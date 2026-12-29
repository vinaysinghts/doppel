package snapshot

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/vinaysinghts/doppel/internal/chunk"
	"github.com/vinaysinghts/doppel/internal/manifest"
	"github.com/vinaysinghts/doppel/internal/store"
)

var params = chunk.Params{Min: 4 << 10, Avg: 16 << 10, Max: 128 << 10}

func TestSaveListLatest(t *testing.T) {
	dir := t.TempDir()
	t0 := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	for i, root := range []string{"/a", "/b", "/a"} {
		s := Snapshot{ID: NewID(t0.Add(time.Duration(i)*time.Minute), "0000"), Time: t0, Root: root, Files: i}
		if err := Save(dir, s); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(dir, dirName, "x.json.tmp"), []byte("{half"), 0o644) // crashed Save
	all, err := List(dir)
	if err != nil || len(all) != 3 { // before the same-second pair below
		t.Fatalf("List: %d snapshots, %v", len(all), err)
	}
	s, ok, err := Latest(dir, "", "/a")
	if err != nil || !ok || s.Files != 2 {
		t.Fatalf("Latest(/a) = %+v, %v, %v; want the third one", s, ok, err)
	}
	if _, ok, _ := Latest(dir, "", "/nope"); ok {
		t.Fatal("Latest found a snapshot for an unknown root")
	}
	// Same second, IDs whose random suffixes sort the "wrong" way: time decides.
	same := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	Save(dir, Snapshot{ID: NewID(same, "ffff"), Time: same, Root: "/c", Files: 1})
	Save(dir, Snapshot{ID: NewID(same, "0000"), Time: same.Add(time.Millisecond), Root: "/c", Files: 2})
	if s, _, _ := Latest(dir, "", "/c"); s.Files != 2 {
		t.Fatalf("Latest picked by ID suffix, not by time: %+v", s)
	}
	if _, err := Load(dir, "../../etc/passwd"); err == nil {
		t.Fatal("Load accepted a path as an ID")
	}
}

// A large manifest goes through the store as chunks and comes back intact;
// storing the same manifest again writes nothing new.
func TestManifestThroughStore(t *testing.T) {
	st, _, err := store.Open(t.TempDir(), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	entries := make([]manifest.Entry, 20000)
	for i := range entries {
		entries[i] = manifest.Entry{Path: filepath.ToSlash(filepath.Join("d", string(rune('a'+i%26)), time.Duration(i).String())),
			Size: int64(i), MTimeNs: int64(i)}
	}
	// paths must be sorted and unique
	sortEntries(entries)
	write := func() Snapshot {
		s := Snapshot{ID: "x"}
		if err := WriteManifest(st, params, &s, func(add func(manifest.Entry) error) error {
			for _, e := range entries {
				if err := add(e); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	s1 := write()
	if len(s1.Manifest) < 2 {
		t.Fatalf("manifest of %d bytes in only %d chunk(s)", s1.ManifestBytes, len(s1.Manifest))
	}
	before := st.Stats().Log.Appends
	s2 := write()
	if st.Stats().Log.Appends != before || len(s2.Manifest) != len(s1.Manifest) {
		t.Fatal("storing an identical manifest wrote new chunks")
	}
	mr, err := OpenManifest(st, s1)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for {
		e, err := mr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if e.Path != entries[n].Path {
			t.Fatalf("entry %d: %q, want %q", n, e.Path, entries[n].Path)
		}
		n++
	}
	if n != len(entries) {
		t.Fatalf("read back %d entries, want %d", n, len(entries))
	}
}

func sortEntries(es []manifest.Entry) {
	sort.Slice(es, func(i, j int) bool { return es[i].Path < es[j].Path })
}
