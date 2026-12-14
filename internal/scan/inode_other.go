//go:build !unix

package scan

import "io/fs"

type fileID struct{}

// identity is unsupported on this platform (e.g. Windows), so hardlinks are not
// detected and every path is treated as a separate file.
func identity(fs.FileInfo) (fileID, bool) { return fileID{}, false }
