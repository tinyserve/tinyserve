//go:build darwin && cgo

package main

// #include <sys/stat.h>
import "C"

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"tinyserve/internal/api"
)

var errCommission = errors.New("offline pre-queue commissioning refused")

func commission(data, root string, owner uint32) error {
	return initializeOffline(data, root, owner, false)
}
func enroll(data, root string, owner uint32) error { return initializeOffline(data, root, owner, true) }
func initializeOffline(data, root string, owner uint32, brew bool) error {
	uid := uint32(os.Geteuid())
	for _, dir := range []string{data, data + "/generated"} {
		if protectedNode(dir, uid, os.ModeDir) != nil {
			return errCommission
		}
	}
	if protectedNode(data+"/generated/skip-autorecover-once", uid, 0) != nil {
		return errCommission
	}
	for _, path := range []string{root + "/first-authority.sock", data + "/state.db-wal", data + "/state.db-shm", data + "/state.db-journal"} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			return errCommission
		}
	}
	init := api.InitializeProtectedLedger
	if brew {
		if _, err := os.Lstat(root + "/anchor"); !os.IsNotExist(err) {
			return errCommission
		}
		init = api.InitializeBrewEpoch
	}
	return init(data, func() error { return spend(data, root, owner, brew) })
}

// The reviewed record binds BOTH the quiesced original state and an
// independently provisioned append-only inode outside daemon backups.
func spendCommission(data, root string, owner uint32) error {
	return spend(data, root, owner, false)
}
func spend(data, root string, owner uint32, brew bool) error {
	path := data + "/state.db"
	if protectedNode(path, uint32(os.Geteuid()), 0) != nil {
		return errCommission
	}
	f, err := os.Open(path)
	if err != nil {
		return errCommission
	}
	defer f.Close()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return errCommission
	}
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return errCommission
	}
	s := info.Sys().(*syscall.Stat_t)
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return errCommission
	}
	record := root + "/commission.record"
	if protectedNode(record, owner, 0) != nil {
		return errCommission
	}
	meta, err := os.Lstat(record)
	if err != nil || meta.Mode() != 0440 || meta.Size() > 512 {
		return errCommission
	}
	ticket, err := os.ReadFile(record)
	if err != nil {
		return errCommission
	}
	pathSpent := root + "/commission.spent"
	spent, err := os.OpenFile(pathSpent, os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return errCommission
	}
	defer spent.Close()
	if syscall.Flock(int(spent.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return errCommission
	}
	meta, err = spent.Stat()
	if err != nil || meta.Mode() != 0660 || meta.Size() != 0 || noExtendedACL(pathSpent) != nil {
		return errCommission
	}
	b := meta.Sys().(*syscall.Stat_t)
	if !appendWitness(b, owner) {
		return errCommission
	}
	want := fmt.Sprintf("pre-queue-v1:gui/%d/homebrew.mxcl.tinyserve:%d:%d:%x:%d:%d\n", os.Geteuid(), s.Dev, s.Ino, h.Sum(nil), b.Dev, b.Ino)
	if brew {
		prefix := fmt.Sprintf("unknown-attempts-reviewed:keinemagie:gui/%d/homebrew.mxcl.tinyserve:%d:%d:%x:%d:%d:", os.Geteuid(), s.Dev, s.Ino, h.Sum(nil), b.Dev, b.Ino)
		review := epochRecord(root+"/attempts.review", owner)
		if !validReview(review, prefix) {
			return errCommission
		}
		want = approvalFor(review)
	}
	if string(ticket) != want {
		return errCommission
	}
	// Never open the predecessor through the migrating state constructor.
	u := url.URL{Scheme: "file", Path: path}
	db, err := sql.Open("sqlite", u.String()+"?mode=ro&immutable=1")
	if err != nil {
		return errCommission
	}
	defer db.Close()
	var ok string
	var version int
	if db.QueryRow("PRAGMA quick_check").Scan(&ok) != nil || ok != "ok" || db.QueryRow("SELECT max(version) FROM schema_version").Scan(&version) != nil || version != 5 {
		return errCommission
	}
	if _, err = spent.WriteString("spent\n"); err != nil {
		return errCommission
	}
	return spent.Sync()
}

func initializeFirstLedger() error {
	if _, err := os.Lstat(brewRoot); !os.IsNotExist(err) {
		return errCommission
	}
	u, err := user.Current()
	if err != nil || os.Geteuid() != 501 || os.Getuid() != os.Geteuid() || os.Getenv("HOME") != u.HomeDir || os.Getenv("TINYSERVE_KM_FIRST_AUTHORITY") != "" {
		return errCommission
	}
	exe, err := os.Executable()
	if err != nil || exe != firstProgram {
		return errCommission
	}
	for _, dir := range []string{"/", "/Library", firstRoot} {
		if protectedNode(dir, 0, os.ModeDir) != nil {
			return errCommission
		}
	}
	meta, err := os.Lstat(firstRoot)
	if err != nil || meta.Mode().Perm() != 0750 || protectedNode(firstProgram, 0, 0) != nil {
		return errCommission
	}
	if _, err = os.Lstat(firstPlist); !os.IsNotExist(err) {
		return errCommission
	}
	data := filepath.Join(u.HomeDir, "Library/Application Support/tinyserve")
	if real, err := filepath.EvalSymlinks(data); err != nil || real != data {
		return errCommission
	}
	// A snapshot, not a fence against supervisor respawn.
	pids, err := exec.Command("/usr/bin/pgrep", "-x", "tinyserved").Output()
	if err != nil || !onlyInitializer(string(pids), os.Getpid()) {
		return errCommission
	}
	return commission(data, firstRoot, 0)
}

func appendWitness(b *syscall.Stat_t, owner uint32) bool {
	return b.Uid == owner && b.Nlink == 1 && b.Flags&C.UF_APPEND != 0
}
func onlyInitializer(pids string, pid int) bool { return pids == strconv.Itoa(pid)+"\n" }
