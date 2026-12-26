package eventlog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/tekmora/epitrop/internal/filelock"
)

// eventsLock is the exclusive lock on the events directory. Its errors name the event log,
// because callers join them to their own without a prefix.
type eventsLock struct {
	file io.Closer
}

func (l *eventsLock) Close() error {
	if err := l.file.Close(); err != nil {
		return fmt.Errorf("eventlog: %w", err)
	}
	return nil
}

func acquireLock(ctx context.Context, eventsDir string, timeout time.Duration) (*eventsLock, error) {
	path := filepath.Join(eventsDir, ".lock")
	lock, err := filelock.Acquire(ctx, path, timeout)
	if errors.Is(err, filelock.ErrHeld) {
		return nil, fmt.Errorf("%w: %s", ErrLockTimeout, path)
	}
	if err != nil {
		return nil, fmt.Errorf("eventlog: %w", err)
	}
	return &eventsLock{file: lock}, nil
}
