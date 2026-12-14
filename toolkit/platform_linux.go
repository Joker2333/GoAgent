//go:build linux

package toolkit

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path"
	"strings"

	"golang.org/x/sys/unix"
)

const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK

func openRoot(p string) (*os.File, error) {
	if !strings.HasPrefix(p, "/") || strings.ContainsRune(p, 0) || path.Clean(p) != p {
		return nil, errors.New("Root must be a clean absolute directory path")
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return nil, errors.New("Root traversal forbidden")
		}
	}
	fd, err := unix.Open("/", dirFlags, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "/")
	if p == "/" {
		return f, nil
	}
	for _, part := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		next, e := openChild(f, part, true)
		f.Close()
		if e != nil {
			return nil, e
		}
		f = next
	}
	return f, nil
}

func openChild(parent *os.File, name string, directory bool) (*os.File, error) {
	// The caller supplies a single validated component. O_NONBLOCK prevents a
	// swapped FIFO/device from hanging open; fstat below rejects nonregular files.
	if name == "" || name == ".." || strings.ContainsAny(name, "/\x00") {
		return nil, errors.New("invalid path component")
	}
	flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
	if directory {
		flags = dirFlags
	}
	fd, err := unix.Openat(int(parent.Fd()), name, flags, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if (directory && !st.IsDir()) || (!directory && !st.Mode().IsRegular()) {
		f.Close()
		return nil, errors.New("not a regular file/directory")
	}
	return f, nil
}

func openRelative(root *os.File, p string, directory bool) (*os.File, error) {
	if err := validPath(p, directory); err != nil {
		return nil, err
	}
	// openat(".") creates an independent directory offset, unlike dup(2).
	cur, err := openChild(root, ".", true)
	if err != nil {
		return nil, err
	}
	if p == "." {
		return cur, nil
	}
	parts := strings.Split(p, "/")
	for i, part := range parts {
		next, e := openChild(cur, part, i < len(parts)-1 || directory)
		cur.Close()
		if e != nil {
			return nil, e
		}
		cur = next
	}
	return cur, nil
}

func entryKind(parent *os.File, name string) (string, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(int(parent.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return "", err
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		return "directory", nil
	case unix.S_IFREG:
		return "file", nil
	case unix.S_IFLNK:
		return "symlink", nil
	default:
		return "special", nil
	}
}

func temporary(parent *os.File) (*os.File, string, error) {
	var b [16]byte
	for i := 0; i < 8; i++ {
		if _, err := rand.Read(b[:]); err != nil {
			return nil, "", err
		}
		name := ".toolkit-" + hex.EncodeToString(b[:])
		fd, err := unix.Openat(int(parent.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		return os.NewFile(uintptr(fd), name), name, nil
	}
	return nil, "", errors.New("temporary name collisions")
}

func unlinkTemp(parent *os.File, name string) error {
	return unix.Unlinkat(int(parent.Fd()), name, 0)
}

func renameTemp(parent *os.File, from, to string, createOnly bool) error {
	if createOnly {
		// No check-then-rename fallback: fail closed when RENAME_NOREPLACE is not
		// supported by this kernel/filesystem. EEXIST preserves the destination.
		return unix.Renameat2(int(parent.Fd()), from, int(parent.Fd()), to, unix.RENAME_NOREPLACE)
	}
	return unix.Renameat(int(parent.Fd()), from, int(parent.Fd()), to)
}
