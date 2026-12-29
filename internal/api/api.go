// Package api is doppel's HTTP API for backing up and restoring over the
// network (ADR 0021). openapi.json describes it; a test keeps the two equal.
//
// The shape follows from content addressing. A client cuts files into chunks,
// asks which ones the store lacks, sends only those, and then posts the file
// list. A chunk's name is the hash of its bytes, so sending one twice is
// harmless and every upload can simply be retried.
package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vinaysinghts/doppel/internal/chunk"
	"github.com/vinaysinghts/doppel/internal/clients"
	"github.com/vinaysinghts/doppel/internal/manifest"
	"github.com/vinaysinghts/doppel/internal/segment"
	"github.com/vinaysinghts/doppel/internal/shared"
	"github.com/vinaysinghts/doppel/internal/snapshot"
	"github.com/vinaysinghts/doppel/internal/store"
)

const (
	// MaxChunk is the largest chunk accepted.
	MaxChunk = 4 << 20
	// MaxBulk is the largest body of one bulk upload.
	MaxBulk = 16 << 20
	// MaxAsk is how many fingerprints one "missing" request may hold.
	MaxAsk = 10_000

	maxUploads  = 32 // bodies held in memory at once
	maxReported = 1000
	linger      = 20 * time.Second // see shared.Stores.Borrow
	bodyTimeout = time.Minute      // for one upload
)

// Spec is the OpenAPI description.
//
//go:embed openapi.json
var Spec []byte

// Server answers API requests.
type Server struct {
	Stores *shared.Stores
	Known  func() []string // folders of the stores clients may use

	Practice bool // allow faults, on practice stores only
	Clients  *clients.Hub

	uploads chan struct{}
}

// New returns a Server for the stores known lists.
func New(stores *shared.Stores, known func() []string) *Server {
	return &Server{Stores: stores, Known: known, uploads: make(chan struct{}, maxUploads)}
}

// Route is one method and path of the API.
type Route struct {
	Method, Path string
	Handle       http.HandlerFunc
}

// Routes lists the API, for a mux to register.
func (s *Server) Routes() []Route {
	const st = "/v1/stores/{store}"
	return []Route{
		{"GET", "/v1/openapi.json", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Write(Spec)
		}},
		{"GET", "/v1/stores", s.listStores},
		{"POST", "/v1/agent/next", s.nextTask},
		{"POST", "/v1/agent/tasks/{task}/report", s.report},
		{"POST", st + "/chunks/missing", s.missing},
		{"POST", st + "/chunks", s.putBulk},
		{"PUT", st + "/chunks/{sha256}", s.putChunk},
		{"GET", st + "/chunks/{sha256}", s.getChunk},
		{"GET", st + "/chunks/{sha256}/users", s.users},
		{"GET", st + "/segments", s.segments},
		{"GET", st + "/faults", s.listFaults},
		{"POST", st + "/faults", s.armFault},
		{"DELETE", st + "/faults", s.disarmFaults},
		{"DELETE", st + "/faults/{fault}", s.disarmFaults},
		{"GET", st + "/snapshots", s.listSnapshots},
		{"POST", st + "/snapshots", s.createSnapshot},
		{"GET", st + "/snapshots/{snapshot}", s.getSnapshot},
		{"POST", st + "/snapshots/{snapshot}/compare", s.compare},
		{"GET", st + "/snapshots/{snapshot}/tree", s.tree},
		{"GET", st + "/snapshots/{snapshot}/layout/{path...}", s.layout},
		{"GET", st + "/snapshots/{snapshot}/files", s.listFiles},
		{"GET", st + "/snapshots/{snapshot}/files/{path...}", s.getFile},
	}
}

// StoreID names a store in URLs. A folder path would need escaping, and its
// hash is stable without having to be saved anywhere.
func StoreID(dir string) string {
	h := sha256.Sum256([]byte(dir))
	return hex.EncodeToString(h[:6])
}

