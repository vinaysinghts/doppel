package hashing

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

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
			if err := os.WriteFile(p, []byte(tt.body), 0o644); err != nil {
				t.Fatal(err)
			}
			got, n, err := h.File(context.Background(), p)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want || n != int64(len(tt.body)) {
				t.Errorf("got %s (%d bytes), want %s (%d bytes)", got, n, tt.want, len(tt.body))
			}
		})
	}
}

func TestHasherStopsWhenCancelled(t *testing.T) {
	p := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(p, make([]byte, 3*bufSize), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, n, err := NewHasher().File(ctx, p)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if n != 0 {
		t.Errorf("read %d bytes after cancel, want 0", n)
	}
}

func BenchmarkHasherReuse(b *testing.B) {
	p := filepath.Join(b.TempDir(), "f")
	if err := os.WriteFile(p, make([]byte, 64<<10), 0o644); err != nil {
		b.Fatal(err)
	}
	h := NewHasher()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := h.File(context.Background(), p); err != nil {
			b.Fatal(err)
		}
	}
}
