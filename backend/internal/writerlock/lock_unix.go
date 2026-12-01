//go:build unix

package writerlock

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// TryAcquire attempts a non-blocking exclusive lock. It returns false without
// an error when another open file description holds the lock. A symlink,
// non-regular file, or unreadable lock file is an error and never grants the
// lock, so a misconfigured directory keeps every instance read-only.
func (lock *Lock) TryAcquire() (bool, error) {
	lock.mutex.Lock()
	defer lock.mutex.Unlock()
	if lock.file != nil {
		return true, nil
	}

	file, err := os.OpenFile(lock.path, os.O_RDONLY|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return false, fmt.Errorf("open database writer lock: %w", err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return false, fmt.Errorf("inspect database writer lock: %w", err)
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return false, errors.New("database writer lock is not a regular file")
	}

	if err := flock(file, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return false, nil
		}
		return false, fmt.Errorf("lock database writer file: %w", err)
	}

	// The path may have been unlinked or replaced between open and flock; a
	// lock on an orphaned inode would not exclude a process opening the path.
	current, err := os.Lstat(lock.path)
	if err != nil || !os.SameFile(info, current) {
		_ = file.Close()
		return false, nil
	}
	lock.file = file
	return true, nil
}

// Verify reports ErrLost when the held lock file is no longer the file at the
// lock path. It returns nil when the lock is not held.
func (lock *Lock) Verify() error {
	lock.mutex.Lock()
	defer lock.mutex.Unlock()
	if lock.file == nil {
		return nil
	}
	held, err := lock.file.Stat()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrLost, err)
	}
	current, err := os.Lstat(lock.path)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrLost, err)
	}
	if !os.SameFile(held, current) {
		return ErrLost
	}
	return nil
}

func flock(file *os.File, how int) error {
	connection, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var lockErr error
	if err := connection.Control(func(descriptor uintptr) {
		for {
			lockErr = syscall.Flock(int(descriptor), how)
			if !errors.Is(lockErr, syscall.EINTR) {
				return
			}
		}
	}); err != nil {
		return err
	}
	return lockErr
}
