package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/vinaysinghts/doppel/internal/clients"
	"github.com/vinaysinghts/doppel/internal/jobs"
	"github.com/vinaysinghts/doppel/internal/practice"
	"github.com/vinaysinghts/doppel/internal/units"
)

// The limits of the health checks. The alerts in
// deploy/monitoring/prometheus/alerts.yml use the same ones; a test compares
// them.
const (
	maxBackupAge = 7 * 24 * time.Hour
	maxVerifyAge = 30 * 24 * time.Hour
	minDiskFree  = 10 << 30
	maxFsyncP99  = 0.5 // seconds
)

// check is one thing that was looked at, whether it is fine or not.
type check struct {
	Level  string `json:"level"` // ok, warn or bad
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
	// What helps, for a button: a job kind, "details" of Run, or "" for nothing.
	Fix    string `json:"fix,omitempty"`
	Client string `json:"client,omitempty"`
	Source string `json:"source,omitempty"`
	Store  string `json:"store,omitempty"`
	Run    string `json:"run,omitempty"`
}

func days(d time.Duration) string {
	n := int(d.Hours() / 24)
	if n == 1 {
		return "1 day"
	}
	return fmt.Sprintf("%d days", n)
}

// checkHealth asks the questions of the alert rules, of the state at this
// moment. Unlike an alert it has no memory, so it looks for what is still
// wrong, not for what went wrong lately. Practice stores are left out.
func checkHealth(st state, now time.Time, fsyncP99 float64) []check {
	out := []check{}
	add := func(c check) { out = append(out, c) }
	stores := map[string]storeInfo{}
	for _, s := range st.Stores {
		stores[s.Path] = s
	}
	// The newest finished job per kind and target decides: a later success
	// settles an earlier failure.
	type target struct{ kind, client, source, store string }
	seen := map[target]bool{}
	lastVerify := map[string]*jobs.Run{}
	lastPass := map[string]time.Time{}
	for i := range st.Runs { // newest first
		r := &st.Runs[i]
		if r.Finished == nil || r.Status == jobs.Canceled {
			continue
		}
		if r.Spec.Kind == jobs.Verify {
			if r.Status == jobs.Interrupted {
				continue // says nothing about the store
			}
			if lastVerify[r.Spec.Store] == nil {
				lastVerify[r.Spec.Store] = r
			}
			if _, ok := lastPass[r.Spec.Store]; !ok && r.Status == jobs.Done {
				lastPass[r.Spec.Store] = *r.Finished
			}
			continue
		}
		t := target{r.Spec.Kind, r.Spec.Client, r.Spec.Source, r.Spec.Store}
		s, known := stores[r.Spec.Store]
		if seen[t] || !known || s.Practice || r.Spec.Kind == jobs.Testdata || r.Spec.Kind == jobs.Damage || (r.Spec.Client == "" && practice.Folder(r.Spec.Source)) {
			continue
		}
		seen[t] = true
		if r.Status != jobs.Done && now.Sub(*r.Finished) < maxBackupAge {
			from := onClient(r.Spec.Source, r.Spec.Client)
			names := map[string]string{jobs.Ingest: "The last backup of " + from, jobs.Restore: "The last restore of " + from,
				jobs.GC: "The last cleanup of " + r.Spec.Store, jobs.Forget: "Forgetting a snapshot of " + from}
			c := check{Level: "warn", Title: names[r.Spec.Kind] + " failed", Detail: r.Error, Fix: "details", Run: r.ID, Store: r.Spec.Store, Client: r.Spec.Client, Source: r.Spec.Source}
			if r.Status == jobs.Interrupted {
				c.Title = names[r.Spec.Kind] + " was interrupted"
			}
			add(c)
		}
	}
	for _, p := range st.Plans {
		s := stores[p.Store]
		if s.Error != "" || p.Practice || s.Path == "" {
			continue
		}
		from := onClient(p.Source, p.Client)
		c := check{Level: "ok", Client: p.Client, Source: p.Source, Store: p.Store}
		switch n := len(p.Snapshots); {
		case p.Muted:
			c.Title, c.Detail = from+" has no reminder", "You turned it off, so the age of its backup isn't checked."
		case n == 0:
			c.Level, c.Title, c.Fix = "bad", from+" has never been backed up", jobs.Ingest
		default:
			age := now.Sub(p.Snapshots[n-1].Time)
			c.Title = from + " is backed up"
			if age > maxBackupAge {
				c.Level, c.Fix = "bad", jobs.Ingest
				c.Title = fmt.Sprintf("No backup of %s for %s", from, days(age))
				if p.Client != "" {
					if i := slices.IndexFunc(st.Clients, func(c clients.Info) bool { return c.Name == p.Client }); i < 0 {
						c.Detail, c.Fix = "This client was removed from the server.", ""
					} else if !st.Clients[i].Online {
						c.Detail, c.Fix = p.Client+" isn't connected. Start doppel agent on it.", ""
					}
				} else if _, err := os.Stat(p.Source); err != nil {
					c.Detail, c.Fix = "The folder can't be read. Is it on a disk that isn't connected?", ""
				}
			}
		}
		add(c)
	}
	for _, s := range st.Stores {
		if s.Practice {
			continue
		}
		if s.Error != "" {
			add(check{Level: "bad", Title: s.Path + " can't be read", Detail: "If its disk isn't connected, connect it. If you deleted the store, remove it from the list.", Store: s.Path})
			continue
		}
		if s.Snapshots > 0 {
			c := check{Level: "ok", Title: s.Path + " passed verify", Store: s.Path}
			v, pass := lastVerify[s.Path], lastPass[s.Path]
			switch {
			case v != nil && v.Status == jobs.Failed && v.Result != nil:
				c.Level, c.Title, c.Fix, c.Run = "bad", "The last verify of "+s.Path+" found problems", jobs.Verify, v.ID
				c.Detail = fmt.Sprintf("%d damaged and %d missing chunks. Back up again to repair what is still on your disk, then verify.", result(*v, "bad"), result(*v, "missing"))
			case v != nil && v.Status == jobs.Failed:
				c.Level, c.Title, c.Detail, c.Fix, c.Run = "warn", "The last verify of "+s.Path+" didn't finish", v.Error, "details", v.ID
			case pass.IsZero():
				c.Level, c.Title, c.Fix = "warn", s.Path+" has not been verified", jobs.Verify
				c.Detail = "Verify reads every chunk, so you know that a restore will work."
			case now.Sub(pass) > maxVerifyAge:
				c.Level, c.Title, c.Fix = "warn", fmt.Sprintf("%s was last verified %s ago", s.Path, days(now.Sub(pass))), jobs.Verify
			}
			add(c)
		}
		if s.DiskFree >= 0 {
			c := check{Level: "ok", Title: units.Bytes(s.DiskFree) + " free for " + s.Path, Store: s.Path}
			if s.DiskFree < minDiskFree {
				c.Level, c.Title = "warn", "Only "+c.Title
				c.Detail = "Forget old snapshots and reclaim space, or make room on the disk."
			}
			add(c)
		}
	}
	if fsyncP99 > maxFsyncP99 {
		add(check{Level: "warn", Title: "The disk is slow to save", Detail: "1 in 100 writes took over half a second to reach the disk since the server started."})
	}
	order := map[string]int{"bad": 0, "warn": 1, "ok": 2}
	slices.SortStableFunc(out, func(a, b check) int { return cmp.Compare(order[a.Level], order[b.Level]) })
	return out
}

