package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/vinaysinghts/doppel/internal/api"
	"github.com/vinaysinghts/doppel/internal/chunk"
	"github.com/vinaysinghts/doppel/internal/pool"
	"github.com/vinaysinghts/doppel/internal/scan"
	"github.com/vinaysinghts/doppel/internal/store"
	"github.com/vinaysinghts/doppel/internal/units"
)

// pushBatch is how much file data is collected before asking the server what
// it lacks. Bigger means fewer round trips; each worker holds one in memory.
const pushBatch = 4 << 20

// A server may be restarted in the middle of a push. These allow it about 40 s
// to come back, which is enough for a pod to be replaced.
const (
	maxTries = 14
	maxWait  = 5 * time.Second
)

// A machine that is gone says nothing: no goodbye, no error, only silence. Go's
// defaults notice after 9 probes, 15 s apart. These notice after about 11 s.
var keepAlive = net.KeepAliveConfig{Enable: true, Idle: 5 * time.Second, Interval: 2 * time.Second, Count: 3}

// quick limits one attempt of a request that the server answers at once. Probes
// aren't sent while data waits to be confirmed, so they alone don't suffice.
// The file lists have no such limit: a big one may take long.
var quick = 60 * time.Second

func newTransport() *http.Transport {
	d := &net.Dialer{Timeout: 5 * time.Second, KeepAliveConfig: keepAlive}
	return &http.Transport{DialContext: d.DialContext, MaxIdleConnsPerHost: 64}
}

// client talks to a doppel server.
type client struct {
	base string // http://host/v1/stores/ID
	http *http.Client
	auth string // Authorization header, or ""
	try  int    // attempts for one request

	requests, retries atomic.Int64
	sent, lists       atomic.Int64 // bytes of chunks, and of file names and dates
	fresh, freshBytes atomic.Int64 // chunks the store lacked
}

