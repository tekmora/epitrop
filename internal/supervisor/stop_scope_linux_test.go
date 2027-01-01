// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

//go:build linux

package supervisor

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tekmora/epitrop/internal/config"
)

func TestStartAndStopRefuseAnotherJobsRecord(t *testing.T) {
	for _, kind := range []string{"symlink", "copy", "hardlink"} {
		for _, action := range []string{"start", "stop"} {
			t.Run(kind+"/"+action, func(t *testing.T) { checkForeignRecord(t, kind, action) })
		}
	}
}

func checkForeignRecord(t *testing.T, kind, action string) {
	t.Helper()
	dir := fakeScopeManager(t, "present")
	// Start checks the record in a separate shim process.
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	a := testJob("a", []string{"/bin/true"})
	a.LogPath = filepath.Join(t.TempDir(), "a.log")
	sup := testSupervisor(t, testJob("b", []string{"/bin/true"}), a)
	child, _ := recordedScopeChild(t, sup)
	src, path := sup.recordPath("b"), sup.recordPath(a.Name)
	switch kind {
	case "symlink":
		if err := os.Symlink(src, path); err != nil {
			t.Fatal(err)
		}
	case "hardlink":
		if err := os.Link(src, path); err != nil {
			t.Fatal(err)
		}
	case "copy":
		writeRT03File(t, path, string(mustReadLogFile(t, src)))
	}
	if status := statusOne(t, sup, a.Name); status.PID == child.Process.Pid {
		t.Errorf("status of a shows b's pid: %+v", status)
	}
	run := sup.Start
	if action == "stop" {
		run = sup.Stop
	}
	checkRecovery(t, run(testContext(t), a.Name), path)
	assertPathMissing(t, filepath.Join(dir, "calls"))
}

func TestStopChecksScopeWithFreeLock(t *testing.T) {
	for _, mode := range []string{"unreachable", "present", "gone"} {
		t.Run(mode, func(t *testing.T) {
			dir := fakeScopeManager(t, mode)
			job := testJob("scope", []string{"/bin/true"})
			sup := testSupervisor(t, job)
			path := sup.recordPath(job.Name)
			plantScopeRecord(t, shimConfig{RecordPath: path}, fmt.Sprintf(`{"name":%q,"scope":%q,"pid":42}`, job.Name, oldScope))
			err := sup.Stop(testContext(t), job.Name)
			checkScopeStop(t, sup, mode, path, dir, err)
			if err == nil {
				cfg := shimConfig{EventLogDir: sup.cfg.EventLog.Dir, SigningKey: sup.cfg.EventLog.SigningKeyPath}
				checkClearedScope(t, cfg, "job.stopped", mode == "present")
			}
		})
	}
}

// A free lock and a record without a scope leave only a pid, which may now
// belong to another job. Stop must not fail on it.
func TestStopIgnoresLegacyPIDInAnotherScope(t *testing.T) {
	dir := fakeScopeManager(t, "present")
	job := testJob("legacy", []string{"/bin/true"})
	sup := testSupervisor(t, job)
	pid := sleeper(t, true)
	plantScopeRecord(t, shimConfig{RecordPath: sup.recordPath(job.Name)}, fmt.Sprintf(`{"name":%q,"pid":%d}`, job.Name, pid))
	original := procCgroupReadFile
	t.Cleanup(func() { procCgroupReadFile = original })
	procCgroupReadFile = func(string) ([]byte, error) { return []byte("0::/app.slice/" + oldScope + "\n"), nil }
	err := sup.Stop(testContext(t), job.Name)
	if stops := countEvents(t, sup.cfg.EventLog.Dir, "job.stopped"); err != nil || stops != 1 {
		t.Fatalf("stop = %v, stops=%d, want one recorded stop", err, stops)
	}
	if _, err = os.Stat(filepath.Join(dir, "calls")); !os.IsNotExist(err) || !processExists(pid) {
		t.Fatalf("legacy pid %d or its scope was targeted", pid)
	}
}

func TestStopChecksLastScopeAfterRecordLoss(t *testing.T) {
	for _, mode := range []string{"stuck", "gone", "unpublished", "bare"} {
		t.Run(mode, func(t *testing.T) {
			dir := fakeScopeManager(t, mode)
			job := testJob("scope", []string{"/bin/true"})
			sup := testSupervisor(t, job)
			path := sup.recordPath(job.Name)
			if mode != "unpublished" {
				_, release := recordedScopeChild(t, sup)
				withStopSignaller(t, func(_ int, _ unix.Signal) error {
					if mode == "bare" {
						writeRT03File(t, path, fmt.Sprintf(`{"name":%q,"scope":""}`, job.Name))
					} else if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					release()
					return nil
				})
			}
			err := sup.Stop(testContext(t), job.Name)
			if mode == "gone" {
				checkScopeStop(t, sup, mode, path, dir, err)
				return
			}
			checkLastScopeStop(t, sup, mode, dir, err)
		})
	}
}

