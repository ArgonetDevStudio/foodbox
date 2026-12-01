//go:build !unix

package writerlock

import "errors"

var errUnsupported = errors.New("database writer lock requires a Unix platform")

// TryAcquire always fails on platforms without flock(2), so every instance
// stays read-only.
func (lock *Lock) TryAcquire() (bool, error) {
	return false, errUnsupported
}

// Verify returns nil because the lock can never be held.
func (lock *Lock) Verify() error {
	return nil
}
