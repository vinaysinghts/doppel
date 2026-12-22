//go:build !unix

package store

import "os"

// lockDir on systems without flock: the file is created but not locked.
// doppel's tested platforms are Linux and macOS.
func lockDir(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
}
