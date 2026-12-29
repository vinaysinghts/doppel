// Package jobs runs doppel commands in the background for the web UI
// (ADR 0016): a queue per store, live progress, cancel, and a history that
// survives restarts.
//
// A job is an ordinary command line. The manager runs it in-process, keeps its
// output, and reads progress from the command's own JSON logs, so the UI can
// never show something the terminal wouldn't.
package jobs

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Kinds of job, named as the commands they run.
const (
	Ingest  = "ingest"
	Restore = "restore"
	GC      = "gc"
	Verify  = "verify"
	Forget  = "forget"

	// For practice only.
	Testdata = "testdata" // make a folder of test files, or change it
	Damage   = "damage"   // change one byte of a practice store
)

// Statuses.
const (
	Queued      = "queued"
	Running     = "running"
	Done        = "done"
	Failed      = "failed"
	Canceled    = "canceled"
	Interrupted = "interrupted" // the server stopped while it was queued or running
)

const (
	maxLines   = 2000 // per run; the oldest are dropped
	maxSamples = 600
	maxHistory = 200
)

// Spec says what to run.
type Spec struct {
	Kind       string  `json:"kind"`
	Client     string  `json:"client,omitempty"`   // machine that Source is on; empty: this one
	Store      string  `json:"store"`              // empty for testdata
	Source     string  `json:"source,omitempty"`   // ingest, testdata: folder; restore, forget: the snapshot's root, for display
	Snapshot   string  `json:"snapshot,omitempty"` // restore, forget
	To         string  `json:"to,omitempty"`       // restore
	Only       string  `json:"only,omitempty"`     // restore: path prefix
	Overwrite  bool    `json:"overwrite,omitempty"`
	Full       bool    `json:"full,omitempty"` // ingest: read unchanged files too
	DryRun     bool    `json:"dry_run,omitempty"`
	MinGarbage float64 `json:"min_garbage,omitempty"` // gc; 0 means the default
	Size       string  `json:"size,omitempty"`        // testdata: how much to make
	Add        string  `json:"add,omitempty"`         // testdata: add this much to a folder made earlier
	Change     int     `json:"change,omitempty"`      // testdata: change this percent of the files instead
}

// Args is the command line for the spec, without logging flags.
func (s Spec) Args() []string {
	if s.Kind == Testdata {
		if s.Change > 0 {
			return []string{s.Kind, "-to", s.Source, "-change", strconv.Itoa(s.Change)}
		}
		if s.Add != "" {
			return []string{s.Kind, "-to", s.Source, "-add", s.Add}
		}
		return []string{s.Kind, "-to", s.Source, "-size", s.Size}
	}
	a := []string{s.Kind, "-store", s.Store}
	if s.Kind == Ingest && s.Client != "" {
		a = []string{"remote-backup", "-client", s.Client, "-store", s.Store}
	}
	switch s.Kind {
	case Ingest:
		if s.Full {
			a = append(a, "-full")
		}
		a = append(a, "--", s.Source) // "--": a folder name can't be read as a flag
	case Restore:
		a = append(a, "-snapshot", s.Snapshot)
		if s.Only != "" {
			a = append(a, "-only", s.Only)
		}
		if s.Overwrite {
			a = append(a, "-overwrite")
		}
		a = append(a, "-to", s.To)
	case Forget:
		a = append(a, "-snapshot", s.Snapshot)
	case GC:
		if s.MinGarbage > 0 {
			a = append(a, "-min-garbage", strconv.FormatFloat(s.MinGarbage, 'g', -1, 64))
		}
		if s.DryRun {
			a = append(a, "-dry-run")
		}
	}
	return a
}

// Line is one line of output: Log lines are JSON from the logger.
type Line struct {
	Log  bool   `json:"log,omitempty"`
	Text string `json:"text"`
}

// Progress is the newest progress log, as numbers.
type Progress struct {
	FilesDone  int64 `json:"files_done"`
	FilesTotal int64 `json:"files_total"`
	BytesDone  int64 `json:"bytes_done"`
	BytesTotal int64 `json:"bytes_total"`
	BytesNew   int64 `json:"bytes_new"`
}

// Sample is one point of the throughput chart.
type Sample struct {
	Sec   float64 `json:"sec"`
	Bytes int64   `json:"bytes"`
	New   int64   `json:"new"`
}