// do sends one request, and again if the server is busy or the connection
// broke. Every call made here can be repeated safely except the last one of a
// push, and that would only leave a second identical snapshot.
func (c *client) do(ctx context.Context, method, url, ctype string, body []byte, out any) error {
	for try := 0; ; try++ {
		c.requests.Add(1)
		once, cancel := ctx, func() {}
		if strings.Contains(url, "/chunks") {
			once, cancel = context.WithTimeout(ctx, quick)
		}
		req, err := http.NewRequestWithContext(once, method, url, bytes.NewReader(body))
		if err != nil {
			cancel()
			return err
		}
		req.Header.Set("X-Doppel", "push")
		if c.auth != "" {
			req.Header.Set("Authorization", c.auth)
		}
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		err = c.answer(req, out)
		cancel()
		var refused *api.Error
		if err == nil || ctx.Err() != nil || try+1 >= c.try || (errors.As(err, &refused) && refused.Code != "busy") {
			return err
		}
		c.retries.Add(1)
		// Double the wait each time, and add chance, so that many clients
		// turned away together don't all come back together.
		wait := min(time.Duration(200<<try)*time.Millisecond, maxWait)
		select {
		case <-time.After(wait/2 + rand.N(wait)):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (c *client) answer(req *http.Request, out any) error {
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		e := &api.Error{}
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		if json.Unmarshal(b, e) != nil || e.Code == "" {
			e = &api.Error{Code: "http", Message: fmt.Sprintf("%s: %.200s", res.Status, bytes.TrimSpace(b))}
			if res.StatusCode >= 500 {
				e.Code = "busy" // e.g. a proxy in between: worth another try
			}
		}
		return e
	}
	if out == nil {
		_, err = io.Copy(io.Discard, res.Body)
		return err
	}
	return json.NewDecoder(res.Body).Decode(out)
}

// findStore turns what the user typed, an ID or a folder, into an ID.
func findStore(ctx context.Context, server, auth, want string) (*client, error) {
	u, err := url.Parse(server)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("-server %q is not an http:// address", server)
	}
	c := &client{try: 1, auth: auth, http: &http.Client{Transport: newTransport()}}
	var all struct{ Stores []api.Store }
	base := strings.TrimSuffix(server, "/") + "/v1/stores"
	if err := c.do(ctx, "GET", base, "", nil, &all); err != nil {
		return nil, fmt.Errorf("asking %s for its stores: %w", server, err)
	}
	var names []string
	for _, s := range all.Stores {
		if s.ID == want || s.Path == want {
			c.base, c.try = base+"/"+s.ID, maxTries
			return c, nil
		}
		names = append(names, fmt.Sprintf("  %s  %s", s.ID, s.Path))
	}
	return nil, fmt.Errorf("the server has no store %q. It has:\n%s", want, strings.Join(names, "\n"))
}

type pushed struct {
	idx  int
	file api.File
	err  error
}

// push backs up a folder through a server's API: only chunks the store lacks
// travel over the network.
func push(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("push", flag.ContinueOnError)
	fl.SetOutput(stderr)
	server := fl.String("server", "http://127.0.0.1:7420", "address of doppel serve")
	to := fl.String("store", "", "the server's store: its ID or folder")
	full := fl.Bool("full", false, "read every file, even ones unchanged since the last snapshot")
	tokenPath := fl.String("token-file", os.Getenv("DOPPEL_TOKEN_FILE"), "file with the server's token, if it wants one (or set DOPPEL_TOKEN_FILE)")
	workers := fl.Int("workers", 0, "files sent at once (0 = one per CPU)")
	every := fl.Duration("progress", 5*time.Second, "log progress this often (0 = off)")
	lf := addLogFlags(fl)
	if err := fl.Parse(args); err != nil || *to == "" || fl.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: doppel push [-server URL] [-token-file FILE] [-full] -store ID|DIR PATH")
		return 2
	}
	die := func(err error) int {
		if ctx.Err() != nil {
			fmt.Fprintln(stderr, "doppel: interrupted; no snapshot made. Chunks already sent are kept: run it again to finish.")
			return 130
		}
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	root, err := filepath.Abs(fl.Arg(0))
	if err != nil {
		return die(err)
	}
	if strings.HasPrefix(*to, "/") || strings.HasPrefix(*to, "~") || strings.HasPrefix(*to, ".") {
		if *to, err = filepath.Abs(*to); err != nil {
			return die(err)
		}
	}
	auth := ""
	if *tokenPath != "" {
		t, err := readToken(*tokenPath)
		if err != nil {
			return die(err)
		}
		auth = "Bearer " + t
	}
	logger, closeLog, err := lf.newLogger(stderr, "push")
	if err != nil {
		return die(err)
	}
	defer closeLog()
	start := time.Now()
	c, err := findStore(ctx, *server, auth, *to)
	if err != nil {
		return die(err)
	}
	logger.Info("ingest started", "store", *to, "root", root, "server", *server)
	walk, err := scan.Walk(root, scan.Options{})
	if err != nil {
		return die(err)
	}
	for _, e := range walk.Errors {
		logger.Warn("walk error", "err", e)
	}
	rootIsFile := len(walk.Files) == 1 && walk.Files[0].Path == root
	jobs := make([]job, 0, len(walk.Files))
	for _, f := range walk.Files {
		rel, err := relPath(root, rootIsFile, f.Path)
		if err != nil {
			return die(err)
		}
		jobs = append(jobs, job{rel: rel, file: f})
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].rel < jobs[j].rel })
	for i := range jobs {
		jobs[i].idx = i
	}

	params := chunk.Params{Min: 4 << 10, Avg: 16 << 10, Max: 128 << 10} // the same cuts as ingest, or nothing would match
	var snap api.Snapshot
	var errs []error
	var read int64
	var todo []job
	for round := 1; ; round++ {
		files := make([]*api.File, len(jobs))
		errs, read = nil, 0
		base := ""
		todo = jobs
		if !*full {
			if base, todo, err = c.changed(ctx, root, jobs); err != nil {
				return die(err)
			}
			for _, j := range jobs { // overwritten below for those that changed
				f := describe(j)
				f.Same = true
				files[j.idx] = &f
			}
			for _, j := range todo {
				files[j.idx] = nil
			}
		}
		var todoBytes int64
		for _, j := range todo {
			todoBytes += j.file.Size
		}
		logger.Info("walk done", "files", len(jobs), "to_read", len(todo), "round", round)
		var doneFiles, doneBytes atomic.Int64
		stopProgress := repeatedly(*every, func() {
			logger.Info("progress", slog.Group("raw", "files_done", doneFiles.Load(), "files_total", len(todo),
				"bytes_done", doneBytes.Load(), "bytes_total", todoBytes, "bytes_new", c.freshBytes.Load()))
		})
		err := pool.Run(ctx, todo, *workers, func() func(context.Context, job) pushed {
			sp, _ := chunk.NewFastCDC(params)
			return func(ctx context.Context, j job) pushed {
				f, err := c.sendFile(ctx, sp, j)
				return pushed{idx: j.idx, file: f, err: err}
			}
		}, func(p pushed) {
			if p.err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", jobs[p.idx].rel, p.err))
				return
			}
			files[p.idx] = &p.file
			read += p.file.Size
			doneFiles.Add(1)
			doneBytes.Add(p.file.Size)
		})
		stopProgress()
		if err != nil {
			return die(err)
		}
		for _, e := range errs {
			var broken serverError
			if errors.As(e, &broken) {
				return die(e)
			}
		}
		logger.Info("files read", "files", len(todo)-len(errs))
		var list bytes.Buffer
		enc := json.NewEncoder(&list)
		enc.Encode(map[string]string{"root": root, "chunking": "fastcdc 4/16/128 KiB", "base": base})
		for _, f := range files {
			if f != nil {
				enc.Encode(f)
			}
		}
		c.lists.Add(int64(list.Len()))
		err = c.do(ctx, "POST", c.base+"/snapshots", "application/x-ndjson", list.Bytes(), &snap)
		var refused *api.Error
		if errors.As(err, &refused) && refused.Code == "missing_chunks" && round < 3 {
			// A garbage collection ran after we asked. Asking again names the
			// files that need the missing chunks, and exactly those are sent.
			fmt.Fprintf(stdout, "%d chunks were garbage collected meanwhile; sending them again\n", refused.MissingCount)
			continue
		}
		if errors.As(err, &refused) && refused.Code == "no_snapshot" && round < 3 {
			continue // the base was forgotten meanwhile: compare with another
		}
		if err != nil {
			return die(err)
		}
		break
	}
	took := time.Since(start)
	sent := c.sent.Load()
	fmt.Fprintf(stdout, "%d files, %s in %s\n", snap.Files, units.Bytes(snap.Bytes), took.Round(time.Millisecond))
	fmt.Fprintf(stdout, "unchanged since the last snapshot, not opened: %d files\nread: %d files, %s\n", len(jobs)-len(todo), len(todo), units.Bytes(read))
	fmt.Fprintf(stdout, "sent %s of chunks and %s of file lists in %d requests (%d retries)", units.Bytes(sent), units.Bytes(c.lists.Load()), c.requests.Load(), c.retries.Load())
	if read > 0 {
		fmt.Fprintf(stdout, "; %.1f%% of what was read didn't have to travel", 100*max(0, 1-float64(sent)/float64(read)))
	}
	fmt.Fprintf(stdout, "\nsnapshot: %s (%d files)\n", snap.ID, snap.Files)
	logger.Info("ingest finished", "files", snap.Files, "read", len(todo), "skipped", len(jobs)-len(todo), "bytes_read", read,
		"new_bytes", c.freshBytes.Load(), "new_chunks", c.fresh.Load(), "sent_bytes", sent, "list_bytes", c.lists.Load(),
		"requests", c.requests.Load(), "retries", c.retries.Load(), "snapshot", snap.ID, "errors", len(errs)+len(walk.Errors), "took", took.Round(time.Millisecond))
	for _, e := range errs {
		fmt.Fprintf(stderr, "error: not in the snapshot: %v\n", e)
	}
	if len(errs)+len(walk.Errors) > 0 {
		return 1
	}
	return 0
}

