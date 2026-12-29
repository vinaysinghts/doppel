package store

import "os"

// LockFile takes a lock that lasts until the file is closed or the process
// ends. If another process has it, the error is ErrLocked.
func LockFile(path string) (*os.File, error) { return lockDir(path) }
