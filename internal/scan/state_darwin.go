//go:build darwin

package scan

import (
	"io/fs"
	"syscall"
)

// sysState returns ctime and inode. macOS names the ctime field Ctimespec.
func sysState(info fs.FileInfo) (ctimeSec, ctimeNsec int64, ino uint64) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, 0
	}
	return int64(st.Ctimespec.Sec), int64(st.Ctimespec.Nsec), uint64(st.Ino)
}
