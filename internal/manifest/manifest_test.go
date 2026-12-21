package manifest

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/vinaysinghts/doppel/internal/segment"
)

func sample() []Entry {
	var out []Entry
	for i := 0; i < 50; i++ {
		e := Entry{Path: fmt.Sprintf("dir%02d/file.txt", i), Mode: 0o644, Size: int64(i * 1000),
			MTimeNs: 1_700_000_000_000_000_000 + int64(i), CTimeNs: -5, Inode: uint64(i) << 40}
		for c := 0; c < i%4; c++ {
			e.Chunks = append(e.Chunks, segment.Fingerprint(sha256.Sum256([]byte{byte(i), byte(c)})))
		}
		out = append(out, e)
	}
	return out
}

func encode(t *testing.T, es []Entry) []byte {
	t.Helper()
	var b bytes.Buffer
	w := NewWriter(&b)
	for _, e := range es {
		if err := w.Add(e); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := w.Close(); err != nil || n != len(es) {
		t.Fatalf("Close: %d, %v", n, err)
	}
	return b.Bytes()
}

func TestRoundTrip(t *testing.T) {
	want := sample()
	got, err := ReadAll(bytes.NewReader(encode(t, want)))
	if err != nil {
		t.Fatal(err)
	}
	for i := range want { // nil and empty chunk lists compare equal for our purpose
		if len(want[i].Chunks) == 0 {
			want[i].Chunks = []segment.Fingerprint{}
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal("entries changed through encode/decode")
	}
}

func TestEmptyManifest(t *testing.T) {
	got, err := ReadAll(bytes.NewReader(encode(t, nil)))
	if err != nil || len(got) != 0 {
		t.Fatalf("empty manifest: %v, %d entries", err, len(got))
	}
}

// Same entries → same bytes: what lets an unchanged folder's manifest dedupe.
func TestDeterministic(t *testing.T) {
	if !bytes.Equal(encode(t, sample()), encode(t, sample())) {
		t.Fatal("same entries encoded differently")
	}
}

func TestWriterRejectsUnsortedOrEmpty(t *testing.T) {
	for name, es := range map[string][]Entry{
		"unsorted":  {{Path: "b"}, {Path: "a"}},
		"duplicate": {{Path: "a"}, {Path: "a"}},
		"empty":     {{Path: ""}},
	} {
		w := NewWriter(&bytes.Buffer{})
		var err error
		for _, e := range es {
			if err = w.Add(e); err != nil {
				break
			}
		}
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Any truncation is detected: a cut-off manifest must never look complete.
func TestTruncationDetected(t *testing.T) {
	b := encode(t, sample())
	for cut := 0; cut < len(b); cut += 37 {
		if _, err := ReadAll(bytes.NewReader(b[:cut])); !errors.Is(err, ErrBad) {
			t.Fatalf("cut at %d of %d: err = %v, want ErrBad", cut, len(b), err)
		}
	}
}

func TestHugeCountsRejected(t *testing.T) {
	// header, path "a", mode, size, mtime, ctime, inode, then an absurd chunk count
	b := []byte("dpmf\x01\x01a\x00\x00\x00\x00\x00\xff\xff\xff\xff\x0f")
	if _, err := ReadAll(bytes.NewReader(b)); !errors.Is(err, ErrBad) {
		t.Fatalf("err = %v, want ErrBad for a 4-billion chunk count", err)
	}
}
