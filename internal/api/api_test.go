package api

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vinaysinghts/doppel/internal/segment"
	"github.com/vinaysinghts/doppel/internal/shared"
	"github.com/vinaysinghts/doppel/internal/store"
)

type spec struct {
	Paths map[string]map[string]struct {
		Responses map[string]any `json:"responses"`
	} `json:"paths"`
}

func readSpec(t *testing.T) spec {
	t.Helper()
	var s spec
	if err := json.Unmarshal(Spec, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// The description and the server must list exactly the same operations.
func TestSpecMatchesRoutes(t *testing.T) {
	var want, got []string
	for p, ops := range readSpec(t).Paths {
		for m := range ops {
			want = append(want, strings.ToUpper(m)+" "+p)
		}
	}
	for _, r := range New(nil, nil).Routes() {
		got = append(got, r.Method+" "+strings.ReplaceAll(r.Path, "...}", "}"))
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(want, got) {
		t.Fatalf("openapi.json:\n%s\nroutes:\n%s", strings.Join(want, "\n"), strings.Join(got, "\n"))
	}
}

type env struct {
	t   *testing.T
	url string // of the store
	dir string
	set *shared.Stores
}

// setup serves one store. Every answer in every test is also checked against
// openapi.json: a status that isn't described there is a failure.
func setup(t *testing.T) env {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "st")
	st, _, err := store.Open(dir, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	set := shared.New(func(d string) (*store.Store, store.OpenReport, error) { return store.Open(d, store.Options{}) })
	sp := readSpec(t)
	mux := http.NewServeMux()
	for _, r := range New(set, func() []string { return []string{dir, dir + "-gone"} }).Routes() {
		doc := sp.Paths[strings.ReplaceAll(r.Path, "...}", "}")][strings.ToLower(r.Method)].Responses
		mux.HandleFunc(r.Method+" "+r.Path, func(w http.ResponseWriter, req *http.Request) {
			rec := httptest.NewRecorder()
			r.Handle(rec, req)
			if _, ok := doc[fmt.Sprint(rec.Code)]; !ok {
				t.Errorf("%s %s answered %d, which openapi.json doesn't mention", r.Method, r.Path, rec.Code)
			}
			for k, v := range rec.Header() {
				w.Header()[k] = v
			}
			w.WriteHeader(rec.Code)
			w.Write(rec.Body.Bytes())
		})
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(func() { srv.Close(); set.Close() })
	return env{t, srv.URL + "/v1/stores/" + StoreID(dir), dir, set}
}

func (e env) do(method, url string, body []byte, header ...string) (int, []byte, http.Header) {
	e.t.Helper()
	req, _ := http.NewRequest(method, url, bytes.NewReader(body))
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, b, res.Header
}

func (e env) want(status int, code, method, url string, body []byte) []byte {
	e.t.Helper()
	got, b, _ := e.do(method, url, body)
	var x Error
	json.Unmarshal(b, &x)
	if got != status || x.Code != code {
		e.t.Fatalf("%s %s: %d %q, want %d %q\n%s", method, url, got, x.Code, status, code, b)
	}
	return b
}

func sum(b []byte) string { fp := store.Fingerprint(b); return hex.EncodeToString(fp[:]) }

func blob(seed int64, n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

func ndjson(vs ...any) []byte {
	var b bytes.Buffer
	for _, v := range vs {
		json.NewEncoder(&b).Encode(v)
	}
	return b.Bytes()
}

var head = map[string]string{"root": "/data"}

func TestChunks(t *testing.T) {
	e := setup(t)
	a, b := blob(1, 20_000), blob(2, 30_000)
	ask, _ := json.Marshal(map[string]any{"chunks": []string{sum(a), sum(b)}})
	if got := e.want(200, "", "POST", e.url+"/chunks/missing", ask); !strings.Contains(string(got), sum(a)) {
		t.Fatalf("%s", got)
	}
	e.want(201, "", "PUT", e.url+"/chunks/"+sum(a), a)
	e.want(204, "", "PUT", e.url+"/chunks/"+sum(a), a) // a retry changes nothing
	if got := e.want(200, "", "POST", e.url+"/chunks/missing", ask); strings.Contains(string(got), sum(a)) || !strings.Contains(string(got), sum(b)) {
		t.Fatalf("%s", got)
	}
	if got := e.want(200, "", "GET", e.url+"/chunks/"+sum(a), nil); !bytes.Equal(got, a) {
		t.Fatal("chunk came back different")
	}
	e.want(400, "hash_mismatch", "PUT", e.url+"/chunks/"+sum(a), b)
	e.want(404, "no_chunk", "GET", e.url+"/chunks/"+sum(b), nil) // and was not stored
	e.want(400, "bad_request", "PUT", e.url+"/chunks/"+strings.ToUpper(sum(a)), a)
	e.want(400, "bad_request", "PUT", e.url+"/chunks/"+sum(nil), nil)
	e.want(413, "too_large", "PUT", e.url+"/chunks/"+sum(a), make([]byte, MaxChunk+1))
	e.want(400, "bad_request", "POST", e.url+"/chunks/missing", []byte("{"))
	e.want(404, "no_store", "GET", strings.Replace(e.url, StoreID(e.dir), "ffff", 1)+"/snapshots", nil)
	e.want(404, "no_store", "GET", strings.Replace(e.url, StoreID(e.dir), StoreID(e.dir+"-gone"), 1)+"/snapshots", nil)
}

func bulk(parts ...[]byte) (b []byte) {
	for _, p := range parts {
		b = append(binary.LittleEndian.AppendUint32(b, uint32(len(p))), p...)
	}
	return b
}

func TestBulk(t *testing.T) {
	e := setup(t)
	a, b := blob(1, 20_000), blob(2, 30_000)
	var got struct {
		Chunks []string
		Stored int
	}
	json.Unmarshal(e.want(200, "", "POST", e.url+"/chunks", bulk(a, b, a)), &got)
	if got.Stored != 2 || !slices.Equal(got.Chunks, []string{sum(a), sum(b), sum(a)}) {
		t.Fatalf("%+v", got)
	}
	whole := bulk(a, b)
	for _, bad := range [][]byte{whole[:len(whole)-1], whole[:2], {0, 0, 0, 0}, {255, 255, 255, 255, 1}} {
		e.want(400, "bad_request", "POST", e.url+"/chunks", bad)
	}
	e.want(413, "too_large", "POST", e.url+"/chunks", make([]byte, MaxBulk+1))
}

func TestSnapshotRoundTrip(t *testing.T) {
	e := setup(t)
	a, b := blob(1, 20_000), blob(2, 30_000)
	e.want(200, "", "POST", e.url+"/chunks", bulk(a, b))
	file := append(append([]byte{}, a...), b...)
	files := []any{head,
		File{Path: "dir/both", Mode: 0o640, Size: 50_000, MTimeNs: 1700000000_000000000, Chunks: []string{sum(a), sum(b)}},
		File{Path: "empty", Mode: 0o644},
		File{Path: "ünï cödé & more", Mode: 0o644, Size: 20_000, Chunks: []string{sum(a)}},
	}
	status, body, hdr := e.do("POST", e.url+"/snapshots", ndjson(files...))
	var snap Snapshot
	json.Unmarshal(body, &snap)
	if status != 201 || snap.Files != 3 || snap.Bytes != 70_000 || snap.Root != "/data" {
		t.Fatalf("%d %s", status, body)
	}
	one := strings.TrimSuffix(e.url, "/v1/stores/"+StoreID(e.dir)) + hdr.Get("Location")
	e.want(200, "", "GET", one, nil)

	if got := e.want(200, "", "GET", one+"/files/dir/both", nil); !bytes.Equal(got, file) {
		t.Fatal("file came back different")
	}
	if got := e.want(200, "", "GET", one+"/files/empty", nil); len(got) != 0 {
		t.Fatal("empty file isn't empty")
	}
	e.want(200, "", "GET", one+"/files/%C3%BCn%C3%AF%20c%C3%B6d%C3%A9%20&%20more", nil)
	e.want(404, "no_file", "GET", one+"/files/dir", nil)
	e.want(404, "no_snapshot", "GET", e.url+"/snapshots/nope", nil)

	// Ranges, across the border between the two chunks and at the edges.
	for _, r := range [][2]int{{0, 0}, {19_990, 20_010}, {20_000, 20_000}, {49_999, 49_999}, {100, 49_000}} {
		status, got, h := e.do("GET", one+"/files/dir/both", nil, "Range", fmt.Sprintf("bytes=%d-%d", r[0], r[1]))
		if status != 206 || !bytes.Equal(got, file[r[0]:r[1]+1]) {
			t.Errorf("range %v: %d, %d bytes", r, status, len(got))
		}
		if h.Get("Content-Disposition") != "attachment" {
			t.Error("a file from a backup could be shown as a page of ours")
		}
	}
	e.do("GET", one+"/files/dir/both", nil, "Range", "bytes=60000-")
	_, _, h := e.do("GET", one+"/files/dir/both", nil)
	if status, _, _ := e.do("GET", one+"/files/dir/both", nil, "If-None-Match", h.Get("ETag")); status != 304 {
		t.Errorf("unchanged file: %d", status)
	}

	// Pages.
	var seen []string
	for after := ""; ; {
		var p struct {
			Files []File
			Next  string
		}
		json.Unmarshal(e.want(200, "", "GET", e.url+"/snapshots/"+snap.ID+"/files?limit=2&chunks=true&after="+after, nil), &p)
		for _, f := range p.Files {
			seen = append(seen, f.Path)
		}
		if after = p.Next; after == "" {
			break
		}
	}
	if len(seen) != 3 {
		t.Errorf("pages gave %v", seen)
	}
	e.want(400, "bad_request", "GET", one+"/files?limit=0", nil)
}

func TestSnapshotRefusesBadLists(t *testing.T) {
	e := setup(t)
	a := blob(1, 20_000)
	e.want(201, "", "PUT", e.url+"/chunks/"+sum(a), a)
	ok := File{Path: "a", Size: 20_000, Chunks: []string{sum(a)}}
	with := func(fn func(*File)) File { f := ok; fn(&f); return f }
	for name, body := range map[string][]byte{
		"nothing":     nil,
		"no root":     ndjson(map[string]string{}),
		"escape":      ndjson(head, with(func(f *File) { f.Path = "../../etc/passwd" })),
		"absolute":    ndjson(head, with(func(f *File) { f.Path = "/etc/passwd" })),
		"not clean":   ndjson(head, with(func(f *File) { f.Path = "a//b" })),
		"empty path":  ndjson(head, with(func(f *File) { f.Path = "" })),
		"wrong size":  ndjson(head, with(func(f *File) { f.Size = 19_999 })),
		"setuid":      ndjson(head, with(func(f *File) { f.Mode = 0o4755 })),
		"twice":       ndjson(head, ok, ok),
		"not sorted":  ndjson(head, with(func(f *File) { f.Path = "b" }), ok),
		"cut short":   ndjson(head, ok)[:60],
		"wrong field": append(ndjson(head), []byte(`{"path":"a","evil":1}`)...),
	} {
		t.Run(name, func(t *testing.T) { e.want(400, "bad_request", "POST", e.url+"/snapshots", body) })
	}
	if got := e.want(200, "", "GET", e.url+"/snapshots", nil); !regexp.MustCompile(`"snapshots":\[\]`).Match(got) {
		t.Fatalf("a refused list left a snapshot: %s", got)
	}
}

// Between uploading chunks and creating the snapshot, nothing refers to them,
// so a garbage collection may remove them. The commit has to notice.
func TestGCBetweenUploadAndSnapshot(t *testing.T) {
	e := setup(t)
	a := blob(1, 20_000)
	e.want(201, "", "PUT", e.url+"/chunks/"+sum(a), a)
	h, err := e.set.Borrow(context.Background(), e.dir, shared.Collect, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Store.GC(context.Background(), func() (map[segment.Fingerprint]struct{}, error) { return nil, nil }, store.GCOptions{}); err != nil {
		t.Fatal(err)
	}
	h.Release()
	list := ndjson(head, File{Path: "a", Size: 20_000, Chunks: []string{sum(a)}})
	var x Error
	json.Unmarshal(e.want(409, "missing_chunks", "POST", e.url+"/snapshots", list), &x)
	if x.MissingCount != 1 || len(x.Missing) != 1 || x.Missing[0] != sum(a) {
		t.Fatalf("%+v", x)
	}
	e.want(201, "", "PUT", e.url+"/chunks/"+sum(a), a)
	e.want(201, "", "POST", e.url+"/snapshots", list)
}

func TestTooManyUploadsAreTurnedAway(t *testing.T) {
	s := New(nil, nil)
	for i := 0; i < maxUploads; i++ {
		s.uploads <- struct{}{}
	}
	start := time.Now()
	_, _, err := s.body(httptest.NewRecorder(), httptest.NewRequest("PUT", "/", strings.NewReader("x")), 10)
	w := httptest.NewRecorder()
	replyErr(w, err)
	if w.Code != 503 || w.Header().Get("Retry-After") == "" || time.Since(start) > 5*time.Second {
		t.Fatalf("%d after %s", w.Code, time.Since(start))
	}
}
