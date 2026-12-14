package hashing

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vinaysinghts/doppel/internal/scan"
)

// walked returns p as the walk would: path, size and state at this moment.
func walked(t testing.TB, p string) scan.File {
	t.Helper()
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return scan.File{Path: p, Size: info.Size(), State: scan.StateOf(info)}
}

func write(t testing.TB, p, body string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestHasherFile(t *testing.T) {
	dir := t.TempDir()
	tests := []struct {
		name, body, want string
	}{
		// Known SHA-256 test vectors.
		{"empty", "", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
		{"abc", "abc", "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"},
	}
	h := NewHasher() // reused across cases on purpose: proves Reset works
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := filepath.Join(dir, tt.name)
			write(t, p, tt.body)
			got, n, err := h.File(context.Background(), walked(t, p))
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want || n != int64(len(tt.body)) {
				t.Errorf("got %s (%d bytes), want %s (%d bytes)", got, n, tt.want, len(tt.body))
			}
		})
	}
}

func TestHasherDetectsChange(t *testing.T) {
	future := time.Now().Add(time.Hour)
	tests := []struct {
		name       string
		beforeOpen func(p string) // runs after the walk, before hashing
		midRead    func(p string) // runs after reading, before the final check
	}{
		{
			name:       "grew between walk and hash",
			beforeOpen: func(p string) { appendTo(t, p, "more") },
		},
		{
			name: "same size, new content, between walk and hash",
			beforeOpen: func(p string) {
				write(t, p, "HELLO")
				os.Chtimes(p, future, future)
			},
		},
		{
			name:    "appended while being read",
			midRead: func(p string) { appendTo(t, p, "more") },
		},
		{
			name: "rewritten same size while being read",
			midRead: func(p string) {
				write(t, p, "HELLO")
				os.Chtimes(p, future, future)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "f")
			write(t, p, "hello")
			f := walked(t, p)
			if tt.beforeOpen != nil {
				tt.beforeOpen(p)
			}
			h := NewHasher()
			if tt.midRead != nil {
				h.afterRead = func() { tt.midRead(p) }
			}
			_, _, err := h.File(context.Background(), f)
			if !errors.Is(err, scan.ErrChanged) {
				t.Fatalf("err = %v, want scan.ErrChanged", err)
			}
		})
	}
}

func TestHasherUnchangedFilePasses(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	write(t, p, "stable")
	if _, _, err := NewHasher().File(context.Background(), walked(t, p)); err != nil {
		t.Fatalf("unchanged file reported as: %v", err)
	}
}

func TestHasherStopsWhenCancelled(t *testing.T) {
	p := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(p, make([]byte, 3*bufSize), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, n, err := NewHasher().File(ctx, walked(t, p))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if n != 0 {
		t.Errorf("read %d bytes after cancel, want 0", n)
	}
}

func appendTo(t testing.TB, p, s string) {
	t.Helper()
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkHasherReuse(b *testing.B) {
	p := filepath.Join(b.TempDir(), "f")
	if err := os.WriteFile(p, make([]byte, 64<<10), 0o644); err != nil {
		b.Fatal(err)
	}
	f := walked(b, p)
	h := NewHasher()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := h.File(context.Background(), f); err != nil {
			b.Fatal(err)
		}
	}
}