// repeatedly calls fn at an interval, until stop; not at all if d is 0.
func repeatedly(d time.Duration, fn func()) (stop func()) {
	if d <= 0 {
		return func() {}
	}
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(d)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				fn()
			case <-quit:
				return
			}
		}
	}()
	return func() { close(quit); <-done }
}

func describe(j job) api.File {
	size, mt, ct, ino := j.file.State.Fields()
	return api.File{Path: j.rel, Mode: uint32(j.file.Mode.Perm()), Size: size, MTimeNs: mt, CTimeNs: ct, Inode: ino}
}

// changed asks the server which files differ from the newest snapshot of root.
// Without such a snapshot, base is "" and every file has to be read.
func (c *client) changed(ctx context.Context, root string, jobs []job) (base string, todo []job, err error) {
	var all struct{ Snapshots []api.Snapshot }
	if err := c.do(ctx, "GET", c.base+"/snapshots?root="+url.QueryEscape(root), "", nil, &all); err != nil {
		return "", nil, err
	}
	if len(all.Snapshots) == 0 {
		return "", jobs, nil
	}
	base = all.Snapshots[0].ID // newest first
	var list bytes.Buffer
	enc := json.NewEncoder(&list)
	for _, j := range jobs {
		enc.Encode(describe(j))
	}
	var got struct {
		Files   int
		Changed []int
	}
	c.lists.Add(int64(list.Len()))
	err = c.do(ctx, "POST", c.base+"/snapshots/"+base+"/compare", "application/x-ndjson", list.Bytes(), &got)
	var refused *api.Error
	if errors.As(err, &refused) && refused.Code != "busy" {
		return "", jobs, nil // forgotten, or damaged: reading everything always works
	}
	if err != nil {
		return "", nil, err
	}
	if got.Files != len(jobs) {
		return "", nil, fmt.Errorf("the server compared %d files, but %d were sent", got.Files, len(jobs))
	}
	for _, i := range got.Changed {
		if i < 0 || i >= len(jobs) {
			return "", nil, fmt.Errorf("the server named file %d of %d", i, len(jobs))
		}
		todo = append(todo, jobs[i])
	}
	return base, todo, nil
}

