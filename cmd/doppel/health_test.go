package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vinaysinghts/doppel/internal/jobs"
	"github.com/vinaysinghts/doppel/internal/store"
)

func TestCheckHealth(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	src := t.TempDir()
	const st = "/s"
	run := func(kind, status string, age time.Duration, result string) jobs.Run {
		f := ago(age)
		r := jobs.Run{ID: kind + status, Spec: jobs.Spec{Kind: kind, Store: st}, Status: status, Finished: &f}
		if kind == jobs.Ingest {
			r.Spec.Source = src
		}
		if result != "" {
			json.Unmarshal([]byte(result), &r.Result)
		}
		return r
	}
	const day = 24 * time.Hour
	good := func() state {
		return state{
			Stores: []storeInfo{{Path: st, Usage: store.Usage{LogBytes: 1}, Snapshots: 1, DiskFree: 100 << 30}},
			Plans:  []planInfo{{Source: src, Store: st, Snapshots: []snapInfo{{ID: "x", Time: ago(day)}}}},
			Runs:   []jobs.Run{run(jobs.Verify, jobs.Done, day, "")},
		}
	}
	for _, c := range []struct {
		name  string
		fsync float64
		edit  func(*state)
		want  string // "level: title" of the first problem, "" for none
		fix   string
	}{
		{"all good", 0, func(*state) {}, "", ""},
		{"old backup", 0, func(s *state) { s.Plans[0].Snapshots[0].Time = ago(8 * day) }, "bad: No backup of " + src + " for 8 days", jobs.Ingest},
		{"old, reminder off", 0, func(s *state) { s.Plans[0].Snapshots[0].Time = ago(8 * day); s.Plans[0].Muted = true }, "", ""},
		{"old, source gone", 0, func(s *state) { s.Plans[0].Snapshots[0].Time = ago(8 * day); s.Plans[0].Source = "/not/there" }, "bad: No backup of /not/there for 8 days", ""},
		{"never backed up", 0, func(s *state) { s.Plans[0].Snapshots = nil }, "bad: " + src + " has never been backed up", jobs.Ingest},
		{"store gone", 0, func(s *state) { s.Stores[0].Error = "gone" }, "bad: /s can't be read", ""},
		{"never verified", 0, func(s *state) { s.Runs = nil }, "warn: /s has not been verified", jobs.Verify},
		{"verified long ago", 0, func(s *state) { s.Runs = []jobs.Run{run(jobs.Verify, jobs.Done, 40*day, "")} }, "warn: /s was last verified 40 days ago", jobs.Verify},
		{"damage", 0, func(s *state) {
			s.Runs = []jobs.Run{run(jobs.Verify, jobs.Failed, time.Hour, `{"bad":1,"missing":2}`), run(jobs.Verify, jobs.Done, day, "")}
		}, "bad: The last verify of /s found problems", jobs.Verify},
		{"damage, repaired since", 0, func(s *state) {
			s.Runs = []jobs.Run{run(jobs.Verify, jobs.Done, time.Hour, ""), run(jobs.Verify, jobs.Failed, day, `{"bad":1}`)}
		}, "", ""},
		{"failed backup", 0, func(s *state) { s.Runs = append([]jobs.Run{run(jobs.Ingest, jobs.Failed, time.Hour, "")}, s.Runs...) }, "warn: The last backup of " + src + " failed", "details"},
		{"failed backup, then a good one", 0, func(s *state) {
			s.Runs = append([]jobs.Run{run(jobs.Ingest, jobs.Done, time.Minute, ""), run(jobs.Ingest, jobs.Failed, time.Hour, "")}, s.Runs...)
		}, "", ""},
		{"disk full", 0, func(s *state) { s.Stores[0].DiskFree = 1 << 30 }, "warn: Only 1.0 GiB free for /s", ""},
		{"slow disk", 1, func(*state) {}, "warn: The disk is slow to save", ""},
		{"practice store in ruins", 0, func(s *state) {
			s.Stores[0].Practice, s.Plans[0].Practice = true, true
			s.Plans[0].Snapshots[0].Time = ago(90 * day)
			s.Runs = []jobs.Run{run(jobs.Verify, jobs.Failed, time.Hour, `{"bad":9}`), run(jobs.Ingest, jobs.Failed, time.Hour, "")}
		}, "", ""},
	} {
		s := good()
		c.edit(&s)
		got, fix := "", ""
		if l := checkHealth(s, now, c.fsync); len(l) > 0 && l[0].Level != "ok" {
			got, fix = l[0].Level+": "+l[0].Title, l[0].Fix
		}
		if got != c.want || fix != c.fix {
			t.Errorf("%s: %q fix %q, want %q fix %q", c.name, got, fix, c.want, c.fix)
		}
	}
}

