package api

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"syscall"
)

// InitializeProtectedLedger is offline only. The caller must attest the
// predecessor and durably spend independent authorization in consume.
// Never clean up interrupted attempts: even an empty directory fences retry.
func InitializeProtectedLedger(dir string, consume func() error) error {
	return initializeLedger(dir, consume, 3)
}

// InitializeBrewEpoch creates a non-downgradable ledger, never an import.
func InitializeBrewEpoch(dir string, consume func() error) error {
	return initializeLedger(dir, consume, 4)
}

const jobsSchema = ` CREATE TABLE jobs (
 id INTEGER PRIMARY KEY, run INTEGER NOT NULL, attempt INTEGER NOT NULL,
 payload TEXT NOT NULL, state TEXT NOT NULL, generation TEXT NOT NULL DEFAULT '',
 due INTEGER NOT NULL DEFAULT 0, UNIQUE(payload));
 CREATE UNIQUE INDEX admitted_run ON jobs(run,attempt) WHERE state NOT IN ('rejected','stale');
`

func initializeLedger(dir string, consume func() error, version int) error {
	return createLedger(dir, consume, version, nil)
}
func createLedger(dir string, consume func() error, version int, config []byte) error {
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	if err = syscall.Flock(int(parent.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return err
	}
	names, err := parent.Readdirnames(-1)
	if err != nil {
		return err
	}
	const base = "protected-keinemagie"
	for _, name := range names {
		if strings.HasPrefix(strings.ToLower(name), base) || strings.HasPrefix(strings.ToLower(name), standaloneBase) {
			return errors.New("protected history present")
		}
	}
	if err = consume(); err != nil {
		return err
	}
	root := dir + "/" + base
	if config != nil {
		root = dir + "/" + standaloneBase
	}
	if err = os.Mkdir(root, 0700); err != nil {
		return err
	}
	lock, err := os.Open(root)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return err
	}
	u := url.URL{Scheme: "file", Path: root + "/queue.db"}
	f, err := os.OpenFile(u.Path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", u.String()+"?mode=rw&_pragma=synchronous(EXTRA)&_pragma=fullfsync(ON)")
	if err != nil {
		return err
	}
	defer db.Close()
	var identity string
	if config != nil {
		_, err = db.Exec(`BEGIN IMMEDIATE;`+jobsSchema+`
 CREATE TABLE standalone(slot INTEGER PRIMARY KEY CHECK(slot=1),nonce TEXT NOT NULL, config TEXT NOT NULL);
 INSERT INTO standalone VALUES(1,lower(hex(randomblob(32))),?);
 COMMIT;`, string(config))
		if err != nil {
			return err
		}
		identity, err = standaloneIdentity(root, db, config)
		if err != nil {
			return err
		}
	} else {
		_, err = db.Exec(fmt.Sprintf(`BEGIN IMMEDIATE;
`+jobsSchema+` CREATE TABLE maintenance(slot INTEGER PRIMARY KEY CHECK(slot=1), active TEXT NOT NULL, identity TEXT NOT NULL,
 first_id TEXT NOT NULL DEFAULT '', floor TEXT NOT NULL DEFAULT '', session TEXT NOT NULL DEFAULT '',
 incident TEXT NOT NULL DEFAULT '', phase TEXT NOT NULL DEFAULT '', publication TEXT NOT NULL DEFAULT '');
 CREATE TABLE used_windows(id TEXT PRIMARY KEY NOT NULL);
 CREATE TABLE first_incidents(id TEXT PRIMARY KEY NOT NULL);
 INSERT INTO maintenance(slot,active,identity) VALUES(1,'',lower(hex(randomblob(32))));
 PRAGMA user_version=%d;
 COMMIT;`, version))
		if err != nil {
			return err
		}
		if err = db.QueryRow("SELECT identity FROM maintenance WHERE slot=1").Scan(&identity); err != nil {
			return err
		}
	}
	if err = db.Close(); err != nil {
		return err
	}
	if err = lock.Sync(); err != nil {
		return err
	}
	if err = parent.Sync(); err != nil {
		return err
	}
	// Publish the anchor last; startup cannot adopt a partial database.
	anchor, err := os.OpenFile(root+".identity", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer anchor.Close()
	if _, err = anchor.WriteString(identity); err != nil {
		return err
	}
	if err = anchor.Sync(); err != nil {
		return err
	}
	return parent.Sync()
}