// serverError marks a failure of the server or the network, which ends the
// push. Any other error concerns one file, which is left out and reported.
type serverError struct{ error }

func (e serverError) Unwrap() error { return e.error }

// sendFile cuts one file into chunks and sends those the store lacks.
func (c *client) sendFile(ctx context.Context, sp *chunk.Splitter, j job) (api.File, error) {
	f := describe(j)
	in, err := scan.OpenStable(j.file)
	if err != nil {
		return f, err
	}
	defer in.Close()
	var names []string // of the chunks in this batch, each once
	data := map[string][]byte{}
	var held int
	flush := func() error {
		if len(names) == 0 {
			return nil
		}
		ask, _ := json.Marshal(map[string]any{"chunks": names})
		var lack struct{ Missing []string }
		if err := c.do(ctx, "POST", c.base+"/chunks/missing", "application/json", ask, &lack); err != nil {
			return serverError{err}
		}
		if len(lack.Missing) > 0 {
			var body []byte
			for _, n := range lack.Missing {
				body = binary.LittleEndian.AppendUint32(body, uint32(len(data[n])))
				body = append(body, data[n]...)
			}
			var got struct{ Chunks []string }
			if err := c.do(ctx, "POST", c.base+"/chunks", "application/octet-stream", body, &got); err != nil {
				return serverError{err}
			}
			if strings.Join(got.Chunks, " ") != strings.Join(lack.Missing, " ") {
				return serverError{errors.New("the server stored something else than was sent: data was damaged on the way")}
			}
			c.sent.Add(int64(len(body)))
			c.fresh.Add(int64(len(lack.Missing)))
			c.freshBytes.Add(int64(len(body) - 4*len(lack.Missing))) // each has its length in front
		}
		names, held = names[:0], 0
		clear(data)
		return nil
	}
	n, err := sp.Split(in, func(ch chunk.Chunk) error {
		fp := store.Fingerprint(ch.Data)
		name := hex.EncodeToString(fp[:])
		f.Chunks = append(f.Chunks, name)
		if _, dup := data[name]; !dup {
			names = append(names, name)
			data[name] = bytes.Clone(ch.Data)
			held += len(ch.Data)
		}
		if held >= pushBatch {
			return flush()
		}
		return nil
	})
	if err == nil {
		err = flush()
	}
	if err != nil {
		return f, err
	}
	return f, in.Check(n)
}