// trendPoint is a store's size at one moment.
type trendPoint struct {
	Time     time.Time `json:"t"`
	Store    string    `json:"store"`
	Disk     int64     `json:"disk"`      // bytes of segments
	Logical  int64     `json:"logical"`   // size of all snapshots without dedupe
	DiskFree int64     `json:"disk_free"` // -1 = unknown
}

const (
	trendEvery = time.Hour
	trendKeep  = 365 * 24 * time.Hour
	trendMax   = 400 // points per store sent to the page
)

// trend remembers store sizes, so that the UI can show how they change without
// Prometheus. It keeps one point per store and hour: the last one.
type trend struct {
	path string
	mu   sync.Mutex
	pts  []trendPoint // oldest first
}

func hourOf(p trendPoint) string { return p.Store + "\n" + p.Time.UTC().Format("2006010215") }

// newTrend loads the file at path and drops what is old or was replaced by a
// later point of the same hour.
func newTrend(path string, now time.Time) *trend {
	t := &trend{path: path}
	b, err := os.ReadFile(path)
	if err != nil {
		return t // nothing yet; a chart is not worth failing for
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	n := 0
	for sc.Scan() {
		var p trendPoint
		n++
		if json.Unmarshal(sc.Bytes(), &p) == nil && now.Sub(p.Time) < trendKeep {
			t.put(p)
		}
	}
	if len(t.pts) < n {
		var out bytes.Buffer
		for _, p := range t.pts {
			b, _ := json.Marshal(p)
			out.Write(append(b, '\n'))
		}
		if tmp := path + ".tmp"; os.WriteFile(tmp, out.Bytes(), 0o600) == nil {
			os.Rename(tmp, path)
		}
	}
	return t
}

// put adds p, replacing the point of the same store and hour. It reports false
// if that point says the same already.
func (t *trend) put(p trendPoint) bool {
	for i := len(t.pts) - 1; i >= 0 && p.Time.Sub(t.pts[i].Time) < 2*trendEvery; i-- {
		if old := t.pts[i]; hourOf(old) == hourOf(p) {
			t.pts = append(slices.Delete(t.pts, i, i+1), p)
			return old.Disk != p.Disk || old.Logical != p.Logical
		}
	}
	t.pts = append(t.pts, p)
	return true
}

func (t *trend) sample(st state, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out bytes.Buffer
	for _, s := range st.Stores {
		if s.Error != "" {
			continue // unknown is not 0
		}
		p := trendPoint{now, s.Path, s.LogBytes, s.SnapshotBytes, s.DiskFree}
		if t.put(p) {
			b, _ := json.Marshal(p)
			out.Write(append(b, '\n'))
		}
	}
	if out.Len() == 0 {
		return
	}
	if f, err := os.OpenFile(t.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600); err == nil {
		f.Write(out.Bytes())
		f.Close()
	}
}

// of returns a store's points, thinned out evenly if there are many. The
// newest one is always there.
func (t *trend) of(store string) []trendPoint {
	t.mu.Lock()
	defer t.mu.Unlock()
	all := []trendPoint{}
	for _, p := range t.pts {
		if p.Store == store {
			all = append(all, p)
		}
	}
	step := (len(all) + trendMax - 1) / trendMax
	if step < 2 {
		return all
	}
	out := []trendPoint{}
	for i := (len(all) - 1) % step; i < len(all); i += step {
		out = append(out, all[i])
	}
	return out
}

// watch takes a sample now, every hour, and after each job.
func (t *trend) watch(ctx context.Context, m *jobs.Manager, jobDone <-chan struct{}) {
	tick := time.NewTicker(trendEvery)
	defer tick.Stop()
	for {
		t.sample(readState(m), time.Now())
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-jobDone:
		}
	}
}

func trendPath(stateDir string) string { return filepath.Join(stateDir, "trend.jsonl") }
