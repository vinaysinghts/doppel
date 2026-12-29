package main

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/vinaysinghts/doppel/internal/store"
)

const testToken = "a-token-for-tests-0123456789"

// startServer runs `doppel serve` as a process of its own.
func startServer(t *testing.T, args ...string) (cmd *exec.Cmd, url string, output func() string) {
	t.Helper()
	cmd = exec.Command(os.Args[0], append([]string{"serve", "-state", t.TempDir()}, args...)...)
	cmd.Env = append(os.Environ(), "DOPPEL_TEST_MAIN=1", "DOPPEL_LOG_DIR=off")
	cmd.Stderr = os.Stderr
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill() })
	in := bufio.NewReader(pipe)
	var text strings.Builder
	for url == "" {
		line, err := in.ReadString('\n')
		if err != nil {
			t.Fatalf("server ended: %s", text.String())
		}
		text.WriteString(line)
		if m := regexp.MustCompile(`doppel UI: (http://\S+)`).FindStringSubmatch(line); m != nil {
			url = m[1]
		}
	}
	return cmd, url, func() string { rest, _ := io.ReadAll(in); return text.String() + string(rest) }
}

func tokenAt(t *testing.T, token string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// Kubernetes, systemd and docker stop end a program with SIGTERM.
func TestSIGTERMStopsCleanly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no SIGTERM")
	}
	st := filepath.Join(t.TempDir(), "store")
	cmd, url, output := startServer(t, "-addr", "127.0.0.1:0", "-store", st, "-create-store")
	events, err := http.Get(url + "/api/events") // an open tab, which must not hold it up
	if err != nil {
		t.Fatal(err)
	}
	defer events.Body.Close()
	doppelPush(t, url, st, "", makeTree(t))

	start := time.Now()
	cmd.Process.Signal(syscall.SIGTERM)
	out := output()
	if err := cmd.Wait(); err != nil || !strings.Contains(out, "stopped") {
		t.Fatalf("%v\n%s", err, out)
	}
	if d := time.Since(start); d > 15*time.Second { // net/http waits 5 s for a connection that was opened but not used yet
		t.Errorf("took %v", d)
	}
	// The checkpoint was written, so the next start replays nothing.
	s, rep, err := store.Open(st, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if rep.Checkpoint != "loaded" || rep.Replayed != 0 {
		t.Errorf("%+v", rep)
	}
}

func doppelPush(t *testing.T, url, st, tokenPath, src string) {
	t.Helper()
	if out, code := pushTo(t, url, st, src, "-token-file", tokenPath); code != 0 {
		t.Fatalf("push: exit %d\n%s", code, out)
	}
}

func TestTokenIsNeededEverywhere(t *testing.T) {
	st, tok := filepath.Join(t.TempDir(), "store"), tokenAt(t, testToken)
	_, url, _ := startServer(t, "-addr", "0.0.0.0:0", "-token-file", tok, "-store", st, "-create-store")
	url = strings.Replace(url, "[::]", "127.0.0.1", 1)
	get := func(path string, edit func(*http.Request)) int {
		req, _ := http.NewRequest("GET", url+path, nil)
		req.Host = "doppel.backup.svc:7420" // a name inside the cluster
		if edit != nil {
			edit(req)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	for _, p := range []string{"/", "/app.js", "/api/state", "/api/events", "/v1/stores", "/metrics", "/api/logs.zip", "/healthz/../api/state"} {
		if c := get(p, nil); c != 401 {
			t.Errorf("GET %s without a token: %d", p, c)
		}
	}
	for _, p := range []string{"/healthz", "/readyz"} {
		if c := get(p, nil); c != 200 {
			t.Errorf("probe %s: %d", p, c)
		}
	}
	for want, edit := range map[int]func(*http.Request){
		401: func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+testToken+"x") },
		200: func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+testToken) },
	} {
		if c := get("/v1/stores", edit); c != want {
			t.Errorf("bearer: %d, want %d", c, want)
		}
	}
	if c := get("/", func(r *http.Request) { r.SetBasicAuth("anyone", testToken) }); c != 200 {
		t.Errorf("password: %d", c)
	}
	// A token doesn't replace the header that keeps other web pages out.
	req, _ := http.NewRequest("POST", url+"/api/runs", strings.NewReader("{}"))
	req.SetBasicAuth("x", testToken)
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 403 {
		t.Errorf("POST without X-Doppel: %v %v", res, err)
	}
	doppelPush(t, url, st, tok, makeTree(t))
	if out, code := pushTo(t, url, st, t.TempDir()); code == 0 || !strings.Contains(out, "needs its token") {
		t.Errorf("push without a token: %d %s", code, out)
	}
}

