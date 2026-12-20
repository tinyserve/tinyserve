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
	for path, kind := range map[string]os.FileMode{"state.db": 0, "generated": os.ModeDir, "generated/skip-autorecover-once": 0} {
		f, err := os.Lstat(filepath.Join(dir, path))
		if err != nil || f.Mode().Type() != kind || f.Mode().Perm()&0022 != 0 || f.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || kind == 0 && f.Sys().(*syscall.Stat_t).Nlink != 1 || path == "state.db" && f.Size() == 0 {
			return fmt.Errorf("missing or unsafe %s", path)
		}
	}
	return api.EnrollStandalone(dir, in)
}
