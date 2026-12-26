//go:build !aix && !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris && !windows

package filelock

import (
	"context"
	"errors"
	"time"
)

var errUnsupported = errors.New("platform has no supported exclusive file lock")

// Lock is a placeholder on platforms without a supported exclusive file lock.
type Lock struct{}

// Acquire reports that the platform has no supported exclusive file lock.
func Acquire(context.Context, string, time.Duration) (*Lock, error) {
	return nil, errUnsupported
}

// TryAcquire reports that the platform has no supported exclusive file lock.
func TryAcquire(string) (*Lock, error) {
	return nil, errUnsupported
}

// Close is a no-op on unsupported platforms.
func (l *Lock) Close() error {
	return nil
}
