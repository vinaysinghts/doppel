package api

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestCompareAndSame(t *testing.T) {
	e := setup(t)
	a, b := blob(1, 20_000), blob(2, 30_000)
	e.want(200, "", "POST", e.url+"/chunks", bulk(a, b))
	fa := File{Path: "a", Mode: 0o644, Size: 20_000, MTimeNs: 5, CTimeNs: 6, Inode: 7, Chunks: []string{sum(a)}}
	fb := File{Path: "d/b", Mode: 0o644, Size: 30_000, MTimeNs: 5, Chunks: []string{sum(b)}}
	empty := File{Path: "e", Mode: 0o600}
	var snap Snapshot
	json.Unmarshal(e.want(201, "", "POST", e.url+"/snapshots", ndjson(head, fa, fb, empty)), &snap)
	url := e.url + "/snapshots/" + snap.ID + "/compare"

	bare := func(f File, edit ...func(*File)) File {
		f.Chunks = nil
		for _, fn := range edit {
			fn(&f)
		}
		return f
	}
	for _, c := range []struct {
		name string
		list []any
		want string
	}{
		{"all the same", []any{bare(fa), bare(fb), bare(empty)}, "[]"},
		{"nothing to compare", nil, "[]"},
		{"some gone", []any{bare(fb)}, "[]"},
		{"new ones around", []any{bare(empty, func(f *File) { f.Path = "0" }), bare(fa), bare(empty, func(f *File) { f.Path = "b" }), bare(fb), bare(empty, func(f *File) { f.Path = "z" })}, "[0 2 4]"},
		{"size", []any{bare(fa, func(f *File) { f.Size++ })}, "[0]"},
		{"mtime", []any{bare(fa, func(f *File) { f.MTimeNs++ })}, "[0]"},
		{"ctime", []any{bare(fa, func(f *File) { f.CTimeNs++ })}, "[0]"},
		{"inode", []any{bare(fa, func(f *File) { f.Inode++ })}, "[0]"},
		{"mode", []any{bare(fa, func(f *File) { f.Mode = 0o600 })}, "[0]"},
	} {
		var got struct {
			Files   int
			Changed []int
		}
		json.Unmarshal(e.want(200, "", "POST", url, ndjson(c.list...)), &got)
		if got.Files != len(c.list) || fmt.Sprint(got.Changed) != c.want {
			t.Errorf("%s: %+v, want %s", c.name, got, c.want)
		}
	}
	e.want(400, "bad_request", "POST", url, ndjson(bare(fb), bare(fa)))
	e.want(404, "no_snapshot", "POST", e.url+"/snapshots/nope/compare", nil)

	// A snapshot made from the base holds the same chunks.
	same := func(f File) File { f.Same = true; return bare(f) }
	based := map[string]string{"root": "/data", "base": snap.ID}
	var next Snapshot
	json.Unmarshal(e.want(201, "", "POST", e.url+"/snapshots", ndjson(based, same(fa), same(fb))), &next)
	if next.Files != 2 || next.Bytes != 50_000 {
		t.Fatalf("%+v", next)
	}
	if got := e.want(200, "", "GET", e.url+"/snapshots/"+next.ID+"/files/d/b", nil); string(got) != string(b) {
		t.Fatal("content differs")
	}

	// The server doesn't take the client's word for it.
	other := same(fa)
	other.Size = 1
	withChunks := fa
	withChunks.Same = true
	for name, list := range map[string][]any{
		"no base":      {head, same(fa)},
		"not in base":  {based, File{Path: "zz", Same: true}},
		"not the same": {based, other},
		"both":         {based, withChunks},
	} {
		t.Run(name, func(t *testing.T) { e.want(400, "bad_request", "POST", e.url+"/snapshots", ndjson(list...)) })
	}
	e.want(404, "no_snapshot", "POST", e.url+"/snapshots", ndjson(map[string]string{"root": "/data", "base": "nope"}, same(fa)))
}