func TestServeRefusesToBeOpen(t *testing.T) {
	for _, args := range [][]string{
		{"-addr", "0.0.0.0:0"},
		{"-addr", "0.0.0.0:0", "-token-file", tokenAt(t, "short")},
		{"-addr", "0.0.0.0:0", "-token-file", "/not/there"},
	} {
		cmd := exec.Command(os.Args[0], append([]string{"serve", "-state", t.TempDir()}, args...)...)
		cmd.Env = append(os.Environ(), "DOPPEL_TEST_MAIN=1", "DOPPEL_LOG_DIR=off")
		if out, err := cmd.CombinedOutput(); cmd.ProcessState.ExitCode() != 2 {
			t.Errorf("%v: %v %s", args, err, out)
		}
	}
}

func TestTokenIsReadAgain(t *testing.T) {
	p := tokenAt(t, testToken)
	f := &tokenFile{path: p}
	if f.get() != testToken {
		t.Fatal("first read")
	}
	next := strings.ToUpper(testToken)
	os.WriteFile(p, []byte(next), 0o600)
	f.checked = time.Time{}
	if f.get() != next {
		t.Error("a new token is not used")
	}
	os.Remove(p)
	f.checked = time.Time{}
	if f.get() != next {
		t.Error("locked everyone out when the file was gone")
	}
}

// A push survives a restart of the server, which is what happens when
// Kubernetes replaces its pod.
func TestPushSurvivesAKilledServer(t *testing.T) {
	dir := t.TempDir()
	src, st := filepath.Join(dir, "src"), filepath.Join(dir, "store")
	doppel(t, "testdata", "-to", src, "-size", "40MiB", "-log-level", "error")
	first, url, _ := startServer(t, "-addr", "127.0.0.1:0", "-store", st, "-create-store")
	done := make(chan string, 1)
	go func() {
		out, code := pushTo(t, url, st, src)
		if code != 0 {
			out = "FAILED " + out
		}
		done <- out
	}()
	for size := int64(0); size < 5<<20; time.Sleep(5 * time.Millisecond) { // until it is well under way
		if fi, err := os.Stat(filepath.Join(st, "log", "seg-00000001.log")); err == nil {
			size = fi.Size()
		}
	}
	first.Process.Kill() // no warning, no cleanup
	first.Wait()
	select {
	case out := <-done:
		t.Fatalf("the push was over before the kill; make the test data bigger\n%s", out)
	case <-time.After(300 * time.Millisecond):
	}
	startServer(t, "-addr", strings.TrimPrefix(url, "http://"), "-store", st)
	out := <-done
	if strings.HasPrefix(out, "FAILED") || strings.Contains(out, "(0 retries)") {
		t.Fatal(out)
	}
}

// A server that goes silent must cost one timeout, not hang the push.
func TestPushGivesUpOnSilence(t *testing.T) {
	defer func(d time.Duration) { quick = d }(quick)
	quick = 300 * time.Millisecond
	srv, m := startUI(t)
	st := filepath.Join(t.TempDir(), "st")
	doppel(t, "ingest", "-store", st, "-log-level", "error", makeTree(t))
	m.AddStore(st)
	var asked atomic.Int64
	target, _ := url.Parse(srv.URL)
	proxy := httputil.NewSingleHostReverseProxy(target)
	rewrite := proxy.Director
	proxy.Director = func(r *http.Request) { rewrite(r); r.Host = target.Host }
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/chunks") && asked.Add(1) == 1 {
			io.Copy(io.Discard, r.Body)
			<-r.Context().Done() // never answers
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	defer silent.Close()
	tree := makeTree(t)
	os.WriteFile(filepath.Join(tree, "new"), []byte("something new"), 0o600)
	if out, code := pushTo(t, silent.URL, st, tree); code != 0 || !strings.Contains(out, "(1 retries)") {
		t.Fatalf("exit %d\n%s", code, out)
	}
}
