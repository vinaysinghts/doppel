package scan

import (
	"errors"
	"io/fs"
	"time"
)

// ErrChanged means a file's metadata differs between two observations: it was
// modified, replaced or truncated while the scan was running. Its hash can't
// be trusted, so callers skip it instead of reporting it.
var ErrChanged = errors.New("file changed during scan")

// State is a file's metadata at one moment. Comparing two States is how the
// scan notices a file changing underneath it (optimistic concurrency: assume
// nothing changes, verify before trusting the result).
//
// Size and ModTime are portable. ctime and inode come from the OS where
// available: ctime changes on every write and, unlike mtime, programs can't
// set it back (cp -p and rsync -t restore mtime), so it catches edits that
// mtime alone would miss.
type State struct {
	Size    int64
	ModTime time.Time

	ctimeSec, ctimeNsec int64
	ino                 uint64
}

// StateOf captures a State from file metadata.
func StateOf(info fs.FileInfo) State {
	s := State{Size: info.Size(), ModTime: info.ModTime()}
	s.ctimeSec, s.ctimeNsec, s.ino = sysState(info)
	return s
}

// Known reports whether the State was actually captured (zero means unknown).
func (s State) Known() bool { return !s.ModTime.IsZero() }

// Same reports whether two observations describe the same unchanged file.
func (s State) Same(o State) bool {
	return s.Size == o.Size && s.ModTime.Equal(o.ModTime) &&
		s.ctimeSec == o.ctimeSec && s.ctimeNsec == o.ctimeNsec && s.ino == o.ino
}
