package main

import (
	"cmp"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/vinaysinghts/doppel/internal/api"
	"github.com/vinaysinghts/doppel/internal/clients"
	"github.com/vinaysinghts/doppel/internal/jobs"
	"github.com/vinaysinghts/doppel/internal/practice"
	"github.com/vinaysinghts/doppel/internal/shared"
	"github.com/vinaysinghts/doppel/internal/snapshot"
	"github.com/vinaysinghts/doppel/internal/store"
)

//go:embed web
var webFiles embed.FS

// serve runs the web UI: a job queue around the other commands (ADR 0016).
func serve(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("serve", flag.ContinueOnError)
	fl.SetOutput(stderr)
	addr := fl.String("addr", "127.0.0.1:7420", "address to listen on; other than this machine only with -token-file")
	stateDir := fl.String("state", "", "folder for job history (default: doppel in your user config folder)")
	storeDir := fl.String("store", "", "also list this store; the UI remembers it from then on")
	metricsAddr := fl.String("metrics-addr", "", "also serve /metrics, and nothing else, on this address; needed when Prometheus runs in a container")
	tokenPath := fl.String("token-file", "", "file with a token that every request must bring; needed to listen for other machines")
	create := fl.Bool("create-store", false, "make -store if it doesn't exist yet")
	practiceMode := fl.Bool("practice", false, "offer test data, damage and faults in the UI and the API; they only work on test data")
	if err := fl.Parse(args); err != nil || fl.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: doppel serve [-practice] [-addr 127.0.0.1:7420] [-token-file FILE] [-store DIR [-create-store]] [-state DIR] [-metrics-addr 127.0.0.1:7421]")
		return 2
	}
	host, _, err := net.SplitHostPort(*addr)
	if err != nil || (!isLoopback(host) && *tokenPath == "") {
		// The UI can read and overwrite any file this user can.
		fmt.Fprintf(stderr, "doppel: -addr %s: without -token-file only 127.0.0.1, ::1 or localhost is allowed, because anyone who can reach the UI could use it\n", *addr)
		return 2
	}
	var token *tokenFile
	if *tokenPath != "" {
		t, err := readToken(*tokenPath)
		if err != nil {
			fmt.Fprintf(stderr, "doppel: %v\n", err)
			return 2
		}
		token = &tokenFile{path: *tokenPath, token: t, checked: time.Now()}
	}
	if *stateDir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			fmt.Fprintf(stderr, "doppel: %v (use -state DIR)\n", err)
			return 1
		}
		*stateDir = filepath.Join(base, "doppel")
	}
	// Jobs and API requests share one open store per folder (ADR 0020).
	// The server's own problems go to the terminal and the log file.
	logger, _, err := (&logFlags{level: "warn", format: "text"}).newLogger(stderr, "serve")
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	stores := shared.New(openShared(logger))
	m, hub, err := newManager(*stateDir, stores)
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	if *storeDir != "" {
		p, err := cleanPath(*storeDir)
		if err != nil {
			fmt.Fprintf(stderr, "doppel: %v\n", err)
			return 2
		}
		if *create && !store.Exists(p) {
			h, err := stores.Borrow(ctx, p, shared.Together, 0)
			if err != nil {
				fmt.Fprintf(stderr, "doppel: %v\n", err)
				return 1
			}
			h.Release()
			fmt.Fprintf(stdout, "new store: %s\n", p)
		}
		m.AddStore(p)
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	mt := newServerMetrics(m)
	mt.trend = newTrend(trendPath(*stateDir), time.Now())
	go mt.trend.watch(ctx, m, mt.jobDone)
	var metricsSrv *http.Server
	if *metricsAddr != "" {
		mln, err := net.Listen("tcp", *metricsAddr)
		if err != nil {
			ln.Close()
			fmt.Fprintf(stderr, "doppel: %v\n", err)
			return 1
		}
		mux := http.NewServeMux()
		mux.Handle("GET /metrics", mt.handler())
		metricsSrv = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go metricsSrv.Serve(mln)
		fmt.Fprintf(stdout, "metrics: http://%s/metrics (anyone who can reach this address can read folder names and sizes)\n", mln.Addr())
	}
	var stopping atomic.Bool
	srv := &http.Server{Handler: withProbes(&stopping, protect(mt, token, hub, newHandler(m, mt, stores, hub, *practiceMode))), ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelError), ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(ln)
	fmt.Fprintf(stdout, "doppel UI: http://%s\njob history: %s\nCtrl-C stops the server and any running job\n", ln.Addr(), *stateDir)
	<-ctx.Done()
	// Stop in this order: no new work, end jobs, let requests finish, close the
	// stores. What isn't finished is safe too, only slower to pick up again.
	fmt.Fprintln(stdout, "stopping...")
	stopping.Store(true)
	m.Close()
	hub.Close() // agents wait in long requests, which Shutdown would wait for
	stopCtx, cancel := context.WithTimeout(context.Background(), stopWait)
	defer cancel()
	srv.Shutdown(stopCtx)
	if metricsSrv != nil {
		metricsSrv.Shutdown(stopCtx)
	}
	stores.Close()
	fmt.Fprintln(stdout, "stopped")
	return 0
}

