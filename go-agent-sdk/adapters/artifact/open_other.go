//go:build !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly

package artifact

import (
	"errors"
	"os"
)

func openReadNoFollow(string) (*os.File, error) {
	return nil, errors.New("artifact Store requires a supported Unix filesystem")
}
