package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vinaysinghts/doppel/internal/jobs"
	"github.com/vinaysinghts/doppel/internal/shared"
)

func startUI(t *testing.T) (*httptest.Server, *jobs.Manager) {
	t.Helper()
	stores := shared.New(openShared(slog.New(slog.DiscardHandler)))
	m, err := jobs.New(t.TempDir(), func(ctx context.Context, args []string, out, errOut io.Writer) int {
		return run(shared.With(ctx, stores), args, out, errOut)
	})
	if err != nil {
		t.Fatal(err)
	}
	mt := newServerMetrics(m)
	srv := httptest.NewServer(protect(mt, nil, newHandler(m, mt, stores, true)))
	t.Cleanup(func() { m.Close(); srv.CloseClientConnections(); srv.Close(); stores.Close() })
	return srv, m
}

func call(t *testing.T, srv *httptest.Server, method, path string, body any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, srv.URL+path, bytes.NewReader(b))
	req.Header.Set("X-Doppel", "1")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

// runJob submits a job over HTTP and waits for it.
func runJob(t *testing.T, srv *httptest.Server, m *jobs.Manager, body map[string]any) jobs.Run {
	t.Helper()
	code, out := call(t, srv, "POST", "/api/runs", body)
	if code != http.StatusAccepted {
		t.Fatalf("%v: %d %v", body, code, out)
	}
	for i := 0; i < 1000; i++ {
		if r, _ := m.Get(out["id"].(string)); r.Finished != nil {
			return r
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("job didn't finish")
	return jobs.Run{}
}

func TestUIBackupAndRestore(t *testing.T) {
	srv, m := startUI(t)
	tree, st := makeTree(t), filepath.Join(t.TempDir(), "store")
	if r := runJob(t, srv, m, map[string]any{"kind": "ingest", "source": tree, "store": st}); r.Status != jobs.Done || r.Result["stages"] == nil {
		t.Fatalf("backup: %s %s", r.Status, r.Error)
	}
	_, state := call(t, srv, "GET", "/api/state", nil)
	plan := state["plans"].([]any)[0].(map[string]any)
	snap := plan["snapshots"].([]any)[0].(map[string]any)["id"].(string)
	info := state["stores"].([]any)[0].(map[string]any)
	if plan["source"] != tree || info["log_bytes"].(float64) == 0 || info["chunks"].(float64) == 0 {
		t.Fatalf("state: %v", state)
	}

	dest := filepath.Join(t.TempDir(), "elsewhere")
	req := map[string]any{"kind": "restore", "store": st, "snapshot": snap, "to": dest}
	if r := runJob(t, srv, m, req); r.Status != jobs.Done {
		t.Fatalf("restore: %s", r.Error)
	}
	sameTree(t, tree, dest)
	if r := runJob(t, srv, m, req); r.Status != jobs.Failed || !strings.Contains(r.Error, "already exists") {
		t.Fatalf("restore over existing files: %s %q", r.Status, r.Error)
	}

	// Original place: damaged file comes back, a newer file is left alone.
	os.WriteFile(filepath.Join(tree, "small.txt"), []byte("damaged"), 0o644)
	os.WriteFile(filepath.Join(tree, "newer.txt"), []byte("mine"), 0o644)
	if r := runJob(t, srv, m, map[string]any{"kind": "restore", "store": st, "snapshot": snap, "original": true}); r.Status != jobs.Done || r.Spec.To != tree {
		t.Fatalf("restore in place: %s to %s", r.Error, r.Spec.To)
	}
	if b, _ := os.ReadFile(filepath.Join(tree, "newer.txt")); string(b) != "mine" {
		t.Fatal("a file added after the snapshot was touched")
	}
	os.Remove(filepath.Join(tree, "newer.txt"))
	sameTree(t, tree, dest)

	for _, kind := range []string{"gc", "verify"} {
		if r := runJob(t, srv, m, map[string]any{"kind": kind, "store": st}); r.Status != jobs.Done || r.Result == nil {
			t.Fatalf("%s: %s", kind, r.Error)
		}
	}
	if r := runJob(t, srv, m, map[string]any{"kind": "forget", "store": st, "snapshot": snap}); r.Status != jobs.Done {
		t.Fatalf("forget: %s", r.Error)
	}
}

func TestUIRejectsBadRequests(t *testing.T) {
	srv, _ := startUI(t)
	tree := makeTree(t)
	other := t.TempDir()
	os.WriteFile(filepath.Join(other, "x"), nil, 0o644)
	for name, c := range map[string]struct {
		body map[string]any
		want string
	}{
		"store in source":  {map[string]any{"kind": "ingest", "source": tree, "store": filepath.Join(tree, "s")}, "inside the source"},
		"relative path":    {map[string]any{"kind": "ingest", "source": "docs", "store": "/s"}, "full path"},
		"missing source":   {map[string]any{"kind": "ingest", "source": tree + "/nope", "store": "/s"}, "can't be read"},
		"source is a file": {map[string]any{"kind": "ingest", "source": tree + "/small.txt", "store": "/s"}, "not a folder"},
		"store in use":     {map[string]any{"kind": "ingest", "source": tree, "store": other}, "other files"},
		"not a store":      {map[string]any{"kind": "gc", "store": other}, "not a doppel store"},
		"unknown kind":     {map[string]any{"kind": "rm", "store": other}, ""},
		"unknown field":    {map[string]any{"kind": "gc", "shell": "x"}, "unknown field"},
	} {
		code, out := call(t, srv, "POST", "/api/runs", c.body)
		if msg, _ := out["error"].(string); code != 400 || !strings.Contains(msg, c.want) {
			t.Errorf("%s: %d %q, want 400 with %q", name, code, msg, c.want)
		}
	}
}

// Any web page can make the browser send requests to 127.0.0.1.
func TestUIKeepsOtherSitesOut(t *testing.T) {
	srv, _ := startUI(t)
	do := func(method, path, host, header string) *http.Response {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader("{}"))
		if host != "" {
			req.Host = host
		}
		if header != "" {
			req.Header.Set(header, "1")
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res
	}
	if c := do("POST", "/api/runs", "", "").StatusCode; c != 403 {
		t.Errorf("POST without the header: %d", c)
	}
	if c := do("GET", "/api/state", "evil.example", "").StatusCode; c != 403 {
		t.Errorf("foreign Host (DNS rebinding): %d", c)
	}
	if res := do("OPTIONS", "/api/runs", "", "Origin"); res.Header.Get("Access-Control-Allow-Origin") != "" || res.StatusCode < 400 {
		t.Errorf("CORS preflight answered: %d", res.StatusCode)
	}
	if res := do("GET", "/", "", ""); res.StatusCode != 200 || !strings.Contains(res.Header.Get("Content-Security-Policy"), "default-src 'self'") {
		t.Errorf("page: %d, CSP %q", res.StatusCode, res.Header.Get("Content-Security-Policy"))
	}
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"serve", "-addr", "0.0.0.0:0", "-state", t.TempDir()}, &out, &errOut); code != 2 {
		t.Errorf("serve on every interface: exit %d", code)
	}
}

