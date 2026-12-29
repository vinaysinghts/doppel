// Package snapshot names a completed backup: a small JSON file that points at
// the manifest's chunks in the store (ADR 0013).
//
// Writing the snapshot file is the commit point of a backup. File data is
// stored first, then the manifest, then this file. A crash at any point before
// it leaves no snapshot (the stored chunks wait for GC); a crash after leaves a
// complete one.
package snapshot

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/vinaysinghts/doppel/internal/chunk"
	"github.com/vinaysinghts/doppel/internal/faults"
	"github.com/vinaysinghts/doppel/internal/manifest"
	"github.com/vinaysinghts/doppel/internal/segment"
	"github.com/vinaysinghts/doppel/internal/store"
)

const dirName = "snapshots"

// Snapshot describes one backup.
type Snapshot struct {
	ID            string    `json:"id"`
	Time          time.Time `json:"time"`
	Client        string    `json:"client,omitempty"` // machine that Root is on; empty: the one with the store
	Root          string    `json:"root"`             // absolute path that was backed up
	Files         int       `json:"files"`
	Bytes         int64     `json:"bytes"`
	Chunking      string    `json:"chunking"`
	ManifestBytes int64     `json:"manifest_bytes"`
	Manifest      []string  `json:"manifest"` // hex fingerprints of the manifest's chunks, in order
}

// NewID makes a sortable, human-readable ID.
func NewID(t time.Time, suffix string) string {
	return t.UTC().Format("20060102-150405") + "-" + suffix
}

// WriteManifest streams entries into the store as chunks (one fsync for the
// whole manifest) and fills in s.Manifest and s.ManifestBytes.
func WriteManifest(st *store.Store, p chunk.Params, s *Snapshot, entries func(add func(manifest.Entry) error) error) error {
	sp, err := chunk.NewFastCDC(p)
	if err != nil {
		return err
	}
	pr, pw := io.Pipe()
	b := st.NewBatch()
	var fps []string
	var size int64
	done := make(chan error, 1)
	go func() { // reader side: cut the stream into chunks and store them
		n, err := sp.Split(pr, func(c chunk.Chunk) error {
			fp, _, err := b.Add(c.Data)
			fps = append(fps, hex.EncodeToString(fp[:]))
			return err
		})
		size = n
		pr.CloseWithError(err) // unblock the writer if we stopped early
		done <- err
	}()
	mw := manifest.NewWriter(pw)
	err = entries(mw.Add)
	if err == nil {
		_, err = mw.Close()
	}
	pw.CloseWithError(err) // EOF for the splitter, or the error
	splitErr := <-done
	commitErr := b.Commit()
	if err = errors.Join(err, splitErr, commitErr); err != nil {
		return err
	}
	s.Manifest, s.ManifestBytes = fps, size
	return nil
}

// OpenManifest returns a reader over the manifest stream, fetching and
// verifying one chunk at a time. A caller that goes on to read the files' chunks
// must call st.Use for them first: the snapshot may have been saved and
// forgotten again during a garbage collection that is still running.
func OpenManifest(st *store.Store, s Snapshot) (*manifest.Reader, error) {
	fps := make([]segment.Fingerprint, len(s.Manifest))
	for i, h := range s.Manifest {
		b, err := hex.DecodeString(h)
		if err != nil || len(b) != segment.FingerprintSize {
			return nil, fmt.Errorf("snapshot %s: bad manifest fingerprint %q", s.ID, h)
		}
		copy(fps[i][:], b)
		st.Use(fps[i]) // the snapshot may be forgotten while we read it; if this is too late, reading fails
	}
	return manifest.NewReader(&chunkReader{st: st, fps: fps})
}

// chunkReader concatenates chunks fetched from the store.
type chunkReader struct {
	st  *store.Store
	fps []segment.Fingerprint
	cur []byte
}

func (r *chunkReader) Read(p []byte) (int, error) {
	for len(r.cur) == 0 {
		if len(r.fps) == 0 {
			return 0, io.EOF
		}
		data, err := r.st.Get(r.fps[0])
		if err != nil {
			return 0, err
		}
		r.cur, r.fps = data, r.fps[1:]
	}
	n := copy(p, r.cur)
	r.cur = r.cur[n:]
	return n, nil
}