// newManager makes the job queue and the list of clients. Jobs hand work to
// clients, and a client that comes or goes is news for the browsers.
func newManager(stateDir string, stores *shared.Stores) (*jobs.Manager, *clients.Hub, error) {
	var hub *clients.Hub
	m, err := jobs.New(stateDir, func(ctx context.Context, args []string, stdout, stderr io.Writer) int {
		return run(clients.With(shared.With(ctx, stores), hub), args, stdout, stderr)
	})
	if err != nil {
		return nil, nil, err
	}
	hub, err = clients.Open(filepath.Join(stateDir, "clients.json"), clients.DefaultTiming, func() { go m.Changed() })
	return m, hub, err
}

// stopWait is how long requests may take to finish at the end. Kubernetes
// kills a pod after its grace period, 60 s in our chart.
const stopWait = 20 * time.Second

// withProbes answers the two questions Kubernetes asks, without a token,
// because it has none. They say nothing about the data.
//
//   - /healthz: is the process able to answer at all? If not, restart it.
//   - /readyz: should it get requests? Not while it stops.
//
// Neither looks at the stores. A restart doesn't repair a full or unplugged
// disk, it would only add an outage.
func withProbes(stopping *atomic.Bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/healthz", r.URL.Path == "/readyz" && !stopping.Load():
			fmt.Fprintln(w, "ok")
		case r.URL.Path == "/readyz":
			http.Error(w, "stopping", http.StatusServiceUnavailable)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

// protect keeps strangers out: by token if there is one, else by accepting
// this machine only. Refused requests are counted too: many of them mean that
// someone is trying.
func protect(mt *serverMetrics, token *tokenFile, hub *clients.Hub, h http.Handler) http.Handler {
	users := guard(true, h)
	if token != nil {
		// The token already stops DNS rebinding: a browser sends a password only to
		// the site it was typed in for. So the server may have any name.
		users = requireToken(token, guard(false, h))
	}
	return mt.measure(admitClients(hub, guard(false, h), users))
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// guard keeps other web pages out. A page on any site can send requests to
// 127.0.0.1 from the user's browser, so:
//   - with localOnly, Host must name this machine (stops DNS rebinding: evil.com
//     resolving here);
//   - anything that changes state needs a custom header, which a foreign page
//     can't send without a CORS preflight, and we never answer one.
func guard(localOnly bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if localOnly && !isLoopback(strings.Trim(host, "[]")) {
			http.Error(w, "unknown host", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("X-Doppel") == "" {
			http.Error(w, "missing X-Doppel header", http.StatusForbidden)
			return
		}
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

const eventsRoute = "GET /api/events"

func newHandler(m *jobs.Manager, mt *serverMetrics, stores *shared.Stores, hub *clients.Hub, practiceMode bool) http.Handler {
	web, _ := fs.Sub(webFiles, "web")
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(web))
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		st := readState(m)
		st.Practice = practiceMode
		st.Clients = hub.List()
		if a, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
			st.Listen = a.String()
		}
		st.Host, _ = os.Hostname()
		st.Health = checkHealth(st, time.Now(), fsyncWait.Quantile(0.99))
		reply(w, 200, st)
	})
	mux.HandleFunc("GET /api/runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		run, err := m.Get(r.PathValue("id"))
		if err != nil {
			replyErr(w, err)
			return
		}
		reply(w, 200, run)
	})
	mux.HandleFunc("POST /api/runs", func(w http.ResponseWriter, r *http.Request) {
		var req runRequest
		if !decode(w, r, &req) {
			return
		}
		if (req.Kind == jobs.Testdata || req.Kind == jobs.Damage) && !practiceMode {
			replyErr(w, badRequest{errors.New("start the server with doppel serve -practice to use this")})
			return
		}
		spec, err := req.spec(hub)
		if err != nil {
			replyErr(w, badRequest{err})
			return
		}
		run, err := m.Submit(spec)
		if err != nil {
			replyErr(w, err)
			return
		}
		reply(w, http.StatusAccepted, run)
	})
	mux.HandleFunc("POST /api/runs/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		if err := m.Cancel(r.PathValue("id")); err != nil {
			replyErr(w, err)
			return
		}
		reply(w, http.StatusAccepted, struct{}{})
	})
	mux.HandleFunc("POST /api/stores", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Path string }
		if !decode(w, r, &req) {
			return
		}
		p, err := cleanPath(req.Path)
		if err == nil {
			if _, uerr := store.ReadUsage(p); uerr != nil {
				err = fmt.Errorf("%s is not a doppel store. To create one, back up a folder into it", p)
			}
		}
		if err != nil {
			replyErr(w, badRequest{err})
			return
		}
		m.AddStore(p)
		reply(w, 200, struct{}{})
	})
	mux.HandleFunc("DELETE /api/stores", func(w http.ResponseWriter, r *http.Request) {
		m.RemoveStore(r.URL.Query().Get("path"))
		reply(w, 200, struct{}{})
	})
	mux.HandleFunc("GET /api/folders", listFolders)
	mux.HandleFunc("GET /api/browse", func(w http.ResponseWriter, r *http.Request) { browse(hub, w, r) })
	mux.HandleFunc("POST /api/clients", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Name string }
		if !decode(w, r, &req) {
			return
		}
		token, err := hub.Add(req.Name)
		if err != nil {
			replyErr(w, badRequest{err})
			return
		}
		reply(w, http.StatusCreated, map[string]string{"name": req.Name, "token": token})
	})
	mux.HandleFunc("DELETE /api/clients/{name}", func(w http.ResponseWriter, r *http.Request) {
		if err := hub.Remove(r.PathValue("name")); err != nil {
			replyErr(w, badRequest{err})
			return
		}
		reply(w, 200, struct{}{})
	})
	mux.HandleFunc("GET /api/trend", func(w http.ResponseWriter, r *http.Request) {
		out := []trendPoint{}
		if mt.trend != nil {
			out = mt.trend.of(r.URL.Query().Get("store"))
		}
		reply(w, 200, out)
	})
	mux.HandleFunc("POST /api/reminder", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Client, Source, Store string
			Off                   bool
		}
		if decode(w, r, &req) {
			m.Mute(jobs.Plan{Client: req.Client, Source: req.Source, Store: req.Store}, req.Off)
			reply(w, 200, struct{}{})
		}
	})
	serveLogs(mux, func() []string { s, _ := m.Config(); return s })
	mux.HandleFunc(eventsRoute, func(w http.ResponseWriter, r *http.Request) { events(m, w, r) })
	v1 := api.New(stores, func() []string { s, _ := m.Config(); return s })
	v1.Practice, v1.Clients = practiceMode, hub
	for _, rt := range v1.Routes() {
		mux.HandleFunc(rt.Method+" "+rt.Path, rt.Handle)
	}
	mux.Handle("GET /metrics", mt.handler())
	return mux
}

