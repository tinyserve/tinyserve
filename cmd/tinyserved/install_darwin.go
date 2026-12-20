//go:build darwin && cgo

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"tinyserve/internal/api"
)

const firstRoot = "/Library/Keinemagie"
const firstProgram = firstRoot + "/tinyserved"
const firstPlist = "/Library/LaunchDaemons/dev.tinyserve.daemon.plist"

type firstSocket struct {
	SockType, SockPathName string
	SockPassive            bool
	SockPathMode           int
}
type firstJob struct {
	Label, UserName, ProcessType string
	ProgramArguments             []string
	EnvironmentVariables         map[string]string
	Sockets                      map[string]firstSocket
	RunAtLoad                    bool
	KeepAlive                    map[string]bool
	ThrottleInterval             int
}

func readFirstJob(path string) (firstJob, error) {
	var j firstJob
	out, err := exec.Command("/usr/bin/plutil", "-convert", "json", "-o", "-", path).Output()
	if err != nil {
		return j, err
	}
	d := json.NewDecoder(bytes.NewReader(out))
	d.DisallowUnknownFields()
	err = d.Decode(&j)
	return j, err
}
func (j firstJob) validate(name, home string) error {
	env := j.EnvironmentVariables
	socket := firstSocket{"stream", firstRoot + "/first-authority.sock", true, 0666}
	if name == "root" || name == "" || j.UserName != name || env["HOME"] != home ||
		env["TINYSERVE_KM_FIRST_AUTHORITY"] != "1" || j.Label != "dev.tinyserve.daemon" ||
		!slices.Equal(j.ProgramArguments, []string{firstProgram, "first-launchd"}) ||
		len(j.Sockets) != 1 || j.Sockets["FirstAuthority"] != socket {
		return fmt.Errorf("invalid first-authority launch job or runtime account")
	}
	return nil
}

func protectedNode(path string, owner uint32, kind os.FileMode) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	st := info.Sys().(*syscall.Stat_t)
	if info.Mode().Type() != kind || info.Mode()&(0022|os.ModeSetuid|os.ModeSetgid) != 0 || st.Uid != owner || (kind == 0 && st.Nlink != 1) {
		return fmt.Errorf("unprotected first-authority path: %s", path)
	}
	switch filepath.Base(path) {
	case "first-policy2.json", "first-publication.json":
		if info.Mode() != 0444 {
			return fmt.Errorf("immutable 0444 pin required: %s", path)
		}
	}
	return noExtendedACL(path)
}

func noExtendedACL(path string) error {
	// Darwin ls -e emits an extra line per extended ACL entry. Reject even
	// benign ACLs here rather than guessing effective rights for other users.
	out, err := exec.Command("/bin/ls", "-lde", path).CombinedOutput()
	if err != nil || bytes.Count(out, []byte("\n")) != 1 {
		return fmt.Errorf("ACL or unreadable metadata: %s", path)
	}
	return nil
}

// Pin existing mutable databases by inode, not their changing contents.
func firstIdentity(data string, uid uint32) (string, error) {
	q := data + "/protected-keinemagie"
	for _, dir := range []string{data, q} {
		if err := protectedNode(dir, uid, os.ModeDir); err != nil {
			return "", err
		}
	}
	var ino []uint64
	for _, path := range []string{data + "/state.db", q + "/queue.db", q + ".identity"} {
		if err := protectedNode(path, uid, 0); err != nil {
			return "", err
		}
		f, err := os.Lstat(path)
		if err != nil || f.Size() == 0 {
			return "", fmt.Errorf("missing or empty %s", path)
		}
		ino = append(ino, f.Sys().(*syscall.Stat_t).Ino)
	}
	anchor, err := os.ReadFile(q + ".identity")
	if err != nil || len(anchor) != 64 {
		return "", fmt.Errorf("invalid ledger anchor")
	}
	return fmt.Sprintf("%d:%d:%x", ino[0], ino[1], sha256.Sum256(anchor)), nil
}

func (j firstJob) checkEnvironment(offline bool) error {
	env := j.EnvironmentVariables
	if !offline {
		for _, entry := range os.Environ() {
			key, value, _ := strings.Cut(entry, "=")
			if (strings.HasPrefix(key, "DOCKER_") || strings.HasPrefix(key, "TINYSERVE_")) && env[key] != value {
				return fmt.Errorf("unreviewed launch setting: %s", key)
			}
		}
	}
	for key, v := range env {
		switch key {
		case "HOME", "PATH", "DOCKER_CONTEXT", "DOCKER_HOST", "DOCKER_CONFIG", "TINYSERVE_API", "TINYSERVE_UI_ADDR", "TINYSERVE_WEBHOOK_ADDR", "TINYSERVE_FIRST_IDENTITY", "TINYSERVE_FIRST_BREW_SHA256", "TINYSERVE_KM_FIRST_AUTHORITY", "TINYSERVE_KM_ADAPTER", "TINYSERVE_KM_ADAPTER_SHA256", "TINYSERVE_KM_TOKEN_SHA256", "TINYSERVE_KM_MAINTENANCE_SHA256":
		default:
			return fmt.Errorf("unreviewed environment key: %s", key)
		}
		if !offline && os.Getenv(key) != v {
			return fmt.Errorf("launch environment mismatch: %s", key)
		}
	}
	if env["PATH"] != firstRoot+"/bin:/usr/bin:/bin:/usr/sbin:/sbin" || (env["DOCKER_CONTEXT"] == "" && env["DOCKER_HOST"] == "") {
		return fmt.Errorf("protected PATH and explicit Docker target required")
	}
	return nil
}

