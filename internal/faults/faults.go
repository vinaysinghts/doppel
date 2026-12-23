// Package faults makes chosen operations fail on purpose, to see how the rest
// of doppel copes (ADR 0025).
//
// Code that touches a disk asks Hit at a named point. Normally nothing is
// armed and that costs one atomic load. A rule names a point, what should
// happen there, and the folders it is limited to, so that breaking a practice
// store can't break another one in the same process.
package faults

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Points where a fault can be placed.
const (
	LogWrite     = "log.write"
	LogSync      = "log.sync"
	LogRead      = "log.read"
	SourceRead   = "source.read"
	SnapshotSave = "snapshot.save"
	Checkpoint   = "index.checkpoint"
)

// Actions: what happens at a point.
const (
	Error = "error" // the operation fails: a full disk for log.write, else an I/O error
	Delay = "delay" // the operation takes longer
	Torn  = "torn"  // log.write: half of the record is written, then it fails
	Flip  = "flip"  // log.read: one bit is wrong, and nobody says so
	Kill  = "kill"  // the process ends at once, like kill -9
)

// Info describes a point for people.
type Info struct {
	Name    string   `json:"name"`
	About   string   `json:"about"`
	Actions []string `json:"actions"`
}

// Points lists every point and what can happen there.
var Points = []Info{
	{LogWrite, "Appending a chunk to the store", []string{Error, Torn, Delay, Kill}},
	{LogSync, "Making written chunks durable (fsync)", []string{Error, Delay, Kill}},
	{LogRead, "Reading a chunk from the store", []string{Error, Flip, Delay, Kill}},
	{SourceRead, "Reading a file that is being backed up", []string{Error, Delay, Kill}},
	{SnapshotSave, "Saving the snapshot, the last step of a backup", []string{Error, Delay, Kill}},
	{Checkpoint, "Saving the index", []string{Error, Delay, Kill}},
}

// What the caller has to do itself.
var (
	ErrTorn = errors.New("injected fault: write cut short")
	ErrFlip = errors.New("injected fault: flip a bit")
)

// MaxDelay limits one delay.
const MaxDelay = 10 * time.Second

const maxRules = 50

// Rule is one armed fault.
type Rule struct {
	ID      string   `json:"id"`
	Point   string   `json:"point"`
	Action  string   `json:"action"`
	DelayMS int      `json:"delay_ms,omitempty"`
	After   int      `json:"after"` // let this many operations pass first
	Times   int      `json:"times"` // then fire this often; 0 means until removed
	Hits    int      `json:"hits"`  // operations seen
	Fired   int      `json:"fired"`
	Scope   []string `json:"-"` // folders it applies to
}

var (
	armed atomic.Int32 // number of rules
	mu    sync.Mutex
	rules []*Rule

	exit = func() { // replaced in tests
		fmt.Fprintln(os.Stderr, "doppel: killed by an injected fault")
		os.Exit(137) // no deferred calls, no checkpoint
	}
)

// Arm checks and adds a rule.
func Arm(r Rule) (Rule, error) {
	i := slices.IndexFunc(Points, func(p Info) bool { return p.Name == r.Point })
	switch {
	case i < 0:
		return r, fmt.Errorf("no point %q", r.Point)
	case !slices.Contains(Points[i].Actions, r.Action):
		return r, fmt.Errorf("%q can't happen at %s", r.Action, r.Point)
	case r.After < 0 || r.Times < 0:
		return r, errors.New("after and times can't be negative")
	case (r.Action == Delay) != (r.DelayMS > 0) || time.Duration(r.DelayMS)*time.Millisecond > MaxDelay:
		return r, fmt.Errorf("delay_ms goes with the action delay, and is 1 to %d", MaxDelay.Milliseconds())
	case len(r.Scope) == 0:
		return r, errors.New("a fault needs a folder to apply to")
	}
	id := make([]byte, 4)
	rand.Read(id)
	r.ID, r.Hits, r.Fired = hex.EncodeToString(id), 0, 0
	r.Scope = slices.Clone(r.Scope)
	mu.Lock()
	defer mu.Unlock()
	if len(rules) >= maxRules {
		return r, fmt.Errorf("%d faults are armed already", maxRules)
	}
	added := r
	rules = append(rules, &added)
	armed.Store(int32(len(rules)))
	return r, nil
}

// List returns the rules for a folder, used up ones included.
func List(dir string) []Rule {
	mu.Lock()
	defer mu.Unlock()
	out := []Rule{}
	for _, r := range rules {
		if r.covers(dir) {
			out = append(out, *r)
		}
	}
	return out
}

// On reports whether any fault is set for a folder.
func On(dir string) bool { return armed.Load() > 0 && len(List(dir)) > 0 }

// Disarm removes the rules for a folder: one, or all with id "". It returns how
// many there were.
func Disarm(dir, id string) int {
	mu.Lock()
	defer mu.Unlock()
	n := len(rules)
	rules = slices.DeleteFunc(rules, func(r *Rule) bool { return r.covers(dir) && (id == "" || r.ID == id) })
	armed.Store(int32(len(rules)))
	return n - len(rules)
}

func (r *Rule) covers(path string) bool {
	for _, d := range r.Scope {
		if rel, err := filepath.Rel(d, path); err == nil && (rel == "." || filepath.IsLocal(rel)) {
			return true
		}
	}
	return false
}

// Hit is called just before an operation on path. It returns the error the
// operation should fail with, or nil.
func Hit(point, path string) error {
	if armed.Load() == 0 {
		return nil
	}
	mu.Lock()
	var wait time.Duration
	action := ""
	for _, r := range rules {
		if r.Point != point || !r.covers(path) {
			continue
		}
		r.Hits++
		if r.Hits <= r.After || (r.Times > 0 && r.Fired >= r.Times) {
			continue
		}
		r.Fired++
		if r.Action == Delay {
			wait += time.Duration(r.DelayMS) * time.Millisecond
		} else if action == "" {
			action = r.Action
		}
	}
	mu.Unlock()
	time.Sleep(wait)
	switch action {
	case Error:
		if point == LogWrite {
			return fmt.Errorf("injected fault: %w", syscall.ENOSPC)
		}
		return fmt.Errorf("injected fault: %w", syscall.EIO)
	case Torn:
		return ErrTorn
	case Flip:
		return ErrFlip
	case Kill:
		exit()
	}
	return nil
}

// Reader asks Hit before every read.
func Reader(r io.Reader, point, path string) io.Reader {
	if armed.Load() == 0 {
		return r
	}
	return reader{r, point, path}
}

type reader struct {
	io.Reader
	point, path string
}

func (r reader) Read(p []byte) (int, error) {
	if err := Hit(r.point, r.path); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}
