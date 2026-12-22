package metrics

import (
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func text(t *testing.T, r *Registry) string {
	t.Helper()
	var b strings.Builder
	if err := r.Write(&b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestTextFormat(t *testing.T) {
	var r Registry
	c := r.Counter("jobs_total", "Jobs.", "kind")
	c.Add(2, "gc")
	h := r.Histogram("wait_seconds", "Wait.\nIn seconds.", []float64{0.01, 0.1})
	for _, x := range []float64{0.01, 0.05, 5} { // 0.01 belongs to le="0.01": bounds are inclusive
		h.Observe(x)
	}
	r.Collect(func(s *Set) { s.Gauge("free_bytes", "Free.", 1.5e12, "store", "/a", "disk", "d1") })
	want := `# HELP free_bytes Free.
# TYPE free_bytes gauge
free_bytes{store="/a",disk="d1"} 1.5e+12
# HELP jobs_total Jobs.
# TYPE jobs_total counter
jobs_total{kind="gc"} 2
# HELP wait_seconds Wait.\nIn seconds.
# TYPE wait_seconds histogram
wait_seconds_bucket{le="0.01"} 1
wait_seconds_bucket{le="0.1"} 2
wait_seconds_bucket{le="+Inf"} 3
wait_seconds_sum 5.06
wait_seconds_count 3
`
	if got := text(t, &r); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// A folder can be called anything, and one bad label loses the whole scrape.
func TestHostileLabelValues(t *testing.T) {
	var r Registry
	c := r.Counter("x_total", "X.", "path")
	c.Add(1, "/a\"b\\c\nd")
	c.Add(1, "/bad\xffbyte")
	out := text(t, &r)
	if !strings.Contains(out, `x_total{path="/a\"b\\c\nd"} 1`) || !strings.Contains(out, "/bad\uFFFDbyte") || !utf8.ValidString(out) {
		t.Fatalf("%q", out)
	}
	if n := strings.Count(out, "\n"); n != 4 { // HELP, TYPE, two samples
		t.Fatalf("%d lines: %q", n, out)
	}
}

func TestZeroIsShownBeforeTheFirstEvent(t *testing.T) {
	var r Registry
	r.Counter("a_total", "A.")
	r.Counter("b_total", "B.", "kind").Add(0, "gc")
	out := text(t, &r)
	if !strings.Contains(out, "\na_total 0\n") || !strings.Contains(out, "\nb_total{kind=\"gc\"} 0\n") {
		t.Fatal(out)
	}
}

func TestConcurrentUse(t *testing.T) {
	var r Registry
	c := r.Counter("n_total", "N.", "k")
	h := r.Histogram("s", "S.", []float64{1})
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 1000; i++ {
				c.Add(1, "x")
				h.Observe(0.5)
				if i%100 == 0 {
					var b strings.Builder
					r.Write(&b)
				}
			}
		}()
	}
	wg.Wait()
	out := text(t, &r)
	if !strings.Contains(out, `n_total{k="x"} 8000`) || !strings.Contains(out, "s_sum 4000\ns_count 8000") {
		t.Fatal(out)
	}
}

func BenchmarkObserve(b *testing.B) {
	var r Registry
	h := r.Histogram("s", "S.", []float64{.001, .01, .1, 1})
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			h.Observe(0.02)
		}
	})
}
