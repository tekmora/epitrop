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

func TestStopChecksScopeWithFreeLock(t *testing.T) {
	for _, mode := range []string{"unreachable", "present", "gone"} {
		t.Run(mode, func(t *testing.T) {
			dir := fakeScopeManager(t, mode)
			job := testJob("scope", []string{"/bin/true"})
			sup := testSupervisor(t, job)
			path := sup.recordPath(job.Name)
			plantScopeRecord(t, shimConfig{RecordPath: path}, fmt.Sprintf(`{"scope":%q,"pid":42}`, oldScope))
			err := sup.Stop(testContext(t), job.Name)
			checkScopeStop(t, sup, mode, path, dir, err)
		})
	}
}

// Advance the post-kill poll clock without sleeping. Release a real lock
// only after cleanup and output drain have consumed their full budgets.
func TestStopWaitsForScopeCleanupAndDrain(t *testing.T) {
	job := testJob("draining", []string{"/bin/true"})
	job.Stop.GraceSeconds = 3
	sup := testSupervisor(t, job)
	lock, err := holdLock(sup.lockPath(job.Name))
	if err != nil {
		t.Fatal(err)
	}
	held := true
	originalPause, originalTerminate := postKillPause, terminateStopTarget
	t.Cleanup(func() {
		postKillPause, terminateStopTarget = originalPause, originalTerminate
		if held {
			closeLockForShim(lock)
		}
	})
	var elapsed time.Duration
	release := scopeCleanupTimeout + shimDrainTimeout(job.Stop.GraceSeconds)
	postKillPause = func(ctx context.Context, d time.Duration) bool {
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
		if !s.waitUnlocked(ctx, job, target.Scope != "") {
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
	if err = writeRecord(cfg, child.Process.Pid, time.Now().UTC().Format(time.RFC3339Nano), oldScope); err != nil {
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
	read, pause := procCgroupReadFile, postKillPause
	t.Cleanup(func() { procCgroupReadFile, postKillPause = read, pause })
	procCgroupReadFile = func(string) ([]byte, error) {
		if mode == "collected" {
			collectScopeChild(t, child)
		} else {
			next := sleeper(t, true)
			want = append(want, recordedSignal{-next, unix.SIGTERM})
			cfg := shimConfig{Name: job.Name, RecordPath: sup.recordPath(job.Name)}
			if err := writeRecord(cfg, next, "next", oldScope); err != nil {
				t.Fatal(err)
			}
		}
		return nil, os.ErrNotExist
	}
	postKillPause = func(context.Context, time.Duration) bool {
		if mode == "collected" {
			release()
			return true
		}
		return false
	}
	signals := withStopSignaller(t, func(pid int, sig unix.Signal) error {
		if pid != -child.Process.Pid && sig == unix.SIGTERM {
			release()
		}
		return nil
	})
	err := sup.Stop(testContext(t), job.Name)
	if !slices.Equal(*signals, want) {
		t.Errorf("signals = %v, want %v", *signals, want)
	}
	checkScopeStop(t, sup, "gone", sup.recordPath(job.Name), manager, err)
}
