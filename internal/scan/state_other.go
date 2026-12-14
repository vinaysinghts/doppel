//go:build !linux && !darwin

package scan

import "io/fs"

// sysState is not implemented on this OS; size and mtime are still compared.
func sysState(fs.FileInfo) (ctimeSec, ctimeNsec int64, ino uint64) { return 0, 0, 0 }
