package artifact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	agent "github.com/Joker2333/GoAgent/go-agent-sdk"
)

var alice = agent.Scope{Namespace: "tenant-a", Subject: "alice"}

func openTest(t *testing.T) (*Store, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "artifacts")
	store, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	return store, root
}

func TestDurableRestartAndCopies(t *testing.T) {
	store, root := openTest(t)
	ctx := context.Background()
	data := []byte("immutable artifact bytes")
	ref, err := store.Put(ctx, alice, "text/plain", data)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	if !ref.Durable || ref.Retention == "" || ref.Size != int64(len(data)) || ref.SHA256 != hex.EncodeToString(digest[:]) || ref.Scope != alice {
		t.Fatalf("bad reference: %#v", ref)
	}
	data[0] = 'X'
	store, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(ctx, alice, ref)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "immutable artifact bytes" {
		t.Fatalf("mutated artifact: %q", got)
	}
	got[0] = 'Y'
	again, err := store.Get(ctx, alice, ref)
	if err != nil || string(again) != "immutable artifact bytes" {
		t.Fatalf("read aliases persistent bytes: %q %v", again, err)
	}
	duplicate, err := store.Put(ctx, alice, "text/plain", again)
	if err != nil {
		t.Fatal(err)
	}
	if ref.ID == duplicate.ID {
		t.Fatal("Put overwrote an immutable artifact identity")
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("unexpected publication/staging entries: %d", len(entries))
	}
}

func TestScopedReferences(t *testing.T) {
	store, _ := openTest(t)
	ctx := context.Background()
	ref, err := store.Put(ctx, alice, "text/plain", []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	for _, stranger := range []agent.Scope{{Namespace: "tenant-b", Subject: "alice"}, {Namespace: "tenant-a", Subject: "bob"}, {}} {
		if _, err := store.Get(ctx, stranger, ref); !errors.Is(err, ErrScope) {
			t.Fatalf("cross-scope access: %v", err)
		}
		forged := ref
		forged.Scope = stranger
		if _, err := store.Get(ctx, stranger, forged); !errors.Is(err, ErrScope) {
			t.Fatalf("ID granted authorization with forged scope: %v", err)
		}
	}
	for name, mutate := range map[string]func(*agent.Artifact){
		"type":          func(a *agent.Artifact) { a.ContentType = "application/json" },
		"size":          func(a *agent.Artifact) { a.Size++ },
		"checksum":      func(a *agent.Artifact) { a.SHA256 = strings.Repeat("0", 64) },
		"retention":     func(a *agent.Artifact) { a.Retention = "forever" },
		"durability":    func(a *agent.Artifact) { a.Durable = false },
		"traversal":     func(a *agent.Artifact) { a.ID = "../outside" },
		"absolute":      func(a *agent.Artifact) { a.ID = "/etc/passwd" },
		"separator":     func(a *agent.Artifact) { a.ID = strings.Repeat("a", 62) + "/b" },
		"negative size": func(a *agent.Artifact) { a.Size = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			altered := ref
			mutate(&altered)
			if _, err := store.Get(ctx, alice, altered); !errors.Is(err, ErrReference) {
				t.Fatalf("accepted mismatched reference: %v", err)
			}
		})
	}
	missing := ref
	missing.ID = strings.Repeat("0", 64)
	if _, err := store.Get(ctx, alice, missing); !errors.Is(err, agent.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
}

func TestTamper(t *testing.T) {
	for name, mutate := range map[string]func(string, agent.Artifact) error{
		"same size content": func(root string, ref agent.Artifact) error {
			return os.WriteFile(filepath.Join(root, ref.ID, "content"), []byte("SECRET"), 0600)
		},
		"truncated": func(root string, ref agent.Artifact) error {
			return os.WriteFile(filepath.Join(root, ref.ID, "content"), []byte("x"), 0600)
		},
		"expanded": func(root string, ref agent.Artifact) error {
			return os.WriteFile(filepath.Join(root, ref.ID, "content"), []byte("too many bytes"), 0600)
		},
		"metadata": func(root string, ref agent.Artifact) error {
			return os.WriteFile(filepath.Join(root, ref.ID, "metadata.json"), []byte("{broken"), 0600)
		},
		"content symlink": func(root string, ref agent.Artifact) error {
			path := filepath.Join(root, ref.ID, "content")
			if err := os.Remove(path); err != nil {
				return err
			}
			return os.Symlink("/etc/passwd", path)
		},
		"metadata symlink": func(root string, ref agent.Artifact) error {
			path := filepath.Join(root, ref.ID, "metadata.json")
			if err := os.Remove(path); err != nil {
				return err
			}
			return os.Symlink("/etc/passwd", path)
		},
		"directory symlink": func(root string, ref agent.Artifact) error {
			path := filepath.Join(root, ref.ID)
			if err := os.Rename(path, path+"-moved"); err != nil {
				return err
			}
			return os.Symlink(path+"-moved", path)
		},
	} {
		t.Run(name, func(t *testing.T) {
			store, root := openTest(t)
			ref, err := store.Put(context.Background(), alice, "text/plain", []byte("secret"))
			if err != nil {
				t.Fatal(err)
			}
			if err := mutate(root, ref); err != nil {
				t.Fatal(err)
			}
			if _, err := store.Get(context.Background(), alice, ref); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("tamper not detected: %v", err)
			}
		})
	}
}

