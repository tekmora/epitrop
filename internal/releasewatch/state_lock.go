package releasewatch

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/tekmora/epitrop/internal/filelock"
)

const stateLockFileName = "release-watch-seen.lock"

// LockState takes the exclusive lock on stateDir so only one epitropctl watch command
// writes its seen-set at a time. It does not wait: a held directory is refused at once.
func LockState(stateDir string) (*filelock.Lock, error) {
	if stateDir == "" {
		return nil, errors.New("state_dir is required")
	}
	if err := os.MkdirAll(stateDir, 0o750); err != nil {
		return nil, fmt.Errorf("create state_dir %s: %w", stateDir, err)
	}
	lock, err := filelock.TryAcquire(filepath.Join(stateDir, stateLockFileName))
	if errors.Is(err, filelock.ErrHeld) {
		return nil, fmt.Errorf("release-watch: state_dir %s is in use by another epitropctl watch command; stop it first: %w", stateDir, filelock.ErrHeld)
	}
	if err != nil {
		return nil, fmt.Errorf("release-watch: state_dir: %w", err)
	}
	return lock, nil
}
