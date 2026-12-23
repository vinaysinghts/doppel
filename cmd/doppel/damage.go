package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"

	"github.com/vinaysinghts/doppel/internal/practice"
	"github.com/vinaysinghts/doppel/internal/shared"
	"github.com/vinaysinghts/doppel/internal/snapshot"
	"github.com/vinaysinghts/doppel/internal/store"
)

// damage changes one byte of a practice store, to see what verify and the next
// backup make of it. It picks a chunk whose file still is as it was backed up,
// so that the next backup can repair it.
func damage(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("damage", flag.ContinueOnError)
	fl.SetOutput(stderr)
	dir := fl.String("store", "", "practice store: one that holds only backups of testdata folders")
	lf := addLogFlags(fl)
	if err := fl.Parse(args); err != nil || *dir == "" || fl.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: doppel damage -store DIR   (only for stores that hold nothing but testdata backups)")
		return 2
	}
	logger, closeLog, err := lf.newLogger(stderr, "damage")
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 2
	}
	defer closeLog()
	work := func() error {
		d, err := damageStore(*dir)
		if err != nil {
			return err
		}
		logger.Info("damage finished", "path", d.path, "segment", d.segment, "offset", d.offset, "chunk_bytes", d.size)
		fmt.Fprintf(stdout, "changed 1 byte: segment %d, byte %d. It is in a chunk of %d bytes that %s needs\n", d.segment, d.offset, d.size, d.path)
		fmt.Fprintf(stdout, "next: doppel verify, then back up again, then verify\n")
		return nil
	}
	if set := shared.From(ctx); set != nil {
		err = set.WhileClosed(ctx, *dir, work) // an open store would not notice
	} else {
		err = work()
	}
	if err != nil {
		fmt.Fprintf(stderr, "doppel: %v\n", err)
		return 1
	}
	return 0
}

type damaged struct {
	path         string
	segment      uint32
	offset, size int64
}

func damageStore(dir string) (d damaged, err error) {
	if !store.Exists(dir) {
		return d, fmt.Errorf("no store in %s", dir)
	}
	s, _, err := store.Open(dir, store.Options{}) // takes the lock, so nobody is writing
	if err != nil {
		return d, err
	}
	defer s.Close()
	snaps, err := snapshot.List(dir)
	if err != nil {
		return d, err
	}
	if _, ok := practice.Store(snaps); !ok {
		return d, fmt.Errorf("%s doesn't hold only backups of testdata folders, so it is not touched", dir)
	}
	segs, err := s.Segments()
	if err != nil {
		return d, err
	}
	// The last segment is the one that recovery looks at when the store opens.
	last, snap := segs[len(segs)-1].ID, snaps[len(snaps)-1]
	mr, err := snapshot.OpenManifest(s, snap)
	if err != nil {
		return d, err
	}
	n := 0
	for {
		e, err := mr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return d, err
		}
		st, err := os.Stat(filepath.Join(snap.Root, filepath.FromSlash(e.Path)))
		if err != nil || st.Size() != e.Size || st.ModTime().UnixNano() != e.MTimeNs {
			continue
		}
		for _, fp := range e.Chunks {
			loc, ok := s.Lookup(fp)
			if !ok || loc.Segment != last || loc.Length == 0 {
				continue
			}
			if n++; rand.IntN(n) == 0 { // each candidate is equally likely, without a list of them
				d = damaged{e.Path, loc.Segment, loc.Offset + store.RecordHeader + int64(loc.Length)/2, int64(loc.Length)}
			}
		}
	}
	if n == 0 {
		return d, errors.New("nothing to damage: the newest segment holds no chunk of the latest backup. Back up again first; if nothing is stored then, change the test files and back up")
	}
	if err := s.Close(); err != nil { // saves the checkpoint
		return d, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "log", fmt.Sprintf("seg-%08d.log", d.segment)), os.O_RDWR, 0)
	if err != nil {
		return d, err
	}
	b := make([]byte, 1)
	_, err = f.ReadAt(b, d.offset)
	if err == nil {
		b[0] ^= 0xff
		_, err = f.WriteAt(b, d.offset)
	}
	return d, errors.Join(err, f.Close())
}
