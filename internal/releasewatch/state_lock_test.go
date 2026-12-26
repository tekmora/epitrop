//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || windows

package releasewatch

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tekmora/epitrop/internal/filelock"
)

func TestLockState(t *testing.T) {
	t.Run("second holder refused and message names directory", testLockStateHeldRefused)
	t.Run("other directory stays free", testLockStateOtherDirectoryFree)
	t.Run("free again after Close", testLockStateFreeAfterClose)
	t.Run("leftover lock file without holder is no obstacle", testLockStateLeftoverFile)
	t.Run("empty stateDir refused", testLockStateEmptyDir)
	t.Run("uncreatable stateDir refused", testLockStateUncreatableDir)
}

func testLockStateHeldRefused(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested-state")
	first, err := LockState(dir)
	if err != nil {
		t.Fatalf("LockState(first) = %v, want nil", err)
	}
	t.Cleanup(func() {
		if closeErr := first.Close(); closeErr != nil {
			t.Errorf("first.Close() = %v, want nil", closeErr)
		}
	})
	start := time.Now()
	second, err := LockState(dir)
	waited := time.Since(start)
	if err == nil {
		if closeErr := second.Close(); closeErr != nil {
			t.Errorf("second.Close() = %v", closeErr)
		}
		t.Fatal("LockState(second) = nil, want ErrHeld")
	}
	if !errors.Is(err, filelock.ErrHeld) {
		t.Fatalf("LockState(second) = %v, want errors.Is(_, filelock.ErrHeld)", err)
	}
	if waited > time.Second {
		t.Fatalf("LockState(second) waited %s, want a refusal at once", waited)
	}
	for _, want := range []string{dir, "epitropctl watch", "stop"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("LockState(second) = %q, want %q", err.Error(), want)
		}
	}
}

func testLockStateOtherDirectoryFree(t *testing.T) {
	firstDir := t.TempDir()
	otherDir := t.TempDir()
	first, err := LockState(firstDir)
	if err != nil {
		t.Fatalf("LockState(firstDir) = %v, want nil", err)
	}
	defer func() {
		if closeErr := first.Close(); closeErr != nil {
			t.Errorf("first.Close() = %v, want nil", closeErr)
		}
	}()
	other, err := LockState(otherDir)
	if err != nil {
		t.Fatalf("LockState(otherDir) = %v, want nil", err)
	}
	if err := other.Close(); err != nil {
		t.Fatalf("other.Close() = %v, want nil", err)
	}
}

func testLockStateFreeAfterClose(t *testing.T) {
	dir := t.TempDir()
	first, err := LockState(dir)
	if err != nil {
		t.Fatalf("LockState(first) = %v, want nil", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("first.Close() = %v, want nil", err)
	}
	again, err := LockState(dir)
	if err != nil {
		t.Fatalf("LockState(after Close) = %v, want nil", err)
	}
	if err := again.Close(); err != nil {
		t.Fatalf("again.Close() = %v, want nil", err)
	}
}

func testLockStateLeftoverFile(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, stateLockFileName)
	if err := os.WriteFile(lockPath, []byte("leftover"), 0o600); err != nil {
		t.Fatalf("WriteFile(leftover lock) = %v", err)
	}
	lock, err := LockState(dir)
	if err != nil {
		t.Fatalf("LockState(with leftover lock file) = %v, want nil", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatalf("lock.Close() = %v, want nil", err)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("Stat(lock file after Close) = %v, want file kept in state_dir", err)
	}
}

func testLockStateEmptyDir(t *testing.T) {
	lock, err := LockState("")
	if err == nil {
		if closeErr := lock.Close(); closeErr != nil {
			t.Errorf("lock.Close() = %v", closeErr)
		}
		t.Fatal("LockState(\"\") = nil, want error")
	}
	if !strings.Contains(err.Error(), "state_dir is required") || errors.Is(err, filelock.ErrHeld) {
		t.Fatalf("LockState(\"\") = %v, want state_dir is required without ErrHeld", err)
	}
}

func testLockStateUncreatableDir(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile(blocker) = %v", err)
	}
	lock, err := LockState(filepath.Join(blocker, "state"))
	if err == nil {
		if closeErr := lock.Close(); closeErr != nil {
			t.Errorf("lock.Close() = %v", closeErr)
		}
		t.Fatal("LockState(uncreatable dir) = nil, want error")
	}
	if errors.Is(err, filelock.ErrHeld) {
		t.Fatalf("LockState(uncreatable dir) = %v, want non-ErrHeld error", err)
	}
}