// Run is one job, past or present.
type Run struct {
	ID       string                     `json:"id"`
	Spec     Spec                       `json:"spec"`
	Command  []string                   `json:"command"`
	Status   string                     `json:"status"`
	Phase    string                     `json:"phase,omitempty"` // message of the last log line that marks a step
	Queued   time.Time                  `json:"queued"`
	Started  *time.Time                 `json:"started,omitempty"`
	Finished *time.Time                 `json:"finished,omitempty"`
	Progress *Progress                  `json:"progress,omitempty"`
	Result   map[string]json.RawMessage `json:"result,omitempty"` // fields of the command's final log line
	Error    string                     `json:"error,omitempty"`
	Samples  []Sample                   `json:"samples,omitempty"`
	Lines    []Line                     `json:"lines,omitempty"`

	cancel   context.CancelFunc
	canceled bool
}

// summary is the run without its bulky parts.
func (r *Run) summary() Run {
	c := *r
	c.Lines, c.Samples, c.cancel = nil, nil, nil
	return c
}

// Plan is a source that is backed up to a store.
type Plan struct {
	Client string `json:"client,omitempty"` // machine that Source is on; empty: this one
	Source string `json:"source"`
	Store  string `json:"store"`
}

type config struct {
	Stores []string `json:"stores"`
	Plans  []Plan   `json:"plans"`
	Muted  []Plan   `json:"muted,omitempty"` // no reminder when their backup is old
}

// Event is pushed to subscribers. Type is "run" (a Run summary), "line" or
// "sample" (for one run), or "state" (stores or plans changed: re-fetch).
type Event struct {
	Type string
	Data []byte
}

// Runner executes one command line, like a process: output and exit code.
type Runner func(ctx context.Context, args []string, stdout, stderr io.Writer) int

// Observer is told about jobs as they happen, e.g. to count them. Calls are
// made one at a time with the manager's lock held: be quick, and don't call
// the manager back.
type Observer interface {
	JobProgress(Run) // Run.Progress is set
	JobFinished(Run)
}

// Manager owns the queue and the history. Safe for concurrent use.
type Manager struct {
	dir  string
	exec Runner

	mu      sync.Mutex
	cfg     config
	runs    []*Run // oldest first
	subs    map[chan Event]struct{}
	obs     Observer // may be nil
	closing bool
	wg      sync.WaitGroup
}

// Errors a caller can turn into an HTTP status.
var (
	ErrNotFound  = errors.New("no such job")
	ErrDuplicate = errors.New("the same job is already queued or running")
	ErrClosing   = errors.New("the server is shutting down")
	ErrCantStop  = errors.New("this job can't be stopped halfway; it will finish on its own")
	ErrFinished  = errors.New("the job has already finished")
)

// New loads the history in dir (created if missing).
func New(dir string, exec Runner) (*Manager, error) {
	m := &Manager{dir: dir, exec: exec, subs: map[chan Event]struct{}{}}
	if err := os.MkdirAll(filepath.Join(dir, "runs"), 0o700); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err == nil {
		err = json.Unmarshal(b, &m.cfg)
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		return nil, fmt.Errorf("jobs: config: %w", err)
	}
	paths, _ := filepath.Glob(filepath.Join(dir, "runs", "*.json"))
	for _, p := range paths {
		var r Run
		if b, err := os.ReadFile(p); err != nil || json.Unmarshal(b, &r) != nil || r.ID == "" {
			continue // one damaged history file must not stop the server
		}
		if r.Status == Queued || r.Status == Running {
			r.Status, r.Error = Interrupted, "the server stopped before this job finished"
			m.save(&r)
		}
		m.runs = append(m.runs, &r)
	}
	sort.Slice(m.runs, func(i, j int) bool { return m.runs[i].Queued.Before(m.runs[j].Queued) })
	m.prune()
	return m, nil
}

func writeAtomic(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path) // history, not backup data: no fsync
}

func (m *Manager) save(r *Run) { writeAtomic(filepath.Join(m.dir, "runs", r.ID+".json"), r) }
func (m *Manager) saveConfig() { writeAtomic(filepath.Join(m.dir, "config.json"), m.cfg) }

// prune drops the oldest finished runs. Called with mu held (or in New).
func (m *Manager) prune() {
	for len(m.runs) > maxHistory && m.runs[0].Finished != nil {
		os.Remove(filepath.Join(m.dir, "runs", m.runs[0].ID+".json"))
		m.runs = m.runs[1:]
	}
}

