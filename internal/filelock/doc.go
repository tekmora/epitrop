// Package filelock takes and releases exclusive file locks on disk, backed by flock(2) on
// Unix and LockFileEx on Windows through github.com/gofrs/flock.
package filelock

import (
	"errors"
	"time"
)

// RetryDelay is how long Acquire waits between two tries of a held lock.
const RetryDelay = 10 * time.Millisecond

// ErrHeld reports that the lock file is already locked.
var ErrHeld = errors.New("lock held")
