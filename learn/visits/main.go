// Visits counts how often its page was opened, and keeps the number in a file.
// It is small on purpose: the exercise is everything around it (Dockerfile,
// metrics, alerts, dashboard, Kubernetes, Helm).
package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

func main() {
	dir := os.Getenv("DATA_DIR") // where the number is kept
	if dir == "" {
		dir = "."
	}
	file := filepath.Join(dir, "visits.txt")
	host, _ := os.Hostname()

	var mu sync.Mutex // two visits at once must not read the same number
	http.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		b, _ := os.ReadFile(file) // no file yet: start at 0
		n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		n++
		if err := os.WriteFile(file, []byte(strconv.Itoa(n)), 0o644); err != nil {
			log.Print(err)
			http.Error(w, "can't save the number", http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, "visit %d, answered by %s\n", n, host)
	})
	http.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "ok")
	})

	log.Printf("listening on :8080, the number is in %s", file)
	log.Fatal(http.ListenAndServe(":8080", nil))
}
