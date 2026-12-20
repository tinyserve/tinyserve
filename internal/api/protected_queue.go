package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

// The lock covers startup recovery and the entire worker lifetime. Dispatch
// intent is committed before exec; an orphaned child can never trigger replay.
type protectedQueue struct {
	standalone           *standaloneBinding
	epoch                *BrewEpoch
	files                firstFiles
	root                 string
	rootInfo, ledgerInfo os.FileInfo
	db                   *sql.DB
	wake                 chan struct{}
	mu                   sync.Mutex
	changed              chan struct{}
	failed               bool
}

func openQueue(dir string) (*protectedQueue, func(), error) { return (firstFiles{}).openQueue(dir) }
func (files firstFiles) openQueue(dir string) (*protectedQueue, func(), error) {
	return files.openBoundQueue(dir, nil)
}

// BrewEpoch comes only from the platform administrator's sealed enrollment.
type BrewEpoch struct {
	Identity                                                   string
	AdapterPath, AdapterSHA256, TokenSHA256, MaintenanceSHA256 string
	Verify                                                     func() error
}

// CheckFirstEpoch checks the enrolled installation without starting recovery.
// A non-nil epoch requires version 4 before initMaintenance can migrate anything.
func CheckFirstEpoch(dir string, epoch *BrewEpoch) error {
	if epoch == nil || epoch.Verify == nil || epoch.Verify() != nil || !(adapter{epoch.AdapterPath, epoch.AdapterSHA256, epoch.TokenSHA256}).pinned(io.Discard) {
		return errors.New("invalid first enrollment or adapter")
	}
	root := filepath.Join(dir, "protected-keinemagie")
	u := url.URL{Scheme: "file", Path: filepath.Join(root, "queue.db")}
	db, err := sql.Open("sqlite", u.String()+"?mode=ro")
	if err != nil {
		return err
	}
	defer db.Close()
	return (firstFiles{}).initMaintenance(db, root+".identity", epoch)
}

