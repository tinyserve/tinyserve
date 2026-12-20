package api

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"tinyserve/internal/docker"
)

const standaloneBase = "standalone-keinemagie"

func StandalonePresent(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if strings.HasPrefix(strings.ToLower(e.Name()), standaloneBase) {
			return true, nil
		}
	}
	return false, nil
}

var errStandalone = errors.New("invalid standalone installation or conflicting managed evidence")

type standaloneConfig struct {
	Container string `json:"container"`
	Source    string `json:"source_sha"`
	Image     string `json:"image"`
	Path      string `json:"adapter"`
	Pin       string `json:"adapter_sha256"`
	Token     string `json:"token_sha256"`
}

func (c standaloneConfig) adapter() adapter { return adapter{c.Path, c.Pin, c.Token} }
func parseStandalone(raw []byte) (standaloneConfig, error) {
	var c standaloneConfig
	if len(raw) > maxMessage || !exactObject(raw, &c) || c.Container != docker.StandaloneContainer || !sourceRE.MatchString(c.Source) || !validPublicationImage(c.Image) || !filepath.IsAbs(c.Path) || !digestRE.MatchString(c.Pin) || !digestRE.MatchString(c.Token) || !c.adapter().pinned(io.Discard) {
		return c, errStandalone
	}
	return c, nil
}
func standaloneEnvironment(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0022 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return errStandalone
	}
	if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir || !filepath.IsAbs(dir) {
		return errStandalone
	}
	for _, path := range []string{firstDir, "/private/etc/tinyserve-keinemagie", "/Library/LaunchDaemons/dev.tinyserve.daemon.plist"} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			return errStandalone
		}
	}
	for _, v := range os.Environ() {
		if strings.HasPrefix(v, "TINYSERVE_KM_") || strings.HasPrefix(v, "TINYSERVE_FIRST_") {
			return errStandalone
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := strings.ToLower(entry.Name())
		if strings.HasPrefix(name, "protected-keinemagie") || strings.HasPrefix(name, standaloneBase) && name != standaloneBase && name != standaloneBase+".identity" {
			return errStandalone
		}
	}
	return nil
}

// EnrollStandalone creates only a new queue; it never synthesizes a delivery.
func EnrollStandalone(dir string, in io.Reader) error {
	raw, err := io.ReadAll(io.LimitReader(in, maxMessage+1))
	if err != nil {
		return err
	}
	if _, err = parseStandalone(raw); err != nil {
		return err
	}
	return createLedger(dir, func() error { return standaloneEnvironment(dir) }, 0, raw)
}
func standaloneIdentity(root string, db windowReader, raw []byte) (string, error) {
	// Include the original schema, not mutable jobs, in the external anchor.
	// A mixed maintenance/standalone database must never enter recovery.
	var schema string
	if err := db.QueryRow(`SELECT group_concat(sql, char(10)) FROM
 (SELECT sql FROM sqlite_schema WHERE sql IS NOT NULL ORDER BY name)
 HAVING (SELECT user_version FROM pragma_user_version)=0`).Scan(&schema); err != nil {
		return "", errStandalone
	}
	var nonce, config string
	if err := db.QueryRow(`SELECT nonce,config FROM standalone WHERE slot=1`).Scan(&nonce, &config); err != nil || !digestRE.MatchString(nonce) || config != string(raw) {
		return "", errStandalone
	}
	f, err := os.Lstat(filepath.Join(root, "queue.db"))
	if err != nil || !f.Mode().IsRegular() || f.Mode().Perm() != 0600 {
		return "", errStandalone
	}
	st := f.Sys().(*syscall.Stat_t)
	if st.Nlink != 1 || st.Uid != uint32(os.Geteuid()) {
		return "", errStandalone
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("standalone-v1:%d:%s:%x:%s", st.Ino, nonce, sha256.Sum256([]byte(schema)), config)))), nil
}

type standaloneBinding struct {
	config standaloneConfig
	raw    []byte
}

func (s *standaloneBinding) verify(root string, db windowReader) error {
	if err := standaloneEnvironment(filepath.Dir(root)); err != nil {
		return err
	}
	f, err := os.Lstat(root)
	if err != nil || !f.IsDir() || f.Mode().Perm() != 0700 || f.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return errStandalone
	}
	anchor := root + ".identity"
	f, err = os.Lstat(anchor)
	if err != nil || !f.Mode().IsRegular() || f.Mode().Perm() != 0600 || f.Size() != 64 || f.Sys().(*syscall.Stat_t).Nlink != 1 || f.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return errStandalone
	}
	id, err := standaloneIdentity(root, db, s.raw)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(anchor)
	if err != nil || string(b) != id {
		return errStandalone
	}
	return nil
}