func TestUIEventStream(t *testing.T) {
	srv, m := startUI(t)
	res, err := http.Get(srv.URL + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	runJob(t, srv, m, map[string]any{"kind": "ingest", "source": makeTree(t), "store": filepath.Join(t.TempDir(), "s")})
	seen := map[string]bool{}
	sc := bufio.NewScanner(io.LimitReader(res.Body, 1<<20))
	for sc.Scan() && !(seen["hello"] && seen["run"] && seen["line"] && seen["state"]) {
		if name, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
			seen[name] = true
		}
	}
	if len(seen) < 4 {
		t.Fatalf("events seen: %v", seen)
	}
}

func TestServeStopsCleanly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int)
	go func() {
		done <- run(ctx, []string{"serve", "-addr", "127.0.0.1:0", "-state", t.TempDir()}, io.Discard, io.Discard)
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve didn't stop")
	}
}

func TestBrowseFolders(t *testing.T) {
	srv, m := startUI(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"b/inner", "a", ".hidden"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(dir, "file"), nil, 0o600)
	os.Symlink(filepath.Join(dir, "b"), filepath.Join(dir, "link"))
	os.Symlink("/not/there", filepath.Join(dir, "broken"))
	runJob(t, srv, m, map[string]any{"kind": "ingest", "source": makeTree(t), "store": filepath.Join(dir, "store")})

	list := func(path string) (at string, names []string) {
		code, out := call(t, srv, "GET", "/api/browse?path="+url.QueryEscape(path), nil)
		if code != 200 {
			t.Fatalf("%s: %d %v", path, code, out)
		}
		for _, f := range out["folders"].([]any) {
			n := f.(map[string]any)["name"].(string)
			if f.(map[string]any)["store"].(bool) {
				n += "*"
			}
			names = append(names, n)
		}
		return out["path"].(string), names
	}
	if at, got := list(dir); at != dir || strings.Join(got, " ") != ".hidden a b link store*" {
		t.Errorf("%s: %v", at, got)
	}
	// A folder that doesn't exist yet: start at the one it would be in.
	if at, _ := list(filepath.Join(dir, "a", "new", "deeper")); at != filepath.Join(dir, "a") {
		t.Errorf("started at %s", at)
	}
	if at, _ := list(filepath.Join(dir, "file")); at != dir {
		t.Errorf("a file: started at %s", at)
	}
	if code, _ := call(t, srv, "GET", "/api/browse?path=relative", nil); code != 400 {
		t.Errorf("relative path: %d", code)
	}
}
