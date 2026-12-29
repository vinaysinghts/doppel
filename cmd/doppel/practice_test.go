package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vinaysinghts/doppel/internal/api"
	"github.com/vinaysinghts/doppel/internal/jobs"
	"github.com/vinaysinghts/doppel/internal/runlog"
)

// practiceUI makes test data and backs it up, over HTTP.
func practiceUI(t *testing.T) (srv *httptest.Server, do func(kind string, more ...any) jobs.Run, faultsURL, root, st string) {
	t.Helper()
	srv, m := startUI(t)
	dir := t.TempDir()
	root, st = filepath.Join(dir, "files"), filepath.Join(dir, "store")
	do = func(kind string, more ...any) jobs.Run {
		t.Helper()
		b := map[string]any{"kind": kind, "store": st}
		switch kind {
		case "testdata":
			b = map[string]any{"kind": kind, "source": root}
		case "ingest":
			b["source"] = root
		}
		for i := 0; i < len(more); i += 2 {
			b[more[i].(string)] = more[i+1]
		}
		return runJob(t, srv, m, b)
	}
	for _, r := range []jobs.Run{do("testdata", "size", "5MiB"), do("ingest")} {
		if r.Status != jobs.Done {
			t.Fatalf("%s: %s", r.Spec.Kind, r.Error)
		}
	}
	return srv, do, "/v1/stores/" + api.StoreID(st) + "/faults", root, st
}

func TestPracticeRound(t *testing.T) {
	_, do, _, _, _ := practiceUI(t)
	if r := do("testdata", "add", "1MiB"); r.Status != jobs.Done || result(r, "added") == 0 {
		t.Fatalf("add: %+v", r)
	}
	if r := do("testdata", "change", 10); r.Status != jobs.Done {
		t.Fatalf("change: %s", r.Error)
	}
	do("ingest")
	if r := do("damage"); r.Status != jobs.Done {
		t.Fatalf("damage: %s", r.Error)
	}
	if r := do("verify"); r.Status != jobs.Failed || result(r, "bad") != 1 || result(r, "missing") != 1 {
		t.Fatalf("verify after damage: %s %s", r.Status, r.Result)
	}
	if r := do("ingest"); r.Status != jobs.Done || result(r, "new_bytes") == 0 {
		t.Fatalf("repair: %s %s", r.Status, r.Result)
	}
	if r := do("gc", "min_garbage", 1e-6); r.Status != jobs.Done {
		t.Fatalf("gc: %s", r.Error)
	}
	if r := do("verify"); r.Status != jobs.Done {
		t.Fatalf("last verify: %s", r.Error)
	}
}

// Whatever fails in a job, the job says so, and the next one works.
func TestEveryFaultIsSurvived(t *testing.T) {
	srv, do, url, _, _ := practiceUI(t)
	restoreTo := func() jobs.Run {
		_, s := call(t, srv, "GET", "/api/state", nil)
		snaps := s["plans"].([]any)[0].(map[string]any)["snapshots"].([]any)
		return do("restore", "snapshot", snaps[0].(map[string]any)["id"], "to", filepath.Join(t.TempDir(), "r"))
	}
	for _, c := range []struct{ point, action string }{
		{"log.write", "error"}, {"log.write", "torn"}, {"log.sync", "error"}, {"source.read", "error"},
		{"snapshot.save", "error"}, {"index.checkpoint", "error"}, {"log.read", "error"}, {"log.read", "flip"},
		{"log.write", "delay"},
	} {
		body := map[string]any{"point": c.point, "action": c.action}
		if c.action == "delay" {
			body["delay_ms"] = 20
		}
		do("testdata", "add", "1MiB")
		if code, out := call(t, srv, "POST", url, body); code != http.StatusCreated {
			t.Fatalf("arm %v: %d %v", c, code, out)
		}
		job := func() jobs.Run { return do("ingest") }
		if c.point == "log.read" {
			job = restoreTo
		}
		r := job()
		_, out := call(t, srv, "GET", url, nil)
		if f := out["faults"].([]any)[0].(map[string]any); f["fired"].(float64) != 1 {
			t.Errorf("%v fired %v times", c, f["fired"])
		}
		if want := c.action == "delay"; (r.Status == jobs.Done) != want {
			t.Errorf("%v: job is %s: %s", c, r.Status, r.Error)
		}
		if r = job(); r.Status != jobs.Done {
			t.Errorf("%v: the job after it is %s: %s", c, r.Status, r.Error)
		}
		if r = do("ingest"); r.Status != jobs.Done {
			t.Errorf("%v: backup after it is %s: %s", c, r.Status, r.Error)
		}
		if r = do("verify"); r.Status != jobs.Done {
			t.Errorf("%v: verify after it is %s: %s", c, r.Status, r.Error)
		}
		if code, _ := call(t, srv, "DELETE", url, nil); code != 200 {
			t.Fatal(code)
		}
	}

}

