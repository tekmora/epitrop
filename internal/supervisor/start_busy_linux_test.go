// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

package supervisor

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"

	"github.com/tekmora/epitrop/internal/eventlog"
	"github.com/tekmora/epitrop/internal/telemetry"
	"github.com/tekmora/epitrop/internal/telemetry/telemetrytest"
)

func TestStartDuringIdleStop(t *testing.T) {
	sup := testSupervisor(t, testJob("daemon", longJobCommand(t)))
	// Stop still owns the job lock while committing its event.
	var manual, once, automatic error
	interceptAppendEvent(t, func(ctx context.Context, ev eventlog.Event) error {
		if ev.Type == "job.stopped" {
			manual = sup.Start(ctx, "daemon")
			once = sup.StartOnce(ctx, "daemon")
			automatic = sup.startUnlessStopped(ctx, "daemon", eventlog.Job{})
		}
		return nil
	})
	if err := sup.Stop(testContext(t), "daemon"); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(manual, ErrBusy) || !errors.Is(once, ErrBusy) || automatic != nil {
		t.Errorf("Start = %v, StartOnce = %v, automatic = %v, want ErrBusy, ErrBusy, nil", manual, once, automatic)
	}
	if n := countEvents(t, sup.cfg.EventLog.Dir, "job.started"); n != 0 || sup.shimWaiters.Load() != 0 {
		t.Fatalf("during stop: starts = %d, shims = %d, want none", n, sup.shimWaiters.Load())
	}
	if err := sup.Start(testContext(t), "daemon"); err != nil {
		t.Fatal(err)
	}
	if n := countEvents(t, sup.cfg.EventLog.Dir, "job.started"); n != 1 {
		t.Fatalf("after stop: starts = %d, want 1", n)
	}
}

func supervisorWithBusyLock(t *testing.T) *Supervisor {
	t.Helper()
	sup := testSupervisor(t, testJob("daemon", []string{"/bin/true"}))
	lock, err := holdLock(sup.lockPath("daemon"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeTestHeldLock(t, lock) })
	return sup
}

func TestStartBusyWithDeadShim(t *testing.T) {
	sup := supervisorWithBusyLock(t)
	writeStaleRecord(t, sup, "daemon", exitedShimPID(t), exitedShimPID(t))
	if err := sup.Start(testContext(t), ""); !errors.Is(err, ErrBusy) {
		t.Errorf("Start(all) = %v, want ErrBusy", err)
	}
	if err := sup.StartOnce(testContext(t), "daemon"); !errors.Is(err, ErrBusy) {
		t.Errorf("StartOnce = %v, want ErrBusy", err)
	}
}

func TestStartBusyWithUnrelatedProcess(t *testing.T) {
	sup := supervisorWithBusyLock(t)
	writeStaleRecord(t, sup, "daemon", exitedShimPID(t), os.Getpid())
	err := sup.Start(testContext(t), "daemon")
	if want := ErrBusy.Error() + ": daemon"; !errors.Is(err, ErrBusy) || err.Error() != want {
		t.Errorf("Start with unrelated shim PID = %v, want %q", err, want)
	}
}

func TestStartBusyWithUnreadableRecord(t *testing.T) {
	sup := supervisorWithBusyLock(t)
	read := jobRecordReadFile
	t.Cleanup(func() { jobRecordReadFile = read })
	jobRecordReadFile = func(string) ([]byte, error) { return nil, os.ErrPermission }
	for _, start := range []func(context.Context, string) error{sup.Start, sup.StartOnce} {
		if err := start(testContext(t), "daemon"); !errors.Is(err, ErrBusy) || !errors.Is(err, os.ErrPermission) {
			t.Errorf("start = %v, want ErrBusy wrapping permission denied", err)
		}
	}
}

func TestTriggeredStartDuringStopKeepsReconcileAlive(t *testing.T) {
	for name, trigger := range map[string]func(*Supervisor, context.Context) error{
		"cron": func(s *Supervisor, ctx context.Context) error {
			return s.triggerCronJob(ctx, s.cfg.Jobs[0], eventlog.Job{}, time.Unix(0, 0).UTC())
		},
		"event": func(s *Supervisor, ctx context.Context) error {
			return s.triggerEventJob(ctx, s.cfg.Jobs[0], 1)
		},
	} {
		t.Run(name, func(t *testing.T) { checkTriggerDuringStop(t, trigger) })
	}
}

