package segment

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// payload is deterministic test data: record i is always the same bytes.
func payload(i int) []byte {
	n := 1 + (i*7919)%3000
	b := make([]byte, n)
	for j := range b {
		b[j] = byte(i*31 + j)
	}
	if n >= 8 {
		binary.LittleEndian.PutUint64(b, uint64(i))
	}
	return b
}

func fpOf(b []byte) Fingerprint { return sha256.Sum256(b) }

func mustOpen(t *testing.T, dir string, opt Options) (*Log, Recovery) {
	t.Helper()
	l, rec, err := Open(dir, opt)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return l, rec
}

func scanAll(t *testing.T, l *Log) []Location {
	t.Helper()
	var locs []Location
	if err := l.Scan(func(loc Location, _ Fingerprint) error { locs = append(locs, loc); return nil }); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	return locs
}

func checkRead(t *testing.T, l *Log, loc Location, i int) {
	t.Helper()
	fp, data, err := l.Read(loc)
	if err != nil {
		t.Fatalf("Read record %d at %+v: %v", i, loc, err)
	}
	if want := payload(i); !bytes.Equal(data, want) || fp != fpOf(want) {
		t.Fatalf("record %d at %+v: wrong contents", i, loc)
	}
}

func TestRecordRoundTripAndRejectsDamage(t *testing.T) {
	data := []byte("hello, chunk")
	fp := fpOf(data)
	b := encode(nil, &fp, data)
	gotFP, gotData, n, err := decode(b)
	if err != nil || n != len(b) || gotFP != fp || !bytes.Equal(gotData, data) {
		t.Fatalf("round trip failed: n=%d err=%v", n, err)
	}
	// Flipping any single bit anywhere must be caught.
	for i := range b {
		for bit := 0; bit < 8; bit++ {
			c := append([]byte(nil), b...)
			c[i] ^= 1 << bit
			if _, _, _, err := decode(c); err == nil {
				t.Fatalf("flip of byte %d bit %d not detected", i, bit)
			}
		}
	}
	// Every truncation must be caught.
	for cut := 0; cut < len(b); cut++ {
		if _, _, _, err := decode(b[:cut]); err == nil {
			t.Fatalf("record cut to %d bytes not detected", cut)
		}
	}
}

func TestPutReadReopen(t *testing.T) {
	dir := t.TempDir()
	l, rec := mustOpen(t, dir, Options{})
	if rec.Segments != 0 {
		t.Fatalf("new log found %d segments", rec.Segments)
	}
	var locs []Location
	for i := 0; i < 100; i++ {
		loc, err := l.Put(fpOf(payload(i)), payload(i))
		if err != nil {
			t.Fatal(err)
		}
		locs = append(locs, loc)
	}
	for i, loc := range locs {
		checkRead(t, l, loc, i)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Put(Fingerprint{}, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("Put after Close = %v, want ErrClosed", err)
	}

	l, rec = mustOpen(t, dir, Options{})
	defer l.Close()
	if rec.TailRecords != 100 || rec.TruncatedBytes != 0 {
		t.Fatalf("clean reopen: %+v", rec)
	}
	for i, loc := range locs {
		checkRead(t, l, loc, i)
	}
	if got := scanAll(t, l); len(got) != 100 || got[99] != locs[99] {
		t.Fatalf("Scan found %d records", len(got))
	}
}

func TestRotationAcrossSegments(t *testing.T) {
	dir := t.TempDir()
	l, _ := mustOpen(t, dir, Options{MaxSegmentBytes: 8 << 10})
	var locs []Location
	for i := 0; i < 60; i++ {
		loc, err := l.Put(fpOf(payload(i)), payload(i))
		if err != nil {
			t.Fatal(err)
		}
		locs = append(locs, loc)
	}
	l.Close()
	if locs[59].Segment < 5 {
		t.Fatalf("expected many segments, last record is in segment %d", locs[59].Segment)
	}
	for i := 1; i < len(locs); i++ {
		if locs[i].Segment < locs[i-1].Segment {
			t.Fatal("segment numbers went backwards")
		}
	}

	l, rec := mustOpen(t, dir, Options{MaxSegmentBytes: 8 << 10})
	defer l.Close()
	if rec.Segments != int(locs[59].Segment) {
		t.Fatalf("found %d segments, want %d", rec.Segments, locs[59].Segment)
	}
	got := scanAll(t, l)
	if len(got) != 60 {
		t.Fatalf("Scan found %d records, want 60", len(got))
	}
	for i, loc := range got {
		if loc != locs[i] {
			t.Fatalf("record %d: Scan %+v, Put %+v", i, loc, locs[i])
		}
		checkRead(t, l, loc, i)
	}
}

// writeRecords makes a fresh log with n records and returns the segment path
// and each record's start offset (plus the end offset at index n).
func writeRecords(t *testing.T, dir string, n int) (string, []int64) {
	t.Helper()
	l, _ := mustOpen(t, dir, Options{})
	var offs []int64
	for i := 0; i < n; i++ {
		loc, err := l.Put(fpOf(payload(i)), payload(i))
		if err != nil {
			t.Fatal(err)
		}
		offs = append(offs, loc.Offset)
	}
	l.Close()
	path := filepath.Join(dir, segName(1))
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, append(offs, st.Size())
}

// A crash can cut the last record at any byte. Every cut must recover to
// exactly the earlier records, and the log must accept new writes after.
func TestTornTailEveryCut(t *testing.T) {
	src := t.TempDir()
	path, offs := writeRecords(t, src, 5)
	full, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	last, end := offs[4], offs[5]

	for cut := last; cut < end; cut++ {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, segName(1)), full[:cut], 0o644); err != nil {
			t.Fatal(err)
		}
		l, rec, err := Open(dir, Options{})
		if err != nil {
			t.Fatalf("cut %d: Open: %v", cut, err)
		}
		if rec.TailRecords != 4 || rec.TruncatedBytes != cut-last || rec.ValidAfterCut != 0 {
			t.Fatalf("cut %d: recovery %+v", cut, rec)
		}
		loc, err := l.Put(fpOf(payload(4)), payload(4))
		if err != nil {
			t.Fatalf("cut %d: Put after recovery: %v", cut, err)
		}
		if loc.Offset != last {
			t.Fatalf("cut %d: new record at %d, want %d (where the torn one started)", cut, loc.Offset, last)
		}
		if got := len(scanAll(t, l)); got != 5 {
			t.Fatalf("cut %d: %d records after rewrite", cut, got)
		}
		l.Close()
	}
}

