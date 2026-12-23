// Package runlog keeps the log of every doppel run on disk, so that a problem
// can be looked at after the terminal is closed (ADR 0023).
//
// One JSON object per line, one file per day. Days instead of a size limit
// with renaming: several doppel processes may write at the same time, and
// none of them has to coordinate with the others to start a new file.
package runlog

import (
	"archive/zip"
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// EnvDir overrides where logs go; "off" keeps none.
	EnvDir = "DOPPEL_LOG_DIR"
	// Keep is how long a day's file is kept.
	Keep = 30 * 24 * time.Hour

	prefix, suffix = "doppel-", ".jsonl"
	day            = "2006-01-02"
)

// Dir returns the log folder, or "" if logs are off.
func Dir() string {
	switch d := os.Getenv(EnvDir); d {
	case "":
	case "off":
		return ""
	default:
		return d
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(base, "doppel", "logs")
}

// Sink appends lines to the current day's file. Safe for concurrent use, also
// by several processes: each line is one write to a file opened for append.
type Sink struct {
	dir string
	now func() time.Time

	mu  sync.Mutex
	day string
	f   *os.File
}

// Open returns a Sink writing to dir and deletes files older than Keep. With
// dir "" it returns nil, which is a valid Sink that drops everything.
func Open(dir string) (*Sink, error) {
	if dir == "" {
		return nil, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil { // it holds file names
		return nil, err
	}
	s := &Sink{dir: dir, now: time.Now}
	files, _ := Files(dir)
	for _, p := range files {
		d, err := time.ParseInLocation(day, strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), prefix), suffix), time.Local)
		if err == nil && s.now().Sub(d) > Keep {
			os.Remove(p)
		}
	}
	return s, nil
}

func (s *Sink) Write(b []byte) (int, error) {
	if s == nil {
		return len(b), nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if today := s.now().Format(day); s.f == nil || today != s.day {
		if s.f != nil {
			s.f.Close()
		}
		f, err := os.OpenFile(filepath.Join(s.dir, prefix+today+suffix), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			s.f = nil
			return 0, err
		}
		s.f, s.day = f, today
	}
	return s.f.Write(b)
}

// Close closes the file.
func (s *Sink) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f != nil {
		s.f.Close()
		s.f = nil
	}
}

// Files lists the log files in dir, oldest first.
func Files(dir string) ([]string, error) {
	files, err := filepath.Glob(filepath.Join(dir, prefix+"*"+suffix))
	sort.Strings(files) // the date sorts as text
	return files, err
}

// Handler sends records to both the terminal's handler and the file.
type Handler struct {
	Term, File slog.Handler
}

// NewHandler returns a Handler that also writes to s, at level Info or lower
// if the terminal shows more.
func NewHandler(term slog.Handler, s *Sink, level slog.Level) slog.Handler {
	return Handler{term, slog.NewJSONHandler(s, &slog.HandlerOptions{Level: min(level, slog.LevelInfo)})}
}

func (h Handler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.Term.Enabled(ctx, l) || h.File.Enabled(ctx, l)
}

func (h Handler) Handle(ctx context.Context, r slog.Record) error {
	var err error
	if h.Term.Enabled(ctx, r.Level) {
		err = h.Term.Handle(ctx, r.Clone())
	}
	if h.File.Enabled(ctx, r.Level) && r.Message != "progress" { // several per second, and worthless afterwards
		h.File.Handle(ctx, r) // a full disk must not fail the backup
	}
	return err
}

func (h Handler) WithAttrs(a []slog.Attr) slog.Handler {
	return Handler{h.Term.WithAttrs(a), h.File.WithAttrs(a)}
}

func (h Handler) WithGroup(n string) slog.Handler {
	return Handler{h.Term.WithGroup(n), h.File.WithGroup(n)}
}

// Line is one log record.
type Line struct {
	Time  time.Time
	Level string
	Msg   string
	Run   string // run_id: the same for all lines of one command
	Cmd   string
	Raw   map[string]json.RawMessage // every field
}

// Str returns a text field, or "".
func (l Line) Str(field string) string {
	var s string
	json.Unmarshal(l.Raw[field], &s)
	return s
}

// Read calls fn for each line in dir not older than since, oldest first.
// Lines that aren't valid, e.g. cut short by a crash, are skipped.
func Read(dir string, since time.Time, fn func(Line)) error {
	files, err := Files(dir)
	if err != nil {
		return err
	}
	from := prefix + since.Format(day) + suffix
	for _, p := range files {
		if filepath.Base(p) < from {
			continue
		}
		f, err := os.Open(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(nil, 4<<20)
		for sc.Scan() {
			l := Line{}
			if json.Unmarshal(sc.Bytes(), &l.Raw) != nil || json.Unmarshal(l.Raw["time"], &l.Time) != nil {
				continue
			}
			l.Level, l.Msg, l.Run, l.Cmd = l.Str("level"), l.Str("msg"), l.Str("run_id"), l.Str("cmd")
			if !l.Time.Before(since) {
				fn(l)
			}
		}
		err = sc.Err()
		f.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// Bundle writes a zip with the log files from since on and the extra files
// (name to content), for whoever looks into a problem.
func Bundle(w io.Writer, dir string, since time.Time, extra map[string][]byte) error {
	z := zip.NewWriter(w)
	files, err := Files(dir)
	if err != nil {
		return err
	}
	from := prefix + since.Format(day) + suffix
	for _, p := range files {
		if filepath.Base(p) >= from {
			if extra[filepath.Base(p)], err = os.ReadFile(p); err != nil {
				return err
			}
		}
	}
	names := make([]string, 0, len(extra))
	for n := range extra {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		f, err := z.Create(n)
		if err != nil {
			return err
		}
		if _, err := f.Write(extra[n]); err != nil {
			return err
		}
	}
	return z.Close()
}
