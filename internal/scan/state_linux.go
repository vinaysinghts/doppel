//go:build linux

package scan

import (
	"io/fs"
	"syscall"
)

// sysState returns ctime and inode. Linux names the ctime field Ctim.
func sysState(info fs.FileInfo) (ctimeSec, ctimeNsec int64, ino uint64) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, 0
	}
	return int64(st.Ctim.Sec), int64(st.Ctim.Nsec), uint64(st.Ino)
}
