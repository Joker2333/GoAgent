//go:build linux

package skills

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// LoadDir loads a local collection of skill directories. On Linux every path
// component is opened relative to an already-open directory descriptor with
// O_NOFOLLOW: links, including a symlink root or ancestor, fail closed. The
// resulting registry holds no file handles and never reads the directory again.
func LoadDir(root string, opts ...Option) (*Registry, error) {
	if root == "" {
		return nil, fmt.Errorf("%w: empty root", ErrInvalid)
	}
	// Reject lexical traversal before filepath.Abs can clean it away.
	for _, p := range strings.Split(filepath.ToSlash(root), "/") {
		if p == ".." {
			return nil, fmt.Errorf("%w: parent traversal", ErrInvalid)
		}
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	f, err := os.Open("/")
	if err != nil {
		return nil, err
	}
	for _, component := range strings.Split(strings.TrimPrefix(abs, "/"), "/") {
		if component == "" {
			continue
		}
		fd, openErr := syscall.Openat(int(f.Fd()), component, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		f.Close()
		if openErr != nil {
			return nil, fmt.Errorf("%w: open root component %q (links forbidden): %v", ErrInvalid, component, openErr)
		}
		f = os.NewFile(uintptr(fd), component)
	}
	defer f.Close()
	return LoadFS(secureDirFS{root: f}, ".", opts...)
}

type secureDirFS struct{ root *os.File }

func (s secureDirFS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) || strings.Contains(name, "\\") {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	fd, err := syscall.Openat(int(s.root.Fd()), ".", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if name == "." {
		return os.NewFile(uintptr(fd), name), nil
	}
	parts := strings.Split(name, "/")
	for i, component := range parts {
		flags := syscall.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC | syscall.O_NONBLOCK
		if i < len(parts)-1 {
			flags |= syscall.O_DIRECTORY
		}
		next, openErr := syscall.Openat(fd, component, flags, 0)
		syscall.Close(fd)
		if openErr != nil {
			return nil, fmt.Errorf("%w: open %s (links forbidden): %v", ErrInvalid, name, openErr)
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), name), nil
}
