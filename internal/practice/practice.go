// Package practice tells folders and stores made for practice from real ones.
// Only the former may be damaged on purpose.
package practice

import (
	"os"
	"path/filepath"

	"github.com/vinaysinghts/doppel/internal/snapshot"
)

// Marker is a file that doppel testdata leaves in the folders it makes.
const Marker = ".doppel-testdata.json"

// Folder reports whether doppel testdata made dir.
func Folder(dir string) bool {
	st, err := os.Lstat(filepath.Join(dir, Marker))
	return err == nil && st.Mode().IsRegular()
}

// Store reports whether a store with these snapshots holds nothing but backups
// of such folders, and lists the folders. An empty store doesn't count: what
// goes into it is not known yet.
func Store(snaps []snapshot.Snapshot) (roots []string, ok bool) {
	seen := map[string]bool{}
	for _, s := range snaps {
		if s.Client != "" {
			return nil, false // its folder is elsewhere, so it can't be told
		}
		if seen[s.Root] {
			continue
		}
		seen[s.Root] = true
		if !Folder(s.Root) {
			return nil, false
		}
		roots = append(roots, s.Root)
	}
	return roots, len(roots) > 0
}
