//go:build linux || darwin

package main

import "syscall"

// diskFree is the space available to this user on path's filesystem.
func diskFree(path string) int64 {
	var st syscall.Statfs_t
	if syscall.Statfs(path, &st) != nil {
		return -1
	}
	return int64(uint64(st.Bavail) * uint64(st.Bsize))
}
