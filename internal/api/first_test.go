package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Run the original client with only its /Library root ownership check
// translated to this unprivileged fixture. No wire or connect substitutions.
const firstClient = `
import sys,os,time,pathlib
sys.path.insert(0,sys.argv[1])
import policy2_admin as a
class Fixture(type(pathlib.Path())):
    def lstat(self):
        st=super().lstat()
        assert st.st_uid==os.geteuid()
        return os.stat_result((*st[:4],0,*st[5:]))
a.SOCKET=Fixture('first.sock')
d=lambda c:c*64
b=dict(subject=d('1'),review=d('2'),report=d('3'),consent=d('4'),expires=4102444800,
       current=dict(inventory=d('5'),writers=d('6'),constraints=d('7'),process=d('8')))
a.gate.PIN_FILE=Fixture('first-publication.json')
a.first.PIN_FILE=Fixture('first-policy2.json')
installed=a.first.installed()
c=dict(service=a.life.SERVICE,policy=installed.policy,binding=b,adapter=dict(installed.adapter))
r=dict(c,session=d('a'),incident=None)
x=a._exchange
if sys.argv[2]=='first':
    assert not x('acquire',dict(r,incident=d('e')))
    assert not x('acquire',dict(r,binding=dict(b,review=d('0'))))
    assert x('acquire',r)
    assert not x('acquire',r) and not x('commit-target-only',r)
    assert not x('check',dict(r,session=d('b')))
    assert x('check',r) and not x('readback',r)
    assert x('commit-target-only',r) and x('readback',r)
else:
    rr=dict(r,incident=d('e'),session=d('b'))
    assert not x('recover-held',dict(rr,incident=d('f')))
    assert x('recover-held',rr) and not x('recover-held',rr)
    assert not x('check',r) and x('check',rr) and x('readback',rr)
`

// Separate fixture authority: the client never supplies the expected record.
func fixtureCommitment() map[string]any {
	d := func(c string) string { return strings.Repeat(c, 64) }
	return map[string]any{
		"service": "keinemagie",
		"adapter": map[string]string{
			"policy2_admin.py":     "e57f9e95174737d60ad5b65625401c73fc62c3d731d589e9bcd3ef18f0fc998c",
			"policy2_first.py":     "6827384df7365a55607394449cb787a430609675d4a2e797cd3fb521f2be80c3",
			"release_admission.py": "d302716b96a877c3e13930f30c63b1e2c61a22c48ec714f95e68ef8e8334b259",
			"release_window.py":    "e84092fc48bfc1e6b0be63b29461198d32cb7560ea12182fcf7d21af218117b7",
			"first_host.py":        "2c8f19e3545aebb2f7642c402aa991ea032cc53f45b61a675ceb6af04e1f11a0"},
		"binding": map[string]any{"subject": d("1"), "review": d("2"), "report": d("3"), "consent": d("4"), "expires": 4102444800,
			"current": map[string]string{"inventory": d("5"), "writers": d("6"), "constraints": d("7"), "process": d("8")}},
		"policy": map[string]string{"protocol": "first-policy2-restart-1", "source": strings.Repeat("b", 40), "image": "sha256:" + sum("image"), "only": sum("validator"), "predecessor": "2e132740446101887897eccc36d14d3750afd8cb", "denied": sum("prior")}}
}

