//go:build darwin && cgo

package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"tinyserve/internal/api"
)

var hexPin = regexp.MustCompile(`^[0-9a-f]{64}$`)

func validReview(review, prefix string) bool {
	return strings.HasPrefix(review, prefix) && strings.HasSuffix(review, "\n") && hexPin.MatchString(strings.TrimSuffix(strings.TrimPrefix(review, prefix), "\n"))
}
func approvalFor(review string) string {
	return fmt.Sprintf("brew-0.1.24:keinemagie:new-epoch:%x\n", sha256.Sum256([]byte(review)))
}
func epochRecord(path string, owner uint32) string {
	if protectedNode(path, owner, 0) != nil {
		return ""
	}
	f, err := os.Lstat(path)
	if err != nil || f.Mode() != 0440 || f.Size() > 512 {
		return ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}
func brewAccount(data string) bool {
	u, err := user.Current()
	if err != nil || os.Getuid() != os.Geteuid() || os.Getuid() == 0 || os.Getenv("HOME") != u.HomeDir || data != filepath.Join(u.HomeDir, "Library/Application Support/tinyserve") {
		return false
	}
	if real, err := filepath.EvalSymlinks(data); err != nil || real != data {
		return false
	}
	for _, dir := range []string{"/", "/private", "/private/etc", brewRoot} {
		if protectedNode(dir, 0, os.ModeDir) != nil {
			return false
		}
	}
	st, err := os.Lstat(brewRoot)
	return err == nil && st.Mode().Perm() == 0750
}
func enrollHomebrew() error {
	data := filepath.Join(os.Getenv("HOME"), "Library/Application Support/tinyserve")
	if !brewAccount(data) {
		return errCommission
	}
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "TINYSERVE_KM_") {
			return errCommission
		}
	}
	for _, path := range []string{firstRoot, firstPlist} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			return errCommission
		}
	}
	pids, err := exec.Command("/usr/bin/pgrep", "-x", "tinyserved").Output()
	if err != nil || !onlyInitializer(string(pids), os.Getpid()) {
		return errCommission
	}
	return enroll(data, brewRoot, 0)
}
func installedEpoch(data string) (*api.BrewEpoch, error) {
	if !brewAccount(data) {
		return nil, errCommission
	}
	return loadEpoch(data, brewRoot, 0)
}

// The runtime account can append to the denial witness, but cannot seal a
// ledger. A separate administrator pins the result after offline inspection.
func loadEpoch(data, root string, owner uint32) (*api.BrewEpoch, error) {
	seal := epochRecord(root+"/anchor", owner)
	parts := strings.Split(strings.TrimSuffix(seal, "\n"), ":")
	if len(parts) != 8 || !strings.HasSuffix(seal, "\n") || !hexPin.MatchString(parts[5]) || !hexPin.MatchString(parts[6]) || !hexPin.MatchString(parts[7]) || parts[6] == parts[7] {
		return nil, errCommission
	}
	if _, err := firstIdentity(data, uint32(os.Geteuid())); err != nil {
		return nil, errCommission
	}
	raw, err := os.ReadFile(data + "/protected-keinemagie.identity")
	if err != nil || !hexPin.Match(raw) {
		return nil, errCommission
	}
	verify := func() error {
		if protectedNode(root, owner, os.ModeDir) != nil || epochRecord(root+"/anchor", owner) != seal || protectedNode(root+"/adapter", owner, 0) != nil {
			return errCommission
		}
		id, err := firstIdentity(data, uint32(os.Geteuid()))
		if err != nil || !strings.HasSuffix(id, fmt.Sprintf(":%x", sha256.Sum256(raw))) {
			return errCommission
		}
		ticket := epochRecord(root+"/commission.record", owner)
		review := epochRecord(root+"/attempts.review", owner)
		if review == "" || ticket != approvalFor(review) || !strings.HasPrefix(seal, fmt.Sprintf("keinemagie-v2:%x:%s:", sha256.Sum256([]byte(ticket)), id)) {
			return errCommission
		}
		state, err := os.Lstat(data + "/state.db")
		if err != nil {
			return errCommission
		}
		s := state.Sys().(*syscall.Stat_t)
		path := root + "/commission.spent"
		st, err := os.Lstat(path)
		if err != nil || st.Mode() != 0660 || st.Size() != 6 || noExtendedACL(path) != nil {
			return errCommission
		}
		b := st.Sys().(*syscall.Stat_t)
		if !appendWitness(b, owner) {
			return errCommission
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != "spent\n" {
			return errCommission
		}
		prefix := fmt.Sprintf("unknown-attempts-reviewed:keinemagie:gui/%d/homebrew.mxcl.tinyserve:%d:%d:", os.Geteuid(), s.Dev, s.Ino)
		fields := strings.Split(strings.TrimPrefix(review, prefix), ":")
		if len(fields) != 4 || !hexPin.MatchString(fields[0]) || !validReview(review, fmt.Sprintf("%s%s:%d:%d:", prefix, fields[0], b.Dev, b.Ino)) {
			return errCommission
		}
		return nil
	}
	if err := verify(); err != nil {
		return nil, err
	}
	return &api.BrewEpoch{Identity: string(raw), Verify: verify, AdapterPath: root + "/adapter", AdapterSHA256: parts[5], TokenSHA256: parts[6], MaintenanceSHA256: parts[7]}, nil
}