func checkTriggerDuringStop(t *testing.T, trigger func(*Supervisor, context.Context) error) {
	t.Helper()
	sup := testSupervisor(t, testJob("daemon", []string{"/bin/true"}))
	busy := false
	// The stop takes the lock after the trigger found the job idle.
	interceptAppendEvent(t, func(_ context.Context, ev eventlog.Event) error {
		if ev.Type != "job.triggered" {
			return nil
		}
		lock, err := holdLock(sup.lockPath("daemon"))
		if err != nil {
			return err
		}
		busy = true
		t.Cleanup(func() { closeTestHeldLock(t, lock) })
		return nil
	})
	if err := trigger(sup, testContext(t)); err != nil {
		t.Errorf("trigger = %v, want nil", err)
	}
	if n := countEvents(t, sup.cfg.EventLog.Dir, "job.started"); !busy || n != 0 {
		t.Errorf("lock held = %t, starts = %d, want a held lock and no start", busy, n)
	}
	if n := countEvents(t, sup.cfg.EventLog.Dir, "job.triggered"); n != 1 {
		t.Errorf("recorded triggers = %d, want 1", n)
	}
}

func TestHelperProcessGatedShim(t *testing.T) {
	args := argsAfterDash(os.Args)
	if len(args) < 2 || args[1] != "__job-shim" {
		return
	}
	sock, fast := strings.CutPrefix(args[0], "fast:")
	if fast {
		shimLockPause = func(time.Duration) {}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", sock)
	if err != nil {
		os.Exit(1)
	}
	if _, err = io.Copy(io.Discard, conn); err != nil {
		os.Exit(1)
	}
	if err = conn.Close(); err != nil {
		os.Exit(1)
	}
	os.Exit(RunShim(args[1:]))
}

// gateShimBeforeLock pauses the real shim process after checkStartLock and the pre-spawn
// replay have completed, runs between, and then lets RunShim proceed to holdShimLock.
func gateShimBeforeLock(t *testing.T, sup *Supervisor, fast bool, between func()) {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "gate.sock")
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() {
		if closeErr := ln.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
			t.Error(closeErr)
		}
		<-done
	})
	arg := sock
	if fast {
		arg = "fast:" + sock
	}
	sup.shimCommand = []string{os.Args[0], "-test.run=TestHelperProcessGatedShim", "--", arg}
	go func() {
		defer close(done)
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		between()
		if closeErr := conn.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	}()
}

func holdTestJobLock(t *testing.T, sup *Supervisor, name string) bool {
	t.Helper()
	lock, err := holdLock(sup.lockPath(name))
	if err != nil {
		t.Error(err)
		return false
	}
	t.Cleanup(func() { closeTestHeldLock(t, lock) })
	return true
}

func triggerConstructors() map[string]func(*Supervisor, context.Context) error {
	return map[string]func(*Supervisor, context.Context) error{
		"cron": func(s *Supervisor, ctx context.Context) error {
			return s.triggerCronJob(ctx, s.cfg.Jobs[0], eventlog.Job{}, time.Unix(0, 0).UTC())
		},
		"event": func(s *Supervisor, ctx context.Context) error {
			return s.triggerEventJob(ctx, s.cfg.Jobs[0], 1)
		},
	}
}

func TestTriggeredStartBusyAfterCheckKeepsReconcileAlive(t *testing.T) {
	for name, trigger := range triggerConstructors() {
		t.Run(name, func(t *testing.T) {
			sup := testSupervisor(t, testJob("daemon", []string{"/bin/true"}))
			var held atomic.Bool
			gateShimBeforeLock(t, sup, false, func() { held.Store(holdTestJobLock(t, sup, "daemon")) })
			if err := trigger(sup, testContext(t)); err != nil {
				t.Errorf("trigger = %v, want nil", err)
			}
			if !held.Load() || countEvents(t, sup.cfg.EventLog.Dir, "job.started") != 0 {
				t.Errorf("lock held = %v, starts = %d, want held and 0", held.Load(), countEvents(t, sup.cfg.EventLog.Dir, "job.started"))
			}
			if n := countEvents(t, sup.cfg.EventLog.Dir, "job.triggered"); n != 1 {
				t.Errorf("recorded triggers = %d, want 1", n)
			}
		})
	}
}

