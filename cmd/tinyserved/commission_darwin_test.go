//go:build darwin && cgo

package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"tinyserve/internal/state"
)

func setupPreQueue(t *testing.T) (string, string) {
	t.Helper()
	data, root := t.TempDir(), t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Mkdir(data+"/generated", 0700))
	must(os.WriteFile(data+"/generated/skip-autorecover-once", nil, 0600))
	store, err := state.NewSQLiteStore(data + "/state.db")
	must(err)
	must(store.Close())
	raw, err := os.ReadFile(data + "/state.db")
	must(err)
	stat := func(path string) *syscall.Stat_t { f, e := os.Stat(path); must(e); return f.Sys().(*syscall.Stat_t) }
	spent := root + "/commission.spent"
	must(os.WriteFile(spent, nil, 0600))
	must(os.Chmod(spent, 0660))
	s, b := stat(data+"/state.db"), stat(spent)
	ticket := fmt.Sprintf("pre-queue-v1:gui/%d/homebrew.mxcl.tinyserve:%d:%d:%x:%d:%d\n", os.Geteuid(), s.Dev, s.Ino, sha256.Sum256(raw), b.Dev, b.Ino)
	must(os.WriteFile(root+"/commission.record", []byte(ticket), 0440))
	must(os.Chmod(root+"/commission.record", 0440))
	must(syscall.Chflags(spent, 4))
	t.Cleanup(func() { must(syscall.Chflags(spent, 0)) })
	return data, root
}
func TestCommission(t *testing.T) {
	data, root := setupPreQueue(t)
	uid := uint32(os.Geteuid())
	if err := commission(data, root, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := firstIdentity(data, uid); err != nil {
		t.Fatal(err)
	}
	if err := checkHandover(data); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(root+"/commission.spent", 0); err == nil {
		t.Fatal("append marker reset")
	}
	if err := os.RemoveAll(data + "/protected-keinemagie"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(data + "/protected-keinemagie.identity"); err != nil {
		t.Fatal(err)
	}
	if commission(data, root, uid) == nil {
		t.Fatal("replay after total local loss")
	}
}

func TestCommissionCrash(t *testing.T) {
	uid := uint32(os.Geteuid())
	if data := os.Getenv("TS_TEST_SPEND_DIR"); data != "" {
		if spendCommission(data, os.Getenv("TS_TEST_SPEND_ROOT"), uid) != nil {
			t.Fatal("spend")
		}
		os.Exit(73)
	}
	data, root := setupPreQueue(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestCommissionCrash$")
	cmd.Env = append(os.Environ(), "TS_TEST_SPEND_DIR="+data, "TS_TEST_SPEND_ROOT="+root)
	if err := cmd.Run(); err == nil || cmd.ProcessState.ExitCode() != 73 {
		t.Fatal(err)
	}
	if commission(data, root, uid) == nil {
		t.Fatal("retry after crash")
	}
	if _, err := os.Lstat(data + "/protected-keinemagie"); !os.IsNotExist(err) {
		t.Fatal("queue appeared")
	}
}
func TestCommissionRefusals(t *testing.T) {
	if firstStartup([]string{"tinyserved", "init-first-ledger", "--reset"}) == nil {
		t.Fatal("extra args fall through to daemon")
	}
	for _, path := range []string{"state.db", "state.db-wal", "protected-keinemagie", "protected-keinemagie.identity", "protected-keinemagie.old", "missing-record"} {
		data, root := setupPreQueue(t)
		if path == "missing-record" {
			if err := os.Remove(root + "/commission.record"); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(data+"/"+path, []byte("changed"), 0600); err != nil {
			t.Fatal(err)
		}
		if commission(data, root, uint32(os.Geteuid())) == nil {
			t.Fatal(path)
		}
		if f, err := os.Stat(root + "/commission.spent"); err != nil || f.Size() != 0 {
			t.Fatal("spent on refusal", path)
		}
	}
}

func TestCommissionOffline(t *testing.T) {
	for _, pids := range []string{"", "99\n", "42\n99\n", "42\n42\n"} {
		if onlyInitializer(pids, 42) {
			t.Fatal("ambiguous process inventory")
		}
	}
	if !onlyInitializer("42\n", 42) {
		t.Fatal("initializer missing")
	}
}
