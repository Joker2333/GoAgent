package main

import "testing"

func TestOfflineSameUnit(t *testing.T) {
	if err := run(); err != nil {
		t.Fatal(err)
	}
}
