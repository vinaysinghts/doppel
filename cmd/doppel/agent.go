package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/vinaysinghts/doppel/internal/api"
	"github.com/vinaysinghts/doppel/internal/clients"
	"github.com/vinaysinghts/doppel/internal/shared"
	"github.com/vinaysinghts/doppel/internal/store"
)

// How often an agent reports: soon when there is something to say, and now and
// then when there isn't, because the answer may say "stop".
const (
	reportEvery = 400 * time.Millisecond
	reportIdle  = 2 * time.Second
	reportLines = 1000 // at most this many lines at once
)

// askWait is longer than the server holds a question open.
const askWait = 60 * time.Second

// saved is what an agent keeps between runs, beside its token.
type saved struct {
	Server string   `json:"server"`
	Allow  []string `json:"allow"`
}

type dirList []string

func (l *dirList) String() string { return strings.Join(*l, ", ") }
func (l *dirList) Set(s string) error {
	p, err := cleanPath(s)
	if err != nil {
		if p, err = filepath.Abs(s); err != nil {
			return err
		}
	}
	if st, err := os.Stat(p); err != nil || !st.IsDir() {
		return fmt.Errorf("%s is not a folder", p)
	}
	*l = append(*l, p)
	return nil
}

// agent lets a server browse and back up folders of this machine (ADR 0029).
// It only ever calls the server; nothing here listens.
func agent(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("agent", flag.ContinueOnError)
	fl.SetOutput(stderr)
	join := fl.String("join", "", "address of the server; asks for the token once and remembers both")
	tokenPath := fl.String("token-file", "", "read the token from this file instead of asking")
	dir := fl.String("state", "", "folder for the token and settings (default: doppel-agent in your user config folder)")
	var allow dirList
	fl.Var(&allow, "allow", "a folder the server may browse and back up; repeat for more (default: your home folder)")
	if err := fl.Parse(args); err != nil || fl.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: doppel agent [-join URL] [-allow DIR]... [-token-file FILE] [-state DIR]")
		return 2
	}
	die := func(err error) int { fmt.Fprintf(stderr, "doppel: %v\n", err); return 1 }
	if *dir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return die(fmt.Errorf("%w (use -state DIR)", err))
		}
		*dir = filepath.Join(base, "doppel-agent")
	}
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		return die(err)
	}
	// Two agents with one token would each think that the other's work is lost.
	lock, err := store.LockFile(filepath.Join(*dir, "lock"))
	if errors.Is(err, store.ErrLocked) {
		return die(errors.New("an agent is already running on this machine"))
	} else if err != nil {
		return die(err)
	}
	defer lock.Close()

	var cfg saved
	cfgPath := filepath.Join(*dir, "agent.json")
	if b, err := os.ReadFile(cfgPath); err == nil {
		if err := json.Unmarshal(b, &cfg); err != nil {
			return die(fmt.Errorf("%s: %w", cfgPath, err))
		}
	}
	if cfg.Server == "" && *join == "" {
		return die(errors.New("this machine isn't a client yet. In the UI of the server, choose \"Add a client\" and run the command it shows"))
	}
	cfg.Server = strings.TrimSuffix(cmp.Or(*join, cfg.Server), "/")
	if len(allow) > 0 {
		cfg.Allow = allow
	}
	home, _ := os.UserHomeDir()
	if len(cfg.Allow) == 0 {
		if home == "" {
			return die(errors.New("name a folder that the server may back up, with -allow DIR"))
		}
		cfg.Allow = []string{home}
	}
	if *tokenPath == "" {
		*tokenPath = filepath.Join(*dir, "token")
		if *join != "" {
			// Asked for, not a flag: flags end up in the shell's history, and other
			// users of the machine can see them.
			fmt.Fprint(stdout, "Token: ")
			line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
			if err := os.WriteFile(*tokenPath, []byte(strings.TrimSpace(line)+"\n"), 0o600); err != nil {
				return die(err)
			}
		}
	}
	token, err := readToken(*tokenPath)
	if err != nil {
		return die(err)
	}
	if !strings.HasPrefix(token, clients.TokenPrefix) {
		return die(errors.New("this isn't the token of a client. \"Add a client\" in the UI shows one"))
	}

	a := &agentRun{server: cfg.Server, auth: "Bearer " + token, tokenPath: *tokenPath, allow: cfg.Allow, out: stdout,
		http: &http.Client{Transport: newTransport()}, running: map[string]bool{}}
	host, _ := os.Hostname()
	a.hello = clients.Hello{Host: host, OS: runtime.GOOS, Home: home, Allow: cfg.Allow}
	return a.loop(ctx, func() error {
		b, _ := json.MarshalIndent(cfg, "", " ")
		return os.WriteFile(cfgPath, b, 0o600)
	}, stderr)
}