// Garbage after the last record (e.g. zeros from a file extended but never
// written) is a torn tail too.
func TestGarbageTailIsTruncated(t *testing.T) {
	dir := t.TempDir()
	path, offs := writeRecords(t, dir, 3)
	f, _ := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	f.Write(make([]byte, 4096))
	f.Close()
	l, rec := mustOpen(t, dir, Options{})
	defer l.Close()
	if rec.TailRecords != 3 || rec.TruncatedBytes != 4096 {
		t.Fatalf("recovery %+v", rec)
	}
	if st, _ := os.Stat(path); st.Size() != offs[3] {
		t.Fatalf("file is %d bytes, want %d", st.Size(), offs[3])
	}
}

// A bad record with valid ones after it is not a crash; it's corruption.
// Default: keep what's before it, save what's after, report it.
// Strict: refuse to open.
func TestMidLogCorruption(t *testing.T) {
	src := t.TempDir()
	path, offs := writeRecords(t, src, 5)
	full, _ := os.ReadFile(path)
	bad := append([]byte(nil), full...)
	bad[offs[2]+headerSize] ^= 0xff // damage the data of record 2

	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, segName(1)), bad, 0o644)
	if _, _, err := Open(dir, Options{Strict: true}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Strict Open = %v, want ErrCorrupt", err)
	}
	if st, _ := os.Stat(filepath.Join(dir, segName(1))); st.Size() != int64(len(bad)) {
		t.Fatal("Strict mode changed the file")
	}

	l, rec := mustOpen(t, dir, Options{})
	defer l.Close()
	if rec.TailRecords != 2 || rec.ValidAfterCut != 2 {
		t.Fatalf("recovery %+v, want 2 kept and 2 valid after the cut", rec)
	}
	saved, err := os.ReadFile(rec.DroppedFile)
	if err != nil || !bytes.Equal(saved, bad[offs[2]:]) {
		t.Fatalf("dropped bytes not saved intact: %v", err)
	}
}

func TestReadDetectsCorruption(t *testing.T) {
	dir := t.TempDir()
	l, _ := mustOpen(t, dir, Options{})
	defer l.Close()
	loc, _ := l.Put(fpOf(payload(1)), payload(1))
	f, _ := os.OpenFile(filepath.Join(dir, segName(1)), os.O_WRONLY, 0)
	f.WriteAt([]byte{0xAA}, loc.Offset+headerSize+3)
	f.Close()
	if _, _, err := l.Read(loc); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Read of damaged record = %v, want ErrCorrupt", err)
	}
	if err := l.Scan(func(Location, Fingerprint) error { return nil }); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Scan over damaged record = %v, want ErrCorrupt", err)
	}
}

