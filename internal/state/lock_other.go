//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package state

import "os"

// acquireWriterLock is a no-op where flock is unavailable; deployments must
// then ensure a single writer (one replica, Recreate strategy).
func acquireWriterLock(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
}
