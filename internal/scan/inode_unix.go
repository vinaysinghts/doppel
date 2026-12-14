//go:build unix

package scan

import (
	"io/fs"
	"syscall"
)

// fileID identifies a file on disk independent of its path. Two paths with the
// same (device, inode) are hardlinks to the same bytes: deleting one frees nothing.
type fileID struct {
	dev uint64
	ino uint64
}

// identity returns the file's (device, inode) and whether it has more than one
// link. Files with a single link can never be hardlink duplicates, so Walk does
// not track them; that keeps the "seen" map small on normal folders.
//
// Stat_t field types differ by OS (Dev is int32 on macOS, uint64 on Linux), so
// every field is converted to uint64.
func identity(info fs.FileInfo) (id fileID, multiLink bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, false
	}
	return fileID{dev: uint64(st.Dev), ino: uint64(st.Ino)}, uint64(st.Nlink) > 1
}