// 32 writers, each Put waits for durability. With a slow "disk", group commit
// must make one fsync cover many Puts.
func TestGroupCommitSharesFsyncs(t *testing.T) {
	l, _ := mustOpen(t, t.TempDir(), Options{})
	defer l.Close()
	var fsyncs atomic.Int64
	l.syncFile = func(f *os.File) error {
		fsyncs.Add(1)
		time.Sleep(2 * time.Millisecond) // a slow disk
		return f.Sync()
	}
	const writers, each = 32, 20
	var wg sync.WaitGroup
	locs := make([][]Location, writers)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for j := 0; j < each; j++ {
				i := w*each + j
				loc, err := l.Put(fpOf(payload(i)), payload(i))
				if err != nil {
					t.Error(err)
					return
				}
				locs[w] = append(locs[w], loc)
			}
		}(w)
	}
	wg.Wait()
	puts := int64(writers * each)
	t.Logf("%d Puts, %d fsyncs (%.1f Puts per fsync)", puts, fsyncs.Load(), float64(puts)/float64(fsyncs.Load()))
	if fsyncs.Load() > puts/4 {
		t.Fatalf("%d fsyncs for %d Puts: group commit isn't batching", fsyncs.Load(), puts)
	}
	for w := range locs {
		for j, loc := range locs[w] {
			checkRead(t, l, loc, w*each+j)
		}
	}
}

// After a failed fsync the log must refuse all further work (fsyncgate).
func TestFsyncFailureIsSticky(t *testing.T) {
	l, _ := mustOpen(t, t.TempDir(), Options{})
	defer l.Close()
	boom := errors.New("EIO")
	l.syncFile = func(*os.File) error { return boom }
	if _, err := l.Put(fpOf(payload(1)), payload(1)); !errors.Is(err, boom) {
		t.Fatalf("Put = %v, want the fsync error", err)
	}
	l.syncFile = (*os.File).Sync // the "disk" recovers; the log must not trust it
	if _, err := l.Put(fpOf(payload(2)), payload(2)); !errors.Is(err, boom) {
		t.Fatalf("Put after failed fsync = %v, want the sticky error", err)
	}
	if err := l.Sync(); !errors.Is(err, boom) {
		t.Fatalf("Sync after failed fsync = %v, want the sticky error", err)
	}
}

func TestRejectsOversizedRecord(t *testing.T) {
	l, _ := mustOpen(t, t.TempDir(), Options{})
	defer l.Close()
	if _, err := l.Append(Fingerprint{}, make([]byte, MaxRecord+1)); err == nil {
		t.Fatal("oversized record accepted")
	}
}

// The real thing: a child process Puts as fast as it can from 8 goroutines
// and prints each Location after Put returns. We SIGKILL it mid-write, then
// every acknowledged record must read back intact.
//
// SIGKILL kills the process, not the machine: the page cache survives, so
// this proves "ack only after the write" and torn-tail recovery, not power
// loss. Power loss needs a VM or dm-flakey (ADR 0009).
func TestCrashKeepsAcknowledgedRecords(t *testing.T) {
	if dir := os.Getenv("DOPPEL_SEGMENT_CRASH_CHILD"); dir != "" {
		crashChild(dir)
		return
	}
	if runtime.GOOS == "windows" || testing.Short() {
		t.Skip("needs a killable child process")
	}
	for round := 0; round < 5; round++ {
		dir := t.TempDir()
		cmd := exec.Command(os.Args[0], "-test.run=^TestCrashKeepsAcknowledgedRecords$")
		cmd.Env = append(os.Environ(), "DOPPEL_SEGMENT_CRASH_CHILD="+dir)
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		type ack struct {
			loc Location
			i   int
		}
		var acks []ack
		sc := bufio.NewScanner(out)
		target := 300 + round*200
		for sc.Scan() && len(acks) < target {
			var a ack
			if _, err := fmt.Sscanf(sc.Text(), "ack %d %d %d %d", &a.i, &a.loc.Segment, &a.loc.Offset, &a.loc.Length); err == nil {
				acks = append(acks, a)
			}
		}
		cmd.Process.Kill() // SIGKILL: no deferred Close, no cleanup
		cmd.Wait()
		if len(acks) < target {
			t.Fatalf("child produced only %d acks", len(acks))
		}

		l, rec, err := Open(dir, Options{MaxSegmentBytes: 64 << 10})
		if err != nil {
			t.Fatalf("round %d: Open after kill: %v", round, err)
		}
		for _, a := range acks {
			checkRead(t, l, a.loc, a.i)
		}
		total := len(scanAll(t, l))
		t.Logf("round %d: %d acked, %d on disk, %d segments, cut %d bytes",
			round, len(acks), total, rec.Segments, rec.TruncatedBytes)
		if total < len(acks) {
			t.Fatalf("round %d: %d records on disk but %d were acknowledged", round, total, len(acks))
		}
		l.Close()
	}
}

