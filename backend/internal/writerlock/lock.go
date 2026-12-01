// Package writerlock elects the single Foodbox instance allowed to write the
// file database. The election is an exclusive flock(2) on a file inside the
// database directory, so it is shared by every process and container that
// mounts the same host directory, and the kernel releases it when the holder
// exits for any reason, including SIGKILL.
package writerlock

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// Filename is the lock file kept next to db.json. Deployment snapshot,
// validation, and restore helpers ignore it.
const Filename = ".writer.lock"

// ErrLost reports that the lock path no longer refers to the locked file, so
// another instance could acquire a different file at the same path.
var ErrLost = errors.New("database writer lock file was removed or replaced")

// Lock is a non-blocking exclusive lock on Filename in one directory.
type Lock struct {
	path  string
	mutex sync.Mutex
	file  *os.File
}

// New returns an unacquired lock for directory.
func New(directory string) *Lock {
	return &Lock{path: filepath.Join(directory, Filename)}
}

// Path returns the lock file path.
func (lock *Lock) Path() string {
	return lock.path
}

// Held reports whether this Lock currently owns the lock.
func (lock *Lock) Held() bool {
	lock.mutex.Lock()
	defer lock.mutex.Unlock()
	return lock.file != nil
}

// Release unlocks and closes the lock file. Production writers never call it:
// the lock must outlive every goroutine that may still write, so it is
// released by process exit.
func (lock *Lock) Release() error {
	lock.mutex.Lock()
	defer lock.mutex.Unlock()
	if lock.file == nil {
		return nil
	}
	err := lock.file.Close()
	lock.file = nil
	return err
}

// Role is the process-wide writer flag consulted before every database write,
// crawl, OCR request, and Slack send.
type Role struct {
	writer atomic.Bool

	mutex     sync.Mutex
	lockError error
}

// IsWriter reports whether this process currently holds the writer lock.
func (role *Role) IsWriter() bool {
	return role != nil && role.writer.Load()
}

// Err returns the last lock acquisition failure other than contention. A
// standby that cannot even attempt the lock could never be promoted, so it
// must not report ready.
func (role *Role) Err() error {
	if role == nil {
		return nil
	}
	role.mutex.Lock()
	defer role.mutex.Unlock()
	return role.lockError
}

func (role *Role) setErr(err error) {
	role.mutex.Lock()
	defer role.mutex.Unlock()
	role.lockError = err
}

// Run serves as a read-only standby until lock is acquired, then marks role
// as writer and calls work. While work runs, the lock is re-verified every
// interval; if the lock file is removed or replaced, role is demoted, work is
// cancelled, and ErrLost is returned so the process can exit. Run returns nil
// when ctx is cancelled before promotion.
func Run(
	ctx context.Context,
	lock *Lock,
	role *Role,
	interval time.Duration,
	logger *slog.Logger,
	work func(context.Context) error,
) error {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if interval <= 0 {
		interval = time.Second
	}

	standbyLogged := false
	lastError := ""
	for {
		acquired, err := lock.TryAcquire()
		role.setErr(err)
		switch {
		case err != nil:
			if err.Error() != lastError {
				logger.Error("database writer lock unavailable; serving as read-only standby", "error", err)
				lastError = err.Error()
			}
		case acquired:
		case !standbyLogged:
			logger.Info("database writer lock held by another instance; serving as read-only standby")
			standbyLogged = true
		}
		if acquired {
			break
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}

	role.writer.Store(true)
	logger.Info("database writer lock acquired")

	workContext, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- work(workContext) }()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-ticker.C:
			if err := lock.Verify(); err != nil {
				role.writer.Store(false)
				logger.Error("database writer lock lost; stopping writer work", "error", err)
				cancel()
				<-done
				return err
			}
		}
	}
}