func checkLastScopeStop(t *testing.T, sup *Supervisor, mode, dir string, err error) {
	t.Helper()
	stops := countEvents(t, sup.cfg.EventLog.Dir, "job.stopped")
	calls := filepath.Join(dir, "calls")
	if mode == "stuck" {
		if err == nil || !strings.Contains(err.Error(), oldScope) || stops != 0 {
			t.Fatalf("stop = %v, stops=%d, want error naming %s and no stop", err, stops, oldScope)
		}
		log := string(mustReadLogFile(t, calls))
		if !strings.Contains(log, "\n--user kill --signal=KILL "+oldScope+"\n--user list-units ") {
			t.Error("stop did not kill and recheck the last scope")
		}
		return
	}
	if _, statErr := os.Stat(calls); !os.IsNotExist(statErr) || err != nil || stops != 1 {
		t.Fatalf("stop = %v, stops=%d, manager calls stat = %v", err, stops, statErr)
	}
}

// The last attempt takes the lock without another wait for a target.
func TestLastStopAttemptChecksScopeAfterRecordLoss(t *testing.T) {
	fakeScopeManager(t, "stuck")
	job := testJob("scope", []string{"/bin/true"})
	sup := testSupervisor(t, job)
	target := sup.recordTarget(job.Name, jobRecord{Scope: oldScope})
	wait, terminate := waitStopTargetForStop, terminateStopTarget
	t.Cleanup(func() { waitStopTargetForStop, terminateStopTarget = wait, terminate })
	waitStopTargetForStop = func(*Supervisor, context.Context, config.JobConfig) (*heldLock, jobSignalTarget, error) {
		return nil, target, nil
	}
	attempts := 0
	terminateStopTarget = func(*Supervisor, context.Context, config.JobConfig, jobSignalTarget) error {
		attempts++
		return nil
	}
	err := sup.Stop(testContext(t), job.Name)
	stops := countEvents(t, sup.cfg.EventLog.Dir, "job.stopped")
	if attempts != maxStopAttempts || err == nil || !strings.Contains(err.Error(), oldScope) || stops != 0 {
		t.Fatalf("stop = %v, attempts=%d, stops=%d, want error naming %s and no stop", err, attempts, stops, oldScope)
	}
}

// Advance the post-kill poll clock without sleeping. Release a real lock
// only after cleanup and output drain have consumed their full budgets.
func TestStopWaitsForScopeCleanupAndDrain(t *testing.T) {
	fakeScopeManager(t, "gone")
	job := testJob("draining", []string{"/bin/true"})
	job.Stop.GraceSeconds = 3
	sup := testSupervisor(t, job)
	lock, err := holdLock(sup.lockPath(job.Name))
	if err != nil {
		t.Fatal(err)
	}
	held := true
	originalPause, originalTerminate := stopPollPause, terminateStopTarget
	t.Cleanup(func() {
		stopPollPause, terminateStopTarget = originalPause, originalTerminate
		if held {
			closeLockForShim(lock)
		}
	})
	var elapsed time.Duration
	release := scopeCleanupTimeout + shimDrainTimeout(job.Stop.GraceSeconds)
	stopPollPause = func(ctx context.Context, d time.Duration) bool {
		elapsed += d
		if elapsed >= release && held {
			held = false
			if err := lock.Close(); err != nil {
				t.Fatal(err)
			}
		}
		return ctx.Err() == nil
	}
	terminateStopTarget = func(s *Supervisor, ctx context.Context, job config.JobConfig, target jobSignalTarget) error {
		if !s.waitUnlocked(ctx, job, target) {
			return fmt.Errorf("lock wait ended at %s before cleanup and drain took %s", elapsed, release)
		}
		return nil
	}
	if err = sup.stopCommitted(testContext(t), job, jobSignalTarget{Scope: oldScope}); err != nil {
		t.Fatal(err)
	}
	if elapsed != release || countEvents(t, sup.cfg.EventLog.Dir, "job.stopped") != 1 {
		t.Fatalf("expected job.stopped at %s, elapsed %s", release, elapsed)
	}
}

func checkScopeStop(t *testing.T, sup *Supervisor, mode, path, dir string, err error) {
	t.Helper()
	stops := countEvents(t, sup.cfg.EventLog.Dir, "job.stopped")
	if mode == "unreachable" {
		checkRecovery(t, err, path)
		if err == nil || !strings.Contains(err.Error(), "cannot query user manager") || stops != 0 {
			t.Fatalf("unreachable manager: %v, stops=%d", err, stops)
		}
		return
	}
	if err != nil || stops != 1 {
		t.Fatalf("stop = %v, stops=%d", err, stops)
	}
	if _, err = os.Stat(filepath.Join(dir, "live")); !os.IsNotExist(err) {
		t.Errorf("scope still live: %v", err)
	}
	if !strings.Contains(string(mustReadLogFile(t, filepath.Join(dir, "calls"))), "list-units") {
		t.Error("scope absence not confirmed")
	}
}