// AddStore remembers a store. It reports whether it was new.
func (m *Manager) AddStore(path string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.addStore(path)
}

func (m *Manager) addStore(path string) bool {
	for _, s := range m.cfg.Stores {
		if s == path {
			return false
		}
	}
	m.cfg.Stores = append(m.cfg.Stores, path)
	m.saveConfig()
	m.publish("state", struct{}{})
	return true
}

// RemoveStore forgets a store and its plans. Nothing on disk is touched.
func (m *Manager) RemoveStore(path string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var c config
	for _, s := range m.cfg.Stores {
		if s != path {
			c.Stores = append(c.Stores, s)
		}
	}
	for _, p := range m.cfg.Plans {
		if p.Store != path {
			c.Plans = append(c.Plans, p)
		}
	}
	for _, p := range m.cfg.Muted {
		if p.Store != path {
			c.Muted = append(c.Muted, p)
		}
	}
	m.cfg = c
	m.saveConfig()
	m.publish("state", struct{}{})
}

// Config returns the known stores and plans.
func (m *Manager) Config() (stores []string, plans []Plan) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string{}, m.cfg.Stores...), append([]Plan{}, m.cfg.Plans...)
}

// Mute turns the reminder for an old backup off or on again.
func (m *Manager) Mute(p Plan, off bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfg.Muted = slices.DeleteFunc(m.cfg.Muted, func(q Plan) bool { return q == p })
	if off {
		m.cfg.Muted = append(m.cfg.Muted, p)
	}
	m.saveConfig()
	m.publish("state", struct{}{})
}

// Muted returns the plans without a reminder.
func (m *Manager) Muted() []Plan {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.cfg.Muted)
}

// Runs returns every run without output, newest first.
func (m *Manager) Runs() []Run {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Run, 0, len(m.runs))
	for i := len(m.runs) - 1; i >= 0; i-- {
		out = append(out, m.runs[i].summary())
	}
	return out
}

func (m *Manager) find(id string) *Run {
	for _, r := range m.runs {
		if r.ID == id {
			return r
		}
	}
	return nil
}

// Get returns one run with its output.
func (m *Manager) Get(id string) (Run, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.find(id)
	if r == nil {
		return Run{}, ErrNotFound
	}
	c := *r
	c.Lines = append([]Line(nil), r.Lines...)
	c.Samples = append([]Sample(nil), r.Samples...)
	return c, nil
}

// Observe sets the observer. Call it before submitting jobs.
func (m *Manager) Observe(o Observer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.obs = o
}

// finished saves and announces a job that has just ended. Called with mu held.
func (m *Manager) finished(r *Run) {
	m.save(r)
	m.publish("run", r.summary())
	if m.obs != nil {
		m.obs.JobFinished(r.summary())
	}
}

// Submit queues a job. The caller has validated the paths.
func (m *Manager) Submit(s Spec) (Run, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closing {
		return Run{}, ErrClosing
	}
	for _, r := range m.runs {
		if (r.Status == Queued || r.Status == Running) && r.Spec == s {
			return Run{}, ErrDuplicate // e.g. a double click
		}
	}
	id := make([]byte, 3)
	rand.Read(id)
	now := time.Now()
	r := &Run{ID: now.UTC().Format("20060102-150405.000") + "-" + hex.EncodeToString(id), Spec: s,
		Command: append([]string{"doppel"}, s.Args()...), Status: Queued, Queued: now}
	m.runs = append(m.runs, r)
	if s.Store != "" {
		m.addStore(s.Store)
	}
	if s.Kind == Ingest {
		p, known := Plan{s.Client, s.Source, s.Store}, false
		for _, q := range m.cfg.Plans {
			known = known || q == p
		}
		if !known {
			m.cfg.Plans = append(m.cfg.Plans, p)
			m.saveConfig()
		}
	}
	m.save(r)
	m.publish("run", r.summary())
	m.dispatch()
	return r.summary(), nil
}

// maxPerStore is how many jobs run at once on one store. The CPUs are shared
// anyway (package shared), but each backup also holds its file list in memory.
const maxPerStore = 4

// weight is a job's share of maxPerStore. A GC may wait a long time for a
// backup, and must not keep others out while it does.
func (s Spec) weight() int {
	if s.Kind == GC {
		return 0
	}
	return 1
}