func TestStartBusyAfterCheckWithoutLiveShim(t *testing.T) {
	for name, call := range map[string]func(*Supervisor, context.Context, string) error{
		"Start":     (*Supervisor).Start,
		"StartOnce": (*Supervisor).StartOnce,
	} {
		t.Run(name, func(t *testing.T) {
			sup := testSupervisor(t, testJob("daemon", []string{"/bin/true"}))
			rec := telemetrytest.Install(t)
			gateShimBeforeLock(t, sup, false, func() { holdTestJobLock(t, sup, "daemon") })
			if err := call(sup, testContext(t), "daemon"); !errors.Is(err, ErrBusy) {
				t.Fatalf("%s = %v, want ErrBusy", name, err)
			}
			if got := rec.Value(t, telemetry.MetricJobRunsTotal, "outcome", "failed"); got != 1 {
				t.Errorf("failed job runs = %d, want 1", got)
			}
			spans := rec.Spans()
			if len(spans) != 1 || spans[0].Status.Code != codes.Error || len(spans[0].Events) == 0 {
				t.Errorf("want one failed start span, got %v", spans)
			}
		})
	}
}

func TestStartBusyAfterCheckWithLiveShim(t *testing.T) {
	t.Run("StartOnce", func(t *testing.T) {
		checkBusyAfterCheckWithLiveShim(t, (*Supervisor).StartOnce, ErrRunning)
	})
	t.Run("Start", func(t *testing.T) {
		checkBusyAfterCheckWithLiveShim(t, (*Supervisor).Start, nil)
	})
}

func checkBusyAfterCheckWithLiveShim(t *testing.T, call func(*Supervisor, context.Context, string) error, want error) {
	t.Helper()
	rt := testRuntime(t)
	job := testJob("daemon", longJobCommand(t))
	peer := testSupervisorAt(t, rt, job)
	sup := testSupervisorAt(t, rt, job)
	rec := telemetrytest.Install(t)
	gateShimBeforeLock(t, sup, false, func() {
		if err := peer.Start(testContext(t), "daemon"); err != nil {
			t.Error(err)
		}
	})
	assertStartResult(t, call(sup, testContext(t), "daemon"), want)
	if starts := countEvents(t, rt.EventLogDir, "job.started"); starts != 1 {
		t.Errorf("job.started = %d, want 1", starts)
	}
	assertNoFailedStartTelemetry(t, rec)
}

func assertStartResult(t *testing.T, got, want error) {
	t.Helper()
	if want == nil && got != nil {
		t.Fatalf("start = %v, want nil", got)
	}
	if want != nil && !errors.Is(got, want) {
		t.Fatalf("start = %v, want %v", got, want)
	}
}

func assertNoFailedStartTelemetry(t *testing.T, rec *telemetrytest.Recorder) {
	t.Helper()
	if got := rec.Value(t, telemetry.MetricJobRunsTotal, "outcome", "failed"); got != 0 {
		t.Errorf("failed job runs = %d, want 0", got)
	}
	for _, span := range rec.Spans() {
		if span.Name == "supervisor.job.start" && (span.Status.Code == codes.Error || len(span.Events) != 0) {
			t.Errorf("busy start recorded span error: %v, %v", span.Status, span.Events)
		}
	}
}

func TestAutomaticStartBusyPollsExhausted(t *testing.T) {
	sup := testSupervisor(t, testJob("daemon", []string{"/bin/true"}))
	rec := telemetrytest.Install(t)
	var held atomic.Bool
	gateShimBeforeLock(t, sup, true, func() { held.Store(holdTestJobLock(t, sup, "daemon")) })
	if err := sup.Reconcile(testContext(t)); err != nil {
		t.Fatalf("Reconcile = %v, want nil", err)
	}
	if !held.Load() || countEvents(t, sup.cfg.EventLog.Dir, "job.started") != 0 {
		t.Fatalf("lock held = %v, starts = %d, want held and 0", held.Load(), countEvents(t, sup.cfg.EventLog.Dir, "job.started"))
	}
	assertNoFailedStartTelemetry(t, rec)
}

func stopWhileHoldingLockAfterCheck(t *testing.T, sup *Supervisor) {
	t.Helper()
	gateShimBeforeLock(t, sup, false, func() {
		holdTestJobLock(t, sup, "daemon")
		payload := map[string]any{"state": string(StateStopped)}
		if err := sup.appendJobEvent(testContext(t), "job.stopped", "daemon", payload); err != nil {
			t.Error(err)
		}
	})
}