func fixturePins(t *testing.T, run int64) {
	c := fixtureCommitment()
	p := c["policy"].(map[string]string)
	pub, _ := json.Marshal(map[string]any{
		"sha":            p["source"],
		"ci_run":         run,
		"ci_attempt":     2,
		"image":          "ghcr.io/ptmt/diktat-server@" + p["image"],
		"image_id":       p["image"],
		"validator":      p["only"],
		"helper_image":   "python@sha256:" + sum("helper"),
		"artifact":       sum("artifact"),
		"history":        sum("history"),
		"receipt_id":     55,
		"receipt_digest": "sha256:" + sum("receipt"),
		"protocol":       "restart-1",
	})
	policy, _ := json.Marshal(map[string]any{"adapter": c["adapter"], "denied": p["denied"], "predecessor": p["predecessor"], "publication_sha256": sum(string(pub))})
	for name, data := range map[string][]byte{"first-policy2.json": policy, "first-publication.json": pub} {
		if err := os.WriteFile(name, data, 0444); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFirstTrust(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	fixturePins(t, 76543)
	uid := uint32(os.Geteuid())
	for _, bad := range []bool{false, true} {
		c := fixtureCommitment()
		if bad {
			c["adapter"].(map[string]string)["first_host.py"] = sum("drift")
		}
		commitment, _ := json.Marshal(c)
		c["session"] = sum("session")
		c["incident"] = nil
		raw, _ := json.Marshal(map[string]any{"operation": "acquire", "nonce": sum("nonce"), "record": c})
		var req firstRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Fatal(err)
		}
		if req.trusted(raw, firstFiles{dir, uid}) != "" {
			t.Fatal("unprovisioned")
		}
		if err := os.WriteFile("first.json", commitment, 0600); err != nil {
			t.Fatal(err)
		}
		if (req.trusted(raw, firstFiles{dir, uid}) != "") == bad {
			t.Fatalf("adapter drift=%v", bad)
		}
		if req.trusted(raw, firstFiles{dir, uid + 1}) != "" || req.trusted(append(raw, ' '), firstFiles{dir, uid}) != "" {
			t.Fatal("invalid record")
		}
		if err := os.Remove("first.json"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFirstEndpoint(t *testing.T) {
	dir := commissionedDir(t)
	t.Chdir(dir)
	fixturePins(t, 76543)
	h, _, _, stop := guard(t, dir)
	defer stop()
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: "first.sock", Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, err = h.StartFirstAuthority(ln); err == nil {
		t.Fatal("served untrusted endpoint")
	}
	client, err := net.Dial("unix", "first.sock")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	c, err := ln.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	uid := uint32(os.Geteuid())
	if !firstPeer(c, uid) || firstPeer(c, uid+1) {
		t.Fatal("kernel peer identity")
	}
}

func TestFirstDurability(t *testing.T) {
	if want := os.Getenv("FIRST_TEST_REOPEN"); want != "" {
		dir, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		files := firstFiles{dir, uint32(os.Geteuid())}
		if _, err := files.load(); err != nil {
			t.Fatal("fixture itself must be internally consistent", err)
		}
		q, stop, err := files.openQueue(dir)
		if err == nil {
			defer stop()
		}
		if want == "drift" {
			if err == nil || !strings.Contains(err.Error(), "invalid first policy") {
				t.Fatal("expected durable pin rejection", err)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if denied, err := q.floorBlocks(publicationRequest{}); err != nil || !denied {
			t.Fatal("lost floor", err)
		}
		return
	}

	dir := commissionedDir(t)
	t.Chdir(dir)
	fixturePins(t, 76543)
	t.Setenv("TINYSERVE_KM_MAINTENANCE_SHA256", sum(admin))
	c := fixtureCommitment()
	expected, _ := json.Marshal(c)
	if err := os.WriteFile("first.json", expected, 0600); err != nil {
		t.Fatal(err)
	}
	c["session"] = sum("first-session")
	c["incident"] = nil
	var target publicationRequest
	exactObject([]byte(publication), &target)
	target.Source = strings.Repeat("b", 40)
	target.Image = "ghcr.io/ptmt/diktat-server@sha256:" + sum("image")
	target.Run, target.Attempt = 76543, 2
	for _, op := range []string{"acquire", "check", "commit-target-only", "readback"} {
		func() {
			h, local, _, stop := guard(t, dir)
			defer stop()
			if op == "acquire" {
				if _, code, _ := h.queue.lookup(target, true); code != 202 {
					t.Fatal(code)
				}
			}
			ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: "first.sock", Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			uid := uint32(os.Geteuid())
			closeServer := h.serveFirst(ln, uid)
			defer closeServer()
			exchange := func() bool {
				raw, _ := json.Marshal(map[string]any{"operation": op, "record": c, "nonce": sum(op)})
				client, err := net.Dial("unix", "first.sock")
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()
				if _, err = client.Write(append(raw, '\n')); err != nil {
					t.Fatal(err)
				}
				reply, err := io.ReadAll(client)
				if err != nil {
					t.Fatal(err)
				}
				return string(reply) == fmt.Sprintf(`{"authorized":true,"request_sha256":"%s"}`+"\n", sum(string(raw)))
			}
			if op == "check" {
				// Admin can mutate a synthetic input despite the daemon hold. Detect drift.
				if err := os.WriteFile("first.json", []byte("changed"), 0600); err != nil {
					t.Fatal(err)
				}
				if exchange() {
					t.Fatal("trusted record drift")
				}
				if err := os.WriteFile("first.json", expected, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if !exchange() || exchange() {
				t.Fatal(op)
			}
			if post(local, control, body("check", string(expected)), admin).Code != 200 {
				t.Fatal("not held")
			}
			if op == "readback" && post(local, control, body("reconcile", string(expected)), admin).Code != 200 {
				t.Fatal("reconcile")
			}
		}()
	}
	// Same first.json and validator, different CI run, both root pins updated.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"drift", "original"} {
		for _, name := range []string{"first-policy2.json", "first-publication.json"} {
			if err := os.Remove(name); err != nil {
				t.Fatal(err)
			}
		}
		run := int64(76543)
		if stage == "drift" {
			run++
		}
		fixturePins(t, run)
		cmd := exec.Command(exe, "-test.run=^TestFirstDurability$")
		cmd.Env = []string{"HOME=" + dir, "FIRST_TEST_REOPEN=" + stage}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v %s", stage, err, out)
		}
	}
	h, _, _, stop := guard(t, dir)
	defer stop()
	for _, field := range []string{"run", "attempt", "image"} {
		other := target
		switch field {
		case "run":
			other.Run++
		case "attempt":
			other.Attempt++
		case "image":
			other.Image = "ghcr.io/ptmt/diktat-server@sha256:" + sum("different")
		}
		if _, code, _ := h.queue.lookup(other, true); code != 423 {
			t.Errorf("%s drift: %d", field, code)
		}
	}
	if _, code, _ := h.queue.lookup(target, true); code != 202 {
		t.Errorf("pinned queued target: %d", code)
	}
	old := target
	old.Source = strings.Repeat("a", 40)
	if _, code, _ := h.queue.lookup(old, true); code != 423 {
		t.Errorf("rollback %d", code)
	}
}

func TestFirstClient(t *testing.T) {
	ops := os.Getenv("KM_OPS")
	if ops == "" {
		t.Skip("set KM_OPS to 25be9069 ops directory")
	}
	dir := commissionedDir(t)
	t.Chdir(dir)
	fixturePins(t, 76543)
	t.Setenv("TINYSERVE_KM_MAINTENANCE_SHA256", sum(admin))
	for _, stage := range []string{"first", "recover"} {
		func() {
			h, _, _ := lifecycleHandler(t)
			h.firstFiles = firstFiles{dir, uint32(os.Geteuid())}
			local := http.NewServeMux()
			h.RegisterRoutes(local, nil)
			stop, err := h.RegisterProtected(context.Background(), http.NewServeMux(), dir)
			if err != nil {
				t.Fatal(err)
			}
			c := fixtureCommitment()
			if stage == "recover" {
				c["incident"] = strings.Repeat("e", 64)
			}
			expected, _ := json.Marshal(c)
			file := "first.json"
			if stage == "recover" {
				file = "recovery.json"
			}
			if err := os.WriteFile(file, expected, 0600); err != nil {
				t.Fatal(err)
			}
			if stage == "first" {
				var pub publicationRequest
				exactObject([]byte(publication), &pub)
				if _, code, _ := h.queue.lookup(pub, true); code != 202 {
					t.Fatal(code)
				}
			}
			defer stop()
			ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: "first.sock", Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			closeServer := h.serveFirst(ln, uint32(os.Geteuid()))
			defer closeServer()
			cmd := exec.Command("python3", "-IB", "-c", firstClient, ops, stage)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if w := post(local, "/deploy", `{"service":"other"}`, token); w.Code != 200 {
				t.Fatalf("sibling: %d %s", w.Code, w.Body)
			}
			if stage == "recover" {
				raw, err := os.ReadFile("first.json")
				if err != nil {
					t.Fatal(err)
				}
				if post(local, control, body("reconcile", string(raw)), admin).Code != 200 {
					t.Fatal("reconcile")
				}
				if w := post(local, "/deploy", `{"service":"other"}`, token); w.Code != 200 {
					t.Fatalf("sibling after reconcile: %d %s", w.Code, w.Body)
				}
			}
		}()
	}
	h, _, _, stop := guard(t, dir)
	defer stop()
	var pub publicationRequest
	exactObject([]byte(publication), &pub)
	if _, code, _ := h.queue.lookup(pub, true); code != 423 {
		t.Errorf("predecessor allowed after reconcile: %d", code)
	}
	if more, err := h.queue.step(context.Background(), h, adapter{}); err != nil || more {
		t.Errorf("stale dispatch %v %v", more, err)
	}
	// Even a stale retry present at dispatch must not reach the adapter.
	if _, err := h.queue.db.Exec(`UPDATE jobs SET state='busy' WHERE state='rejected'`); err != nil {
		t.Fatal(err)
	}
	if more, err := h.queue.step(context.Background(), h, adapter{}); err != nil || !more {
		t.Fatalf("stale retry not retired: %v %v", more, err)
	}
	var state string
	if err := h.queue.db.QueryRow(`SELECT state FROM jobs WHERE run=42`).Scan(&state); err != nil || state != "rejected" {
		t.Fatal(state, err)
	}
	pub.Source = strings.Repeat("b", 40)
	pub.Image = "ghcr.io/ptmt/diktat-server@sha256:" + sum("image")
	pub.Run, pub.Attempt = 76543, 2
	if _, code, _ := h.queue.lookup(pub, true); code != 202 {
		t.Errorf("target refused %d", code)
	}
	local := http.NewServeMux()
	h.RegisterRoutes(local, nil)
	if w := post(local, "/rollback", "", token); w.Code != 423 {
		t.Error(w.Code)
	}
}

func TestFirstIndependentFiles(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	fixturePins(t, 76543)
	raw, _ := json.Marshal(fixtureCommitment())
	if err := os.WriteFile("first.json", raw, 0440); err != nil {
		t.Fatal(err)
	}
	files := firstFiles{dir, uint32(os.Getuid())}
	for _, name := range []string{"first-publication.json", "first-policy2.json"} {
		data := files.read(name)
		if data == nil {
			t.Fatal(name)
		}
		if err := os.Rename(name, "saved"); err != nil {
			t.Fatal(err)
		}
		reject := func(reason string) {
			t.Helper()
			if _, err := files.load(); err == nil {
				t.Fatal(name, reason)
			}
		}
		reject("missing")
		if err := os.Symlink("saved", name); err != nil {
			t.Fatal(err)
		}
		reject("symlink")
		remove := func() {
			if err := os.Remove(name); err != nil {
				t.Fatal(err)
			}
		}
		remove()
		if err := os.Link("saved", name); err != nil {
			t.Fatal(err)
		}
		reject("hardlink")
		remove()
		if err := os.WriteFile(name, data, 0644); err != nil {
			t.Fatal(err)
		}
		reject("writable")
		remove()
		changes := [][2]string{
			{`"ci_run":76543`, `"ci_run":76544`},
			{`"ci_run":76543`, `"ci_run":76543,"ci_run":76543`},
			{`"adapter":{`, `"adapter":{"extra":"*",`},
			{sum("prior"), sum("validator")},
			{`"adapter":{`, `"adapter":{},"adapter":{`},
			{`"policy2_admin.py":`, `"policy2_admin.py":"*","policy2_admin.py":`},
			{`"publication_sha256":"`, `"publication_sha256":"0`},
		}
		for _, change := range changes {
			if !strings.Contains(string(data), change[0]) {
				continue
			}
			if err := os.WriteFile(name, []byte(strings.Replace(string(data), change[0], change[1], 1)), 0444); err != nil {
				t.Fatal(err)
			}
			reject(change[1])
			remove()
		}
		if err := os.Rename("saved", name); err != nil {
			t.Fatal(err)
		}
		if _, err := files.load(); err != nil {
			t.Fatal(err)
		}
	}
}
func TestFirstLegacyMigration(t *testing.T) {
	for _, started := range []bool{false, true} {
		dir := commissionedDir(t)
		q, closeQueue, err := openQueue(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := q.db.Exec(`ALTER TABLE maintenance DROP COLUMN publication; PRAGMA user_version=2;`); err != nil {
			t.Fatal(err)
		}
		if started {
			if _, err := q.db.Exec(`UPDATE maintenance SET first_id=?,phase='held'`, sum("legacy")); err != nil {
				t.Fatal(err)
			}
		}
		closeQueue()
		_, stop, err := openQueue(dir)
		if err == nil {
			stop()
		}
		if started && (err == nil || !strings.Contains(err.Error(), "unbound legacy")) {
			t.Fatal("legacy authority backfilled", err)
		}
		if !started && err != nil {
			t.Fatal(err)
		}
	}
}
