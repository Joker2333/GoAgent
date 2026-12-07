//go:build !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly

package sqlite

import "errors"

func acquireLock(string) (*fileLock, error) {
	return nil, errors.New("sqlite Store requires a supported Unix local filesystem with flock")
}
