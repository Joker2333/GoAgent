//go:build linux

package toolkit

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestWriteCommitStageTruthfulness(t *testing.T) {
	injected := errors.New("injected local filesystem failure")
	cases := []struct {
		name      string
		configure func(*Toolkit)
		unknown   bool
		committed bool
		code      string
		leak      bool
	}{
		{"temp_sync", func(k *Toolkit) { k.fs.syncTemp = func(*os.File) error { return injected } }, false, false, "toolkit_temporary_sync", false},
		{"temp_close", func(k *Toolkit) { k.fs.closeTemp = func(f *os.File) error { _ = f.Close(); return injected } }, false, false, "toolkit_temporary_close", false},
		{"rename_before", func(k *Toolkit) { k.fs.rename = func(*os.File, string, string, bool) error { return injected } }, true, false, "toolkit_rename", false},
		{"rename_committed_but_error", func(k *Toolkit) {
			k.fs.rename = func(p *os.File, from, to string, create bool) error {
				if err := renameTemp(p, from, to, create); err != nil {
					return err
				}
				return injected
			}
		}, true, true, "toolkit_cleanup", false},
		{"directory_sync", func(k *Toolkit) { k.fs.syncDir = func(*os.File) error { return injected } }, true, true, "toolkit_directory_sync", false},
		{"cleanup_uncertain", func(k *Toolkit) {
			k.fs.syncTemp = func(*os.File) error { return injected }
			k.fs.remove = func(*os.File, string) error { return injected }
		}, true, false, "toolkit_cleanup", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			k := newFixture(t, Config{AllowWrites: true})
			put(t, k.cfg.Root, "file", "before")
			tc.configure(k)
			r, e := invoke(t, k, "write", map[string]any{"path": "file", "content": "after", "expected_sha256": digest([]byte("before"))})
			bad(t, r, e, tc.unknown)
			if r.Error.Code != tc.code {
				t.Fatalf("stage code=%s want=%s", r.Error.Code, tc.code)
			}
			b, err := os.ReadFile(filepath.Join(k.cfg.Root, "file"))
			if err != nil {
				t.Fatal(err)
			}
			want := "before"
			if tc.committed {
				want = "after"
			}
			if string(b) != want {
				t.Fatalf("target=%q want=%q", b, want)
			}
			if tc.name == "directory_sync" {
				v := decoded[writeResult](t, r)
				if !v.Committed || v.Durable {
					t.Fatalf("dishonest receipt %+v", v)
				}
			}
			entries, err := os.ReadDir(k.cfg.Root)
			if err != nil {
				t.Fatal(err)
			}
			if (len(entries) > 1) != tc.leak {
				t.Fatalf("temp cleanup entries=%v leakExpected=%t", entries, tc.leak)
			}
		})
	}
}

func TestCASRecheckedImmediatelyBeforeRename(t *testing.T) {
	k := newFixture(t, Config{AllowWrites: true})
	put(t, k.cfg.Root, "file", "before")
	k.fs.syncTemp = func(f *os.File) error {
		if e := f.Sync(); e != nil {
			return e
		}
		return os.WriteFile(filepath.Join(k.cfg.Root, "file"), []byte("external change"), 0600)
	}
	r, e := invoke(t, k, "write", map[string]any{"path": "file", "content": "wrong", "expected_sha256": digest([]byte("before"))})
	bad(t, r, e, false)
	if r.Error.Code != "toolkit_conflict" {
		t.Fatal(r.Error)
	}
	if b, _ := os.ReadFile(filepath.Join(k.cfg.Root, "file")); string(b) != "external change" {
		t.Fatal("CAS did not recheck")
	}
}

func TestWriteCancellationBeforeAndAfterCommit(t *testing.T) {
	t.Run("before_commit", func(t *testing.T) {
		k := newFixture(t, Config{AllowWrites: true})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		k.fs.syncTemp = func(f *os.File) error { e := f.Sync(); cancel(); return e }
		r, e := execute(t, ctx, k, "write", json.RawMessage(`{"path":"file","content":"after","create_only":true}`))
		bad(t, r, e, false)
		if !errors.Is(e, context.Canceled) {
			t.Fatal(e)
		}
		if _, e := os.Stat(filepath.Join(k.cfg.Root, "file")); !errors.Is(e, os.ErrNotExist) {
			t.Fatal("cancelled commit")
		}
	})
	t.Run("settled_commit", func(t *testing.T) {
		k := newFixture(t, Config{AllowWrites: true})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		k.fs.syncDir = func(f *os.File) error { e := f.Sync(); cancel(); return e }
		r, e := execute(t, ctx, k, "write", json.RawMessage(`{"path":"file","content":"after","create_only":true}`))
		if e != nil || r.Unknown || r.Error != nil {
			t.Fatalf("settled commit was erased %+v %v", r, e)
		}
		v := decoded[writeResult](t, r)
		if !v.Committed || !v.Durable {
			t.Fatalf("receipt %+v", v)
		}
	})
}

type checkingContext struct {
	context.Context
	calls  atomic.Int32
	cancel context.CancelFunc
}

func (c *checkingContext) Err() error {
	if c.calls.Add(1) >= 5 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestMidReadAndTraversalCancellation(t *testing.T) {
	k := newFixture(t, Config{})
	put(t, k.cfg.Root, "file", strings.Repeat("text\n", 100000))
	for _, name := range []string{"read", "grep", "list"} {
		t.Run(name, func(t *testing.T) {
			base, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx := &checkingContext{Context: base, cancel: cancel}
			args := json.RawMessage(`{"path":"file"}`)
			if name == "grep" {
				args = json.RawMessage(`{"query":"text"}`)
			}
			if name == "list" {
				for i := 0; i < 10; i++ {
					put(t, k.cfg.Root, strings.Repeat("x", i+1), "text")
				}
				args = json.RawMessage(`{}`)
			}
			r, e := execute(t, ctx, k, name, args)
			bad(t, r, e, false)
			if !errors.Is(e, context.Canceled) || len(r.JSON) != 0 {
				t.Fatalf("cancel result %+v %v", r, e)
			}
		})
	}
}
