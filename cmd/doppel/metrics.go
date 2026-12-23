package main

import (
	"encoding/json"
	"net/http"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/vinaysinghts/doppel/internal/jobs"
	"github.com/vinaysinghts/doppel/internal/metrics"
	"github.com/vinaysinghts/doppel/internal/practice"
	"github.com/vinaysinghts/doppel/internal/snapshot"
)

// fsyncWait is package-level because the code that knows it (a batch commit
// inside a job) runs far below the server. It is recorded in every doppel
// command and only visible in serve.
var (
	storeMetrics metrics.Registry
	fsyncWait    = storeMetrics.Histogram("doppel_fsync_wait_seconds",
		"Time a batch of chunks waited for its fsync, including the group commit queue.",
		[]float64{.0005, .001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 5})
)

// serverMetrics is what doppel serve reports at /metrics (ADR 0017). It is
// the job manager's observer; the manager doesn't know what it is used for.
type serverMetrics struct {
	reg metrics.Registry

	jobs          *metrics.Counter
	jobSeconds    *metrics.Histogram
	ingestRead    *metrics.Counter
	ingestNew     *metrics.Counter
	restored      *metrics.Counter
	gcFreed       *metrics.Counter
	orphans       *metrics.Counter
	fileErrors    *metrics.Counter
	damagedChunks *metrics.Counter
	requests      *metrics.Counter
	reqSeconds    *metrics.Histogram

	trend   *trend        // may be nil
	jobDone chan struct{} // tells trend that sizes may have changed

	mu   sync.Mutex
	seen map[string]jobs.Progress // per running job: how much was already counted
}

var processStart = time.Now()

func newServerMetrics(m *jobs.Manager) *serverMetrics {
	s := &serverMetrics{seen: map[string]jobs.Progress{}, jobDone: make(chan struct{}, 1)}
	r := &s.reg
	s.jobs = r.Counter("doppel_jobs_total", "Finished jobs. practice is true for test data (doppel serve -practice).", "kind", "status", "practice")
	s.jobSeconds = r.Histogram("doppel_job_duration_seconds", "Run time of finished jobs, without the time queued.",
		[]float64{1, 5, 15, 60, 300, 900, 3600, 14400}, "kind")
	s.ingestRead = r.Counter("doppel_ingest_read_bytes_total", "Bytes read from source files by backups.")
	s.ingestNew = r.Counter("doppel_ingest_new_bytes_total", "Bytes backups had to store because no chunk matched.")
	s.restored = r.Counter("doppel_restore_written_bytes_total", "Bytes written by restores.")
	s.gcFreed = r.Counter("doppel_gc_freed_bytes_total", "Bytes given back to the disk by garbage collection.")
	s.orphans = r.Counter("doppel_ingest_orphans_total", "Chunks stored twice by concurrent writers. Should stay 0 (ADR 0015).")
	s.fileErrors = r.Counter("doppel_job_file_errors_total", "Files a backup or restore could not process.", "kind")
	s.damagedChunks = r.Counter("doppel_verify_damaged_chunks_total", "Bad or missing chunks found by verify.", "practice")
	s.requests = r.Counter("doppel_http_requests_total", "HTTP requests by route.", "route", "code")
	s.reqSeconds = r.Histogram("doppel_http_request_duration_seconds", "HTTP request time by route, without event streams.",
		[]float64{.001, .005, .025, .1, .5, 2.5, 10}, "route")

	// Create every series now: an alert on increase() can't see a counter
	// whose first ever value is already 1.
	for _, k := range []string{jobs.Ingest, jobs.Restore, jobs.GC, jobs.Verify, jobs.Forget} {
		for _, st := range []string{jobs.Done, jobs.Failed, jobs.Canceled, jobs.Interrupted} {
			s.jobs.Add(0, k, st, "false")
		}
	}
	s.damagedChunks.Add(0, "false")
	s.fileErrors.Add(0, jobs.Ingest)
	s.fileErrors.Add(0, jobs.Restore)

	r.Collect(func(set *metrics.Set) { collectStores(m, set) })
	r.Collect(collectRuntime)
	m.Observe(s)
	return s
}

// JobProgress turns a job's running totals into counter steps. Counting while
// the job runs, not at its end, is what lets rate() show throughput.
func (s *serverMetrics) JobProgress(r jobs.Run) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.count(r, *r.Progress)
}