func (j firstJob) checkBrewBytes(enrolled bool, source, installed string) error {
	env := j.EnvironmentVariables
	pin, present := env["TINYSERVE_FIRST_BREW_SHA256"]
	if !enrolled && !present {
		return nil // independently commissioned legacy ledger
	}
	if !enrolled || !hexPin.MatchString(pin) {
		return fmt.Errorf("first job and Homebrew enrollment disagree")
	}
	for key := range env {
		if strings.HasPrefix(key, "TINYSERVE_KM_") && key != "TINYSERVE_KM_FIRST_AUTHORITY" {
			return fmt.Errorf("enrolled job cannot override sealed credentials")
		}
	}
	// Never execute the writable opt path. Both files must match the independent plist pin.
	for _, path := range []string{source, installed} {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Mode().Perm()&0111 == 0 {
			return fmt.Errorf("invalid Homebrew executable: %s", path)
		}
		raw, err := os.ReadFile(path)
		if err != nil || fmt.Sprintf("%x", sha256.Sum256(raw)) != pin {
			return fmt.Errorf("Homebrew executable drift: %s", path)
		}
	}
	return nil
}

func checkFirstInstall(offline bool) error {
	u, err := user.Current()
	if err != nil || os.Geteuid() == 0 || os.Getuid() != os.Geteuid() {
		return fmt.Errorf("existing nonroot daemon user required")
	}
	for _, dir := range []string{"/", "/Library", "/Library/LaunchDaemons", firstRoot} {
		if err := protectedNode(dir, 0, os.ModeDir); err != nil {
			return err
		}
	}
	info, err := os.Lstat(firstRoot)
	if err != nil || info.Mode().Perm() != 0750 {
		return fmt.Errorf("private 0750 authority directory required")
	}
	for _, path := range []string{firstProgram, firstPlist, firstRoot + "/first-publication.json", firstRoot + "/first-policy2.json", firstRoot + "/first.json", firstRoot + "/recovery.json"} {
		if path == firstRoot+"/recovery.json" {
			if _, err := os.Lstat(path); os.IsNotExist(err) {
				continue
			}
		}
		if err := protectedNode(path, 0, 0); err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		f.Close()
	}
	if err := api.CheckFirstInstallation(); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil || exe != firstProgram {
		return fmt.Errorf("use installed protected executable")
	}
	j, err := readFirstJob(firstPlist)
	if err != nil {
		return err
	}
	if err = j.validate(u.Username, u.HomeDir); err != nil {
		return err
	}
	env := j.EnvironmentVariables
	if err := j.checkEnvironment(offline); err != nil {
		return err
	}

	if err := protectedNode(firstRoot+"/bin", 0, os.ModeDir); err != nil {
		return err
	}
	if err := protectedNode(firstRoot+"/bin/docker", 0, 0); err != nil {
		return err
	}
	if p := env["TINYSERVE_KM_ADAPTER"]; p != "" {
		if !strings.HasPrefix(p, firstRoot+"/") || filepath.Clean(p) != p || filepath.Dir(p) != firstRoot {
			return fmt.Errorf("adapter outside protected directory")
		}
		if err := protectedNode(p, 0, 0); err != nil {
			return err
		}
	}
	data := filepath.Join(u.HomeDir, "Library/Application Support/tinyserve")
	if resolved, err := filepath.EvalSymlinks(data); err != nil || resolved != data {
		return fmt.Errorf("unsafe existing data directory")
	}
	id, err := firstIdentity(data, uint32(os.Geteuid()))
	if err != nil {
		return err
	}
	if id != env["TINYSERVE_FIRST_IDENTITY"] {
		return fmt.Errorf("state or protected ledger identity mismatch")
	}
	epoch, err := brewStartup(data)
	if err != nil {
		return err
	}
	if err := j.checkBrewBytes(epoch != nil, "/opt/homebrew/opt/tinyserve/bin/tinyserved", firstProgram); err != nil {
		return err
	}
	if epoch != nil {
		if err := api.CheckFirstEpoch(data, epoch); err != nil {
			return err
		}
	}
	if offline {
		if _, err := os.Lstat(firstRoot + "/first-authority.sock"); !os.IsNotExist(err) {
			return fmt.Errorf("authority socket already exists or inaccessible")
		}
		return checkHandover(data)
	}
	if os.Getppid() != 1 {
		return fmt.Errorf("system launchd parent required")
	}
	return nil
}

// A point-in-time check only. The operator must disable the old supervisor;
// openQueue takes the lifetime lock before recovery or worker dispatch.
func checkHandover(data string) error {
	marker, err := os.Lstat(data + "/generated/skip-autorecover-once")
	if err != nil || !marker.Mode().IsRegular() {
		return fmt.Errorf("install handover barrier required")
	}
	f, err := os.Open(data + "/protected-keinemagie")
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("ledger still owned or unavailable: %w", err)
	}
	return nil
}
