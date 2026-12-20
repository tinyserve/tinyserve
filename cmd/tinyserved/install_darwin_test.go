//go:build darwin && cgo

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestFirstNoEarlyDocker(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/docker", []byte("#!/bin/sh\ntouchfile=$PWD/probed\n: > \"$touchfile\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestFirstRefusesBeforeStartup$")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if _, err := os.Stat(dir + "/probed"); !os.IsNotExist(err) {
		t.Fatal("Docker invoked before installation guard")
	}
}

func TestFirstRefusesBeforeStartup(t *testing.T) {
	t.Setenv("TINYSERVE_KM_FIRST_AUTHORITY", "1")
	t.Setenv("HOME", t.TempDir())
	if err := firstStartup([]string{"tinyserved"}); err == nil {
		t.Fatal("unprotected opt-in")
	}
	if err := firstStartup([]string{"tinyserved", "first-launchd"}); err == nil {
		t.Fatal("unprotected launcher")
	}
	if _, err := os.Stat(os.Getenv("HOME") + "/Library"); !os.IsNotExist(err) {
		t.Fatal("created state")
	}
}

func TestFirstOfflineHandover(t *testing.T) {
	data := t.TempDir()
	for _, dir := range []string{"generated", "protected-keinemagie"} {
		if err := os.Mkdir(data+"/"+dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if checkHandover(data) == nil {
		t.Fatal("missing barrier accepted")
	}
	if err := os.WriteFile(data+"/generated/skip-autorecover-once", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkHandover(data); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(data + "/protected-keinemagie")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if checkHandover(data) == nil {
		t.Fatal("running ledger owner accepted")
	}
}

func TestFirstExisting(t *testing.T) {
	dir := t.TempDir()
	q := dir + "/protected-keinemagie"
	uid := uint32(os.Getuid())
	if err := os.Mkdir(q, 0700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{dir + "/state.db", q + "/queue.db", q + ".identity"} {
		if err := os.WriteFile(p, make([]byte, 64), 0600); err != nil {
			t.Fatal(err)
		}
	}
	id, err := firstIdentity(dir, uid)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(q+"/queue.db", q+"/old"); err != nil {
		t.Fatal(err)
	}
	if _, err = firstIdentity(dir, uid); err == nil {
		t.Fatal("missing ledger accepted")
	}
	if err = os.WriteFile(q+"/queue.db", make([]byte, 64), 0600); err != nil {
		t.Fatal(err)
	}
	if next, err := firstIdentity(dir, uid); err != nil || next == id {
		t.Fatal("replacement not detected", err)
	}
}

func TestFirstEnvironment(t *testing.T) {
	job, err := readFirstJob("../../docs/launchd/first-authority.plist")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range os.Environ() {
		k, _, _ := strings.Cut(e, "=")
		if strings.HasPrefix(k, "DOCKER_") || strings.HasPrefix(k, "TINYSERVE_") {
			t.Setenv(k, "")
		}
	}
	for k, v := range job.EnvironmentVariables {
		t.Setenv(k, v)
	}
	if err := job.checkEnvironment(false); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TINYSERVE_KM_ADAPTER", "/unreviewed")
	if job.checkEnvironment(false) == nil {
		t.Fatal("inherited adapter accepted")
	}
}

func TestFirstJob(t *testing.T) {
	job, err := readFirstJob("../../docs/launchd/first-authority.plist")
	if err != nil {
		t.Fatal(err)
	}
	if err = job.validate("tinyserve", "/Users/tinyserve"); err != nil {
		t.Fatal(err)
	}
	job.UserName = "root"
	if job.validate("root", "/var/root") == nil {
		t.Fatal("root accepted")
	}
	job.UserName = "tinyserve"
	job.Sockets["Other"] = job.Sockets["FirstAuthority"]
	if job.validate("tinyserve", "/Users/tinyserve") == nil {
		t.Fatal("extra socket accepted")
	}
}

func TestFirstProtection(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "first.json")
	if err := os.WriteFile(p, []byte("fixture"), 0640); err != nil {
		t.Fatal(err)
	}
	uid := uint32(os.Getuid())
	if err := protectedNode(p, uid, 0); err != nil {
		t.Fatal(err)
	}
	if protectedNode(p, 0, 0) == nil {
		t.Fatal("user-owned input")
	}
	if err := os.Chmod(p, 0660); err != nil {
		t.Fatal(err)
	}
	if protectedNode(p, uid, 0) == nil {
		t.Fatal("writable input")
	}
	if err := os.Symlink(dir, p+"link"); err != nil {
		t.Fatal(err)
	}
	if protectedNode(p+"link", uid, os.ModeDir) == nil {
		t.Fatal("symlink")
	}
}
func TestFirstInstallPins(t *testing.T) {
	dir := t.TempDir()
	uid := uint32(os.Getuid())
	for _, name := range []string{"first-policy2.json", "first-publication.json"} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("fixture"), 0644); err != nil {
			t.Fatal(err)
		}
		if protectedNode(p, uid, 0) == nil {
			t.Fatal("mutable pin", name)
		}
		if err := os.Chmod(p, 0444); err != nil {
			t.Fatal(err)
		}
		if err := protectedNode(p, uid, 0); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(p, p+".link"); err != nil {
			t.Fatal(err)
		}
		if protectedNode(p, uid, 0) == nil {
			t.Fatal("linked pin", name)
		}
	}
}
