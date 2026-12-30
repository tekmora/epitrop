//go:build linux

package supervisor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/tekmora/epitrop/internal/config"
	"github.com/tekmora/epitrop/internal/eventlog"
)

func TestR21StartWaitBounds(t *testing.T) {
	cleanup := scopeCleanupTimeout + scopeCommandWaitDelay
	manual := maxStartPolls*startPollInterval + cleanup + guardStartTimeout
	for seconds, wait := range map[int]time.Duration{0: eventlog.DefaultLockTimeout, 42: 42 * time.Second, 300: 300 * time.Second} {
		lock := maxStatusPolls*startPollInterval + cleanup + wait
		if got := time.Duration(shimLockPolls(seconds)) * startPollInterval; got != lock {
			t.Errorf("lock timeout=%d wait = %v, want %v", seconds, got, lock)
		}
		automatic := manual + lock + shimReplayTimeout
		for auto, want := range map[bool]time.Duration{false: manual, true: automatic} {
			if got := time.Duration(startWaitPolls(auto, seconds)) * startPollInterval; got != want {
				t.Errorf("automatic=%t wait = %v, want %v", auto, got, want)
			}
		}
	}
}

func TestR21StartWaitUsesPollLimit(t *testing.T) {
	for _, automatic := range []bool{true, false} {
		t.Run(map[bool]string{true: "automatic", false: "manual"}[automatic], func(t *testing.T) {
			old := startWaitPollLimit
			var gotAutomatic bool
			var gotSeconds int
			startWaitPollLimit = func(got bool, seconds int) int {
				gotAutomatic, gotSeconds = got, seconds
				return 3
			}
			t.Cleanup(func() { startWaitPollLimit = old })
			sup := testSupervisor(t)
			sup.cfg.EventLog.LockTimeoutSeconds = 42
			pid := startSleep(t, true).Process.Pid
			ctx, cancel := context.WithTimeout(testContext(t), 2*time.Second)
			defer cancel()
			start := time.Now()
			err := sup.waitStartedFor(ctx, "daemon", eventlog.Job{}, pid, automatic, nil)
			elapsed := time.Since(start)
			if err == nil || !strings.Contains(err.Error(), "did not start") {
				t.Errorf("waitStartedFor = %v, want did not start", err)
			}
			if ctx.Err() != nil || elapsed >= time.Second {
				t.Errorf("wait took %v, context error = %v", elapsed, ctx.Err())
			}
			if gotSeconds != 42 || gotAutomatic != automatic {
				t.Errorf("poll limit arguments = %t, %d, want %t, 42", gotAutomatic, gotSeconds, automatic)
			}
		})
	}
}

func TestR21CanceledStopDoesNotSignal(t *testing.T) {
	job := testJob("daemon", longJobCommand(t))
	sup := testSupervisor(t, job)
	if err := sup.Start(testContext(t), job.Name); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	old := jobRecordReadFile
	jobRecordReadFile = func(path string) ([]byte, error) { cancel(); return old(path) }
	t.Cleanup(func() { jobRecordReadFile = old })
	signals := withRecordingSignaller(t)
	err := sup.Stop(ctx, job.Name)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Stop = %v, want canceled", err)
	}
	if len(*signals) != 0 {
		t.Fatalf("signals = %v, want none", *signals)
	}
	if n := countEvents(t, sup.cfg.EventLog.Dir, "job.stopped"); n != 0 {
		t.Fatalf("stopped events = %d", n)
	}
	held, err := lockHeld(sup.lockPath(job.Name))
	if err != nil || !held {
		t.Fatalf("lock held = %v, %v", held, err)
	}
}

func TestR21MarkedCronConsumesDueTick(t *testing.T) {
	job := testJob("cron", longJobCommand(t))
	job.Schedule = "0 2 * * *"
	job.Restart = config.JobRestartConfig{Policy: "never"}
	clk := clockwork.NewFakeClockAt(time.Date(2026, 11, 18, 1, 59, 0, 0, time.UTC))
	sup := testSupervisorWithClock(t, testRuntime(t), clk, job)
	reconcileOnce(t, sup, "arm")
	clk.Advance(90 * time.Second)
	seedMarkedRunningNonAlwaysJob(t, sup, job, false)
	reconcileOnce(t, sup, "adopt and consume tick")
	triggers := collectTriggeredEvents(t, sup, job.Name)
	if len(triggers) != 1 || triggers[0].Outcome != "skipped" || triggers[0].Reason != "running" || triggers[0].Due != "2026-11-18T02:00:00Z" {
		t.Fatalf("triggers = %+v, want skipped running 02:00", triggers)
	}
	assertR21Adopted(t, sup, job.Name)
}

func TestR21MarkedEventKeepsMatchQueued(t *testing.T) {
	job := testJob("event-job", longJobCommand(t))
	job.Schedule = "event"
	job.Restart = config.JobRestartConfig{Policy: "never"}
	job.OnEvent = &config.JobEventTrigger{Type: "job.exited", TaskID: "other"}
	clk := clockwork.NewFakeClockAt(time.Date(2026, 11, 18, 1, 59, 0, 0, time.UTC))
	sup := testSupervisorWithClock(t, testRuntime(t), clk, job)
	reconcileOnce(t, sup, "arm")
	seedMarkedRunningNonAlwaysJob(t, sup, job, false)
	before := eventlogJob(t, sup, job.Name)
	appendHistory(t, sup, "job.exited", "other", map[string]any{"state": "dead"})
	reconcileOnce(t, sup, "adopt with queued match")
	after := eventlogJob(t, sup, job.Name)
	if after.ArmedSeq != before.ArmedSeq || after.LastTriggerSeq != before.LastTriggerSeq {
		t.Fatalf("cursor before=%+v after=%+v", before, after)
	}
	if triggers := collectTriggeredEvents(t, sup, job.Name); len(triggers) != 0 {
		t.Fatalf("triggers = %+v, want none", triggers)
	}
	assertR21Adopted(t, sup, job.Name)
}

func assertR21Adopted(t *testing.T, sup *Supervisor, name string) {
	t.Helper()
	if n := countEvents(t, sup.cfg.EventLog.Dir, "job.adopted"); n != 1 {
		t.Fatalf("adopted count = %d", n)
	}
	if n := countEvents(t, sup.cfg.EventLog.Dir, "job.started"); n != 1 {
		t.Fatalf("started count = %d", n)
	}
	if got := eventlogJob(t, sup, name); got.SupervisorStopped {
		t.Fatalf("marker remains: %+v", got)
	}
}

func TestR21AdoptionAppendErrorReturned(t *testing.T) {
	job := testJob("cron", longJobCommand(t))
	job.Schedule = "0 2 * * *"
	job.Restart = config.JobRestartConfig{Policy: "never"}
	clk := clockwork.NewFakeClockAt(time.Date(2026, 11, 18, 1, 59, 0, 0, time.UTC))
	sup := testSupervisorWithClock(t, testRuntime(t), clk, job)
	reconcileOnce(t, sup, "arm")
	seedMarkedRunningNonAlwaysJob(t, sup, job, false)
	failure := errors.New("adoption append failed")
	interceptAppendEvent(t, func(_ context.Context, ev eventlog.Event) error {
		if ev.Type == "job.adopted" {
			return failure
		}
		return nil
	})
	if err := sup.Reconcile(testContext(t)); !errors.Is(err, failure) {
		t.Fatalf("Reconcile = %v, want adoption failure", err)
	}
}
