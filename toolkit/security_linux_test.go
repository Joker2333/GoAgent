//go:build linux

package toolkit

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
)

func mkfifo(p string) error { return unix.Mkfifo(p, 0600) }

func TestDirectorySymlinkExchangeRace(t *testing.T) {
	k := newFixture(t, Config{AllowWrites: true})
	outside := t.TempDir()
	put(t, outside, "secret", "OUTSIDE")
	put(t, k.cfg.Root, "victim/secret", "INSIDE")
	if err := os.Symlink(outside, filepath.Join(k.cfg.Root, "alternate")); err != nil {
		t.Fatal(err)
	}
	fd := int(k.root.Fd())
	if err := unix.Renameat2(fd, "victim", fd, "alternate", unix.RENAME_EXCHANGE); err != nil {
		t.Skipf("RENAME_EXCHANGE unavailable: %v", err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := unix.Renameat2(fd, "victim", fd, "alternate", unix.RENAME_EXCHANGE); err != nil {
				t.Errorf("exchange: %v", err)
				return
			}
		}
	}()
	for i := 0; i < 250; i++ {
		r, e := invoke(t, k, "read", map[string]any{"path": "victim/secret"})
		if e == nil {
			v := decoded[map[string]any](t, r)
			if v["content"] != "INSIDE" {
				t.Errorf("escaped read: %s", r.JSON)
			}
		}
		_, _ = invoke(t, k, "write", map[string]any{"path": "victim/created", "content": "local", "create_only": true})
	}
	close(stop)
	wg.Wait()
	if b, _ := os.ReadFile(filepath.Join(outside, "secret")); string(b) != "OUTSIDE" {
		t.Fatal("outside changed")
	}
	if _, e := os.Stat(filepath.Join(outside, "created")); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("write followed exchanged directory symlink")
	}
}

func TestLeafSymlinkExchangeRace(t *testing.T) {
	k := newFixture(t, Config{AllowWrites: true})
	outside := t.TempDir()
	put(t, outside, "secret", "OUTSIDE")
	put(t, k.cfg.Root, "victim", "INSIDE")
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(k.cfg.Root, "alternate")); err != nil {
		t.Fatal(err)
	}
	fd := int(k.root.Fd())
	if err := unix.Renameat2(fd, "victim", fd, "alternate", unix.RENAME_EXCHANGE); err != nil {
		t.Skipf("exchange: %v", err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := unix.Renameat2(fd, "victim", fd, "alternate", unix.RENAME_EXCHANGE); err != nil {
				t.Errorf("exchange %v", err)
				return
			}
		}
	}()
	for i := 0; i < 250; i++ {
		r, e := execute(t, context.Background(), k, "read", json.RawMessage(`{"path":"victim"}`))
		if e == nil && decoded[map[string]any](t, r)["content"] != "INSIDE" {
			t.Errorf("leaf escaped: %s", r.JSON)
		}
	}
	close(stop)
	wg.Wait()
}
