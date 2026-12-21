// Package scan walks a directory tree and collects regular files.
package scan

import (
	"io/fs"
	"path/filepath"
)

// File is a regular file found during a walk.
type File struct {
	Path  string
	Size  int64
	Mode  fs.FileMode // permission bits, for restoring the file
	State State       // metadata at walk time; re-checked after hashing
}

// Options controls what Walk collects.
type Options struct {
	// MinSize skips files smaller than this many bytes.
	// Empty files are trivially "duplicates" of each other, so the CLI defaults to 1.
	MinSize int64
}

// Result holds the files found and the per-path errors that were skipped.
// A permission error on one file should not abort a scan of a whole disk.
type Result struct {
	Files  []File
	Errors []error
	// Hardlinks lists extra paths to a file already collected. They share the
	// same bytes on disk, so reporting them as duplicates would promise space
	// that deleting them can't free.
	Hardlinks []string
}

// Walk collects regular files under root. Symlinks, devices, sockets and
// directories are ignored, and only the first path to each hardlinked file is
// kept. Errors on individual entries are recorded, not fatal; only an error on
// root itself is returned.
func Walk(root string, opts Options) (Result, error) {
	var res Result
	seen := make(map[fileID]bool) // only multi-link files are ever added
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				return err
			}
			res.Errors = append(res.Errors, err)
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil // directories, symlinks, devices, sockets
		}
		info, err := d.Info()
		if err != nil {
			res.Errors = append(res.Errors, err) // file vanished mid-scan, etc.
			return nil
		}
		if info.Size() < opts.MinSize {
			return nil
		}
		if id, multiLink := identity(info); multiLink {
			if seen[id] {
				res.Hardlinks = append(res.Hardlinks, path)
				return nil
			}
			seen[id] = true
		}
		res.Files = append(res.Files, File{Path: path, Size: info.Size(), Mode: info.Mode().Perm(), State: StateOf(info)})
		return nil
	})
	return res, err
}
