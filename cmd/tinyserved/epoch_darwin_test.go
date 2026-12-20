//go:build darwin && cgo

package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"tinyserve/internal/api"
)

func fixtureEpoch(t *testing.T) (string, string) {
	d, r := setupPreQueue(t)
	old, err := os.ReadFile(r + "/commission.record")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(r + "/commission.record"); err != nil {
		t.Fatal(err)
	}
	review := "unknown-attempts-reviewed:keinemagie:" + strings.TrimPrefix(strings.TrimSpace(string(old)), "pre-queue-v1:") + fmt.Sprintf(":%x\n", sha256.Sum256([]byte("disposable review")))
	for name, value := range map[string]string{"attempts.review": review, "commission.record": fmt.Sprintf("brew-0.1.24:keinemagie:new-epoch:%x\n", sha256.Sum256([]byte(review)))} {
		if err = os.WriteFile(r+"/"+name, []byte(value), 0440); err != nil {
			t.Fatal(err)
		}
		if err = os.Chmod(r+"/"+name, 0440); err != nil {
			t.Fatal(err)
		}
	}
	return d, r
}
func TestBrewEnrollment(t *testing.T) {
	uid := uint32(os.Geteuid())
	d, r := fixtureEpoch(t)
	if commission(d, r, uid) == nil {
		t.Fatal("wrong mode")
	}
	if err := enroll(d, r, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := loadEpoch(d, r, uid); err == nil {
		t.Fatal("no seal")
	}
	id, err := firstIdentity(d, uid)
	if err != nil {
		t.Fatal(err)
	}
	ticket, _ := os.ReadFile(r + "/commission.record")
	script := "#!/bin/sh\nexit 1\n"
	if err = os.WriteFile(r+"/adapter", []byte(script), 0550); err != nil {
		t.Fatal(err)
	}
	seal := fmt.Sprintf("keinemagie-v1:%x:%s:%x:%x:%x\n", sha256.Sum256(ticket), id, sha256.Sum256([]byte(script)), sha256.Sum256([]byte("new token")), sha256.Sum256([]byte("new admin")))
	if err = os.WriteFile(r+"/anchor", []byte(seal), 0440); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(r+"/anchor", 0440); err != nil {
		t.Fatal(err)
	}
	if _, err := loadEpoch(d, r, uid); err == nil {
		t.Fatal("accepted pre-fence v1 seal")
	}
	if err = os.Remove(r + "/anchor"); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(r+"/anchor", []byte(strings.Replace(seal, "keinemagie-v1:", "keinemagie-v2:", 1)), 0440); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(r+"/anchor", 0440); err != nil {
		t.Fatal(err)
	}
	e, err := loadEpoch(d, r, uid)
	if err != nil || e == nil || e.Verify() != nil {
		t.Fatal("reopen", err)
	}
	if err := api.CheckFirstEpoch(d, e); err != nil {
		t.Fatal(err)
	}
	bad := *e
	bad.AdapterSHA256 = strings.Repeat("0", 64)
	if api.CheckFirstEpoch(d, &bad) == nil {
		t.Fatal("wrong adapter accepted by offline check")
	}
	bad = *e
	bad.Identity = strings.Repeat("0", 64)
	if api.CheckFirstEpoch(d, &bad) == nil {
		t.Fatal("foreign ledger accepted by offline check")
	}
	h := &api.Handler{BrewEpoch: e}
	started := false
	stop, err := h.StartProtected(context.Background(), http.NewServeMux(), d, func(held bool) error { started = held; return nil })
	if err != nil {
		t.Fatal(err)
	}
	stop()
	if !started {
		t.Fatal("brew startup must run with the unconfirmed epoch restricted")
	}
	t.Setenv("TINYSERVE_KM_FIRST_AUTHORITY", "1")
	started = false
	stop, err = startDelivery(context.Background(), &api.Handler{BrewEpoch: e}, http.NewServeMux(), d, func(bool) error { started = true; return nil })
	if err == nil {
		stop()
		t.Fatal("served without launchd socket")
	}
	if !started || !strings.Contains(err.Error(), "first authority unavailable") {
		t.Fatal("combined startup did not reach activation", err)
	}
	if err := checkHandover(d); err != nil {
		t.Fatal("failed activation retained lock", err)
	}
	if err = os.Remove(d + "/protected-keinemagie.identity"); err != nil {
		t.Fatal(err)
	}
	if e.Verify() == nil || enroll(d, r, uid) == nil {
		t.Fatal("lost anchor")
	}
	if err = os.RemoveAll(d + "/protected-keinemagie"); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(r + "/anchor"); err != nil {
		t.Fatal(err)
	}
	if enroll(d, r, uid) == nil {
		t.Fatal("replay")
	}
}
func TestBrewCrash(t *testing.T) {
	uid := uint32(os.Geteuid())
	if d := os.Getenv("TS_BREW_TEST_DIR"); d != "" {
		if spend(d, os.Getenv("TS_BREW_TEST_ROOT"), uid, true) != nil {
			t.Fatal("spend")
		}
		os.Exit(73)
	}
	d, r := fixtureEpoch(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestBrewCrash$")
	cmd.Env = append(os.Environ(), "TS_BREW_TEST_DIR="+d, "TS_BREW_TEST_ROOT="+r)
	if cmd.Run() == nil || cmd.ProcessState.ExitCode() != 73 {
		t.Fatal("crash")
	}
	if enroll(d, r, uid) == nil {
		t.Fatal("retry")
	}
}
func TestBrewNegative(t *testing.T) {
	if firstStartup([]string{"tinyserved", "enroll-keinemagie", "--force"}) == nil {
		t.Fatal("extra args")
	}
	for _, name := range []string{"attempts.review", "commission.record", "protected-keinemagie.old", "protected-keinemagie.identity", "state.db-wal", "anchor", "append", "state.db"} {
		d, r := fixtureEpoch(t)
		var err error
		switch name {
		case "attempts.review", "commission.record":
			err = os.Remove(r + "/" + name)
		case "anchor":
			err = os.WriteFile(r+"/anchor", nil, 0600)
		case "append":
			err = syscall.Chflags(r+"/commission.spent", 0)
		default:
			err = os.WriteFile(d+"/"+name, []byte("old"), 0600)
		}
		if err != nil {
			t.Fatal(err)
		}
		if enroll(d, r, uint32(os.Geteuid())) == nil {
			t.Fatal(name)
		}
		if st, err := os.Stat(r + "/commission.spent"); err != nil || st.Size() != 0 {
			t.Fatal(name)
		}
	}
}

func TestFirstBrewBytes(t *testing.T) {
	job, err := readFirstJob("../../docs/launchd/first-authority.plist")
	if err != nil {
		t.Fatal(err)
	}
	env := job.EnvironmentVariables
	dir := t.TempDir()
	source, copyPath := dir+"/brew", dir+"/tinyserved"
	// Exercise a real Mach-O copy, not a path comparison or version label.
	binary, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{source, copyPath} {
		if err := os.WriteFile(path, binary, 0550); err != nil {
			t.Fatal(err)
		}
	}
	env["TINYSERVE_FIRST_BREW_SHA256"] = fmt.Sprintf("%x", sha256.Sum256(binary))
	if err := job.checkEnvironment(true); err != nil {
		t.Fatal(err)
	}
	if err := job.checkBrewBytes(true, source, copyPath); err != nil {
		t.Fatal(err)
	}
	if job.checkBrewBytes(false, source, copyPath) == nil {
		t.Fatal("lost enrollment")
	}
	env["TINYSERVE_KM_ADAPTER"] = "/override"
	if job.checkBrewBytes(true, source, copyPath) == nil {
		t.Fatal("adapter override")
	}
	delete(env, "TINYSERVE_KM_ADAPTER")
	for _, path := range []string{source, copyPath} {
		if err := os.Chmod(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("changed"), 0700); err != nil {
			t.Fatal(err)
		}
		if job.checkBrewBytes(true, source, copyPath) == nil {
			t.Fatal("package drift", path)
		}
		if err := os.WriteFile(path, binary, 0700); err != nil {
			t.Fatal(err)
		}
	}
	delete(env, "TINYSERVE_FIRST_BREW_SHA256")
	if job.checkBrewBytes(true, source, copyPath) == nil || job.checkBrewBytes(false, source, copyPath) != nil {
		t.Fatal("wrong mode")
	}
}
