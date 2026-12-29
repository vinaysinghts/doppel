package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// minToken is the shortest token accepted. Nothing slows down guessing, so it
// has to be too long to guess: `openssl rand -hex 32` makes a good one.
const minToken = 20

// tokenFile reads a token from a file, and again when the file has changed.
// A file rather than a flag: flags are visible to every user of the machine,
// and Kubernetes can replace a mounted secret without restarting the pod.
type tokenFile struct {
	path string

	mu      sync.Mutex
	checked time.Time
	token   string
}

func readToken(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	t := strings.TrimSpace(string(b))
	if len(t) < minToken {
		return "", fmt.Errorf("the token in %s is shorter than %d characters; `openssl rand -hex 32` makes one", path, minToken)
	}
	return t, nil
}

// get returns the current token. If the file can't be read any more, the last
// good one stays valid: a server that locks everyone out helps nobody.
func (f *tokenFile) get() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if time.Since(f.checked) > 5*time.Second {
		f.checked = time.Now()
		if t, err := readToken(f.path); err == nil {
			f.token = t
		}
	}
	return f.token
}

// requireToken lets only requests with the token through: programs send it as
// a bearer token, and a browser asks for it as the password of any user name.
func requireToken(f *tokenFile, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			_, got, _ = r.BasicAuth()
		}
		// Hashes have one length, so the time taken says nothing about the token.
		a, b := sha256.Sum256([]byte(got)), sha256.Sum256([]byte(f.get()))
		if subtle.ConstantTimeCompare(a[:], b[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="doppel: any user name, the token as password", charset="UTF-8"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprintln(w, `{"code":"unauthorized","error":"this server needs its token (-token-file)"}`)
			return
		}
		next.ServeHTTP(w, r)
	})
}
