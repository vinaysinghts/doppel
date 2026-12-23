package api

import (
	"encoding/hex"
	"net/http"
	"path/filepath"
	"sort"
	"strings"

	"github.com/vinaysinghts/doppel/internal/index"
	"github.com/vinaysinghts/doppel/internal/manifest"
	"github.com/vinaysinghts/doppel/internal/segment"
	"github.com/vinaysinghts/doppel/internal/snapshot"
	"github.com/vinaysinghts/doppel/internal/store"
)

// This file is for looking inside a store: folders, files, the chunks of a
// file, where they lie, and who else uses them (ADR 0023). It only reads.

const (
	maxNames  = 2000 // entries of one folder
	maxLayout = 5000 // chunks of one file
	maxUsers  = 100  // files listed for one chunk
)

// Entry is a file or folder in a tree listing.
type Entry struct {
	Name    string `json:"name"`
	Dir     bool   `json:"dir"`
	Files   int    `json:"files"` // 1 for a file
	Size    int64  `json:"size"`
	MTimeNs int64  `json:"mtime_ns,omitempty"`
}

// tree lists one folder of a snapshot. A snapshot has no folder records, only
// full paths, so folders are put together from them.
func (s *Server) tree(w http.ResponseWriter, r *http.Request) {
	s.with(w, r, func(dir string, st *store.Store) error {
		at := strings.Trim(r.URL.Query().Get("path"), "/")
		if at != "" {
			if !filepath.IsLocal(filepath.FromSlash(at)) {
				return fail(http.StatusBadRequest, "bad_request", "%.200q is not a path in a snapshot", at)
			}
			at += "/"
		}
		snap, err := load(dir, r)
		if err != nil {
			return err
		}
		byName := map[string]*Entry{}
		total := Entry{Dir: true}
		err = eachFile(st, snap, func(e manifest.Entry) bool {
			if !strings.HasPrefix(e.Path, at) {
				return e.Path < at // sorted by path: past the folder, nothing more can come
			}
			total.Files++
			total.Size += e.Size
			name, _, isDir := strings.Cut(e.Path[len(at):], "/")
			x := byName[name]
			if x == nil {
				x = &Entry{Name: name, Dir: isDir}
				byName[name] = x
			}
			x.Files++
			x.Size += e.Size
			if !isDir {
				x.MTimeNs = e.MTimeNs
			}
			return true
		})
		if err != nil {
			return err
		}
		if total.Files == 0 && at != "" {
			return fail(http.StatusNotFound, "no_file", "no folder %.200q in this snapshot", at)
		}
		out := make([]Entry, 0, len(byName))
		for _, x := range byName {
			out = append(out, *x)
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].Dir != out[j].Dir {
				return out[i].Dir
			}
			return out[i].Name < out[j].Name
		})
		all := len(out)
		reply(w, 200, map[string]any{"entries": out[:min(all, maxNames)], "count": all, "files": total.Files, "size": total.Size})
		return nil
	})
}

// Piece is one chunk of a file and where it lies.
type Piece struct {
	SHA256        string `json:"sha256"`
	Size          int64  `json:"size"`
	Segment       uint32 `json:"segment"`
	SegmentOffset int64  `json:"segment_offset"`
	Repeat        bool   `json:"repeat,omitempty"` // an earlier piece of this file is the same chunk
	Missing       bool   `json:"missing,omitempty"`
}