func (s *serverMetrics) count(r jobs.Run, now jobs.Progress) {
	last := s.seen[r.ID]
	read, stored := max(0, now.BytesDone-last.BytesDone), max(0, now.BytesNew-last.BytesNew)
	switch r.Spec.Kind {
	case jobs.Ingest:
		s.ingestRead.Add(read)
		s.ingestNew.Add(stored)
	case jobs.Restore:
		s.restored.Add(read)
	}
	s.seen[r.ID] = now
}

// JobFinished counts the outcome, and whatever came after the last progress line.
func (s *serverMetrics) JobFinished(r jobs.Run) {
	select {
	case s.jobDone <- struct{}{}:
	default: // it will look soon anyway
	}
	test := strconv.FormatBool(onTestData(r.Spec))
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.Spec.Kind {
	case jobs.Ingest:
		if r.Result != nil {
			s.count(r, jobs.Progress{BytesDone: result(r, "bytes_read"), BytesNew: result(r, "new_bytes")})
		}
		s.orphans.Add(result(r, "orphans"))
		s.fileErrors.Add(result(r, "errors"), jobs.Ingest)
	case jobs.Restore:
		if r.Result != nil {
			s.count(r, jobs.Progress{BytesDone: result(r, "bytes")})
		}
		s.fileErrors.Add(result(r, "errors"), jobs.Restore)
	case jobs.GC:
		if !r.Spec.DryRun {
			s.gcFreed.Add(max(0, result(r, "freed_bytes")-result(r, "copied_bytes")))
		}
	case jobs.Verify:
		s.damagedChunks.Add(result(r, "bad")+result(r, "missing"), test)
	}
	delete(s.seen, r.ID)
	s.jobs.Add(1, r.Spec.Kind, r.Status, test)
	if r.Started != nil { // not canceled while still queued
		s.jobSeconds.Observe(r.Finished.Sub(*r.Started).Seconds(), r.Spec.Kind)
	}
}

// onTestData reports whether a job worked on practice data only.
func onTestData(s jobs.Spec) bool {
	if s.Kind == jobs.Testdata || s.Kind == jobs.Damage || (s.Source != "" && practice.Folder(s.Source)) {
		return true
	}
	snaps, err := snapshot.List(s.Store)
	_, ok := practice.Store(snaps)
	return err == nil && ok
}

// result reads a number from the job's final log line; 0 if it isn't there.
func result(r jobs.Run, field string) int64 {
	var n int64
	json.Unmarshal(r.Result[field], &n)
	return n
}

