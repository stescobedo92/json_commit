package fsutil

import (
	"errors"
	"io"
)

// ErrLocked reports that another process holds the lock.
var ErrLocked = errors.New("locked by another process")

// Lock takes the lock that the file at path stands for, creating the file
// if needed, and holds it until the result is closed or the process ends.
// It fails with ErrLocked instead of waiting when the lock is taken.
//
// The file is left in place when the lock is released: deleting it would
// let two processes lock two different files with the same name.
func Lock(path string) (io.Closer, error) {
	return lockFile(path)
}
