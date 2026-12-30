// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

package supervisor

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/tekmora/epitrop/internal/eventlog"
	"golang.org/x/sys/unix"
)

// Leave the live shim holding the lock, but expose the previous generation
// through both the record and replay, as during previous-scope cleanup.
func TestStaleRecordDuringScopeCleanup(t *testing.T) {
	for _, mode := range []string{"dead", "reused"} {
		t.Run(mode, func(t *testing.T) {
			checkPendingShim(t, mode)
		})
	}
}

func checkPendingShim(t *testing.T, mode string) {
	t.Helper()
	sup, clk := heartbeatSupervisor(t, 5, "always")
	current := statusOne(t, sup, "hung")
	withRecordingSignaller(t)
	old := jobRecord{PID: exitedShimPID(t), ShimPID: exitedShimPID(t), StartedAt: current.Since}
	if mode == "reused" {
		old.ShimPID = os.Getpid()
	}
	clk.Advance(time.Hour)
	appendHistory(t, sup, "job.started", "hung", map[string]any{"state": "running", "pid": old.PID, "shim_pid": old.ShimPID, "since": old.StartedAt})
	replaceRunRecord(t, old)
	status := statusOne(t, sup, "hung")
	if status != (JobStatus{Name: "hung", State: StateRunning, Sandbox: "unknown"}) {
		t.Errorf("pending status = %+v", status)
	}
	reconcileOnce(t, sup, "previous scope")
	sup.cfg.Jobs[0].Heartbeat.MaxAgeSeconds = 0
	reconcileOnce(t, sup, "previous start")
	for _, typ := range []string{"job.stale", "job.adopted", "job.exited", "job.restarted"} {
		if n := countEvents(t, sup.cfg.EventLog.Dir, typ); n != 0 {
			t.Errorf("%s count = %d", typ, n)
		}
	}
	if n := countEvents(t, sup.cfg.EventLog.Dir, "job.started"); n != 2 || sup.shimWaiters.Load() != 1 {
		t.Fatalf("starts = %d, shims = %d", n, sup.shimWaiters.Load())
	}
}

func replaceRunRecord(t *testing.T, rec jobRecord) {
	t.Helper()
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	read := jobRecordReadFile
	t.Cleanup(func() { jobRecordReadFile = read })
	jobRecordReadFile = func(string) ([]byte, error) { return data, nil }
}

func TestStaleRunReplaced(t *testing.T) {
	for _, phase := range []string{"before-append", "before-signal", "before-kill"} {
		t.Run(phase, func(t *testing.T) { checkStaleReplacement(t, phase) })
	}
}

func checkStaleReplacement(t *testing.T, phase string) {
	t.Helper()
	sup, clk := heartbeatSupervisor(t, 5, "never")
	stale := staleAfterSilence(t, sup, clk)
	job := sup.cfg.Jobs[0]
	job.Stop.GraceSeconds = 0
	next := jobRecord{PID: stale.PID, ShimPID: stale.ShimPID, StartedAt: "new"}
	signals := withRecordingSignaller(t)
	wantEvents, wantSignals := 1, 0
	switch phase {
	case "before-append":
		wantEvents = 0
		original := appendEvent
		t.Cleanup(func() { appendEvent = original })
		appendEvent = func(w *eventlog.Writer, ctx context.Context, check func(context.Context) (eventlog.Event, error)) (eventlog.Record, error) {
			replaceRunRecord(t, next)
			return original(w, ctx, check)
		}
	case "before-signal":
		interceptAppendEvent(t, func(context.Context, eventlog.Event) error {
			replaceRunRecord(t, next)
			return nil
		})
	case "before-kill":
		wantSignals = 1
		signals = withStopSignaller(t, func(_ int, _ unix.Signal) error {
			replaceRunRecord(t, next)
			return nil
		})
	}
	_, err := sup.endIfStale(testContext(t), job, eventlogJob(t, sup, "hung"))
	n := countEvents(t, sup.cfg.EventLog.Dir, "job.stale")
	if err != nil || len(*signals) != wantSignals || n != wantEvents {
		t.Fatalf("stale events = %d, signals = %v, err = %v", n, *signals, err)
	}
}

func TestAdoptRechecksRunUnderLogLock(t *testing.T) {
	sup, _ := heartbeatSupervisor(t, 0, "never")
	status := statusOne(t, sup, "hung")
	snapshot := eventlogJob(t, sup, "hung")
	replaceRunRecord(t, jobRecord{PID: status.PID, ShimPID: status.ShimPID, StartedAt: "new"})
	if err := sup.adoptIfFreshStart(testContext(t), sup.cfg.Jobs[0], snapshot, status); err != nil {
		t.Fatal(err)
	}
	if n := countEvents(t, sup.cfg.EventLog.Dir, "job.adopted"); n != 0 {
		t.Fatalf("adopted replaced generation %d times", n)
	}
}