// Save writes the snapshot file atomically (temp, fsync, rename, fsync dir).
func Save(storeDir string, s Snapshot) error {
	dir := filepath.Join(storeDir, dirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(dir, s.ID+".json")
	if err := faults.Hit(faults.SnapshotSave, path); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}

// List returns every snapshot, oldest first.
func List(storeDir string) ([]Snapshot, error) {
	entries, err := os.ReadDir(filepath.Join(storeDir, dirName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Snapshot
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue // includes leftover .tmp files from a crashed Save
		}
		s, err := Load(storeDir, strings.TrimSuffix(e.Name(), ".json"))
		if errors.Is(err, fs.ErrNotExist) {
			continue // forgotten since we listed the folder
		}
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	// By time (nanoseconds), not by ID: two snapshots in the same second have
	// IDs that differ only in their random suffix.
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Time.Equal(out[j].Time) {
			return out[i].Time.Before(out[j].Time)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// Load reads one snapshot by ID.
func Load(storeDir, id string) (Snapshot, error) {
	var s Snapshot
	if id == "" || strings.ContainsAny(id, `/\`) || id == "." || id == ".." {
		return s, fmt.Errorf("snapshot: bad id %q", id)
	}
	b, err := os.ReadFile(filepath.Join(storeDir, dirName, id+".json"))
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, fmt.Errorf("snapshot %s: %w", id, err)
	}
	return s, nil
}

// Latest returns the newest snapshot of root on client, if any. The same path
// on two machines is two different folders.
func Latest(storeDir, client, root string) (Snapshot, bool, error) {
	all, err := List(storeDir)
	if err != nil {
		return Snapshot{}, false, err
	}
	for i := len(all) - 1; i >= 0; i-- {
		if all[i].Client == client && all[i].Root == root {
			return all[i], true, nil
		}
	}
	return Snapshot{}, false, nil
}

// NewMarker returns GC's view of the snapshots in storeDir (store.Marker):
// every fingerprint they need, their manifest chunks and every file chunk
// listed in them. The second call covers only snapshots saved since the first.
// If any snapshot can't be read completely it fails: GC must never run on a
// partial mark, or it would delete data a snapshot still needs.
//
// count is the number of snapshots seen so far.
func NewMarker(st *store.Store, storeDir string) (mark store.Marker, count func() int) {
	seen := map[string]bool{}
	return func() (map[segment.Fingerprint]struct{}, error) {
		all, err := List(storeDir)
		if err != nil {
			return nil, err
		}
		live := map[segment.Fingerprint]struct{}{}
		for _, s := range all {
			if seen[s.ID] {
				continue
			}
			if err := addLive(st, s, live); err != nil {
				if _, lerr := Load(storeDir, s.ID); errors.Is(lerr, fs.ErrNotExist) {
					continue // forgotten while we were reading it
				}
				return nil, err
			}
			seen[s.ID] = true
		}
		return live, nil
	}, func() int { return len(seen) }
}

// LiveSet returns every fingerprint any snapshot needs, and how many snapshots
// there are.
func LiveSet(st *store.Store, storeDir string) (map[segment.Fingerprint]struct{}, int, error) {
	mark, count := NewMarker(st, storeDir)
	live, err := mark()
	return live, count(), err
}

func addLive(st *store.Store, s Snapshot, live map[segment.Fingerprint]struct{}) error {
	for _, h := range s.Manifest {
		var fp segment.Fingerprint
		if b, err := hex.DecodeString(h); err != nil || len(b) != len(fp) {
			return fmt.Errorf("snapshot %s: bad manifest fingerprint %q", s.ID, h)
		} else {
			copy(fp[:], b)
		}
		live[fp] = struct{}{}
	}
	mr, err := OpenManifest(st, s)
	if err != nil {
		return fmt.Errorf("snapshot %s: %w", s.ID, err)
	}
	for {
		e, err := mr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("snapshot %s: %w (refusing to GC on an incomplete mark)", s.ID, err)
		}
		for _, fp := range e.Chunks {
			live[fp] = struct{}{}
		}
	}
}

// Forget deletes snapshot files (not their data: GC does that).
func Forget(storeDir string, ids []string) error {
	dir := filepath.Join(storeDir, dirName)
	for _, id := range ids {
		if _, err := Load(storeDir, id); err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(dir, id+".json")); err != nil {
			return err
		}
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}