// Error is the body of every failed request.
type Error struct {
	Code    string `json:"code"` // for programs; stable
	Message string `json:"error"`
	// For missing_chunks: up to 1000 of them, and how many there are.
	Missing      []string `json:"missing,omitempty"`
	MissingCount int      `json:"missing_count,omitempty"`

	status int
}

func (e *Error) Error() string { return e.Message }

func fail(status int, code, format string, a ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, a...), status: status}
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func replyErr(w http.ResponseWriter, err error) {
	var e *Error
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &e):
	case errors.As(err, &tooBig):
		e = fail(http.StatusRequestEntityTooLarge, "too_large", "the body is over the limit of %d bytes", tooBig.Limit)
	case errors.Is(err, store.ErrLocked):
		e = fail(http.StatusServiceUnavailable, "busy", "another doppel process is using this store")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		e = fail(http.StatusServiceUnavailable, "busy", "the request was given up while waiting")
	default:
		e = fail(http.StatusInternalServerError, "internal", "%v", err)
	}
	if e.status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "1")
	}
	reply(w, e.status, e)
}

func (s *Server) dir(r *http.Request) (string, error) {
	id := r.PathValue("store")
	for _, d := range s.Known() {
		if StoreID(d) == id {
			if !store.Exists(d) {
				return "", fail(http.StatusNotFound, "no_store", "store %s can't be read right now", id)
			}
			return d, nil
		}
	}
	return "", fail(http.StatusNotFound, "no_store", "no store %q; GET /v1/stores lists them", id)
}

// with runs fn on the request's store. No chunk that fn finds with Use is
// garbage collected before fn returns.
func (s *Server) with(w http.ResponseWriter, r *http.Request, fn func(dir string, st *store.Store) error) {
	dir, err := s.dir(r)
	if err == nil {
		var h *shared.Handle
		if h, err = s.Stores.Borrow(r.Context(), dir, shared.Together, linger); err == nil {
			defer h.Release()
			err = fn(dir, h.Store)
		}
	}
	if err != nil {
		replyErr(w, err)
	}
}

// body reads an upload. Memory is bounded: when too many are in progress, the
// client is told to come back (503 with Retry-After) instead of queueing
// without limit.
func (s *Server) body(w http.ResponseWriter, r *http.Request, limit int64) (b []byte, done func(), err error) {
	t := time.NewTimer(2 * time.Second)
	defer t.Stop()
	select {
	case s.uploads <- struct{}{}:
	case <-t.C:
		return nil, nil, fail(http.StatusServiceUnavailable, "busy", "too many uploads at once")
	case <-r.Context().Done():
		return nil, nil, r.Context().Err()
	}
	done = func() { <-s.uploads }
	rc := http.NewResponseController(w)
	rc.SetReadDeadline(time.Now().Add(bodyTimeout)) // a stalled client must not keep its place
	b, err = io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	rc.SetReadDeadline(time.Time{})
	if err != nil {
		done()
		var tooBig *http.MaxBytesError
		if !errors.As(err, &tooBig) {
			err = fail(http.StatusBadRequest, "bad_request", "the body could not be read: %v", err)
		}
		return nil, nil, err
	}
	return b, done, nil
}

func parseFP(s string) (segment.Fingerprint, error) {
	var fp segment.Fingerprint
	if len(s) != 2*len(fp) || strings.ToLower(s) != s {
		return fp, fail(http.StatusBadRequest, "bad_request", "%.80q is not a SHA-256 in lowercase hex", s)
	}
	if _, err := hex.Decode(fp[:], []byte(s)); err != nil {
		return fp, fail(http.StatusBadRequest, "bad_request", "%.80q is not a SHA-256 in lowercase hex", s)
	}
	return fp, nil
}

// Store is one store in GET /v1/stores.
type Store struct {
	ID        string `json:"id"`
	Path      string `json:"path"`
	Available bool   `json:"available"`
}

