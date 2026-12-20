package main

import (
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"syscall"

	"tinyserve/internal/api"
)

const standaloneCommand = "enroll-standalone-keinemagie"

func standaloneDataDir() (string, error) {
	u, err := user.Current()
	if err != nil || os.Getuid() == 0 || os.Getuid() != os.Geteuid() || u.HomeDir != os.Getenv("HOME") {
		return "", fmt.Errorf("expected the Homebrew service account")
	}
	return filepath.Join(u.HomeDir, "Library", "Application Support", "tinyserve"), nil
}

// Offline only. Reuse the installer's durable, explicitly acknowledged barrier;
// enrollment never runs Compose or edits the service registry.
func enrollStandalone(dir string, in io.Reader) error {
	if err := standaloneStartup(dir); err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(dir, "generated/skip-autorecover-once")); err != nil {
		return err
	}
	return api.EnrollStandalone(dir, in)
}

const ackFile = "km-delivery-handover.ack"

func standaloneStartup(dir string) error {
	proof := "generated/skip-autorecover-once"
	if _, err := os.Lstat(filepath.Join(dir, proof)); os.IsNotExist(err) {
		proof = ackFile
	}
	for path, kind := range map[string]os.FileMode{"state.db": 0, "generated": os.ModeDir, proof: 0} {
		f, err := os.Lstat(filepath.Join(dir, path))
		if err != nil || f.Mode().Type() != kind || f.Mode().Perm()&0022 != 0 || f.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || kind == 0 && f.Sys().(*syscall.Stat_t).Nlink != 1 || path == "state.db" && f.Size() == 0 {
			return fmt.Errorf("missing or unsafe %s", path)
		}
	}
	if proof == ackFile {
		return checkStandaloneAck(dir)
	}
	return nil
}
func checkStandaloneAck(dir string) error {
	id, err := os.ReadFile(filepath.Join(dir, "standalone-keinemagie.identity"))
	if err != nil {
		return err
	}
	b, err := os.ReadFile(filepath.Join(dir, ackFile))
	if err != nil {
		return err
	}
	if len(id) != 64 || string(b) != string(id) {
		return fmt.Errorf("invalid standalone handover")
	}
	return nil
}
func recordStandaloneAck(dir string) error {
	id, err := os.ReadFile(filepath.Join(dir, "standalone-keinemagie.identity"))
	if err != nil || len(id) != 64 {
		return fmt.Errorf("missing standalone identity")
	}
	f, err := os.OpenFile(filepath.Join(dir, ackFile), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if os.IsExist(err) {
		return checkStandaloneAck(dir)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err = f.Write(id); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