// Real data is never made, changed or broken.
func TestPracticeKeepsAwayFromRealData(t *testing.T) {
	srv, m := startUI(t)
	tree, st := makeTree(t), filepath.Join(t.TempDir(), "store")
	runJob(t, srv, m, map[string]any{"kind": "ingest", "source": tree, "store": st})
	if r := runJob(t, srv, m, map[string]any{"kind": "damage", "store": st}); r.Status != jobs.Failed || !strings.Contains(r.Error, "not touched") {
		t.Errorf("damage of a real store: %s %s", r.Status, r.Error)
	}
	if code, out := call(t, srv, "POST", "/v1/stores/"+api.StoreID(st)+"/faults", map[string]any{"point": "log.write", "action": "error"}); code != 403 || out["code"] != "not_practice" {
		t.Errorf("fault on a real store: %d %v", code, out)
	}
	for _, b := range []map[string]any{{"size": "1MiB"}, {"change": 5}, {"add": "1MiB"}} {
		b["kind"], b["source"] = "testdata", tree
		if code, out := call(t, srv, "POST", "/api/runs", b); code != 400 {
			t.Errorf("testdata %v in a real folder: %d %v", b, code, out)
		}
	}

	// Without -practice nothing of it exists, even on a practice store.
	mt := newServerMetrics(m)
	plain := httptest.NewServer(protect(mt, nil, noClients(t), newHandler(m, mt, nil, noClients(t), false)))
	defer plain.Close()
	for _, k := range []string{"testdata", "damage"} {
		if code, _ := call(t, plain, "POST", "/api/runs", map[string]any{"kind": k, "store": st, "source": filepath.Join(t.TempDir(), "x"), "size": "1MiB"}); code != 400 {
			t.Errorf("%s without -practice: %d", k, code)
		}
	}
	for _, method := range []string{"GET", "POST", "DELETE"} {
		if code, _ := call(t, plain, method, "/v1/stores/"+api.StoreID(st)+"/faults", nil); code != 403 {
			t.Errorf("%s faults without -practice: %d", method, code)
		}
	}
}

func TestUILogs(t *testing.T) {
	t.Setenv(runlog.EnvDir, t.TempDir())
	srv, m := startUI(t)
	tree, st := makeTree(t), filepath.Join(t.TempDir(), "store")
	runJob(t, srv, m, map[string]any{"kind": "ingest", "source": tree, "store": st})
	_, out := call(t, srv, "GET", "/api/logs", nil)
	runs := out["runs"].([]any)
	if len(runs) != 1 || runs[0].(map[string]any)["state"] != "ok" {
		t.Fatalf("runs %v", out)
	}
	res, err := http.Get(srv.URL + "/api/logs/" + runs[0].(map[string]any)["id"].(string))
	if err != nil || res.StatusCode != 200 {
		t.Fatal(err, res)
	}
	res.Body.Close()
	if res, err = http.Get(srv.URL + "/api/logs.zip"); err != nil || res.Header.Get("Content-Type") != "application/zip" {
		t.Fatal(err, res)
	}
	res.Body.Close()
}
