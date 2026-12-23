package api

import (
	"encoding/json"
	"testing"
)

func TestLookInside(t *testing.T) {
	e := setup(t)
	a, b := blob(1, 20_000), blob(2, 30_000)
	e.want(200, "", "POST", e.url+"/chunks", bulk(a, b))
	var ids []string
	for range 2 {
		var snap Snapshot
		json.Unmarshal(e.want(201, "", "POST", e.url+"/snapshots", ndjson(head,
			File{Path: "a b/deep/x", Size: 20_000, Chunks: []string{sum(a)}},
			File{Path: "a b/twice", Size: 70_000, Chunks: []string{sum(a), sum(b), sum(a)}},
			File{Path: "a-file", Size: 30_000, Chunks: []string{sum(b)}},
		)), &snap)
		ids = append(ids, snap.ID)
	}
	snap := e.url + "/snapshots/" + ids[0]

	var tr struct {
		Entries      []Entry
		Count, Files int
		Size         int64
	}
	json.Unmarshal(e.want(200, "", "GET", snap+"/tree", nil), &tr)
	if tr.Files != 3 || tr.Size != 120_000 || len(tr.Entries) != 2 || tr.Entries[0] != (Entry{Name: "a b", Dir: true, Files: 2, Size: 90_000}) {
		t.Errorf("top: %+v", tr)
	}
	json.Unmarshal(e.want(200, "", "GET", snap+"/tree?path=a%20b/", nil), &tr)
	if tr.Count != 2 || !tr.Entries[0].Dir || tr.Entries[0].Name != "deep" || tr.Entries[1].Name != "twice" {
		t.Errorf("folder: %+v", tr)
	}
	e.want(404, "no_file", "GET", snap+"/tree?path=nope", nil)
	e.want(404, "no_file", "GET", snap+"/tree?path=a-file", nil) // a file, not a folder
	e.want(400, "bad_request", "GET", snap+"/tree?path=../x", nil)

	var lay struct {
		Chunks                     []Piece
		Count, Different, Segments int
	}
	json.Unmarshal(e.want(200, "", "GET", snap+"/layout/a%20b/twice", nil), &lay)
	if lay.Count != 3 || lay.Different != 2 || lay.Segments != 1 || lay.Chunks[0].Repeat || !lay.Chunks[2].Repeat || lay.Chunks[1].Size != 30_000 || lay.Chunks[1].Segment == 0 {
		t.Errorf("layout: %+v", lay)
	}
	e.want(404, "no_file", "GET", snap+"/layout/nope", nil)

	var us struct {
		Users []User
		Count int
	}
	json.Unmarshal(e.want(200, "", "GET", e.url+"/chunks/"+sum(b)+"/users", nil), &us)
	if us.Count != 4 || us.Users[0].Snapshot != ids[1] || us.Users[0].Path != "a b/twice" || us.Users[1].Path != "a-file" {
		t.Errorf("users: %+v", us)
	}
	e.want(404, "no_chunk", "GET", e.url+"/chunks/"+sum([]byte("x"))+"/users", nil)

	var sg struct{ Segments []Segment }
	json.Unmarshal(e.want(200, "", "GET", e.url+"/segments", nil), &sg)
	if len(sg.Segments) != 1 || !sg.Segments[0].Active || sg.Segments[0].Used != sg.Segments[0].Size || sg.Segments[0].Chunks < 3 {
		t.Errorf("segments: %+v", sg)
	}
}
