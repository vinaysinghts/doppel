package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vinaysinghts/doppel/internal/api"
	"github.com/vinaysinghts/doppel/internal/clients"
	"github.com/vinaysinghts/doppel/internal/jobs"
)

func noClients(t *testing.T) *clients.Hub {
	h, err := clients.Open(filepath.Join(t.TempDir(), "c.json"), clients.DefaultTiming, func() {})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// addClient registers a client and returns its token.
func addClient(t *testing.T, srv *httptest.Server, name string) string {
	t.Helper()
	code, out := call(t, srv, "POST", "/api/clients", map[string]any{"name": name})
	if code != 201 {
		t.Fatalf("add client: %d %v", code, out)
	}
	return out["token"].(string)
}

// startAgent runs an agent until the test ends or stop is called.
func startAgent(t *testing.T, srv *httptest.Server, token string, allow ...string) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	args := []string{"agent", "-join", srv.URL, "-token-file", tokenAt(t, token), "-state", t.TempDir()}
	for _, d := range allow {
		args = append(args, "-allow", d)
	}
	done := make(chan struct{})
	go func() { defer close(done); run(ctx, args, io.Discard, os.Stderr) }()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	for i := 0; i < 500; i++ {
		_, st := call(t, srv, "GET", "/api/state", nil)
		for _, c := range st["clients"].([]any) {
			if c := c.(map[string]any); c["online"] == true && len(c["allow"].([]any)) == len(allow) {
				return stop
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the agent didn't connect")
	return nil
}

func TestClientBackup(t *testing.T) {
	srv, m := startUI(t)
	tree, st := makeTree(t), filepath.Join(t.TempDir(), "store")
	// The server backs up the same path itself. They must stay apart.
	runJob(t, srv, m, map[string]any{"kind": "ingest", "source": tree, "store": st})
	startAgent(t, srv, addClient(t, srv, "laptop"), tree)
	backup := map[string]any{"kind": "ingest", "client": "laptop", "source": tree, "store": st}
	r := runJob(t, srv, m, backup)
	if r.Status != jobs.Done || string(r.Result["new_bytes"]) != "0" || string(r.Result["skipped"]) != "0" {
		t.Fatalf("first: %s %s %s", r.Status, r.Error, r.Result)
	}
	if r = runJob(t, srv, m, backup); string(r.Result["read"]) != "0" {
		t.Fatalf("second backup read files: %s", r.Result)
	}
	_, state := call(t, srv, "GET", "/api/state", nil)
	n := map[string]int{}
	var snap string
	for _, p := range state["plans"].([]any) {
		p := p.(map[string]any)
		n[p["client"].(string)] = len(p["snapshots"].([]any))
		if p["client"] == "laptop" {
			snap = p["snapshots"].([]any)[0].(map[string]any)["id"].(string)
		}
	}
	if n[""] != 1 || n["laptop"] != 2 {
		t.Fatalf("snapshots by machine: %v", n)
	}
	// The original place is on another machine: not here.
	if code, out := call(t, srv, "POST", "/api/runs", map[string]any{"kind": "restore", "store": st, "snapshot": snap, "original": true}); code != 400 {
		t.Fatalf("restore over the server's own files: %d %v", code, out)
	}
	to := t.TempDir()
	if r := runJob(t, srv, m, map[string]any{"kind": "restore", "store": st, "snapshot": snap, "to": to}); r.Status != jobs.Done {
		t.Fatal(r.Error)
	}
	sameTree(t, tree, to)
	// A new store is made by the first backup into it.
	if r := runJob(t, srv, m, map[string]any{"kind": "ingest", "client": "laptop", "source": tree, "store": filepath.Join(t.TempDir(), "new")}); r.Status != jobs.Done {
		t.Fatal(r.Error)
	}
}

func TestAgentKeepsToItsFolders(t *testing.T) {
	srv, m := startUI(t)
	base := t.TempDir()
	open, secret := filepath.Join(base, "open"), filepath.Join(base, "secret")
	os.MkdirAll(filepath.Join(open, "in"), 0o755)
	os.MkdirAll(filepath.Join(secret, "keys"), 0o755)
	os.Symlink(secret, filepath.Join(open, "link"))
	other := t.TempDir()
	startAgent(t, srv, addClient(t, srv, "laptop"), open, other)
	list := func(p string) (string, string) {
		code, out := call(t, srv, "GET", "/api/browse?client=laptop&path="+url.QueryEscape(p), nil)
		if code != 200 {
			t.Fatalf("browse %s: %d %v", p, code, out)
		}
		var names []string
		for _, f := range out["folders"].([]any) {
			names = append(names, f.(map[string]any)["name"].(string))
		}
		e, _ := out["error"].(string)
		return strings.Join(names, " "), e
	}
	if got, _ := list(""); got != open+" "+other {
		t.Errorf("top: %s", got)
	}
	if got, _ := list(open); got != "in link" {
		t.Errorf("open: %s", got)
	}
	for _, p := range []string{secret, "/", filepath.Join(open, "link"), open + "/../secret", "relative"} {
		if got, e := list(p); e == "" || got != open+" "+other {
			t.Errorf("%s was listed: %s %s", p, got, e)
		}
		if p == "/" || !strings.HasPrefix(p, "/") { // refused by the server already
			continue
		}
		r := runJob(t, srv, m, map[string]any{"kind": "ingest", "client": "laptop", "source": p, "store": filepath.Join(t.TempDir(), "s")})
		if r.Status != jobs.Failed || !strings.Contains(r.Error, "may read") {
			t.Errorf("%s was backed up: %s %s", p, r.Status, r.Error)
		}
	}
}

func TestClientTokenOpensLittle(t *testing.T) {
	srv, m := startUI(t)
	tree, st := makeTree(t), filepath.Join(t.TempDir(), "store")
	runJob(t, srv, m, map[string]any{"kind": "ingest", "source": tree, "store": st})
	token := addClient(t, srv, "a")
	base := "/v1/stores/" + api.StoreID(st)
	ask := func(token, method, path, body string) (int, string) {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Doppel", "1")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	_, all := call(t, srv, "GET", base+"/snapshots", nil)
	snap := all["snapshots"].([]any)[0].(map[string]any)["id"].(string)
	if code, body := ask(token, "GET", base+"/snapshots", ""); code != 200 || strings.Contains(body, snap) {
		t.Errorf("sees the snapshot of another machine: %d %s", code, body)
	}
	if code, _ := ask(token, "POST", base+"/snapshots/"+snap+"/compare", ""); code != 404 {
		t.Errorf("compares with the snapshot of another machine: %d", code)
	}
	for _, p := range []string{"GET /api/state", "GET /", "GET /metrics", "POST /api/runs", "POST /api/clients", "GET " + base + "/snapshots/" + snap + "/files", "GET " + base + "/segments", "DELETE " + base + "/faults"} {
		method, path, _ := strings.Cut(p, " ")
		if code, _ := ask(token, method, path, "{}"); code != 403 {
			t.Errorf("%s: %d", p, code)
		}
	}
	call(t, srv, "DELETE", "/api/clients/a", nil)
	if code, _ := ask(token, "GET", "/v1/stores", ""); code != 401 {
		t.Errorf("the token of a removed client: %d", code)
	}
	if code, out := call(t, srv, "POST", "/v1/agent/next", map[string]any{}); code != 403 {
		t.Errorf("a user as an agent: %d %v", code, out)
	}
}

func TestStopAClientBackup(t *testing.T) {
	srv, m := startUI(t)
	dir := t.TempDir()
	for i := range 400 { // incompressible, and different every time
		b := make([]byte, 1<<20)
		for j := range b {
			b[j] = byte((i*7919 + j*j*31 + j>>7*i) >> 3)
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprint(i)), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stopAgent := startAgent(t, srv, addClient(t, srv, "laptop"), dir)
	begin := func(store string) string {
		_, out := call(t, srv, "POST", "/api/runs", map[string]any{"kind": "ingest", "client": "laptop", "source": dir, "store": filepath.Join(t.TempDir(), store)})
		id := out["id"].(string)
		for i := 0; i < 500; i++ {
			if r, _ := m.Get(id); r.Phase == "walk done" || r.Finished != nil {
				return id
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("didn't begin")
		return ""
	}
	end := func(id string) jobs.Run {
		for i := 0; i < 2000; i++ {
			if r, _ := m.Get(id); r.Finished != nil {
				return r
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("didn't end")
		return jobs.Run{}
	}
	id := begin("a")
	call(t, srv, "POST", "/api/runs/"+id+"/cancel", nil)
	if r := end(id); r.Status != jobs.Canceled {
		t.Errorf("stopped in the UI: %s %s", r.Status, r.Error)
	}
	id = begin("b")
	stopAgent()
	if r := end(id); r.Status != jobs.Failed || !strings.Contains(r.Error, "interrupted") {
		t.Errorf("agent stopped: %s %s", r.Status, r.Error)
	}
	if code, out := call(t, srv, "DELETE", "/api/clients/laptop", nil); code != 200 {
		t.Error(out)
	}
}

func TestAgentAsksForTheTokenOnce(t *testing.T) {
	srv, _ := startUI(t)
	token, state := addClient(t, srv, "laptop"), t.TempDir()
	old := os.Stdin
	defer func() { os.Stdin = old }()
	in, w, _ := os.Pipe()
	os.Stdin = in
	fmt.Fprintln(w, token)
	w.Close()
	for i, args := range [][]string{{"-join", srv.URL}, nil} { // the second time without anything
		ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
		var out, errs bytes.Buffer
		code := run(ctx, append([]string{"agent", "-state", state}, args...), &out, &errs)
		cancel()
		if code != 0 || !strings.Contains(out.String(), "connected to "+srv.URL) {
			t.Fatalf("run %d: %d %s %s", i, code, &out, &errs)
		}
	}
	st, err := os.Stat(filepath.Join(state, "token"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("token file: %v %v", st, err)
	}
	b, _ := os.ReadFile(filepath.Join(state, "agent.json"))
	var cfg saved
	if json.Unmarshal(b, &cfg); strings.Contains(string(b), token) || cfg.Server != srv.URL {
		t.Errorf("settings: %s", b)
	}
}
