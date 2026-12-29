// Package clients knows the machines that back up to this server, and hands
// work to the agents running on them (ADR 0029).
//
// The server never connects to a client. An agent asks "anything for me?", and
// the request is held open until there is. So a client needs no open port, and
// may sit behind a router.
package clients

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Timing says how long to wait for whom.
type Timing struct {
	Hold    time.Duration // how long a question is held open
	Left    time.Duration // connection broken, and not back within this: not connected
	Offline time.Duration // no sign of life for this long: not connected
	Silence time.Duration // no news from a task for this long: given up
	Stop    time.Duration // how long a task may take to stop
}

// DefaultTiming must allow for a server that restarts, and a flaky network.
var DefaultTiming = Timing{Hold: 25 * time.Second, Left: 3 * time.Second, Offline: 45 * time.Second, Silence: 90 * time.Second, Stop: 10 * time.Second}

var (
	ErrUnknown = errors.New("no such client")
	ErrNoTask  = errors.New("no such task")
)

var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)

// TokenPrefix tells the token of a client from that of the server.
const TokenPrefix = "dpa_"

// Hello is what an agent says about its machine.
type Hello struct {
	Host  string   `json:"host"`
	OS    string   `json:"os"`
	Home  string   `json:"home"`
	Allow []string `json:"allow"` // the only folders it will read
}

// Question is what an agent asks with.
type Question struct {
	Hello
	Running []string `json:"running"` // tasks it is working on
}

// Info describes a client to the UI.
type Info struct {
	Name   string    `json:"name"`
	Added  time.Time `json:"added"`
	Seen   time.Time `json:"seen"` // zero: never
	Online bool      `json:"online"`
	Hello
}

// Task is something for an agent to do.
type Task struct {
	ID   string `json:"id"`
	Kind string `json:"kind"` // Browse or Backup
	Path string `json:"path"`
	// Backup only. There are no other options: an agent runs what it is told by
	// the network, so there must be little to tell.
	Store string `json:"store,omitempty"` // ID
	Full  bool   `json:"full,omitempty"`
}

const (
	Browse = "browse" // list the folders in Path
	Backup = "backup" // back up Path into Store
)

// Report is news from a task.
type Report struct {
	Seq    int             `json:"seq"` // counts from 1, so that a repeated one is noticed
	Stdout []string        `json:"stdout,omitempty"`
	Stderr []string        `json:"stderr,omitempty"`
	Data   json.RawMessage `json:"data,omitempty"`
	Done   bool            `json:"done,omitempty"`
	Exit   int             `json:"exit,omitempty"`
}

type record struct { // as saved
	Name      string    `json:"name"`
	TokenHash string    `json:"token_hash"`
	Added     time.Time `json:"added"`
	Seen      time.Time `json:"seen"`
	Hello     Hello     `json:"hello"`
}

type client struct {
	record
	arrived chan struct{} // closed and replaced when there is a new task
	leaving *time.Timer   // goes off when it counts as gone
	left    bool          // it hung up
}

type pending struct {
	Task
	client string
	n      int // order of arrival
	news   chan Report
	over   chan struct{} // closed when nobody listens any more
	lost   chan struct{} // closed when the agent turns out to have forgotten it
	one    sync.Mutex    // one report at a time

	// Guarded by Hub.mu.
	seq      int // of the last report taken; 0: maybe the agent never got the task
	canceled bool
}

// Hub is the registry. Safe for concurrent use.
type Hub struct {
	path     string
	timing   Timing
	onChange func() // a client came, went, or changed

	mu      sync.Mutex
	clients map[string]*client
	tasks   map[string]*pending // not finished
	n       int
	stopped chan struct{}
}

// Open loads the clients saved at path. onChange must not block.
func Open(path string, timing Timing, onChange func()) (*Hub, error) {
	h := &Hub{path: path, timing: timing, onChange: onChange, clients: map[string]*client{}, tasks: map[string]*pending{}, stopped: make(chan struct{})}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return h, nil
	}
	if err != nil {
		return nil, err
	}
	var all []record
	if err := json.Unmarshal(b, &all); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err) // starting without them would lock every client out
	}
	for _, r := range all {
		h.clients[r.Name] = &client{record: r, arrived: make(chan struct{})}
	}
	return h, nil
}