func (s *Server) layout(w http.ResponseWriter, r *http.Request) {
	s.with(w, r, func(dir string, st *store.Store) error {
		snap, err := load(dir, r)
		if err != nil {
			return err
		}
		want := r.PathValue("path")
		var file *manifest.Entry
		if err := eachFile(st, snap, func(e manifest.Entry) bool {
			if e.Path == want {
				file = &e
			}
			return e.Path < want
		}); err != nil {
			return err
		}
		if file == nil {
			return fail(http.StatusNotFound, "no_file", "no file %.200q in this snapshot", want)
		}
		seen, segs := map[segment.Fingerprint]bool{}, map[uint32]bool{}
		pieces := []Piece{}
		for _, fp := range file.Chunks {
			loc, ok := st.Lookup(fp)
			if ok {
				segs[loc.Segment] = true
			}
			if len(pieces) < maxLayout {
				pieces = append(pieces, Piece{hex.EncodeToString(fp[:]), int64(loc.Length), loc.Segment, loc.Offset, seen[fp], !ok})
			}
			seen[fp] = true
		}
		reply(w, 200, map[string]any{"path": file.Path, "size": file.Size, "mode": uint32(file.Mode.Perm()), "mtime_ns": file.MTimeNs,
			"chunks": pieces, "count": len(file.Chunks), "different": len(seen), "segments": len(segs)})
		return nil
	})
}

// User is a file that contains a chunk.
type User struct {
	Snapshot string `json:"snapshot"`
	Root     string `json:"root"`
	Path     string `json:"path"` // empty: the snapshot's own file list
}

// users finds the files that contain a chunk. The store keeps no such list: it
// would grow with every snapshot, and only a curious person needs it. So this
// reads the file lists of all snapshots, which takes seconds on a big store.
func (s *Server) users(w http.ResponseWriter, r *http.Request) {
	s.with(w, r, func(dir string, st *store.Store) error {
		fp, err := parseFP(r.PathValue("sha256"))
		if err != nil {
			return err
		}
		if _, ok := st.Lookup(fp); !ok {
			return fail(http.StatusNotFound, "no_chunk", "the store doesn't have this chunk")
		}
		all, err := snapshot.List(dir)
		if err != nil {
			return err
		}
		out, count := []User{}, 0
		add := func(u User) {
			if count++; len(out) < maxUsers {
				out = append(out, u)
			}
		}
		for i := len(all) - 1; i >= 0; i-- { // newest first
			snap := all[i]
			for _, h := range snap.Manifest {
				if h == r.PathValue("sha256") {
					add(User{snap.ID, snap.Root, ""})
					break
				}
			}
			var gone error
			if err := eachFile(st, snap, func(e manifest.Entry) bool {
				for i := range e.Chunks {
					if e.Chunks[i] == fp {
						add(User{snap.ID, snap.Root, e.Path})
						break
					}
				}
				gone = r.Context().Err() // the page was closed: stop reading
				return gone == nil
			}); err != nil {
				return err
			}
			if gone != nil {
				return gone
			}
		}
		reply(w, 200, map[string]any{"users": out, "count": count})
		return nil
	})
}

// Segment is one file of the store's log.
type Segment struct {
	ID     uint32 `json:"id"`
	Size   int64  `json:"size"`
	Used   int64  `json:"used"`   // bytes of records the index points at
	Chunks int    `json:"chunks"` // of those
	Active bool   `json:"active"` // being appended to
}

func (s *Server) segments(w http.ResponseWriter, r *http.Request) {
	s.with(w, r, func(_ string, st *store.Store) error {
		segs, err := st.Segments()
		if err != nil {
			return err
		}
		type use struct {
			bytes  int64
			chunks int
		}
		used := map[uint32]*use{}
		st.Each(func(e index.Entry) {
			u := used[e.Loc.Segment]
			if u == nil {
				u = &use{}
				used[e.Loc.Segment] = u
			}
			u.bytes += int64(e.Loc.Length) + store.RecordHeader
			u.chunks++
		})
		out := make([]Segment, 0, len(segs))
		for _, sg := range segs {
			x := Segment{ID: sg.ID, Size: sg.Size, Active: sg.Active}
			if u := used[sg.ID]; u != nil {
				x.Used, x.Chunks = min(u.bytes, sg.Size), u.chunks
			}
			out = append(out, x)
		}
		reply(w, 200, map[string]any{"segments": out})
		return nil
	})
}
