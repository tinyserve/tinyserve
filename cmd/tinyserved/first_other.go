//go:build !darwin || !cgo

package main

import (
	"errors"
	"tinyserve/internal/api"
)

func checkFirstInstall(bool) error { return errors.New("first installation requires macOS and cgo") }

func activateFirst(*api.Handler) (func(), error) {
	return nil, errors.New("launchd socket activation requires macOS and cgo")
}
func installedEpoch(string) (*api.BrewEpoch, error) {
	return nil, errors.New("brew enrollment requires macOS and cgo")
}
func enrollHomebrew() error        { return errors.New("requires macOS and cgo") }
func initializeFirstLedger() error { return errors.New("requires macOS and cgo") }
