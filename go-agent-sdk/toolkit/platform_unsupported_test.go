//go:build !linux

package toolkit

import "testing"

func TestUnsupportedFailsClosed(t *testing.T) {
	if k, err := New(Config{Root: "/"}); err == nil {
		k.Close()
		t.Fatal("unsupported platform did not fail closed")
	}
}