// pingEvery must be well below QUIET in app.js.
const pingEvery = 5 * time.Second

// events streams job updates as server-sent events: one-way, plain HTTP, and
// the browser reconnects by itself.
func events(m *jobs.Manager, w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	ch, stop := m.Subscribe()
	defer stop()
	w.Header().Set("Content-Type", "text/event-stream")
	// Ask proxies to pass everything on at once. Not all of them do.
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	fmt.Fprint(w, "retry: 1000\nevent: hello\ndata: {}\n\n")
	rc.Flush()
	// An event, not a comment, so that the page sees it: silence tells it that the
	// stream is broken. Also how we notice a closed tab when nothing happens.
	ping := time.NewTicker(pingEvery)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			fmt.Fprint(w, "event: ping\ndata: {}\n\n")
		case e, ok := <-ch:
			if !ok {
				return // too slow: the browser reconnects and re-fetches
			}
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e.Type, e.Data) // JSON has no raw newlines
		}
		if rc.Flush() != nil {
			return
		}
	}
}

type badRequest struct{ error }

func replyErr(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	var br badRequest
	switch {
	case errors.As(err, &br):
		code = http.StatusBadRequest
	case errors.Is(err, jobs.ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, jobs.ErrDuplicate), errors.Is(err, jobs.ErrCantStop), errors.Is(err, jobs.ErrFinished):
		code = http.StatusConflict
	case errors.Is(err, jobs.ErrClosing):
		code = http.StatusServiceUnavailable
	}
	reply(w, code, map[string]string{"error": err.Error()})
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		replyErr(w, badRequest{err})
		return false
	}
	return true
}

