//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package sqlite

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func acquireLock(path string) (*fileLock, error) {
	lock := &fileLock{}
	ok := false
	defer func() {
		if !ok {
			_ = lock.Close()
		}
	}()
	// Never unlink the sidecar: waiters must continue to lock the same inode.
	for _, name := range []string{path + ".lock", path} {
		fd, err := syscall.Open(name, syscall.O_RDWR|syscall.O_CREAT|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0600)
		if err != nil {
			return nil, fmt.Errorf("open sqlite ownership file: %w", err)
		}
		file := os.NewFile(uintptr(fd), name)
		lock.files = append(lock.files, file)
		info, err := file.Stat()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, errors.New("sqlite ownership/database file must be regular")
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Nlink != 1 {
			return nil, errors.New("hard-linked sqlite ownership/database files are unsupported")
		}
		if err = syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
				return nil, fmt.Errorf("%w: %s", ErrLocked, path)
			}
			return nil, fmt.Errorf("lock sqlite ownership: %w", err)
		}
	}
	ok = true
	return lock, nil
}