type agentRun struct {
	server, auth, tokenPath string
	allow                   []string
	hello                   clients.Hello
	http                    *http.Client
	out                     io.Writer

	wg      sync.WaitGroup
	mu      sync.Mutex
	running map[string]bool
}

func (a *agentRun) client(try int) *client {
	return &client{base: a.server, http: a.http, auth: a.auth, try: try}
}

func (a *agentRun) say(format string, args ...any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	fmt.Fprintf(a.out, time.Now().Format("15:04:05 ")+format+"\n", args...)
}

// loop asks for work until ctx ends or the server doesn't want us any more.
func (a *agentRun) loop(ctx context.Context, joined func() error, stderr io.Writer) int {
	defer a.wg.Wait()
	connected, told := false, false
	for fails := 0; ctx.Err() == nil; {
		if !connected { // a question may take long to be answered: first see that somebody is there
			var all struct{ Stores []api.Store }
			err := a.ask(ctx, "GET", "/v1/stores", nil, &all)
			if err == nil {
				if err := joined(); err != nil {
					fmt.Fprintf(stderr, "doppel: %v\n", err)
					return 1
				}
				a.say("connected to %s. It may read: %s", a.server, strings.Join(a.allow, ", "))
				connected, told, fails = true, false, 0
			} else if done := a.refused(err, stderr); done {
				return 1
			} else {
				if !told && ctx.Err() == nil {
					a.say("can't reach %s, will keep trying: %v", a.server, err)
					told = true
				}
				select {
				case <-time.After(min(time.Second<<min(fails, 5), 15*time.Second)):
				case <-ctx.Done():
				}
				fails++
				continue
			}
		}
		var got struct {
			Client string
			Task   *clients.Task
		}
		if err := a.ask(ctx, "POST", "/v1/agent/next", clients.Question{Hello: a.hello, Running: a.busy()}, &got); err != nil {
			if a.refused(err, stderr) {
				return 1
			}
			connected = false
			continue
		}
		if got.Task != nil {
			a.start(ctx, *got.Task)
		}
	}
	a.say("stopped")
	return 0
}

func (a *agentRun) refused(err error, stderr io.Writer) bool {
	var e *api.Error
	if !errors.As(err, &e) || (e.Code != "unauthorized" && e.Code != "not_a_client") {
		return false
	}
	fmt.Fprintf(stderr, "doppel: %v. To connect again, add the client in the UI and use -join with the new token\n", err)
	return true
}

func (a *agentRun) ask(ctx context.Context, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, askWait)
	defer cancel()
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return a.client(1).do(ctx, method, a.server+path, "application/json", body, out)
}

func (a *agentRun) busy() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	ids := []string{}
	for id := range a.running {
		ids = append(ids, id)
	}
	return ids
}

func (a *agentRun) start(ctx context.Context, t clients.Task) {
	a.mu.Lock()
	again := a.running[t.ID]
	a.running[t.ID] = true
	a.mu.Unlock()
	if again {
		return
	}
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		a.work(ctx, t)
		a.mu.Lock()
		delete(a.running, t.ID)
		a.mu.Unlock()
	}()
}

