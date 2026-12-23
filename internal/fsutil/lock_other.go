//go:build !(windows || darwin || dragonfly || freebsd || linux || netbsd || openbsd)

package fsutil

import "os"

// lockFile only creates the file: this system has no lock this package
// knows how to take, so nothing stops a second process.
func lockFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
}