func crashChild(dir string) {
	l, _, err := Open(dir, Options{MaxSegmentBytes: 64 << 10}) // small: exercise rotation too
	if err != nil {
		fmt.Println("open:", err)
		os.Exit(1)
	}
	var next atomic.Int64
	var outMu sync.Mutex
	w := bufio.NewWriter(os.Stdout)
	for g := 0; g < 8; g++ {
		go func() {
			for {
				i := int(next.Add(1))
				loc, err := l.Put(fpOf(payload(i)), payload(i))
				if err != nil {
					os.Exit(1)
				}
				outMu.Lock() // print only after Put returned: that's the ack
				fmt.Fprintf(w, "ack %d %d %d %d\n", i, loc.Segment, loc.Offset, loc.Length)
				w.Flush()
				outMu.Unlock()
			}
		}()
	}
	select {} // until killed
}

func TestScanFromReplaysOnlyTheTail(t *testing.T) {
	dir := t.TempDir()
	l, _ := mustOpen(t, dir, Options{MaxSegmentBytes: 8 << 10})
	defer l.Close()
	for i := 0; i < 20; i++ {
		l.Put(fpOf(payload(i)), payload(i))
	}
	mid := l.End()
	var want []Location
	for i := 20; i < 45; i++ {
		loc, _ := l.Put(fpOf(payload(i)), payload(i))
		want = append(want, loc)
	}
	var got []Location
	if err := l.ScanFrom(mid, func(loc Location, _ Fingerprint) error { got = append(got, loc); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) || got[0] != want[0] || got[len(got)-1] != want[len(want)-1] {
		t.Fatalf("ScanFrom returned %d records, want the %d after the mark", len(got), len(want))
	}
	if err := l.ScanFrom(l.End(), func(Location, Fingerprint) error { t.Fatal("record past the end"); return nil }); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Position{{Segment: 999}, {Segment: mid.Segment, Offset: 1 << 40}} {
		if err := l.ScanFrom(bad, func(Location, Fingerprint) error { return nil }); !errors.Is(err, ErrBadPosition) {
			t.Fatalf("ScanFrom(%+v) = %v, want ErrBadPosition", bad, err)
		}
	}
}

func TestSegmentsScanSegmentRemove(t *testing.T) {
	dir := t.TempDir()
	l, _ := mustOpen(t, dir, Options{MaxSegmentBytes: 8 << 10})
	var locs []Location
	for i := 0; i < 40; i++ {
		loc, _ := l.Put(fpOf(payload(i)), payload(i))
		locs = append(locs, loc)
	}
	segs, err := l.Segments()
	if err != nil || len(segs) < 3 || !segs[len(segs)-1].Active || segs[0].Active {
		t.Fatalf("Segments = %+v, %v", segs, err)
	}
	first := segs[0].ID
	n := 0
	if err := l.ScanSegment(first, func(loc Location, _ Fingerprint) error {
		if loc.Segment != first {
			t.Fatalf("record from segment %d", loc.Segment)
		}
		n++
		return nil
	}); err != nil || n == 0 {
		t.Fatalf("ScanSegment: %d records, %v", n, err)
	}
	if err := l.ScanSegment(segs[len(segs)-1].ID, func(Location, Fingerprint) error { return nil }); err == nil {
		t.Fatal("ScanSegment of the active segment allowed")
	}
	if err := l.Remove(segs[len(segs)-1].ID); err == nil {
		t.Fatal("Remove of the active segment allowed")
	}
	if err := l.Remove(first); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, segName(first))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("segment file still there")
	}
	if _, _, err := l.Read(locs[0]); err == nil {
		t.Fatal("Read from a removed segment succeeded")
	}
	l.Close()

	// A gap in segment numbers must not confuse Open or Scan.
	l, rec := mustOpen(t, dir, Options{MaxSegmentBytes: 8 << 10})
	defer l.Close()
	if rec.Segments != len(segs)-1 {
		t.Fatalf("reopen found %d segments, want %d", rec.Segments, len(segs)-1)
	}
	got := scanAll(t, l)
	if len(got) != 40-n {
		t.Fatalf("Scan after removal: %d records, want %d", len(got), 40-n)
	}
	checkRead(t, l, locs[39], 39)
}

func TestSeal(t *testing.T) {
	l, _ := mustOpen(t, t.TempDir(), Options{})
	defer l.Close()
	if err := l.Seal(); err != nil { // empty: nothing to do
		t.Fatal(err)
	}
	if segs, _ := l.Segments(); len(segs) != 1 {
		t.Fatalf("sealing an empty segment made %d segments", len(segs))
	}
	loc, _ := l.Put(fpOf(payload(1)), payload(1))
	if err := l.Seal(); err != nil {
		t.Fatal(err)
	}
	segs, _ := l.Segments()
	if len(segs) != 2 || segs[0].Active || !segs[1].Active || segs[1].Size != 0 {
		t.Fatalf("after Seal: %+v", segs)
	}
	checkRead(t, l, loc, 1)
}