// work does one task and reports on it.
func (a *agentRun) work(ctx context.Context, t clients.Task) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r := &reporter{a: a, task: t.ID, cancel: cancel}
	switch t.Kind {
	case clients.Browse:
		data, _ := json.Marshal(browseAllowed(a.allow, t.Path))
		r.last(clients.Report{Data: data})
	case clients.Backup:
		stop := repeatedly(reportEvery, r.flush)
		code := a.backup(ctx, t, r)
		stop()
		r.last(clients.Report{Exit: code})
	default:
		r.line(&r.stderr, "doppel: this agent is too old for "+t.Kind)
		r.last(clients.Report{Exit: 1})
	}
}

// backup is a push with the options that a server may choose. The folder is
// checked here: the server isn't trusted to keep to -allow.
func (a *agentRun) backup(ctx context.Context, t clients.Task, r *reporter) int {
	stdout := &lineSplitter{emit: func(s string) { r.line(&r.stdout, s) }}
	stderr := &lineSplitter{emit: func(s string) { r.line(&r.stderr, s) }}
	defer stdout.flush()
	defer stderr.flush()
	if allowedIn(a.allow, t.Path) == "" {
		a.say("refused to back up %s", t.Path)
		fmt.Fprintf(stderr, "doppel: %s is not in a folder that the agent may read. Its -allow decides that\n", t.Path)
		return 1
	}
	if _, err := os.Stat(t.Path); err != nil {
		fmt.Fprintf(stderr, "doppel: %s can't be read: %v\n", t.Path, errors.Unwrap(err))
		return 1
	}
	a.say("backing up %s", t.Path)
	args := []string{"push", "-server", a.server, "-token-file", a.tokenPath, "-store", t.Store, "-log-format", "json", "-progress", "400ms"}
	if t.Full {
		args = append(args, "-full")
	}
	start := time.Now()
	code := run(ctx, append(args, "--", t.Path), stdout, stderr)
	how := "backed up"
	if ctx.Err() != nil {
		how = "stopped backing up"
	} else if code != 0 {
		how = "had problems backing up"
	}
	a.say("%s %s (%s)", how, t.Path, time.Since(start).Round(100*time.Millisecond))
	return code
}

// allowedIn returns the allowed folder that p is in, or "". Symlinks are
// followed first: a link inside an allowed folder may lead out of it.
func allowedIn(allow []string, p string) string {
	if !filepath.IsAbs(p) {
		return ""
	}
	for _, d := range allow {
		if inside(p, d) {
			return d
		}
	}
	return ""
}

// browseAllowed lists folders like foldersIn, but never leaves the allowed
// ones. The level above them is the list of them.
func browseAllowed(allow []string, p string) folderList {
	if p == "" && len(allow) == 1 {
		p = allow[0]
	}
	top := folderList{Folders: []folder{}}
	for _, d := range allow {
		top.Folders = append(top.Folders, folder{Name: d})
	}
	if p == "" {
		return top
	}
	if allowedIn(allow, p) == "" {
		top.Error = p + " is outside the folders this client allows. They are listed here."
		return top
	}
	l := foldersIn(filepath.Clean(p))
	if l.Top = allowedIn(allow, l.Path); l.Top == "" { // the allowed folder itself is gone
		top.Error = p + " doesn't exist on this client."
		return top
	}
	if allowedIn(allow, l.Parent) == "" {
		l.Parent = ""
	}
	return l
}

// reporter sends the output of a task in batches, in order, one at a time.
type reporter struct {
	a      *agentRun
	task   string
	cancel context.CancelFunc

	mu             sync.Mutex
	stdout, stderr []string

	seq    int // used by one goroutine at a time: flush, and after it last
	gone   bool
	latest time.Time
}

func (r *reporter) line(to *[]string, s string) {
	r.mu.Lock()
	*to = append(*to, s)
	r.mu.Unlock()
}

func (r *reporter) take() (out, errs []string, more bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cut := func(l *[]string) []string {
		n := min(len(*l), reportLines)
		got := (*l)[:n:n]
		*l = (*l)[n:]
		return got
	}
	out, errs = cut(&r.stdout), cut(&r.stderr)
	return out, errs, len(r.stdout)+len(r.stderr) > 0
}

