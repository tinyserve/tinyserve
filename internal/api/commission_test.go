package api

import (
	"os"
	"testing"
)

func TestNoImplicitLedger(t *testing.T) {
	dir := t.TempDir()
	if _, stop, err := openQueue(dir); err == nil {
		stop()
		t.Fatal("ordinary startup created a ledger")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("startup modified empty directory")
	}
}
func TestExplicitLedger(t *testing.T) {
	dir := t.TempDir()
	spent := false
	if err := InitializeProtectedLedger(dir, func() error { spent = true; return nil }); err != nil || !spent {
		t.Fatal("not commissioned", err)
	}
	q, stop, err := openQueue(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	var n int
	if err = q.db.QueryRow("SELECT count(*) FROM jobs").Scan(&n); err != nil || n != 0 {
		t.Fatal("nonempty ledger", err)
	}
	if InitializeProtectedLedger(dir, func() error { t.Fatal("existing ledger consumed record"); return nil }) == nil {
		t.Fatal("reset")
	}
}

func commissionedDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := InitializeProtectedLedger(dir, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	return dir
}
