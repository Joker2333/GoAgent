//go:build !linux

package skills

import "fmt"

// LoadDir requires Linux openat/no-follow semantics in this release. On other
// platforms use LoadRegistry or a vetted, stable fs.FS with LoadFS; this method
// fails closed rather than silently providing weaker symlink protection.
func LoadDir(root string, opts ...Option) (*Registry, error) {
	return nil, fmt.Errorf("%w: LoadDir requires Linux; use vetted LoadFS or LoadRegistry", ErrInvalid)
}
