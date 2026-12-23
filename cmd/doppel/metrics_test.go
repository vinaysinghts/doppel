package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

var sampleRE = regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*(?:\{[a-zA-Z_][a-zA-Z0-9_]*="(?:[^"\\\n]|\\["\\n])*"(?:,[a-zA-Z_][a-zA-Z0-9_]*="(?:[^"\\\n]|\\["\\n])*")*\})?) (\S+)$`)

// scrape reads /metrics as strictly as Prometheus would: every line must
// parse and no series may appear twice.
func scrape(t *testing.T, srv *httptest.Server) map[string]float64 {
	t.Helper()
	res, err := http.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("%d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
	out := map[string]float64{}
	for _, line := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		if strings.HasPrefix(line, "# ") {
			continue
		}
		m := sampleRE.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("bad line %q", line)
		}
		v, err := strconv.ParseFloat(m[2], 64)
		if err != nil {
			t.Fatalf("bad value in %q", line)
		}
		if _, dup := out[m[1]]; dup {
			t.Fatalf("series twice: %s", m[1])
		}
		out[m[1]] = v
	}
	return out
}

func TestMetricsFollowRealJobs(t *testing.T) {
	srv, m := startUI(t)
	tree, st := makeTree(t), filepath.Join(t.TempDir(), `st"ore`) // a quote must survive
	label := `{store="` + strings.ReplaceAll(st, `"`, `\"`) + `",practice="false"}`
	plan := `{source="` + tree + `",` + label[1:]

	before := scrape(t, srv)
	for _, k := range []string{`doppel_jobs_total{kind="ingest",status="failed",practice="false"}`, `doppel_ingest_orphans_total`, `doppel_jobs{state="running"}`} {
		if v, ok := before[k]; !ok || v != 0 {
			t.Errorf("%s: %v, present %v; want 0 before any job", k, v, ok)
		}
	}

	start := float64(time.Now().Unix())
	first := runJob(t, srv, m, map[string]any{"kind": "ingest", "source": tree, "store": st})
	one := scrape(t, srv)
	if got, want := one["doppel_ingest_read_bytes_total"], result(first, "bytes_read"); got != float64(want) || want == 0 {
		t.Errorf("bytes read: metric %v, job %d", got, want)
	}
	if got, want := one["doppel_ingest_new_bytes_total"], result(first, "new_bytes"); got != float64(want) || want == 0 {
		t.Errorf("new bytes: metric %v, job %d", got, want)
	}
	if one["doppel_store_up"+label] != 1 || one["doppel_store_log_bytes"+label] == 0 || one["doppel_store_snapshots"+label] != 1 {
		t.Errorf("store metrics: %v", one)
	}
	if v := one["doppel_backup_last_success_timestamp_seconds"+plan]; v < start || v > start+60 {
		t.Errorf("last success %v, started %v", v, start)
	}
	if v := one["doppel_verify_last_success_timestamp_seconds"+label]; v != 0 {
		t.Errorf("never verified, but %v", v)
	}
	if one["doppel_fsync_wait_seconds_count"] <= before["doppel_fsync_wait_seconds_count"] {
		t.Error("no fsyncs observed")
	}

	runJob(t, srv, m, map[string]any{"kind": "ingest", "source": tree, "store": st}) // nothing changed
	runJob(t, srv, m, map[string]any{"kind": "verify", "store": st})
	runJob(t, srv, m, map[string]any{"kind": "gc", "store": st})
	runJob(t, srv, m, map[string]any{"kind": "restore", "store": st, "snapshot": snapID(t, srv), "to": tree}) // refuses: files exist
	two := scrape(t, srv)
	for k, want := range map[string]float64{
		`doppel_jobs_total{kind="ingest",status="done",practice="false"}`:    2,
		`doppel_jobs_total{kind="verify",status="done",practice="false"}`:    1,
		`doppel_jobs_total{kind="restore",status="failed",practice="false"}`: 1,
		`doppel_job_duration_seconds_count{kind="ingest"}`:                   2,
		`doppel_ingest_read_bytes_total`:                                     one["doppel_ingest_read_bytes_total"],
		`doppel_verify_damaged_chunks_total{practice="false"}`:               0,
		`doppel_store_garbage_bytes` + label:                                 0,
	} {
		if got, ok := two[k]; !ok || got != want {
			t.Errorf("%s = %v (present %v), want %v", k, got, ok, want)
		}
	}
	if two["doppel_verify_last_success_timestamp_seconds"+label] < start {
		t.Error("verify time not recorded")
	}

	// Routes are patterns: no job ID may ever become a label.
	id := first.ID
	call(t, srv, "GET", "/api/runs/"+id, nil)
	last := scrape(t, srv)
	if last[`doppel_http_requests_total{route="GET /api/runs/{id}",code="200"}`] < 1 {
		t.Error("request not counted by pattern")
	}
	for k := range last {
		if strings.Contains(k, id) {
			t.Errorf("job ID in a label: %s", k)
		}
	}

	// A store that disappears reports "down", not "0 bytes" or "never backed up".
	if err := os.Rename(st, st+".away"); err != nil {
		t.Fatal(err)
	}
	gone := scrape(t, srv)
	if v, ok := gone["doppel_store_up"+label]; !ok || v != 0 {
		t.Errorf("store_up %v, present %v", v, ok)
	}
	for _, k := range []string{"doppel_store_log_bytes" + label, "doppel_backup_last_success_timestamp_seconds" + plan} {
		if v, ok := gone[k]; ok {
			t.Errorf("%s = %v for a missing store", k, v)
		}
	}
}

func snapID(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	_, state := call(t, srv, "GET", "/api/state", nil)
	return state["plans"].([]any)[0].(map[string]any)["snapshots"].([]any)[0].(map[string]any)["id"].(string)
}

// The extra address may be reachable by others, so it must offer metrics only.
func TestMetricsAddressServesOnlyMetrics(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	done := make(chan int)
	go func() {
		done <- run(ctx, []string{"serve", "-addr", "127.0.0.1:0", "-metrics-addr", "127.0.0.1:0", "-state", t.TempDir()}, pw, io.Discard)
	}()
	var text bytes.Buffer
	buf := make([]byte, 512)
	for !strings.Contains(text.String(), "/metrics") {
		n, err := pr.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		text.Write(buf[:n])
	}
	go io.Copy(io.Discard, pr)
	base := regexp.MustCompile(`http://[\d.]+:\d+`).FindString(text.String())
	for path, want := range map[string]int{"/metrics": 200, "/": 404, "/api/state": 404, "/api/runs": 404} {
		req, _ := http.NewRequest("GET", base+path, nil)
		req.Host = "host.docker.internal:7421" // what Prometheus in a container sends
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("%s: %d, want %d", path, res.StatusCode, want)
		}
	}
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("exit %d", code)
	}
}