func (files firstFiles) openBoundQueue(dir string, epoch *BrewEpoch) (*protectedQueue, func(), error) {
	return files.openDeliveryQueue(dir, epoch, false)
}
func (files firstFiles) openDeliveryQueue(dir string, epoch *BrewEpoch, standalone bool) (*protectedQueue, func(), error) {
	if epoch != nil && (epoch.Verify == nil || epoch.Verify() != nil) {
		return nil, nil, errors.New("invalid enrollment seal")
	}
	root := filepath.Join(dir, "protected-keinemagie")
	if standalone {
		root = filepath.Join(dir, standaloneBase)
	}
	anchor := root + ".identity"
	f, err := os.Lstat(anchor)
	if err != nil || !f.Mode().IsRegular() || f.Size() != 64 || f.Sys().(*syscall.Stat_t).Nlink != 1 || f.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return nil, nil, errors.New("missing or unsafe ledger anchor")
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return nil, nil, errors.New("private queue directory required")
	}
	lock, err := os.Open(root)
	if err != nil {
		return nil, nil, err
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.Join(root, "queue.db")}
	f, err = os.Lstat(u.Path)
	if err != nil || !f.Mode().IsRegular() || f.Size() == 0 || f.Sys().(*syscall.Stat_t).Nlink != 1 || f.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		lock.Close()
		return nil, nil, errors.New("missing or unsafe protected ledger")
	}
	db, err := sql.Open("sqlite", u.String()+"?mode=rw&_pragma=synchronous(EXTRA)&_pragma=fullfsync(ON)")
	if err != nil {
		lock.Close()
		return nil, nil, err
	}
	db.SetMaxOpenConns(1)
	cleanup := func() { db.Close(); lock.Close() }
	var binding *standaloneBinding
	if standalone {
		binding = &standaloneBinding{}
		err = db.QueryRow(`SELECT config FROM standalone WHERE slot=1 AND length(config)<=?`, maxMessage).Scan(&binding.raw)
		if err == nil {
			err = binding.verify(root, db)
		}
		if err == nil {
			binding.config, err = parseStandalone(binding.raw)
		}
	} else {
		err = files.initMaintenance(db, anchor, epoch)
	}
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	if epoch != nil {
		if os.Getenv("TINYSERVE_KM_FIRST_AUTHORITY") != "1" {
			if err := files.checkBrewReturn(db); err != nil {
				cleanup()
				return nil, nil, err
			}
		}
		var foreign bool
		if err = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs WHERE substr(payload,1,65) IS NOT ?)`, epoch.Identity+":").Scan(&foreign); err != nil || foreign {
			cleanup()
			return nil, nil, errors.New("foreign task in enrolled ledger")
		}
	}
	_, err = db.Exec(`UPDATE jobs SET state='uncertain' WHERE state='running';
 UPDATE jobs SET due=0 WHERE state='busy'`)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	// Make both the database and queue directory entries durable before
	// dispatch. SQLite journal sync alone does not persist the parent entry.
	if err = lock.Sync(); err != nil {
		cleanup()
		return nil, nil, err
	}
	parent, err := os.Open(dir)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	err = parent.Sync()
	parent.Close()
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	ledger, err := os.Lstat(u.Path)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	q := &protectedQueue{standalone: binding, epoch: epoch, files: files, root: root, rootInfo: info, ledgerInfo: ledger, db: db, wake: make(chan struct{}, 1), changed: make(chan struct{})}
	return q, sync.OnceFunc(cleanup), nil
}
func (q *protectedQueue) start(ctx context.Context, h *Handler, a adapter, cleanup func()) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); q.loop(ctx, h, a) }()
	return sync.OnceFunc(func() { cancel(); <-done; cleanup() })
}
func (q *protectedQueue) notify() { close(q.changed); q.changed = make(chan struct{}) }
func (q *protectedQueue) loop(ctx context.Context, h *Handler, a adapter) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		more, err := q.step(ctx, h, a)
		if err != nil {
			q.mu.Lock()
			q.failed = true
			q.notify()
			q.mu.Unlock()
			return
		}
		if !more {
			select {
			case <-q.wake:
			case <-ticker.C:
			case <-ctx.Done():
				return
			}
		}
	}
}
func (q *protectedQueue) step(ctx context.Context, h *Handler, a adapter) (bool, error) {
	var id, run, attempt int64
	var raw string
	err := q.db.QueryRow(`SELECT id,run,attempt,payload FROM jobs WHERE state IN ('queued','busy') AND due<=?
 AND NOT EXISTS(SELECT 1 FROM jobs WHERE state IN ('running','uncertain'))
 ORDER BY due,id DESC LIMIT 1`, time.Now().Unix()).Scan(&id, &run, &attempt, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if q.epoch != nil {
		var ok bool
		raw, ok = strings.CutPrefix(raw, q.epoch.Identity+":")
		if !ok {
			return false, errors.New("foreign task")
		}
	}
	var p publicationRequest
	if !exactObject([]byte(raw), &p) || !p.valid() || p.Run != run || p.Attempt != attempt {
		return false, errors.New("invalid queued publication")
	}
	h.lifecycleMu.Lock()
	defer h.lifecycleMu.Unlock()
	if ctx.Err() != nil {
		return false, nil
	}
	// Selection may predate acquisition. Check again at the actual dispatch boundary.
	active, err := q.currentWindow(q.db)
	if err != nil || active != "" {
		return false, err
	}
	denied, first, err := q.admitPublication(p)
	if err != nil {
		return false, err
	}
	if denied {
		_, err = q.db.Exec(`UPDATE jobs SET state='rejected' WHERE id=? AND state IN ('queued','busy')`, id)
		return true, err
	}
	if _, err = q.db.Exec(`UPDATE jobs SET state='running' WHERE id=?`, id); err != nil {
		return false, err
	}
	if q.standalone != nil {
		if _, err = q.currentWindow(q.db); err != nil {
			return false, err
		}
	}
	res := a.invoke(p, q.root, first)
	if q.standalone != nil {
		if _, err = q.currentWindow(q.db); err != nil {
			return false, err
		}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	tx, err := q.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// Only a host-authenticated current publication can displace pending work.
	if res.State == "verified" || res.State == "busy" {
		if _, err = tx.Exec(`UPDATE jobs SET state='superseded' WHERE state='busy'`); err != nil {
			return false, err
		}
	}
	if res.State == "verified" {
		if _, err = tx.Exec(`UPDATE jobs SET state='superseded' WHERE state='verified'`); err != nil {
			return false, err
		}
	}
	if _, err = tx.Exec(`UPDATE jobs SET state=?,generation=?,due=? WHERE id=?`, res.State, res.Generation, time.Now().Add(time.Minute).Unix(), id); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	q.notify()
	return true, nil
}

func (q *protectedQueue) lookup(p publicationRequest, submit bool) (deliveryResult, int, <-chan struct{}) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var res deliveryResult
	if q.standalone != nil && !submit {
		if _, err := q.currentWindow(q.db); err != nil {
			return deliveryResult{}, 503, nil
		}
	}
	if q.failed || (!submit && q.epoch != nil && q.epoch.Verify() != nil) {
		return deliveryResult{}, 503, nil
	}
	if submit {
		active, err := q.currentWindow(q.db)
		if err != nil {
			return deliveryResult{}, 503, nil
		}
		if active != "" {
			return deliveryResult{}, http.StatusLocked, nil
		}
		denied, err := q.floorBlocks(p)
		if err != nil {
			return deliveryResult{}, 503, nil
		}
		if denied {
			return deliveryResult{}, http.StatusLocked, nil
		}
	}
	raw, _ := json.Marshal(p)
	if q.epoch != nil {
		raw = append([]byte(q.epoch.Identity+":"), raw...)
	}
	res.publicationRequest = p
	var stored string
	err := q.db.QueryRow(`SELECT payload,state,generation FROM jobs WHERE run=? AND attempt=? AND (payload=? OR state NOT IN ('rejected','stale')) ORDER BY payload=? DESC LIMIT 1`, p.Run, p.Attempt, string(raw), string(raw)).Scan(&stored, &res.State, &res.Generation)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return deliveryResult{}, 503, nil
	}
	if err == nil && stored != string(raw) {
		return deliveryResult{}, 409, nil
	}
	var blocked bool
	if e := q.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs WHERE state='uncertain')`).Scan(&blocked); e != nil {
		return deliveryResult{}, 503, nil
	}
	if blocked {
		res.State = "uncertain"
		res.Generation = ""
		return res, 409, nil
	}
	if err != nil {
		if !submit {
			return res, 404, nil
		}
		result, e := q.db.Exec(`INSERT INTO jobs(run,attempt,payload,state) SELECT ?,?,?,'queued' WHERE (SELECT COUNT(*) FROM jobs WHERE state IN ('queued','running','busy'))<64`, p.Run, p.Attempt, string(raw))
		if e != nil {
			return deliveryResult{}, 503, nil
		}
		if n, e := result.RowsAffected(); e != nil || n != 1 {
			return deliveryResult{}, 503, nil
		}
		res.State = "queued"
		select {
		case q.wake <- struct{}{}:
		default:
		}
	}
	switch res.State {
	case "verified":
		var running bool
		if e := q.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs WHERE state='running')`).Scan(&running); e != nil {
			return deliveryResult{}, 503, nil
		}
		if running {
			return deliveryResult{}, 409, nil
		}
		if !digestRE.MatchString(res.Generation) {
			return deliveryResult{}, 503, nil
		}
		return res, 200, nil
	case "queued", "running":
		return res, 202, q.changed
	case "busy":
		return res, 202, nil
	case "superseded", "stale", "rejected":
		res.Generation = ""
		return res, 409, nil
	default:
		return deliveryResult{}, 503, nil
	}
}
func (q *protectedQueue) serve(w http.ResponseWriter, r *http.Request, p publicationRequest, submit bool) {
	// Wait briefly for synchronous callers, never attach worker lifetime to HTTP.
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	// Only the first lookup admits work. Subsequent observations must not
	// report a later maintenance denial for an already admitted submission.
	admit := submit
	for {
		res, status, changed := q.lookup(p, admit)
		admit = false
		if submit && changed != nil && ctx.Err() == nil {
			select {
			case <-changed:
			case <-ctx.Done():
			}
			continue
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if res.State != "" {
			json.NewEncoder(w).Encode(res)
		} else {
			fmt.Fprintln(w, "{}")
		}
		return
	}
}