func TestTriggeredStartStoppedBeforeShimStarts(t *testing.T) {
	t.Run("manual yields ErrStoppedBeforeStart", func(t *testing.T) {
		sup := testSupervisor(t, testJob("daemon", []string{"/bin/true"}))
		stopWhileHoldingLockAfterCheck(t, sup)
		if err := sup.Start(testContext(t), "daemon"); !errors.Is(err, ErrStoppedBeforeStart) {
			t.Fatalf("Start = %v, want ErrStoppedBeforeStart", err)
		}
	})
	for name, trigger := range triggerConstructors() {
		t.Run(name, func(t *testing.T) {
			sup := testSupervisor(t, testJob("daemon", []string{"/bin/true"}))
			stopWhileHoldingLockAfterCheck(t, sup)
			if err := trigger(sup, testContext(t)); err != nil {
				t.Fatalf("trigger = %v, want nil", err)
			}
			if n := countEvents(t, sup.cfg.EventLog.Dir, "job.started"); n != 0 {
				t.Errorf("job.started = %d, want 0", n)
			}
			if n := countEvents(t, sup.cfg.EventLog.Dir, "job.triggered"); n != 1 {
				t.Errorf("job.triggered = %d, want 1", n)
			}
		})
	}
}

func TestTriggeredStartPropagatesFailures(t *testing.T) {
	for name, trigger := range triggerConstructors() {
		t.Run(name+"/refused", func(t *testing.T) {
			checkTriggerRefused(t, trigger)
		})
		t.Run(name+"/shim-exit-1", func(t *testing.T) {
			checkTriggerShimExitOne(t, trigger)
		})
		t.Run(name+"/shim-exit-2", func(t *testing.T) {
			sup := testSupervisor(t, testJob("daemon", []string{"/bin/true"}))
			sup.shimCommand = []string{os.Args[0], "-test.run=TestHelperProcessShim", "--", "-bad"}
			if err := trigger(sup, testContext(t)); err == nil {
				t.Fatal("trigger(shim exit 2) = nil, want error")
			}
		})
		t.Run(name+"/context-ended", func(t *testing.T) {
			sup := testSupervisor(t, testJob("daemon", []string{"/bin/true"}))
			sup.shimCommand = []string{"/bin/sh", "-c", "sleep 0.2"}
			ctx, cancel := context.WithTimeout(testContext(t), 25*time.Millisecond)
			defer cancel()
			if err := trigger(sup, ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("trigger(context ended) = %v, want DeadlineExceeded", err)
			}
		})
	}
}

func checkTriggerRefused(t *testing.T, trigger func(*Supervisor, context.Context) error) {
	t.Helper()
	job := testJob("daemon", []string{filepath.Join(t.TempDir(), "missing-binary")})
	job.LogPath = filepath.Join(t.TempDir(), "daemon.log")
	sup := testSupervisor(t, job)
	if err := trigger(sup, testContext(t)); !errors.Is(err, ErrRefused) {
		t.Fatalf("trigger(refused) = %v, want ErrRefused", err)
	}
}

func checkTriggerShimExitOne(t *testing.T, trigger func(*Supervisor, context.Context) error) {
	t.Helper()
	fileParent := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(fileParent, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	job := testJob("daemon", []string{"/bin/true"})
	job.LogPath = filepath.Join(fileParent, "daemon.log")
	sup := testSupervisor(t, job)
	if err := trigger(sup, testContext(t)); err == nil {
		t.Fatal("trigger(shim exit 1) = nil, want error")
	}
}

func TestRunShimBusyLockExitCode(t *testing.T) {
	cfg := validShimConfig(t, "busy-shim")
	lock, err := holdLock(cfg.LockPath)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	t.Cleanup(func() {
		if !released {
			closeTestHeldLock(t, lock)
		}
	})
	if code := RunShim(shimArgs(t, cfg)); code != shimExitBusy {
		t.Fatalf("RunShim(held job lock) = %d, want %d", code, shimExitBusy)
	}
	released = true
	closeTestHeldLock(t, lock)
	oldSync := recordSync
	t.Cleanup(func() { recordSync = oldSync })
	recordSync = func(*os.File) error { return errLockBusy }
	var code int
	captureStderr(t, func() { code = RunShim(shimArgs(t, cfg)) })
	if code != 1 {
		t.Fatalf("RunShim(non-holdShimLock errLockBusy) = %d, want 1", code)
	}
}

func TestRunShimUnopenableLockIsNotBusy(t *testing.T) {
	cfg := validShimConfig(t, "unopenable-lock")
	if err := os.MkdirAll(cfg.LockPath, 0o700); err != nil {
		t.Fatal(err)
	}
	var code int
	out := captureStderr(t, func() { code = RunShim(shimArgs(t, cfg)) })
	if code != 1 || !strings.Contains(out, "open lock "+cfg.LockPath) {
		t.Fatalf("RunShim(lock path is a directory) = %d, %q, want 1 and the lock error", code, out)
	}
}
