package main

import (
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	_ "net/http/pprof" // registers /debug/pprof/ handlers; served only with -pprof-addr
	"os"
	"runtime"
	"runtime/pprof"
	"runtime/trace"
	"time"
)

// profFlags turn on Go's built-in profilers. Each answers a different
// question (ADR 0012):
//
//	-cpuprofile    which functions burn CPU?
//	-memprofile    which code allocates memory, and what is still live?
//	-blockprofile  where do goroutines wait (channels, locks, select)?
//	-mutexprofile  which locks are contended, and who holds them?
//	-trace         what did every goroutine do over time (scheduler, GC, syscalls)?
//	-pprof-addr    all of the above live over HTTP while the program runs
type profFlags struct {
	cpu, mem, block, mutex, trace, addr string
}

func addProfFlags(fl *flag.FlagSet) *profFlags {
	pf := &profFlags{}
	fl.StringVar(&pf.cpu, "cpuprofile", "", "write a CPU profile to this file")
	fl.StringVar(&pf.mem, "memprofile", "", "write a heap/allocation profile to this file at the end")
	fl.StringVar(&pf.block, "blockprofile", "", "write a blocking profile (channel and lock waits) to this file")
	fl.StringVar(&pf.mutex, "mutexprofile", "", "write a mutex contention profile to this file")
	fl.StringVar(&pf.trace, "trace", "", "write an execution trace to this file (view: go tool trace FILE)")
	fl.StringVar(&pf.addr, "pprof-addr", "", "serve live profiles over HTTP, e.g. localhost:6060")
	return pf
}

// start turns on the requested profilers and returns a function that stops
// them and writes the files. The stop function logs what it wrote and how to
// open it.
func (pf *profFlags) start(logger *slog.Logger) (stop func(), err error) {
	var stops []func()
	stopAll := func() {
		for i := len(stops) - 1; i >= 0; i-- {
			stops[i]()
		}
	}
	fail := func(err error) (func(), error) {
		stopAll()
		return nil, err
	}
	written := func(kind, path, view string) {
		var size int64
		if st, err := os.Stat(path); err == nil {
			size = st.Size()
		}
		logger.Info("profile written", "kind", kind, "path", path, "bytes", size, "view", view)
	}

	if pf.cpu != "" {
		f, err := os.Create(pf.cpu)
		if err != nil {
			return fail(err)
		}
		if err := pprof.StartCPUProfile(f); err != nil {
			f.Close()
			return fail(err)
		}
		logger.Info("profiling", "kind", "cpu", "path", pf.cpu)
		stops = append(stops, func() {
			pprof.StopCPUProfile()
			f.Close()
			written("cpu", pf.cpu, "go tool pprof -top "+pf.cpu)
		})
	}

	if pf.trace != "" {
		f, err := os.Create(pf.trace)
		if err != nil {
			return fail(err)
		}
		if err := trace.Start(f); err != nil {
			f.Close()
			return fail(err)
		}
		logger.Info("tracing", "path", pf.trace)
		stops = append(stops, func() {
			trace.Stop()
			f.Close()
			written("trace", pf.trace, "go tool trace "+pf.trace)
		})
	}

	// Block and mutex profiling sample events; they cost a little while on.
	if pf.block != "" || pf.addr != "" {
		runtime.SetBlockProfileRate(int(10 * time.Microsecond)) // record waits of about 10 µs and up
	}
	if pf.mutex != "" || pf.addr != "" {
		runtime.SetMutexProfileFraction(10) // sample 1 in 10 contention events
	}
	if pf.block != "" {
		stops = append(stops, func() { writeProfile(logger, "block", pf.block, written) })
	}
	if pf.mutex != "" {
		stops = append(stops, func() { writeProfile(logger, "mutex", pf.mutex, written) })
	}
	if pf.mem != "" {
		stops = append(stops, func() {
			runtime.GC() // up-to-date live-heap numbers
			writeProfile(logger, "allocs", pf.mem, written)
		})
	}

	if pf.addr != "" {
		ln, err := net.Listen("tcp", pf.addr)
		if err != nil {
			return fail(err)
		}
		srv := &http.Server{Handler: http.DefaultServeMux, ReadHeaderTimeout: 5 * time.Second}
		go srv.Serve(ln)
		logger.Info("live profiles", "url", "http://"+ln.Addr().String()+"/debug/pprof/",
			"cpu_30s", "go tool pprof http://"+ln.Addr().String()+"/debug/pprof/profile?seconds=30")
		stops = append(stops, func() { srv.Close() })
	}
	return stopAll, nil
}

func writeProfile(logger *slog.Logger, name, path string, written func(kind, path, view string)) {
	f, err := os.Create(path)
	if err != nil {
		logger.Error("profile not written", "kind", name, "err", err)
		return
	}
	err = pprof.Lookup(name).WriteTo(f, 0)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		logger.Error("profile not written", "kind", name, "err", err)
		return
	}
	view := "go tool pprof -top " + path
	if name == "allocs" {
		view = "go tool pprof -sample_index=alloc_space -top " + path
	}
	written(name, path, view)
}

// runtimeAttrs are the runtime's health numbers for progress logs: is the
// heap growing, is GC busy, are goroutines piling up?
func runtimeAttrs() []any {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // a brief stop-the-world; fine every few seconds
	return []any{
		"goroutines", runtime.NumGoroutine(),
		"heap_live", fmt.Sprintf("%.1fMiB", float64(m.HeapAlloc)/(1<<20)),
		"heap_sys", fmt.Sprintf("%.1fMiB", float64(m.HeapSys)/(1<<20)),
		"allocated_total", fmt.Sprintf("%.1fMiB", float64(m.TotalAlloc)/(1<<20)),
		"gc_runs", m.NumGC,
		"gc_pause_total", time.Duration(m.PauseTotalNs).Round(time.Microsecond),
		"gc_cpu_pct", fmt.Sprintf("%.2f", 100*m.GCCPUFraction),
	}
}