// The test process stands in for the shim and owns a real lock and child.
func recordedScopeChild(t *testing.T, sup *Supervisor) (*exec.Cmd, func()) {
	t.Helper()
	job := sup.cfg.Jobs[0]
	cfg := shimConfig{Name: job.Name, RecordPath: sup.recordPath(job.Name), LockPath: sup.lockPath(job.Name), LogPath: job.LogPath}
	lock, err := holdLock(cfg.LockPath)
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(func() { closeTestHeldLock(t, lock) })
	t.Cleanup(release)
	child := startSleep(t, true)
	if err = writeTestRecord(cfg, child.Process.Pid, time.Now().UTC().Format(time.RFC3339Nano), oldScope); err != nil {
		t.Fatal(err)
	}
	withProcCmdline(t, []string{"__job-shim", "--name", cfg.Name, "--record", cfg.RecordPath, "--lock", cfg.LockPath})
	return child, release
}

func collectScopeChild(t *testing.T, child *exec.Cmd) {
	t.Helper()
	assertSafeSignalPID(t, child.Process.Pid)
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	assertGuardSignal(t, child.Wait(), unix.SIGKILL)
}

func TestStopDuringScopeOpen(t *testing.T) {
	for _, mode := range []string{"collected", "replaced"} {
		t.Run(mode, func(t *testing.T) { checkStopDuringScopeOpen(t, mode) })
	}
}

func checkStopDuringScopeOpen(t *testing.T, mode string) {
	t.Helper()
	manager := fakeScopeManager(t, "gone")
	job := boundedJob("daemon", 1, 0, 0)
	sup := testSupervisor(t, job)
	child, release := recordedScopeChild(t, sup)
	want := []recordedSignal{{-child.Process.Pid, unix.SIGTERM}}
	read, pause := procCgroupReadFile, stopPollPause
	t.Cleanup(func() { procCgroupReadFile, stopPollPause = read, pause })
	procCgroupReadFile = func(string) ([]byte, error) {
		if mode == "collected" {
			collectScopeChild(t, child)
		} else {
			next := sleeper(t, true)
			want = append(want, recordedSignal{-next, unix.SIGTERM})
			cfg := shimConfig{Name: job.Name, RecordPath: sup.recordPath(job.Name)}
			if err := writeTestRecord(cfg, next, "next", oldScope); err != nil {
				t.Fatal(err)
			}
		}
		return nil, os.ErrNotExist
	}
	pauses := 0
	stopPollPause = func(context.Context, time.Duration) bool {
		pauses++
		if mode == "collected" {
			release()
		}
		return true
	}
	signals := withStopSignaller(t, func(pid int, sig unix.Signal) error {
		if pid != -child.Process.Pid && sig == unix.SIGTERM {
			release()
		}
		return nil
	})
	err := sup.Stop(testContext(t), job.Name)
	if mode == "replaced" && pauses != 0 {
		t.Errorf("post-kill pauses after replacement = %d, want 0", pauses)
	}
	if !slices.Equal(*signals, want) {
		t.Errorf("signals = %v, want %v", *signals, want)
	}
	checkScopeStop(t, sup, "gone", sup.recordPath(job.Name), manager, err)
}

func TestStopWaitsOnlyForTargetRun(t *testing.T) {
	for _, phase := range []string{"grace", "post-kill"} {
		t.Run(phase, func(t *testing.T) { checkStopWaitReplacement(t, phase) })
	}
}

func checkStopWaitReplacement(t *testing.T, phase string) {
	t.Helper()
	fakeScopeManager(t, "gone")
	job := boundedJob("daemon", 1, 0, 0)
	if phase == "grace" {
		job.Stop.GraceSeconds = 1
	}
	sup := testSupervisor(t, job)
	child, _ := recordedScopeChild(t, sup)
	control := fakeKillControl(t, "/app.slice/"+oldScope, false)
	signals := withRecordingSignaller(t)
	next, err := loadJobRecord(sup.recordPath(job.Name))
	if err != nil {
		t.Fatal(err)
	}
	target := sup.recordTarget(job.Name, next)
	next.StartedAt = "next"
	read, pause := jobRecordReadFile, stopPollPause
	t.Cleanup(func() { jobRecordReadFile, stopPollPause = read, pause })
	pauses := 0
	stopPollPause = func(context.Context, time.Duration) bool {
		pauses++
		switch pauses {
		case 1:
			jobRecordReadFile = func(string) ([]byte, error) { return nil, os.ErrNotExist }
		case 2:
			jobRecordReadFile = func(string) ([]byte, error) { return nil, os.ErrPermission }
		case 3:
			replaceRunRecord(t, next)
		}
		return true
	}
	err = sup.terminateTarget(testContext(t), job, target)
	if err != nil || pauses != 3 {
		t.Errorf("terminateTarget = %v after %d pauses, want nil after 3", err, pauses)
	}
	if !slices.Equal(*signals, []recordedSignal{{-child.Process.Pid, unix.SIGTERM}}) || fileHas(t, control, "1") != (phase == "post-kill") {
		t.Errorf("signals = %v, scope control = %q", *signals, mustReadLogFile(t, control))
	}
}