// cleanPath makes p absolute and expands a leading "~". A relative path is
// refused: relative to what would be a guess.
func cleanPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(home, p[1:])
	}
	if p == "" {
		return "", errors.New("enter a folder path")
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("%q is not a full path; start with / or ~/", p)
	}
	return filepath.Clean(p), nil
}

// inside reports whether p is dir or below it, following symlinks where the
// paths exist.
func inside(p, dir string) bool {
	real := func(x string) string {
		for rest := ""; ; {
			if r, err := filepath.EvalSymlinks(x); err == nil {
				return filepath.Join(r, rest)
			}
			if filepath.Dir(x) == x {
				return filepath.Join(x, rest)
			}
			rest = filepath.Join(filepath.Base(x), rest)
			x = filepath.Dir(x)
		}
	}
	rel, err := filepath.Rel(real(dir), real(p))
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

type runRequest struct {
	jobs.Spec
	Original bool `json:"original"` // restore to where the snapshot was taken
}

// spec validates a request and fills in what the command needs.
func (q runRequest) spec(hub *clients.Hub) (jobs.Spec, error) {
	s := q.Spec
	var err error
	if s.Kind != jobs.Ingest {
		s.Client = "" // set below, if a snapshot has one
	}
	if s.Kind == jobs.Testdata {
		s.Store = ""
		if s.Source, err = cleanPath(s.Source); err != nil {
			return s, fmt.Errorf("folder: %w", err)
		}
		if s.Change < 0 || s.Change > 100 {
			return s, errors.New("change between 1 and 100% of the files")
		}
		size := s.Size
		if s.Add != "" {
			size = s.Add
		}
		if n, err := parseSize(size); s.Change == 0 && (err != nil || n > 20<<30) {
			return s, errors.New("the size must be like 200MiB, and at most 20GiB")
		}
		if s.Change > 0 || s.Add != "" {
			if !practice.Folder(s.Source) {
				return s, fmt.Errorf("%s was not made as test data, so it is not changed", s.Source)
			}
			return s, nil
		}
		// Make the folder now, so that a backup of it can be queued right behind.
		if err := os.MkdirAll(s.Source, 0o755); err != nil {
			return s, err
		}
		if old, err := os.ReadDir(s.Source); err != nil || len(old) > 0 {
			return s, fmt.Errorf("%s already has files in it. Pick a new folder", s.Source)
		}
		return s, nil
	}
	if s.Store, err = cleanPath(s.Store); err != nil {
		return s, fmt.Errorf("store: %w", err)
	}
	if s.Kind != jobs.Ingest {
		if _, err := store.ReadUsage(s.Store); err != nil {
			return s, fmt.Errorf("%s is not a doppel store", s.Store)
		}
	}
	var snap snapshot.Snapshot
	if s.Kind == jobs.Restore || s.Kind == jobs.Forget {
		if snap, err = snapshot.Load(s.Store, s.Snapshot); err != nil {
			return s, fmt.Errorf("snapshot %q is not in this store", s.Snapshot)
		}
		s.Client, s.Source = snap.Client, snap.Root
	}
	switch s.Kind {
	case jobs.Ingest:
		if s.Client != "" {
			if s.Source, err = clientPath(hub, s.Client, s.Source); err != nil {
				return s, err
			}
		} else if s.Source, err = cleanPath(s.Source); err != nil {
			return s, fmt.Errorf("source: %w", err)
		}
		c, _ := hub.Get(s.Client)
		host, _ := os.Hostname()
		here := s.Client == "" || c.Host == host // an agent may run beside the server
		if st, err := os.Stat(s.Source); !here {
			// The agent looks at the folder: we can't.
		} else if err != nil {
			return s, fmt.Errorf("source: %s can't be read: %w", s.Source, errors.Unwrap(err))
		} else if !st.IsDir() {
			return s, fmt.Errorf("source: %s is not a folder", s.Source)
		}
		if here {
			if inside(s.Store, s.Source) {
				return s, errors.New("the store is inside the source folder, so every backup would back up the store itself. Pick a store outside it")
			}
			if inside(s.Source, s.Store) {
				return s, errors.New("the source is inside the store folder")
			}
		}
		if entries, err := os.ReadDir(s.Store); err == nil && len(entries) > 0 {
			if _, err := store.ReadUsage(s.Store); err != nil {
				return s, fmt.Errorf("%s already has other files in it. Pick an empty or new folder for a new store", s.Store)
			}
		}
	case jobs.Restore:
		if q.Original && snap.Client != "" {
			return s, fmt.Errorf("%s was backed up from %s, and restoring to a client isn't possible yet. Restore to a folder on this server instead", snap.Root, snap.Client)
		}
		if q.Original {
			s.To, s.Overwrite = snap.Root, true
			st, err := os.Stat(snap.Root)
			switch {
			case err == nil && !st.IsDir():
				s.To = filepath.Dir(snap.Root) // a single file was backed up
			case err != nil && snap.Files == 1:
				return s, fmt.Errorf("%s no longer exists and may have been a file or a folder. Restore to another folder instead", snap.Root)
			}
		} else if s.To, err = cleanPath(s.To); err != nil {
			return s, fmt.Errorf("target: %w", err)
		}
		if inside(s.To, s.Store) {
			return s, errors.New("the target is inside the store folder")
		}
	case jobs.GC:
		if s.MinGarbage < 0 || s.MinGarbage > 1 {
			return s, errors.New("the garbage threshold must be between 0 and 100%")
		}
	case jobs.Verify, jobs.Forget, jobs.Damage:
	default:
		return s, fmt.Errorf("unknown job kind %q", s.Kind)
	}
	return s, nil
}

type snapInfo struct {
	ID            string    `json:"id"`
	Time          time.Time `json:"time"`
	Files         int       `json:"files"`
	Bytes         int64     `json:"bytes"`
	ManifestBytes int64     `json:"manifest_bytes"`
}

type planInfo struct {
	Client    string     `json:"client"` // "": this machine
	Source    string     `json:"source"`
	Store     string     `json:"store"`
	Snapshots []snapInfo `json:"snapshots"` // oldest first
	Practice  bool       `json:"practice"`  // the source is test data
	Muted     bool       `json:"muted"`     // no reminder when the backup is old
}

type storeInfo struct {
	Path string `json:"path"`
	store.Usage
	Snapshots     int    `json:"snapshots"`
	SnapshotBytes int64  `json:"snapshot_bytes"` // sum over snapshots: the size without dedupe
	DiskFree      int64  `json:"disk_free"`      // -1 = unknown
	Practice      bool   `json:"practice"`       // holds only test data: may be damaged on purpose
	Error         string `json:"error,omitempty"`
}

type state struct {
	Home     string      `json:"home"`
	Stores   []storeInfo `json:"stores"`
	Plans    []planInfo  `json:"plans"`
	Runs     []jobs.Run  `json:"runs"`
	Practice bool        `json:"practice"` // doppel serve -practice
	Health   []check     `json:"health"`

	Host    string         `json:"host"`
	Listen  string         `json:"listen"` // address and port that the server listens on
	Clients []clients.Info `json:"clients"`
}

// readState collects everything the page shows. It never opens a store, so it
// works while a job holds the lock. Plans are the saved source and store
// pairs plus any pair found in the stores' snapshots, so backups made from
// the terminal show up too.
func readState(m *jobs.Manager) state {
	stores, plans := m.Config()
	muted := m.Muted()
	st := state{Stores: []storeInfo{}, Plans: []planInfo{}, Runs: m.Runs()}
	st.Home, _ = os.UserHomeDir()
	at := map[jobs.Plan]int{}
	plan := func(p jobs.Plan) *planInfo {
		i, ok := at[p]
		if !ok {
			i = len(st.Plans)
			at[p] = i
			st.Plans = append(st.Plans, planInfo{Client: p.Client, Source: p.Source, Store: p.Store, Snapshots: []snapInfo{}, Practice: p.Client == "" && practice.Folder(p.Source), Muted: slices.Contains(muted, p)})
		}
		return &st.Plans[i]
	}
	for _, p := range plans {
		plan(p)
	}
	for _, path := range stores {
		info := storeInfo{Path: path, DiskFree: diskFree(path)}
		u, err := store.ReadUsage(path)
		if err != nil {
			info.Error = "not created yet, or not reachable"
		}
		info.Usage = u
		snaps, err := snapshot.List(path)
		if err != nil {
			info.Error = err.Error()
		}
		_, info.Practice = practice.Store(snaps)
		for _, s := range snaps {
			info.Snapshots++
			info.SnapshotBytes += s.Bytes
			p := plan(jobs.Plan{Client: s.Client, Source: s.Root, Store: path})
			p.Snapshots = append(p.Snapshots, snapInfo{s.ID, s.Time, s.Files, s.Bytes, s.ManifestBytes})
		}
		st.Stores = append(st.Stores, info)
	}
	return st
}

const maxBrowse = 2000 // folders in one list; nobody scrolls through more

type folder struct {
	Name  string `json:"name"`
	Store bool   `json:"store"`
}

type folderList struct {
	Path    string   `json:"path"`
	Parent  string   `json:"parent"`        // "" at the top
	Top     string   `json:"top,omitempty"` // of a client: the allowed folder that Path is in
	Folders []folder `json:"folders"`       // names; full paths if Path is ""
	More    bool     `json:"more"`
	Error   string   `json:"error,omitempty"`
}

// browse lists the folders in a folder, of this machine or of a client.
func browse(hub *clients.Hub, w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if name := q.Get("client"); name != "" {
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		var data json.RawMessage
		err := hub.Do(ctx, name, clients.Task{Kind: clients.Browse, Path: q.Get("path")}, func(r clients.Report) { data = r.Data })
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("%s took too long to answer", name)
		}
		var l folderList
		if err == nil {
			err = json.Unmarshal(data, &l) // checked here: it comes from another machine
		}
		if err != nil {
			replyErr(w, badRequest{err})
			return
		}
		reply(w, 200, l)
		return
	}
	dir, err := cleanPath(cmp.Or(q.Get("path"), "~"))
	if err != nil {
		replyErr(w, badRequest{err})
		return
	}
	reply(w, 200, foldersIn(dir))
}