// Close ends all waiting questions.
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	select {
	case <-h.stopped:
	default:
		close(h.stopped)
	}
}

func (h *Hub) save() error { // with mu held
	all := []record{}
	for _, c := range h.clients {
		all = append(all, c.record)
	}
	slices.SortFunc(all, func(a, b record) int { return strings.Compare(a.Name, b.Name) })
	b, err := json.MarshalIndent(all, "", " ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(h.path+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(h.path+".tmp", h.path)
}

func hash(token string) string {
	s := sha256.Sum256([]byte(token))
	return hex.EncodeToString(s[:])
}

// Add registers a client and returns its token. Only a hash is kept, so the
// token can't be shown again, or stolen from this machine.
func (h *Hub) Add(name string) (token string, err error) {
	if !nameRE.MatchString(name) {
		return "", errors.New("a client name has up to 40 small letters, digits and hyphens, like my-laptop")
	}
	b := make([]byte, 32)
	rand.Read(b)
	token = TokenPrefix + base64.RawURLEncoding.EncodeToString(b)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.clients[name] != nil {
		return "", fmt.Errorf("there is already a client %q", name)
	}
	h.clients[name] = &client{record: record{Name: name, TokenHash: hash(token), Added: time.Now()}, arrived: make(chan struct{})}
	if err := h.save(); err != nil {
		delete(h.clients, name)
		return "", err
	}
	h.onChange()
	return token, nil
}

// Remove makes a client's token useless. Its backups stay.
func (h *Hub) Remove(name string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.clients[name]
	if c == nil {
		return ErrUnknown
	}
	delete(h.clients, name)
	if err := h.save(); err != nil {
		h.clients[name] = c
		return err
	}
	close(c.arrived) // ends its question
	h.onChange()
	return nil
}

// ByToken returns the client a token belongs to. The token is the proof of who
// is asking: a name alone could be claimed by anyone.
func (h *Hub) ByToken(token string) (name string, ok bool) {
	if !strings.HasPrefix(token, TokenPrefix) {
		return "", false
	}
	want := hash(token)
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.clients {
		if c.TokenHash == want {
			return c.Name, true
		}
	}
	return "", false
}

// List returns all clients by name.
func (h *Hub) List() []Info {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []Info{}
	for _, c := range h.clients {
		out = append(out, h.info(c))
	}
	slices.SortFunc(out, func(a, b Info) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Get returns one client.
func (h *Hub) Get(name string) (Info, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c := h.clients[name]; c != nil {
		return h.info(c), true
	}
	return Info{}, false
}

func (h *Hub) online(c *client) bool { return !c.left && time.Since(c.Seen) < h.timing.Offline }
func (h *Hub) info(c *client) Info {
	return Info{Name: c.Name, Added: c.Added, Seen: c.Seen, Online: h.online(c), Hello: c.Hello}
}

// seen notes a sign of life. With mu held.
func (h *Hub) seen(c *client) {
	was := h.online(c)
	c.Seen, c.left = time.Now(), false
	if c.leaving != nil {
		c.leaving.Stop()
	}
	c.leaving = time.AfterFunc(h.timing.Offline+time.Millisecond, h.onChange)
	if !was {
		h.save() // once per connection, not per question
		h.onChange()
	}
}

// hungUp notes that the connection of a question broke. An agent that is still
// there asks again at once.
func (h *Hub) hungUp(c *client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	last := c.Seen
	time.AfterFunc(h.timing.Left, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if c.Seen.Equal(last) && !c.left {
			c.left = true
			h.save()
			h.onChange()
		}
	})
}

// Poll is an agent's question. It returns the next task, or false if there was
// none for a while.
//
// What the agent says it is running decides, not what was handed out: an
// answer can get lost on the way, and an agent can be restarted.
func (h *Hub) Poll(ctx context.Context, name string, q Question) (Task, bool, error) {
	timer := time.NewTimer(h.timing.Hold)
	defer timer.Stop()
	for first := true; ; first = false {
		h.mu.Lock()
		c := h.clients[name]
		if c == nil {
			h.mu.Unlock()
			return Task{}, false, ErrUnknown
		}
		if first {
			if c.Hello.Host != q.Host || c.Hello.OS != q.OS || c.Hello.Home != q.Home || !slices.Equal(c.Hello.Allow, q.Allow) {
				c.Hello = q.Hello
				h.save()
				h.onChange()
			}
			h.seen(c)
		}
		var next *pending
		for _, t := range h.tasks {
			switch {
			case t.client != name || slices.Contains(q.Running, t.ID):
			case t.seq == 0: // never got it, or not yet
				if next == nil || t.n < next.n {
					next = t
				}
			case first: // it had begun, and doesn't know it any more. Later rounds can't tell: q is old by then
				close(t.lost)
				delete(h.tasks, t.ID)
			}
		}
		arrived := c.arrived
		h.mu.Unlock()
		if next != nil {
			return next.Task, true, nil
		}
		select {
		case <-arrived:
		case <-timer.C:
			return Task{}, false, nil
		case <-ctx.Done():
			h.hungUp(c)
			return Task{}, false, ctx.Err()
		case <-h.stopped:
			return Task{}, false, nil
		}
	}
}

// Report takes news from an agent. stop tells it to give the task up. A client
// can only report on its own tasks.
func (h *Hub) Report(ctx context.Context, name, id string, r Report) (stop bool, err error) {
	h.mu.Lock()
	t, c := h.tasks[id], h.clients[name]
	if t == nil || c == nil || t.client != name {
		h.mu.Unlock()
		return true, ErrNoTask
	}
	h.seen(c)
	h.mu.Unlock()

	t.one.Lock() // the same report may come twice at once, if the first try got stuck
	defer t.one.Unlock()
	h.mu.Lock()
	old := r.Seq <= t.seq // our last answer got lost, and it was sent again
	stop = t.canceled
	h.mu.Unlock()
	if old {
		return stop, nil
	}
	select {
	case t.news <- r:
	case <-t.over:
		return true, nil
	case <-ctx.Done():
		return stop, ctx.Err()
	}
	h.mu.Lock()
	t.seq = r.Seq // only now: what wasn't taken must be sent again
	h.mu.Unlock()
	return stop, nil
}

// Do gives a task to a client's agent, and calls on for all its news. It
// returns after the last one, or when the agent went silent. If ctx ends, the
// agent is told to stop and gets a moment to do so.
func (h *Hub) Do(ctx context.Context, name string, task Task, on func(Report)) error {
	id := make([]byte, 8)
	rand.Read(id)
	task.ID = hex.EncodeToString(id)
	t := &pending{Task: task, client: name, news: make(chan Report), over: make(chan struct{}), lost: make(chan struct{})}
	h.mu.Lock()
	c := h.clients[name]
	if c == nil {
		h.mu.Unlock()
		return ErrUnknown
	}
	if !h.online(c) {
		h.mu.Unlock()
		return fmt.Errorf("%s is not connected. Is its agent running?", name)
	}
	h.n++
	t.n = h.n
	h.tasks[t.ID] = t
	close(c.arrived)
	c.arrived = make(chan struct{})
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.tasks, t.ID)
		h.mu.Unlock()
		close(t.over)
	}()

	quiet := time.NewTimer(h.timing.Silence)
	defer quiet.Stop()
	done := ctx.Done()
	for {
		select {
		case r := <-t.news:
			on(r)
			if r.Done {
				return nil
			}
			if done != nil {
				quiet.Reset(h.timing.Silence)
			}
		case <-done:
			h.mu.Lock()
			t.canceled = true
			h.mu.Unlock()
			done = nil
			quiet.Reset(h.timing.Stop)
		case <-t.lost:
			return fmt.Errorf("the agent on %s was restarted in the middle of this", name)
		case <-quiet.C:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("%s stopped answering", name)
		}
	}
}

type ctxKey struct{}

// With makes the hub available to a command run by the server.
func With(ctx context.Context, h *Hub) context.Context { return context.WithValue(ctx, ctxKey{}, h) }

// From returns the hub, or nil in a command run from a terminal.
func From(ctx context.Context) *Hub { h, _ := ctx.Value(ctxKey{}).(*Hub); return h }

type nameKey struct{}

// As marks a request as made by a client, whose token was checked.
func As(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, nameKey{}, name)
}

// Name returns which client makes the request; "" is a user of the server.
func Name(ctx context.Context) string { n, _ := ctx.Value(nameKey{}).(string); return n }