// The UI and Prometheus must not disagree about what is a problem.
func TestHealthAndAlertsUseTheSameLimits(t *testing.T) {
	b, err := os.ReadFile("../../deploy/monitoring/prometheus/alerts.yml")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		fmt.Sprintf(`doppel_backup_last_success_timestamp_seconds{practice="false"} > %d * 86400`, int(maxBackupAge.Hours()/24)),
		fmt.Sprintf(`doppel_verify_last_success_timestamp_seconds{practice="false"} > %d * 86400`, int(maxVerifyAge.Hours()/24)),
		fmt.Sprintf(`doppel_store_disk_free_bytes{practice="false"} < %d * 2^30`, minDiskFree>>30),
		fmt.Sprintf(`> %v`+"\n", maxFsyncP99),
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("alerts.yml doesn't say %q", want)
		}
	}
}

func TestPracticeIsLabeledAndNotUnhealthy(t *testing.T) {
	srv, do, _, _, _ := practiceUI(t)
	do("damage")
	do("verify") // fails
	m := scrape(t, srv)
	if m[`doppel_jobs_total{kind="verify",status="failed",practice="true"}`] != 1 || m[`doppel_jobs_total{kind="verify",status="failed",practice="false"}`] != 0 ||
		m[`doppel_verify_damaged_chunks_total{practice="true"}`] == 0 || m[`doppel_verify_damaged_chunks_total{practice="false"}`] != 0 {
		t.Errorf("practice counted as real: %v", m)
	}
	_, s := call(t, srv, "GET", "/api/state", nil)
	for _, c := range s["health"].([]any) {
		if c.(map[string]any)["level"] != "ok" {
			t.Errorf("practice store in the health checks: %v", c)
		}
	}
}

func TestReminderOffRemovesTheAge(t *testing.T) {
	srv, m := startUI(t)
	tree, st := makeTree(t), filepath.Join(t.TempDir(), "store")
	runJob(t, srv, m, map[string]any{"kind": "ingest", "source": tree, "store": st})
	key := `doppel_backup_last_success_timestamp_seconds{source="` + tree + `",store="` + st + `",practice="false"}`
	for _, off := range []bool{true, false} {
		if code, _ := call(t, srv, "POST", "/api/reminder", map[string]any{"Source": tree, "Store": st, "Off": off}); code != 200 {
			t.Fatal(code)
		}
		if _, there := scrape(t, srv)[key]; there == off {
			t.Errorf("reminder off=%v, but the age is reported: %v", off, there)
		}
	}
}

func TestTrendKeepsOnePointPerHour(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trend.jsonl")
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	tr := newTrend(path, at)
	size := func(n int64) state {
		return state{Stores: []storeInfo{{Path: "/a", Usage: store.Usage{LogBytes: n}}, {Path: "/gone", Error: "x"}}}
	}
	for h := range 1000 {
		tr.sample(size(int64(h)), at.Add(time.Duration(h)*time.Hour))
		tr.sample(size(int64(h)+1), at.Add(time.Duration(h)*time.Hour+time.Minute)) // replaces it
	}
	if len(tr.pts) != 1000 || tr.pts[999].Disk != 1000 {
		t.Fatalf("%d points, last %+v", len(tr.pts), tr.pts[len(tr.pts)-1])
	}
	again := newTrend(path, at.Add(1000*time.Hour))
	if len(again.pts) != 1000 || again.pts[999].Disk != 1000 {
		t.Fatalf("after a restart: %d points", len(again.pts))
	}
	if b, _ := os.ReadFile(path); strings.Count(string(b), "\n") != 1000 {
		t.Errorf("the file was not tidied: %d lines", strings.Count(string(b), "\n"))
	}
	if l := again.of("/a"); len(l) > trendMax || l[len(l)-1].Disk != 1000 {
		t.Errorf("%d points sent, last %+v", len(l), l[len(l)-1])
	}
	if old := newTrend(path, at.Add(trendKeep+500*time.Hour)); len(old.pts) != 499 && len(old.pts) != 500 {
		t.Errorf("%d points after a year", len(old.pts))
	}
}
