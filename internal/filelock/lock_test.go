//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || windows

package filelock

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAcquire(t *testing.T) {
	t.Run("free lock", testAcquireFree)
	t.Run("held lock returns ErrHeld and free again after Close", testAcquireHeldAndReacquire)
	t.Run("held lock with zero timeout", testAcquireHeldZeroTimeout)
	t.Run("ended context", testAcquireEndedContext)
	t.Run("free lock after deadline", testAcquireFreeAfterDeadline)
	t.Run("missing directory", testAcquireMissingDir)
}

func holdPath(t *testing.T, path string) {
	t.Helper()
	held, err := Acquire(context.Background(), path, time.Second)
	if err != nil {
		t.Fatalf("Acquire(held) = %v, want nil", err)
	}
	t.Cleanup(func() {
		if err := held.Close(); err != nil {
			t.Errorf("held.Close() = %v, want nil", err)
		}
	})
}

func testAcquireFree(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".lock")
	lock, err := Acquire(context.Background(), path, 0)
	if err != nil {
		t.Fatalf("Acquire(free, 0) = %v, want nil", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatalf("lock.Close() = %v, want nil", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("Stat(lock file after Close) = %v, want file kept on disk", err)
	}
}

func testAcquireHeldAndReacquire(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), ".lock")
	first, err := Acquire(ctx, path, time.Second)
	if err != nil {
		t.Fatalf("Acquire(first) = %v, want nil", err)
	}
	second, err := Acquire(ctx, path, 20*time.Millisecond)
	if !errors.Is(err, ErrHeld) {
		if err == nil {
			if closeErr := second.Close(); closeErr != nil {
				t.Errorf("second.Close() = %v", closeErr)
			}
		}
		if closeErr := first.Close(); closeErr != nil {
			t.Errorf("first.Close() = %v", closeErr)
		}
		t.Fatalf("Acquire(second while held) = %v, want ErrHeld", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("first.Close() = %v, want nil", err)
	}
	third, err := Acquire(ctx, path, 0)
	if err != nil {
		t.Fatalf("Acquire(third after Close) = %v, want nil", err)
	}
	if err := third.Close(); err != nil {
		t.Fatalf("third.Close() = %v, want nil", err)
	}
}

func testAcquireHeldZeroTimeout(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".lock")
	holdPath(t, path)
	if _, err := Acquire(context.Background(), path, 0); !errors.Is(err, ErrHeld) {
		t.Fatalf("Acquire(held, 0) = %v, want ErrHeld", err)
	}
}

func testAcquireEndedContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".lock")
	holdPath(t, path)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if _, err := Acquire(ctx, path, time.Minute); !errors.Is(err, ErrHeld) {
		t.Fatalf("Acquire(held, ended context) = %v, want ErrHeld", err)
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Fatalf("Acquire(held, ended context) waited %s, want immediate return", waited)
	}
}

func testAcquireFreeAfterDeadline(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".lock")
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	free, err := Acquire(ctx, path, time.Millisecond)
	if err != nil {
		t.Fatalf("Acquire(free, deadline past) = %v, want nil", err)
	}
	if err := free.Close(); err != nil {
		t.Fatalf("free.Close() = %v, want nil", err)
	}
}

func testAcquireMissingDir(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing-dir", ".lock")
	lock, err := Acquire(context.Background(), path, 50*time.Millisecond)
	if err == nil {
		if closeErr := lock.Close(); closeErr != nil {
			t.Errorf("lock.Close() = %v", closeErr)
		}
		t.Fatal("Acquire(missing dir) = nil, want error")
	}
	if !errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrHeld) {
		t.Fatalf("Acquire(missing dir) = %v, want fs.ErrNotExist and not ErrHeld", err)
	}
}

func TestTryAcquire(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".lock")
	first, err := TryAcquire(path)
	if err != nil {
		t.Fatalf("TryAcquire(free) = %v, want nil", err)
	}
	if _, err := TryAcquire(path); !errors.Is(err, ErrHeld) {
		t.Errorf("TryAcquire(held) = %v, want ErrHeld", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("first.Close() = %v, want nil", err)
	}
	again, err := TryAcquire(path)
	if err != nil {
		t.Fatalf("TryAcquire(after Close) = %v, want nil", err)
	}
	if err := again.Close(); err != nil {
		t.Fatalf("again.Close() = %v, want nil", err)
	}
	missing := filepath.Join(t.TempDir(), "missing-dir", ".lock")
	if _, err := TryAcquire(missing); !errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrHeld) {
		t.Fatalf("TryAcquire(missing dir) = %v, want fs.ErrNotExist and not ErrHeld", err)
	}
}
