// Package metrics keeps counters, histograms and scrape-time values, and
// writes them in the Prometheus text format (ADR 0017).
//
// Prometheus pulls: it asks for /metrics every few seconds and stores what it
// gets. So nothing here has a clock or a history. A counter only goes up, a
// gauge is read at the moment of the scrape, and rates and percentiles are
// worked out later by Prometheus.
package metrics

import (
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// ContentType is the media type of the text format.
const ContentType = "text/plain; version=0.0.4; charset=utf-8"

var (
	nameRE  = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	labelRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

// Registry is a set of metrics served together. Safe for concurrent use.
type Registry struct {
	mu         sync.Mutex
	collectors []func(*Set)
}

// Collect registers fn to be called on every scrape. Use it for values that
// already exist somewhere else (a folder's size, a queue's length): reading
// them when asked can't drift from the truth the way a copy could.
func (r *Registry) Collect(fn func(*Set)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.collectors = append(r.collectors, fn)
}

// Write collects everything and writes it to w.
func (r *Registry) Write(w io.Writer) error {
	r.mu.Lock()
	fns := append([]func(*Set){}, r.collectors...)
	r.mu.Unlock()
	s := &Set{families: map[string]*family{}}
	for _, fn := range fns {
		fn(s)
	}
	return s.write(w)
}

// vec holds one value per combination of label values. Every combination is
// kept in memory here and forever in Prometheus, so labels must come from a
// small, bounded set: a job kind, never a job ID.
type vec[T any] struct {
	labels []string
	make   func() *T
	mu     sync.RWMutex
	series map[string]*T
}

func newVec[T any](labels []string, mk func() *T) vec[T] {
	return vec[T]{labels: labels, make: mk, series: map[string]*T{}}
}

const sep = "\xff" // not valid UTF-8, so never inside a label value

func (v *vec[T]) with(values []string) *T {
	if len(values) != len(v.labels) {
		panic(fmt.Sprintf("metrics: %d label values for labels %v", len(values), v.labels))
	}
	clean := make([]string, len(values))
	for i, x := range values {
		clean[i] = strings.ToValidUTF8(x, "\uFFFD")
	}
	key := strings.Join(clean, sep)
	v.mu.RLock()
	s := v.series[key]
	v.mu.RUnlock()
	if s != nil {
		return s
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if s = v.series[key]; s == nil { // someone may have made it in between
		s = v.make()
		v.series[key] = s
	}
	return s
}

func (v *vec[T]) each(fn func(labels []string, s *T)) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	for key, s := range v.series {
		var pairs []string
		if len(v.labels) > 0 {
			for i, x := range strings.Split(key, sep) {
				pairs = append(pairs, v.labels[i], x)
			}
		}
		fn(pairs, s)
	}
}

// Counter counts things that happened. It only goes up, and restarts from 0
// with the process; Prometheus's rate() and increase() understand that.
type Counter struct{ v vec[atomic.Int64] }

// Counter registers a counter. Names end in _total by convention.
func (r *Registry) Counter(name, help string, labels ...string) *Counter {
	c := &Counter{newVec(labels, func() *atomic.Int64 { return new(atomic.Int64) })}
	if len(labels) == 0 {
		c.Add(0) // show 0, not "missing", before the first event
	}
	r.Collect(func(s *Set) {
		s.family(name, "counter", help)
		c.v.each(func(l []string, n *atomic.Int64) { s.add(name, "counter", help, name, float64(n.Load()), l) })
	})
	return c
}

// Add adds n, which must not be negative. Add(0) creates the series: a
// series that first appears with value 1 has no earlier value to compare
// with, so increase() would miss the first event.
func (c *Counter) Add(n int64, labels ...string) {
	if n < 0 {
		panic("metrics: counters only go up")
	}
	c.v.with(labels).Add(n)
}

// Histogram counts observations into buckets. Percentiles are estimated from
// the buckets by Prometheus, and unlike ready-made percentiles, buckets from
// several machines can be added together.
type Histogram struct {
	bounds []float64
	v      vec[hist]
}

type hist struct {
	buckets []atomic.Uint64 // per bucket, not cumulative; last is +Inf
	sum     atomic.Uint64   // float64 bits
}

// Histogram registers a histogram with these bucket upper bounds.
func (r *Registry) Histogram(name, help string, bounds []float64, labels ...string) *Histogram {
	if !sort.Float64sAreSorted(bounds) {
		panic("metrics: histogram bounds must be sorted")
	}
	h := &Histogram{bounds: bounds}
	h.v = newVec(labels, func() *hist { return &hist{buckets: make([]atomic.Uint64, len(bounds)+1)} })
	if len(labels) == 0 {
		h.v.with(nil)
	}
	r.Collect(func(s *Set) {
		s.family(name, "histogram", help)
		h.v.each(func(l []string, x *hist) {
			var n uint64
			for i := range x.buckets {
				n += x.buckets[i].Load() // cumulative: "how many were at most le"
				le := math.Inf(1)
				if i < len(bounds) {
					le = bounds[i]
				}
				s.add(name, "histogram", help, name+"_bucket", float64(n), append(append([]string{}, l...), "le", formatFloat(le)))
			}
			s.add(name, "histogram", help, name+"_sum", math.Float64frombits(x.sum.Load()), l)
			s.add(name, "histogram", help, name+"_count", float64(n), l) // same n, so it always matches +Inf
		})
	})
	return h
}

// Observe records one value.
func (h *Histogram) Observe(x float64, labels ...string) {
	s := h.v.with(labels)
	s.buckets[sort.SearchFloat64s(h.bounds, x)].Add(1) // first bound >= x
	for {
		old := s.sum.Load()
		if s.sum.CompareAndSwap(old, math.Float64bits(math.Float64frombits(old)+x)) {
			return
		}
	}
}

// Quantile estimates a percentile over all series since the start: the upper
// bound of the bucket it falls in. With nothing observed it is 0. Prometheus
// does better, because it can look at a period.
func (h *Histogram) Quantile(q float64) float64 {
	counts, total := make([]uint64, len(h.bounds)+1), uint64(0)
	h.v.each(func(_ []string, x *hist) {
		for i := range x.buckets {
			n := x.buckets[i].Load()
			counts[i] += n
			total += n
		}
	})
	if total == 0 {
		return 0
	}
	need, seen := uint64(math.Ceil(q*float64(total))), uint64(0)
	for i, b := range h.bounds {
		if seen += counts[i]; seen >= need {
			return b
		}
	}
	return math.Inf(1)
}

// Set is one scrape's values.
type Set struct{ families map[string]*family }

type family struct {
	typ, help string
	samples   []string
}

// Gauge adds a value that can go up and down. labels are name, value pairs.
func (s *Set) Gauge(name, help string, v float64, labels ...string) {
	s.add(name, "gauge", help, name, v, labels)
}

// Counter adds a total that is kept elsewhere, e.g. by the Go runtime.
func (s *Set) Counter(name, help string, v float64, labels ...string) {
	s.add(name, "counter", help, name, v, labels)
}

// family finds or creates a family. The format wants all samples of one
// metric together, whatever order collectors add them in.
func (s *Set) family(name, typ, help string) *family {
	f := s.families[name]
	if f == nil {
		if !nameRE.MatchString(name) {
			panic("metrics: bad name " + name)
		}
		f = &family{typ: typ, help: help}
		s.families[name] = f
	}
	if f.typ != typ {
		panic("metrics: " + name + " used as " + f.typ + " and " + typ)
	}
	return f
}

var escapeLabel = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
var escapeHelp = strings.NewReplacer(`\`, `\\`, "\n", `\n`)

func (s *Set) add(name, typ, help, sample string, v float64, labels []string) {
	f := s.family(name, typ, help)
	var b strings.Builder
	b.WriteString(sample)
	for i := 0; i < len(labels); i += 2 {
		if !labelRE.MatchString(labels[i]) {
			panic("metrics: bad label " + labels[i])
		}
		b.WriteByte("{,"[min(i, 1)])
		// Label values can be folder names, and a folder name can hold any
		// bytes. One invalid byte would make Prometheus reject the whole page.
		fmt.Fprintf(&b, `%s="%s"`, labels[i], escapeLabel.Replace(strings.ToValidUTF8(labels[i+1], "\uFFFD")))
	}
	if len(labels) > 0 {
		b.WriteByte('}')
	}
	b.WriteByte(' ')
	b.WriteString(formatFloat(v))
	f.samples = append(f.samples, b.String())
}

func formatFloat(v float64) string {
	if math.IsInf(v, 1) {
		return "+Inf"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

func (s *Set) write(w io.Writer) error {
	names := make([]string, 0, len(s.families))
	for n := range s.families {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		f := s.families[n]
		if len(f.samples) == 0 {
			continue
		}
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", n, escapeHelp.Replace(f.help), n, f.typ)
		for _, x := range f.samples {
			b.WriteString(x)
			b.WriteByte('\n')
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}
