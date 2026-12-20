//go:build darwin && !cgo

package main

import "testing"

func TestBrewNoDowngrade(t *testing.T) {
	if _, err := installedEpoch(t.TempDir()); err == nil {
		t.Fatal("unsupported build ignored enrollment")
	}
}