// conflict reports whether two jobs must not overlap.
func conflict(a, b Spec) bool {
	alone := func(s Spec) bool { return s.Kind == Verify || s.Kind == Damage }
	if a.Store == b.Store && (alone(a) || alone(b) || (a.Kind == GC && b.Kind == GC)) {
		return true // verify and damage run alone, and one GC at a time
	}
	// Restore and testdata change files: don't let a backup read them, or
	// another job write them, at the same time.
	touch := func(s Spec) string {
		switch s.Kind {
		case Ingest, Testdata:
			if s.Client != "" {
				return "" // a path on another machine
			}
			return s.Source
		case Restore:
			return s.To
		}
		return ""
	}
	writes := func(s Spec) bool { return s.Kind == Restore || s.Kind == Testdata }
	pa, pb := touch(a), touch(b)
	return pa != "" && pb != "" && (writes(a) || writes(b)) && (within(pa, pb) || within(pb, pa))
}

func within(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

// dispatch starts every queued job that can run beside the running ones. It
// also has to wait for conflicting jobs queued before it: otherwise new
// backups could keep passing a waiting verify forever. Called with
// mu held.
func (m *Manager) dispatch() {
	if m.closing {
		return
	}
	var ahead []*Run // running, or queued earlier
	perStore := map[string]int{}
	for _, r := range m.runs {
		if r.Status == Running {
			ahead = append(ahead, r)
			perStore[r.Spec.Store] += r.Spec.weight()
		}
	}
	for _, r := range m.runs {
		if r.Status != Queued {
			continue
		}
		wait := r.Spec.weight() > 0 && perStore[r.Spec.Store] >= maxPerStore
		for _, a := range ahead {
			wait = wait || conflict(a.Spec, r.Spec)
		}
		ahead = append(ahead, r)
		perStore[r.Spec.Store] += r.Spec.weight()
		if wait {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		now := time.Now()
		r.Status, r.Started, r.cancel = Running, &now, cancel
		m.save(r)
		m.publish("run", r.summary())
		m.wg.Add(1)
		go m.run(ctx, r)
	}
}

func (m *Manager) run(ctx context.Context, r *Run) {
	defer m.wg.Done()
	args := r.Spec.Args()
	if r.Spec.Kind != Forget { // forget has no log flags
		flags := []string{"-log-format", "json"}
		if r.Spec.Kind == Ingest || r.Spec.Kind == Restore {
			flags = append(flags, "-progress", "400ms")
		}
		args = append(append([]string{args[0]}, flags...), args[1:]...)
	}
	stdout := &lineWriter{emit: func(s string) { m.line(r, Line{Text: s}) }}
	stderr := &lineWriter{emit: func(s string) { m.line(r, Line{Log: strings.HasPrefix(s, "{"), Text: s}) }}
	code := func() (code int) {
		defer func() { // a bug in one job must not take the server down
			if p := recover(); p != nil {
				m.line(r, Line{Text: fmt.Sprintf("doppel: panic: %v", p)})
				code = 1
			}
		}()
		return m.exec(ctx, args, stdout, stderr)
	}()
	stdout.flush()
	stderr.flush()

	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	r.Finished = &now
	stopped := ctx.Err() != nil // ask before releasing the context, which also sets Err
	r.cancel()
	switch {
	case code == 0:
		r.Status = Done
	case stopped && m.closing && !r.canceled:
		r.Status, r.Error = Interrupted, "the server stopped before this job finished"
	case stopped:
		r.Status = Canceled
	default:
		r.Status = Failed
		r.Error = lastError(r.Lines)
	}
	m.finished(r)
	m.prune()
	m.publish("state", struct{}{}) // snapshots and sizes may have changed
	m.dispatch()
}

// lastError picks the line that explains a failure.
func lastError(lines []Line) string {
	for i := len(lines) - 1; i >= 0; i-- {
		if t := lines[i].Text; !lines[i].Log && (strings.HasPrefix(t, "doppel: ") || strings.HasPrefix(t, "error: ") || strings.HasPrefix(t, "BAD ")) {
			return strings.TrimPrefix(strings.TrimPrefix(t, "doppel: "), "error: ")
		}
	}
	for i := len(lines) - 1; i >= 0; i-- { // file errors are only logged
		var l struct{ Level, Msg, Path, Err string }
		if lines[i].Log && json.Unmarshal([]byte(lines[i].Text), &l) == nil && l.Level == "ERROR" {
			return strings.TrimSpace(l.Msg + ": " + strings.TrimSpace(l.Path+" "+l.Err))
		}
	}
	return "the command failed; see its output"
}

// line records one line of output and updates progress from log lines.
func (m *Manager) line(r *Run, l Line) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l.Log {
		var f map[string]json.RawMessage
		if json.Unmarshal([]byte(l.Text), &f) == nil {
			var msg string
			json.Unmarshal(f["msg"], &msg)
			switch msg {
			case "progress":
				var p Progress
				if json.Unmarshal(f["raw"], &p) == nil {
					r.Progress = &p
					if m.obs != nil {
						m.obs.JobProgress(r.summary())
					}
					if len(r.Samples) == maxSamples { // keep the whole run, at half the detail
						for i := 0; i < maxSamples/2; i++ {
							r.Samples[i] = r.Samples[2*i+1]
						}
						r.Samples = r.Samples[:maxSamples/2]
					}
					s := Sample{Sec: time.Since(*r.Started).Seconds(), Bytes: p.BytesDone, New: p.BytesNew}
					r.Samples = append(r.Samples, s)
					m.publish("run", r.summary())
					m.publish("sample", struct {
						ID     string `json:"id"`
						Sample Sample `json:"sample"`
					}{r.ID, s})
				}
				return // shown as a bar, not as hundreds of lines
			case "ingest finished", "restore finished", "gc finished", "gc dry run",
				"gc: nothing worth compacting", "verify finished", "testdata finished", "damage finished":
				for _, k := range []string{"time", "level", "msg", "run_id", "cmd"} {
					delete(f, k)
				}
				r.Result = f
			case "ingest started", "index ready", "previous snapshot loaded", "walk done", "files read",
				"snapshot saved", "restore started", "checkpoint written", "gc waiting", "gc compacting":
				r.Phase = msg
				m.publish("run", r.summary())
			}
		}
	}
	r.Lines = append(r.Lines, l)
	if len(r.Lines) > maxLines {
		r.Lines = r.Lines[len(r.Lines)-maxLines:]
	}
	m.publish("line", struct {
		ID   string `json:"id"`
		Line Line   `json:"line"`
	}{r.ID, l})
}

// Changed tells the browsers to fetch the state again.
func (m *Manager) Changed() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.publish("state", struct{}{})
}