func TestEmptyAndCanceled(t *testing.T) {
	store, root := openTest(t)
	ctx := context.Background()
	ref, err := store.Put(ctx, alice, "application/octet-stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	data, err := store.Get(ctx, alice, ref)
	if err != nil || len(data) != 0 {
		t.Fatalf("empty artifact: %v %v", data, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.Put(canceled, alice, "text/plain", []byte("no")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put canceled: %v", err)
	}
	if _, err := store.Get(canceled, alice, ref); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get canceled: %v", err)
	}
	if _, err := store.Put(ctx, agent.Scope{}, "text/plain", nil); !errors.Is(err, ErrScope) {
		t.Fatalf("invalid scope: %v", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 {
		t.Fatalf("canceled Put leaked content: %d %v", len(entries), err)
	}
}

func TestConcurrentPutGetAndScopePathSafety(t *testing.T) {
	store, _ := openTest(t)
	scope := agent.Scope{Namespace: "../../tenant", Subject: "/etc/../alice"}
	ctx := context.Background()
	var wg sync.WaitGroup
	ids := make(chan string, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ref, err := store.Put(ctx, scope, "text/plain", bytes.Repeat([]byte("x"), 128*1024))
			if err != nil {
				t.Error(err)
				return
			}
			ids <- ref.ID
			got, err := store.Get(ctx, scope, ref)
			if err != nil || len(got) != 128*1024 {
				t.Errorf("concurrent read: %d %v", len(got), err)
			}
		}()
	}
	wg.Wait()
	close(ids)
	seen := make(map[string]bool)
	for id := range ids {
		if seen[id] {
			t.Fatal("duplicate immutable ID")
		}
		seen[id] = true
	}
}

func TestRootReplacementRejected(t *testing.T) {
	store, root := openTest(t)
	if err := os.Rename(root, root+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(context.Background(), alice, "text/plain", nil); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("root replacement: %v", err)
	}
}

func TestRejectUnroundtrippableMetadata(t *testing.T) {
	store, _ := openTest(t)
	ctx := context.Background()
	invalidScope := agent.Scope{Namespace: string([]byte{0xff}), Subject: "alice"}
	if _, err := store.Put(ctx, invalidScope, "text/plain", nil); !errors.Is(err, ErrScope) {
		t.Fatalf("invalid UTF-8 scope: %v", err)
	}
	if _, err := store.Put(ctx, alice, string([]byte{0xff}), nil); !errors.Is(err, ErrReference) {
		t.Fatalf("invalid UTF-8 content type: %v", err)
	}
	if _, err := store.Put(ctx, alice, strings.Repeat("x", 1024*1024), nil); !errors.Is(err, ErrReference) {
		t.Fatalf("oversized metadata: %v", err)
	}
}
