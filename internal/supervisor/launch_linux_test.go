// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tekmora/epitrop/internal/config"
)

func TestStopFreeLockCancellation(t *testing.T) {
	for _, when := range []string{"before", "during"} {
		t.Run(when, func(t *testing.T) { checkFreeLockCancellation(t, when) })
	}
}

func checkFreeLockCancellation(t *testing.T, when string) {
	t.Helper()
	dir := fakeScopeManager(t, "present")
	job := testJob("scope", []string{"/bin/true"})
	sup := testSupervisor(t, job)
	path := sup.recordPath(job.Name)
	plantScopeRecord(t, shimConfig{RecordPath: path}, fmt.Sprintf(`{"name":%q,"scope":%q,"pid":42}`, job.Name, oldScope))
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	wait, read := waitStopTargetForStop, jobRecordReadFile
	t.Cleanup(func() { waitStopTargetForStop, jobRecordReadFile = wait, read })
	if when == "before" {
		waitStopTargetForStop = func(s *Supervisor, c context.Context, j config.JobConfig) (*heldLock, jobSignalTarget, error) {
			lock, target, err := wait(s, c, j)
			cancel()
			return lock, target, err
		}
	} else {
		jobRecordReadFile = func(p string) ([]byte, error) { cancel(); return read(p) }
	}
	err := sup.Stop(ctx, job.Name)
	assertLockReleased(t, sup.lockPath(job.Name))
	if when == "during" {
		checkScopeStop(t, sup, "present", path, dir, err)
		return
	}
	_, calls := os.Stat(filepath.Join(dir, "calls"))
	if !errors.Is(err, context.Canceled) || !os.IsNotExist(calls) || countEvents(t, sup.cfg.EventLog.Dir, "job.stopped") != 0 {
		t.Fatalf("stop before cleanup = %v, manager calls stat = %v, want cancellation without cleanup or append", err, calls)
	}
}

func TestAutomaticShimWaitsForStopCleanup(t *testing.T) {
	cfg := validShimConfig(t, "daemon")
	cfg.UnlessStopped = true
	cfg.EventLogLockTimeoutSeconds = 42
	lock, err := holdLock(cfg.LockPath)
	if err != nil {
		t.Fatal(err)
	}
	old := shimLockPause
	held := true
	t.Cleanup(func() {
		shimLockPause = old
		if held {
			closeTestHeldLock(t, lock)
		}
	})
	var elapsed time.Duration
	shimLockPause = func(d time.Duration) {
		elapsed += d
		if elapsed >= scopeCleanupTimeout+scopeCommandWaitDelay+42*time.Second && held {
			appendShimTestEvent(t, cfg, "job.stopped", `{"state":"stopped"}`)
			closeTestHeldLock(t, lock)
			held = false
		}
	}
	if err = runShim(cfg); !errors.Is(err, errShimStopped) {
		t.Fatalf("automatic start after %s = %v, want errShimStopped", elapsed, err)
	}
}

func TestAdoptOnlyAcknowledgedStart(t *testing.T) {
	fakeScopeManager(t, "gone")
	for _, tc := range []struct {
		name, since string
		shim, want  int
	}{
		{"new record", "new", 43, 0}, {"same pid", "new", 42, 0}, {"same time", "old", 43, 0}, {"matching", "old", 42, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := testJob("daemon", longJobCommand(t))
			sup := testSupervisor(t, job)
			withShimProbe(t, nil)
			withProcCmdline(t, []string{"__job-shim", "--name", job.Name, "--record", sup.recordPath(job.Name), "--lock", sup.lockPath(job.Name)})
			appendHistory(t, sup, "job.started", job.Name, map[string]any{"state": "running", "since": "old", "shim_pid": 42, "pid": os.Getpid()})
			lock, err := holdLock(sup.lockPath(job.Name))
			if err != nil {
				t.Fatal(err)
			}
			defer closeTestHeldLock(t, lock)
			record := fmt.Sprintf(`{"name":%q,"scope":%q,"pid":%d,"shim_pid":%d,"started_at":%q}`, job.Name, oldScope, os.Getpid(), tc.shim, tc.since)
			plantScopeRecord(t, shimConfig{RecordPath: sup.recordPath(job.Name)}, record)
			reconcileOnce(t, sup, "published record")
			if got := countEvents(t, sup.cfg.EventLog.Dir, "job.adopted"); got != tc.want {
				t.Fatalf("adopted = %d, want %d", got, tc.want)
			}
		})
	}
}
