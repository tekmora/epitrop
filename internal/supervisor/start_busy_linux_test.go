// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

package supervisor

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/tekmora/epitrop/internal/eventlog"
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