// Cancel stops a queued or running job.
func (m *Manager) Cancel(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.find(id)
	switch {
	case r == nil:
		return ErrNotFound
	case r.Status == Queued:
		now := time.Now()
		r.Status, r.Finished = Canceled, &now
		m.finished(r)
		return nil
	case r.Status != Running:
		return ErrFinished
	case r.Spec.Kind == Forget || r.Spec.Kind == Testdata || r.Spec.Kind == Damage:
		return ErrCantStop
	}
	r.canceled = true
	r.cancel()
	return nil
}

// Close stops running jobs and waits for them.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closing = true
	for _, r := range m.runs {
		if r.Status == Running {
			r.cancel()
		}
	}
	for ch := range m.subs { // streams never end by themselves, and would hold up a shutdown
		delete(m.subs, ch)
		close(ch)
	}
	m.mu.Unlock()
	m.wg.Wait()
}

// Subscribe returns a stream of events. A subscriber that falls behind is
// dropped (its channel is closed) so that it can't slow the jobs down; the
// browser reconnects and re-fetches.
func (m *Manager) Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, 256)
	m.mu.Lock()
	if m.closing {
		close(ch)
	} else {
		m.subs[ch] = struct{}{}
	}
	m.mu.Unlock()
	return ch, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if _, ok := m.subs[ch]; ok {
			delete(m.subs, ch)
			close(ch)
		}
	}
}

// publish is called with mu held.
func (m *Manager) publish(typ string, v any) {
	if len(m.subs) == 0 {
		return
	}
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	for ch := range m.subs {
		select {
		case ch <- Event{typ, b}:
		default:
			delete(m.subs, ch)
			close(ch)
		}
	}
}

// lineWriter splits output into lines. slog writes from several goroutines
// but holds its own lock, and stdout is written by one goroutine.
type lineWriter struct {
	emit func(string)
	buf  []byte
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			return len(p), nil
		}
		w.emit(string(w.buf[:i]))
		w.buf = w.buf[i+1:]
	}
}

func (w *lineWriter) flush() {
	if len(w.buf) > 0 {
		w.emit(string(w.buf))
		w.buf = nil
	}
}