// foldersIn lists the folders in dir. If dir doesn't exist, it starts at the
// nearest one above that does: a store that is about to be made has a name,
// but no folder yet.
func foldersIn(dir string) folderList {
	for {
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			break
		}
		up := filepath.Dir(dir)
		if up == dir {
			break
		}
		dir = up
	}
	out := folderList{Path: dir, Folders: []folder{}}
	if up := filepath.Dir(dir); up != dir {
		out.Parent = up
	}
	entries, err := os.ReadDir(dir) // sorted by name
	if err != nil {
		out.Error = "This folder can't be opened: " + errors.Unwrap(err).Error()
	}
	for _, e := range entries {
		isDir := e.IsDir()
		if e.Type()&os.ModeSymlink != 0 { // e.g. a disk under /Volumes
			st, err := os.Stat(filepath.Join(dir, e.Name()))
			isDir = err == nil && st.IsDir()
		}
		if !isDir {
			continue
		}
		if len(out.Folders) == maxBrowse {
			out.More = true
			break
		}
		out.Folders = append(out.Folders, folder{e.Name(), store.Exists(filepath.Join(dir, e.Name()))})
	}
	return out
}

// listFolders suggests folders for a half-typed path. Browsers don't reveal
// real paths from a file picker, so the server does the looking.
func listFolders(w http.ResponseWriter, r *http.Request) {
	out := []string{}
	p := r.URL.Query().Get("path")
	dir, prefix := filepath.Split(p)
	if dir == "" {
		dir, prefix = "~/", ""
	}
	if clean, err := cleanPath(dir); err == nil {
		entries, _ := os.ReadDir(clean)
		for _, e := range entries {
			name := e.Name()
			if !strings.HasPrefix(strings.ToLower(name), strings.ToLower(prefix)) || (prefix == "" && strings.HasPrefix(name, ".")) {
				continue
			}
			if e.IsDir() {
				out = append(out, dir+name)
			}
			if len(out) == 50 {
				break
			}
		}
	}
	sort.Strings(out)
	reply(w, 200, out)
}