func (s *Server) listStores(w http.ResponseWriter, r *http.Request) {
	out := []Store{}
	for _, d := range s.Known() {
		out = append(out, Store{StoreID(d), d, store.Exists(d)})
	}
	reply(w, 200, map[string]any{"stores": out})
}

func (s *Server) missing(w http.ResponseWriter, r *http.Request) {
	s.with(w, r, func(_ string, st *store.Store) error {
		var req struct {
			Chunks []string `json:"chunks"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxAsk*80)).Decode(&req); err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				return err
			}
			return fail(http.StatusBadRequest, "bad_request", "%v", err)
		}
		if len(req.Chunks) > MaxAsk {
			return fail(http.StatusBadRequest, "bad_request", "at most %d chunks per request", MaxAsk)
		}
		out := []string{}
		for _, c := range req.Chunks {
			fp, err := parseFP(c)
			if err != nil {
				return err
			}
			if _, ok := st.Use(fp); !ok {
				out = append(out, c)
			}
		}
		reply(w, 200, map[string]any{"missing": out})
		return nil
	})
}

// putChunk stores one chunk. PUT to a name that is the hash of the content is
// idempotent by construction: a retry after a lost answer changes nothing.
func (s *Server) putChunk(w http.ResponseWriter, r *http.Request) {
	s.with(w, r, func(_ string, st *store.Store) error {
		want, err := parseFP(r.PathValue("sha256"))
		if err != nil {
			return err
		}
		b, done, err := s.body(w, r, MaxChunk)
		if err != nil {
			return err
		}
		defer done()
		if len(b) == 0 {
			return fail(http.StatusBadRequest, "bad_request", "a chunk can't be empty")
		}
		if store.Fingerprint(b) != want {
			return fail(http.StatusBadRequest, "hash_mismatch", "the body doesn't have this SHA-256; it was damaged on the way, or misnamed")
		}
		_, known, err := st.Put(b) // returns after the fsync
		if err != nil {
			return err
		}
		if known {
			w.WriteHeader(http.StatusNoContent)
		} else {
			w.WriteHeader(http.StatusCreated)
		}
		return nil
	})
}

// putBulk stores many chunks with one fsync. Each is sent as a 4-byte
// little-endian length and its bytes.
func (s *Server) putBulk(w http.ResponseWriter, r *http.Request) {
	s.with(w, r, func(_ string, st *store.Store) error {
		b, done, err := s.body(w, r, MaxBulk)
		if err != nil {
			return err
		}
		defer done()
		var parts [][]byte
		for rest := b; len(rest) > 0; {
			n := 0
			if len(rest) >= 4 {
				n = int(binary.LittleEndian.Uint32(rest))
			}
			if n <= 0 || n > MaxChunk || n > len(rest)-4 {
				return fail(http.StatusBadRequest, "bad_request", "bad chunk length at byte %d", len(b)-len(rest))
			}
			parts = append(parts, rest[4:4+n])
			rest = rest[4+n:]
		}
		batch := st.NewBatch()
		names := make([]string, 0, len(parts))
		for _, p := range parts {
			fp, _, err := batch.Add(p)
			if err != nil {
				batch.Commit()
				return err
			}
			names = append(names, hex.EncodeToString(fp[:]))
		}
		if err := batch.Commit(); err != nil {
			return err
		}
		// The client compares these with what it meant to send.
		reply(w, 200, map[string]any{"chunks": names, "stored": batch.New})
		return nil
	})
}

func (s *Server) getChunk(w http.ResponseWriter, r *http.Request) {
	s.with(w, r, func(_ string, st *store.Store) error {
		fp, err := parseFP(r.PathValue("sha256"))
		if err != nil {
			return err
		}
		b, err := st.Get(fp)
		if errors.Is(err, store.ErrNotFound) {
			return fail(http.StatusNotFound, "no_chunk", "the store doesn't have this chunk")
		}
		if err != nil {
			return err
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("ETag", `"`+r.PathValue("sha256")+`"`)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
		return nil
	})
}

// Snapshot is one backup.
type Snapshot struct {
	ID     string    `json:"id"`
	Time   time.Time `json:"time"`
	Client string    `json:"client,omitempty"`
	Root   string    `json:"root"`
	Files  int       `json:"files"`
	Bytes  int64     `json:"bytes"`
}

func brief(s snapshot.Snapshot) Snapshot {
	return Snapshot{s.ID, s.Time, s.Client, s.Root, s.Files, s.Bytes}
}

func (s *Server) listSnapshots(w http.ResponseWriter, r *http.Request) {
	dir, err := s.dir(r)
	if err != nil {
		replyErr(w, err)
		return
	}
	all, err := snapshot.List(dir)
	if err != nil {
		replyErr(w, err)
		return
	}
	q := r.URL.Query()
	root, client, byClient := q.Get("root"), q.Get("client"), q.Has("client") || q.Has("root")
	if me := clients.Name(r.Context()); me != "" {
		client, byClient = me, true // a client sees its own snapshots only
	}
	out := []Snapshot{}
	for i := len(all) - 1; i >= 0; i-- { // newest first
		if (root == "" || root == all[i].Root) && (!byClient || client == all[i].Client) {
			out = append(out, brief(all[i]))
		}
	}
	reply(w, 200, map[string]any{"snapshots": out})
}

func load(dir string, r *http.Request) (snapshot.Snapshot, error) {
	id := r.PathValue("snapshot")
	snap, err := snapshot.Load(dir, id)
	me := clients.Name(r.Context())
	if errors.Is(err, fs.ErrNotExist) || (err == nil && me != "" && me != snap.Client) || (err != nil && strings.ContainsAny(id, `/\`)) || id == "." || id == ".." {
		return snap, fail(http.StatusNotFound, "no_snapshot", "no snapshot %.80q in this store", id)
	}
	return snap, err
}

func (s *Server) getSnapshot(w http.ResponseWriter, r *http.Request) {
	dir, err := s.dir(r)
	if err == nil {
		var snap snapshot.Snapshot
		if snap, err = load(dir, r); err == nil {
			reply(w, 200, brief(snap))
		}
	}
	if err != nil {
		replyErr(w, err)
	}
}

// File is one file of a snapshot, in listings and when creating one.
type File struct {
	Path    string   `json:"path"`
	Mode    uint32   `json:"mode"` // permission bits
	Size    int64    `json:"size"`
	MTimeNs int64    `json:"mtime_ns"`
	CTimeNs int64    `json:"ctime_ns,omitempty"` // with inode: lets a later local
	Inode   uint64   `json:"inode,omitempty"`    // backup see the file is unchanged
	Chunks  []string `json:"chunks,omitempty"`
	// Same, when creating a snapshot from a base: the base has this file, with
	// the same metadata, so take its chunks from there.
	Same bool `json:"same,omitempty"`
}

// fileList reads Files that must come sorted by path, and checks each.
type fileList struct {
	d    *json.Decoder
	last string
	n    int
}

func badRequest(format string, a ...any) error {
	return fail(http.StatusBadRequest, "bad_request", format, a...)
}

// next returns io.EOF after the last file.
func (l *fileList) next() (File, error) {
	var f File
	if err := l.d.Decode(&f); errors.Is(err, io.EOF) {
		return f, io.EOF
	} else if err != nil {
		return f, badRequest("file %d: %v", l.n+1, err)
	}
	switch {
	case !filepath.IsLocal(filepath.FromSlash(f.Path)) || path.Clean(f.Path) != f.Path || strings.ContainsRune(f.Path, 0):
		return f, badRequest("%.200q is not a clean relative path", f.Path)
	case l.n > 0 && f.Path <= l.last:
		return f, badRequest("%.200q after %.200q: files must be sorted by path, without repeats", f.Path, l.last)
	case f.Mode > 0o777 || f.Size < 0 || len(f.Chunks) > manifest.MaxChunks:
		return f, badRequest("%.200q: mode, size or chunk count out of range", f.Path)
	}
	l.last = f.Path
	l.n++
	return f, nil
}

// baseList finds files in an older snapshot. Both lists are sorted, so they
// are walked side by side once (a merge join), with one entry of each in
// memory, however many files there are.
type baseList struct {
	mr  *manifest.Reader
	cur manifest.Entry
	end bool
}

func openBase(st *store.Store, snap snapshot.Snapshot) (*baseList, error) {
	mr, err := snapshot.OpenManifest(st, snap)
	return &baseList{mr: mr}, err
}

// find returns the file at path. Paths must be asked for in ascending order.
func (b *baseList) find(path string) (e manifest.Entry, ok bool, err error) {
	for !b.end && b.cur.Path < path {
		b.cur, err = b.mr.Next()
		if errors.Is(err, io.EOF) {
			b.end = true
		} else if err != nil {
			return e, false, err
		}
	}
	return b.cur, !b.end && b.cur.Path == path, nil
}

// describes reports whether f is the file that was backed up as e, as far as
// metadata can tell. Changing a file's content changes at least one of these,
// unless someone sets the clock back on purpose.
func (f File) describes(e manifest.Entry) bool {
	return f.Size == e.Size && f.MTimeNs == e.MTimeNs && f.CTimeNs == e.CTimeNs && f.Inode == e.Inode && fs.FileMode(f.Mode) == e.Mode.Perm()
}

// compare tells a client which of its files it has to read: all but those that
// look as they did in this snapshot and whose chunks are all still here. The
// answer names files by their place in the request, counted from 0.
//
// The client needn't remember anything between backups, so nothing on its side
// can be out of date.
func (s *Server) compare(w http.ResponseWriter, r *http.Request) {
	s.with(w, r, func(dir string, st *store.Store) error {
		snap, err := load(dir, r)
		if err != nil {
			return err
		}
		base, err := openBase(st, snap)
		if err != nil {
			return err
		}
		l := fileList{d: json.NewDecoder(r.Body)}
		l.d.DisallowUnknownFields()
		changed := []int{}
		for {
			f, err := l.next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err
			}
			e, ok, err := base.find(f.Path)
			if err != nil {
				return err
			}
			ok = ok && f.describes(e)
			for i := 0; ok && i < len(e.Chunks); i++ {
				_, ok = st.Use(e.Chunks[i])
			}
			if !ok {
				changed = append(changed, l.n-1)
			}
		}
		reply(w, http.StatusOK, map[string]any{"files": l.n, "changed": changed})
		return nil
	})
}

// createSnapshot reads a stream of JSON values: first {"root": ...}, then one
// File each, sorted by path. Streaming keeps a million files out of memory.
//
// It is the commit point, and it trusts nothing: every chunk must be in the
// store. A garbage collection between the uploads and this call may have
// removed some, because nothing referred to them yet. Then the answer is 409
// with the missing ones; the client sends them again and retries. Chunks found
// here are safe: a garbage collection that began earlier sees that they were
// taken back, and one that begins later waits for this request.
func (s *Server) createSnapshot(w http.ResponseWriter, r *http.Request) {
	s.with(w, r, func(dir string, st *store.Store) error {
		bad := badRequest
		d := json.NewDecoder(r.Body)
		d.DisallowUnknownFields()
		var head struct {
			Root     string `json:"root"`
			Chunking string `json:"chunking"`
			Base     string `json:"base"` // snapshot that files marked "same" are taken from
		}
		if err := d.Decode(&head); err != nil {
			return bad("first value: %v", err)
		}
		if head.Root == "" {
			return bad("root is empty")
		}
		var base *baseList
		if head.Base != "" {
			r.SetPathValue("snapshot", head.Base)
			old, err := load(dir, r)
			if err != nil {
				return err
			}
			if base, err = openBase(st, old); err != nil {
				return err
			}
		}
		suffix := make([]byte, 2)
		rand.Read(suffix)
		now := time.Now()
		snap := snapshot.Snapshot{ID: snapshot.NewID(now, hex.EncodeToString(suffix)), Time: now, Client: clients.Name(r.Context()), Root: head.Root, Chunking: head.Chunking}
		lost := map[string]bool{}
		l := fileList{d: d}
		params := chunk.Params{Min: 4 << 10, Avg: 16 << 10, Max: 128 << 10} // as in ingest, so file lists dedupe too
		err := snapshot.WriteManifest(st, params, &snap, func(add func(manifest.Entry) error) error {
			for {
				f, err := l.next()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return err
				}
				if f.Same {
					if base == nil || len(f.Chunks) > 0 {
						return bad("%.200q: \"same\" needs a base, and no chunks", f.Path)
					}
					e, ok, err := base.find(f.Path)
					if err != nil {
						return err
					}
					if !ok || !f.describes(e) {
						return bad("%.200q is not the same in the base", f.Path)
					}
					for _, fp := range e.Chunks {
						if _, ok := st.Use(fp); !ok {
							lost[hex.EncodeToString(fp[:])] = true
						}
					}
					if err := add(e); err != nil {
						return err
					}
					snap.Files++
					snap.Bytes += f.Size
					continue
				}
				e := manifest.Entry{Path: f.Path, Mode: fs.FileMode(f.Mode), Size: f.Size, MTimeNs: f.MTimeNs,
					CTimeNs: f.CTimeNs, Inode: f.Inode, Chunks: make([]segment.Fingerprint, len(f.Chunks))}
				var sum int64
				whole := true
				for i, c := range f.Chunks {
					fp, err := parseFP(c)
					if err != nil {
						return err
					}
					loc, ok := st.Use(fp)
					if !ok {
						lost[c], whole = true, false
					}
					e.Chunks[i] = fp
					sum += int64(loc.Length)
				}
				if whole && sum != f.Size {
					return bad("%.200q: its chunks hold %d bytes, not %d", f.Path, sum, f.Size)
				}
				if err := add(e); err != nil {
					return err
				}
				snap.Files++
				snap.Bytes += f.Size
			}
			if len(lost) > 0 {
				e := fail(http.StatusConflict, "missing_chunks", "%d chunks are not in the store; send them and try again", len(lost))
				e.MissingCount = len(lost)
				for c := range lost {
					if e.Missing = append(e.Missing, c); len(e.Missing) == maxReported {
						break
					}
				}
				sort.Strings(e.Missing)
				return e
			}
			return nil
		})
		if err == nil {
			err = snapshot.Save(dir, snap)
		}
		if err != nil {
			return err
		}
		w.Header().Set("Location", "/v1/stores/"+r.PathValue("store")+"/snapshots/"+snap.ID)
		reply(w, http.StatusCreated, brief(snap))
		return nil
	})
}

// eachFile calls fn for a snapshot's files, in path order, until fn returns
// false.
func eachFile(st *store.Store, snap snapshot.Snapshot, fn func(manifest.Entry) bool) error {
	mr, err := snapshot.OpenManifest(st, snap)
	if err != nil {
		return err
	}
	for {
		e, err := mr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if !fn(e) {
			return nil
		}
	}
}

// listFiles pages by path, not by number: "after" stays right however many
// files there are, and the next page starts exactly where this one ended.
func (s *Server) listFiles(w http.ResponseWriter, r *http.Request) {
	s.with(w, r, func(dir string, st *store.Store) error {
		q := r.URL.Query()
		limit := 1000
		if l := q.Get("limit"); l != "" {
			var err error
			if limit, err = strconv.Atoi(l); err != nil || limit < 1 || limit > 10_000 {
				return fail(http.StatusBadRequest, "bad_request", "limit must be from 1 to 10000")
			}
		}
		snap, err := load(dir, r)
		if err != nil {
			return err
		}
		files, next := []File{}, ""
		err = eachFile(st, snap, func(e manifest.Entry) bool {
			if e.Path <= q.Get("after") || !strings.HasPrefix(e.Path, q.Get("prefix")) {
				return true
			}
			if len(files) == limit {
				next = files[limit-1].Path
				return false
			}
			f := File{Path: e.Path, Mode: uint32(e.Mode.Perm()), Size: e.Size, MTimeNs: e.MTimeNs}
			if q.Get("chunks") == "true" {
				for _, fp := range e.Chunks {
					f.Chunks = append(f.Chunks, hex.EncodeToString(fp[:]))
				}
			}
			files = append(files, f)
			return true
		})
		if err != nil {
			return err
		}
		out := map[string]any{"files": files}
		if next != "" {
			out["next"] = next
		}
		reply(w, 200, out)
		return nil
	})
}

// getFile streams one file. ServeContent adds Range, so an interrupted
// download can go on where it stopped.
func (s *Server) getFile(w http.ResponseWriter, r *http.Request) {
	s.with(w, r, func(dir string, st *store.Store) error {
		snap, err := load(dir, r)
		if err != nil {
			return err
		}
		var e manifest.Entry
		want := r.PathValue("path")
		if err := eachFile(st, snap, func(x manifest.Entry) bool {
			if x.Path == want {
				e = x
			}
			return x.Path < want
		}); err != nil {
			return err
		}
		if e.Path == "" {
			return fail(http.StatusNotFound, "no_file", "no file %.200q in this snapshot", want)
		}
		f, err := newFileReader(st, e)
		if err != nil {
			return err
		}
		h := sha256.New()
		for _, fp := range e.Chunks {
			h.Write(fp[:])
		}
		// A backup can hold any web page. It must be saved, never shown as if
		// it were part of doppel's own site.
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", "attachment")
		w.Header().Set("ETag", `"`+hex.EncodeToString(h.Sum(nil))+`"`)
		http.ServeContent(w, r, "", time.Unix(0, e.MTimeNs), f)
		return nil
	})
}

// fileReader reads a file from its chunks, one in memory at a time.
type fileReader struct {
	st     *store.Store
	chunks []segment.Fingerprint
	ends   []int64 // ends[i] is the offset just after chunk i
	pos    int64
	cur    int // index of the chunk in data; -1 = none
	data   []byte
}

func newFileReader(st *store.Store, e manifest.Entry) (*fileReader, error) {
	f := &fileReader{st: st, chunks: e.Chunks, cur: -1}
	var end int64
	for _, fp := range e.Chunks {
		loc, ok := st.Use(fp) // keeps it while we send, even if the snapshot is forgotten
		if !ok {
			return nil, fmt.Errorf("chunk %x of %q is missing from the store", fp[:6], e.Path)
		}
		end += int64(loc.Length)
		f.ends = append(f.ends, end)
	}
	if end != e.Size {
		return nil, fmt.Errorf("%q: chunks hold %d bytes, the snapshot says %d", e.Path, end, e.Size)
	}
	return f, nil
}

func (f *fileReader) size() int64 {
	if len(f.ends) == 0 {
		return 0
	}
	return f.ends[len(f.ends)-1]
}

func (f *fileReader) Read(p []byte) (int, error) {
	if f.pos >= f.size() {
		return 0, io.EOF
	}
	i := sort.Search(len(f.ends), func(i int) bool { return f.ends[i] > f.pos })
	if i != f.cur {
		b, err := f.st.Get(f.chunks[i]) // verified against its fingerprint
		if err != nil {
			return 0, err
		}
		f.cur, f.data = i, b
	}
	n := copy(p, f.data[int64(len(f.data))-(f.ends[i]-f.pos):])
	f.pos += int64(n)
	return n, nil
}

func (f *fileReader) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		off += f.pos
	case io.SeekEnd:
		off += f.size()
	}
	if off < 0 {
		return 0, errors.New("seek before the start")
	}
	f.pos = off
	return off, nil
}
