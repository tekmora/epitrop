// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

func TestStopAllContinuesAfterScopeFailure(t *testing.T) {
	fakeScopeManager(t, "unreachable")
	first := testJob("completed", []string{"/bin/true"})
	second := testJob("bare", longJobCommand(t))
	sup := testSupervisor(t, first, second)
	path := sup.recordPath(first.Name)
	plantScopeRecord(t, shimConfig{RecordPath: path}, fmt.Sprintf(`{"name":%q,"scope":%q,"pid":42}`, first.Name, oldScope))
	appendHistory(t, sup, "job.started", first.Name, map[string]any{"state": "running", "pid": 42, "sandbox": "enforce"})
	appendHistory(t, sup, "job.exited", first.Name, map[string]any{"state": "dead", "code": 0})
	if err := sup.Start(testContext(t), second.Name); err != nil {
		t.Fatal(err)
	}
	err := sup.Stop(testContext(t), "")
	checkRecovery(t, err, path)
	if err == nil || !strings.Contains(err.Error(), "stop completed:") || !strings.Contains(err.Error(), "cannot query user manager") {
		t.Errorf("stop all = %v, want completed job and manager failure", err)
	}
	if got := eventlogJob(t, sup, first.Name); got.LastEvent != "job.exited" {
		t.Errorf("first event = %s, want job.exited", got.LastEvent)
	}
	if got := eventlogJob(t, sup, second.Name); got.LastEvent != "job.stopped" {
		t.Errorf("second event = %s, want job.stopped", got.LastEvent)
	}
	assertLockReleased(t, sup.lockPath(second.Name))
}

func TestStopAllJoinsCancellation(t *testing.T) {
	sup := testSupervisor(t, testJob("first", []string{"/bin/true"}), testJob("next", []string{"/bin/true"}))
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	wait := waitStopTargetForStop
	t.Cleanup(func() { waitStopTargetForStop = wait })
	failure := errors.New("stop failed")
	calls := 0
	waitStopTargetForStop = func(*Supervisor, context.Context, config.JobConfig) (*heldLock, jobSignalTarget, error) {
		calls++
		cancel()
		return nil, jobSignalTarget{}, failure
	}
	err := sup.Stop(ctx, "")
	if calls != 1 || !errors.Is(err, failure) || !errors.Is(err, context.Canceled) {
		t.Fatalf("stop all = %v after %d calls, want both errors after one call", err, calls)
	}
}

// A cancel that arrives while the last job is being stopped leaves nothing undone.
func TestStopAllCanceledDuringLastStop(t *testing.T) {
	sup := testSupervisor(t, testJob("only", longJobCommand(t)))
	if err := sup.Start(testContext(t), "only"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	terminate := terminateStopTarget
	t.Cleanup(func() { terminateStopTarget = terminate })
	terminateStopTarget = func(s *Supervisor, stopCtx context.Context, job config.JobConfig, target jobSignalTarget) error {
		cancel()
		return terminate(s, stopCtx, job, target)
	}
	if err := sup.Stop(ctx, ""); err != nil {
		t.Fatalf("stop all = %v, want nil once every job stopped", err)
	}
	if got := eventlogJob(t, sup, "only"); got.LastEvent != "job.stopped" {
		t.Errorf("last event = %s, want job.stopped", got.LastEvent)
	}
}

func TestStopForeignRecordBehindLock(t *testing.T) {
	sup := testSupervisor(t, testJob("idle", []string{"/bin/true"}))
	path := sup.recordPath("idle")
	plantScopeRecord(t, shimConfig{RecordPath: path}, `{"name":"other","scope":""}`)
	holdStatusLock(t, sup.lockPath("idle"))
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	read := jobRecordReadFile
	t.Cleanup(func() { jobRecordReadFile = read })
	jobRecordReadFile = func(path string) ([]byte, error) {
		cancel()
		return read(path)
	}
	err := sup.Stop(ctx, "idle")
	checkRecovery(t, err, path)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), `record belongs to another job "other"`) {
		t.Fatalf("stop = %v, want cancellation and foreign record reason", err)
	}
}

// Both callers see an idle job. The first run ends between the second
// shim's failed lock attempt and any further check of the lock.
func TestManualStartDoesNotFollowShortRun(t *testing.T) {
	job := testJob("short", longJobCommand(t))
	sup := testSupervisor(t, job)
	ctx := testContext(t)
	if busy, err := checkStartLock(sup.lockPath(job.Name)); err != nil || busy {
		t.Fatalf("second caller's idle check = %t, %v", busy, err)
	}
	if err := sup.Start(ctx, job.Name); err != nil {
		t.Fatal(err)
	}
	target, err := sup.signalTarget(job)
	if err != nil {
		t.Fatal(err)
	}
	job.Command = []string{"/bin/true"}
	checkManualShimBusy(t, sup, job, func() {
		if err := sup.terminateTarget(ctx, job, target); err != nil {
			t.Fatal(err)
		}
	}, 1)
}

func TestManualStartDoesNotUndoStop(t *testing.T) {
	job := testJob("idle", []string{"/bin/true"})
	sup := testSupervisor(t, job)
	lock, err := holdLock(sup.lockPath(job.Name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if lock != nil {
			closeTestHeldLock(t, lock)
		}
	})
	checkManualShimBusy(t, sup, job, func() {
		err := sup.recordStopped(testContext(t), job.Name, lock, "")
		lock = nil
		if err != nil {
			t.Fatal(err)
		}
	}, 0)
	if got := eventlogJob(t, sup, job.Name); got.LastEvent != "job.stopped" || got.State != string(StateStopped) {
		t.Fatalf("job after competing start = %+v, want stopped", got)
	}
}

func checkManualShimBusy(t *testing.T, sup *Supervisor, job config.JobConfig, finish func(), wantStarts int) {
	t.Helper()
	args := sup.shimCmd(testContext(t), job).Args
	cfg, err := parseShimArgs(args[lastArgIndex(args, "__job-shim"):])
	if err != nil {
		t.Fatal(err)
	}
	busy, pause := afterShimLockBusy, shimLockPause
	t.Cleanup(func() { afterShimLockBusy, shimLockPause = busy, pause })
	finished, pauses := false, 0
	afterShimLockBusy = func() {
		finish()
		finished = true
	}
	shimLockPause = func(time.Duration) { pauses++ }
	err = runShim(cfg)
	starts := countEvents(t, cfg.EventLogDir, "job.started")
	if !finished || !errors.Is(err, errLockBusy) || starts != wantStarts || pauses != 0 {
		t.Errorf("shim = %v, job.started = %d, pauses = %d, finished = %t, want busy, %d, 0, true", err, starts, pauses, finished, wantStarts)
	}
}