// collectStores measures stores when Prometheus asks. The truth is on disk,
// so backups made from the terminal count too, and a restart loses nothing.
func collectStores(m *jobs.Manager, set *metrics.Set) {
	st := readState(m)
	readable, test := map[string]bool{}, map[string]string{}
	for _, x := range st.Stores {
		up := 0.0
		test[x.Path] = strconv.FormatBool(x.Practice)
		if x.Error == "" {
			up, readable[x.Path] = 1, true
		}
		set.Gauge("doppel_store_up", "1 if the store's folder can be read.", up, "store", x.Path, "practice", strconv.FormatBool(x.Practice))
		if up == 0 {
			continue // no numbers is honest; 0 bytes would be a false reading
		}
		g := func(name, help string, v float64) {
			set.Gauge(name, help, v, "store", x.Path, "practice", strconv.FormatBool(x.Practice))
		}
		g("doppel_store_log_bytes", "Size of the store's segment files.", float64(x.LogBytes))
		g("doppel_store_segments", "Segment files in the store.", float64(x.Segments))
		g("doppel_store_chunks", "Unique chunks, as of the last checkpoint.", float64(x.Chunks))
		g("doppel_store_snapshots", "Snapshots in the store.", float64(x.Snapshots))
		g("doppel_store_snapshot_bytes", "Size of all snapshots added up: what they would take without dedupe.", float64(x.SnapshotBytes))
		if x.DiskFree >= 0 {
			g("doppel_store_disk_free_bytes", "Free space on the store's disk.", float64(x.DiskFree))
		}
	}
	for _, p := range st.Plans {
		if !readable[p.Store] {
			continue // unknown, which is not the same as "never backed up"
		}
		var last float64 // 0 = never: its age is then huge, so an age alert fires
		var files, bytes float64
		if n := len(p.Snapshots); n > 0 {
			s := p.Snapshots[n-1]
			last, files, bytes = float64(s.Time.Unix()), float64(s.Files), float64(s.Bytes)
		}
		if !p.Muted { // no age, so no alert about it
			set.Gauge("doppel_backup_last_success_timestamp_seconds", "When the newest snapshot was taken; 0 = never.", last, "source", p.Source, "store", p.Store, "practice", strconv.FormatBool(p.Practice))
		}
		set.Gauge("doppel_backup_last_files", "Files in the newest snapshot.", files, "source", p.Source, "store", p.Store, "practice", strconv.FormatBool(p.Practice))
		set.Gauge("doppel_backup_last_bytes", "Size of the newest snapshot before dedupe.", bytes, "source", p.Source, "store", p.Store, "practice", strconv.FormatBool(p.Practice))
	}

	inState := map[string]float64{jobs.Queued: 0, jobs.Running: 0}
	verified, garbage := map[string]float64{}, map[string]float64{}
	for _, r := range st.Runs { // newest first
		switch {
		case r.Status == jobs.Queued || r.Status == jobs.Running:
			inState[r.Status]++
		case r.Status == jobs.Done && r.Spec.Kind == jobs.Verify:
			if _, ok := verified[r.Spec.Store]; !ok {
				verified[r.Spec.Store] = float64(r.Finished.Unix())
			}
		case r.Status == jobs.Done && r.Spec.Kind == jobs.GC:
			if _, ok := garbage[r.Spec.Store]; !ok {
				left := result(r, "garbage_bytes")
				if !r.Spec.DryRun {
					left -= result(r, "freed_bytes") - result(r, "copied_bytes")
				}
				garbage[r.Spec.Store] = float64(left)
			}
		}
	}
	for state, n := range inState {
		set.Gauge("doppel_jobs", "Jobs queued or running now.", n, "state", state)
	}
	for path := range readable {
		set.Gauge("doppel_verify_last_success_timestamp_seconds", "When verify last passed, from the job history; 0 = never.", verified[path], "store", path, "practice", test[path])
		if g, ok := garbage[path]; ok {
			set.Gauge("doppel_store_garbage_bytes", "Garbage left after the last garbage collection. Not measured in between.", g, "store", path, "practice", test[path])
		}
	}
}

// collectRuntime reports the process, under the names the official Go client
// uses, so existing dashboards for Go programs work.
func collectRuntime(set *metrics.Set) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	set.Gauge("process_start_time_seconds", "When the process started, in unix time.", float64(processStart.UnixMilli())/1000)
	set.Gauge("go_goroutines", "Goroutines that exist now.", float64(runtime.NumGoroutine()))
	set.Gauge("go_memstats_heap_inuse_bytes", "Heap in use.", float64(ms.HeapInuse))
	set.Gauge("go_memstats_sys_bytes", "Memory obtained from the system.", float64(ms.Sys))
	set.Counter("go_memstats_alloc_bytes_total", "Bytes allocated since the start, including freed ones.", float64(ms.TotalAlloc))
}

func (s *serverMetrics) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", metrics.ContentType)
		if s.reg.Write(w) == nil {
			storeMetrics.Write(w)
		}
	})
}

// statusWriter remembers the status code. Unwrap lets the event stream still
// reach the real writer to flush it.
type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
	w.ResponseWriter.WriteHeader(code)
}
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// measure counts requests by route pattern ("GET /api/runs/{id}"), not by
// URL: URLs hold IDs, and each new one would be a new series forever.
func (s *serverMetrics) measure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw, start := &statusWriter{ResponseWriter: w}, time.Now()
		next.ServeHTTP(sw, r)
		route := r.Pattern // filled in by the mux
		if route == "" {
			route = "none" // refused by guard, or no such route
		}
		code := sw.code
		if code == 0 {
			code = http.StatusOK
		}
		s.requests.Add(1, route, strconv.Itoa(code))
		if route != eventsRoute { // a stream lasts as long as its tab is open
			s.reqSeconds.Observe(time.Since(start).Seconds(), route)
		}
	})
}