func (r *reporter) flush() {
	out, errs, _ := r.take()
	if len(out)+len(errs) == 0 && time.Since(r.latest) < reportIdle {
		return
	}
	r.send(clients.Report{Stdout: out, Stderr: errs})
}

// last sends what is left, and that the task is over.
func (r *reporter) last(end clients.Report) {
	for {
		out, errs, more := r.take()
		if !more {
			end.Stdout, end.Stderr, end.Done = out, errs, true
			r.send(end)
			return
		}
		r.send(clients.Report{Stdout: out, Stderr: errs})
	}
}

// send reports, and ends the task if the server says so or can't be reached.
// It works after Ctrl-C too: the server should hear why the job ended.
func (r *reporter) send(news clients.Report) {
	if r.gone {
		return
	}
	r.seq++
	news.Seq = r.seq
	r.latest = time.Now()
	body, err := json.Marshal(news)
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), askWait)
		defer cancel()
		var got struct{ Stop bool }
		err = r.a.client(maxTries).do(ctx, "POST", r.a.server+"/v1/agent/tasks/"+r.task+"/report", "application/json", body, &got)
		if err == nil && !got.Stop {
			return
		}
	}
	r.gone = err != nil
	r.cancel()
}

// lineSplitter hands complete lines to emit.
type lineSplitter struct {
	emit func(string)
	mu   sync.Mutex
	rest []byte
}

func (l *lineSplitter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rest = append(l.rest, p...)
	for {
		line, after, ok := strings.Cut(string(l.rest), "\n")
		if !ok {
			return len(p), nil
		}
		l.emit(line)
		l.rest = []byte(after)
	}
}

func (l *lineSplitter) flush() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.rest) > 0 {
		l.emit(string(l.rest))
		l.rest = nil
	}
}

// remoteBackup is the server's side: a job that a client's agent does. Its
// output becomes the output of the job, so the UI needn't know the difference.
func remoteBackup(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("remote-backup", flag.ContinueOnError)
	fl.SetOutput(stderr)
	name := fl.String("client", "", "client that has the folder")
	dir := fl.String("store", "", "store folder on this machine")
	full := fl.Bool("full", false, "read unchanged files too")
	fl.Duration("progress", 0, "decided by the agent")
	lf := addLogFlags(fl)
	if err := fl.Parse(args); err != nil || *dir == "" || fl.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: doppel remote-backup -client NAME -store DIR [-full] PATH")
		return 2
	}
	hub := clients.From(ctx)
	if hub == nil {
		fmt.Fprintln(stderr, "doppel: this is a job of doppel serve, which knows the clients. Start it in the UI, or run doppel push on the client")
		return 2
	}
	logger, closeLog, err := lf.newLogger(stderr, "remote-backup")
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	defer closeLog()
	// Makes a new store if needed. It stays open until the end, like in ingest:
	// a garbage collection that starts now waits for this backup.
	st, err := openStore(ctx, *dir, shared.Together, logger, stdout)
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	defer st.Close()
	code := 1
	err = hub.Do(ctx, *name, clients.Task{Kind: clients.Backup, Path: fl.Arg(0), Store: api.StoreID(*dir), Full: *full}, func(r clients.Report) {
		for _, l := range r.Stdout {
			fmt.Fprintln(stdout, l)
		}
		for _, l := range r.Stderr {
			fmt.Fprintln(stderr, l)
		}
		if r.Done {
			code = r.Exit
		}
	})
	if _, cerr := st.Checkpoint(); err == nil {
		err = cerr
	}
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	return code
}

// clientPath checks a folder of a client before a job is made of it.
func clientPath(hub *clients.Hub, name, p string) (string, error) {
	c, ok := hub.Get(name)
	if !ok {
		return "", fmt.Errorf("there is no client %q", name)
	}
	if !c.Online {
		return "", fmt.Errorf("%s isn't connected. Start doppel agent on it", name)
	}
	p = strings.TrimSpace(p)
	if p == "~" || strings.HasPrefix(p, "~/") {
		p = c.Home + p[1:]
	}
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%q is not a full path; start with / or ~/", p)
	}
	return filepath.Clean(p), nil
}
