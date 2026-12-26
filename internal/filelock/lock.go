//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || windows

package filelock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/gofrs/flock"
)

// Lock is an exclusive lock on a file: flock(2) on Unix, LockFileEx on Windows, both
// through gofrs/flock.
type Lock struct {
	lock *flock.Flock
}

// Acquire takes the exclusive lock on path. When the lock is held and timeout is positive,
// it retries until timeout or ctx ends; a held lock returns an error wrapping ErrHeld. The
// error names path but not this package: each caller puts its own name in front.
func Acquire(ctx context.Context, path string, timeout time.Duration) (*Lock, error) {
	lock := newFlock(path)
	locked, err := tryLock(ctx, lock, timeout)
	return result(lock, locked, err)
}

// TryAcquire takes the exclusive lock on path in one try and never waits. Its errors are those
// of Acquire.
func TryAcquire(path string) (*Lock, error) {
	lock := newFlock(path)
	locked, err := lock.TryLock()
	return result(lock, locked, err)
}

func newFlock(path string) *flock.Flock {
	return flock.New(path, flock.SetFlag(os.O_CREATE|os.O_RDWR))
}

func result(lock *flock.Flock, locked bool, err error) (*Lock, error) {
	path := lock.Path()
	if err != nil {
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	if !locked {
		return nil, fmt.Errorf("%w: %s", ErrHeld, path)
	}
	return &Lock{lock: lock}, nil
}

// tryLock tries once, and when the lock is held and timeout is positive, again until timeout
// or ctx ends, which both report as not locked. The first try comes before the wait: the
// timeout bounds the wait for a held lock, and TryLockContext gives up on an ended context
// before it tries, so a short timeout that ran out on a busy machine would refuse a free lock.
func tryLock(ctx context.Context, lock *flock.Flock, timeout time.Duration) (bool, error) {
	locked, err := lock.TryLock()
	if locked || err != nil || timeout <= 0 {
		return locked, err
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	locked, err = lock.TryLockContext(waitCtx, RetryDelay)
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false, nil
	}
	return locked, err
}

// Close unlocks the file and closes its descriptor, leaving the lock file on disk.
func (l *Lock) Close() error {
	if l == nil || l.lock == nil {
		return nil
	}
	if err := l.lock.Unlock(); err != nil {
		return fmt.Errorf("unlock %s: %w", l.lock.Path(), err)
	}
	return nil
}
