// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
	old := jobRecord{Name: current.Name, PID: exitedShimPID(t), ShimPID: exitedShimPID(t), StartedAt: current.Since}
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
	next := jobRecord{Name: job.Name, PID: stale.PID, ShimPID: stale.ShimPID, StartedAt: "new"}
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
	replaceRunRecord(t, jobRecord{Name: status.Name, PID: status.PID, ShimPID: status.ShimPID, StartedAt: "new"})
	if err := sup.adoptIfFreshStart(testContext(t), sup.cfg.Jobs[0], snapshot, status); err != nil {
		t.Fatal(err)
	}
	if n := countEvents(t, sup.cfg.EventLog.Dir, "job.adopted"); n != 0 {
		t.Fatalf("adopted replaced generation %d times", n)
	}
}

func TestStaleRechecksChildAndHeartbeat(t *testing.T) {
	for _, phase := range []string{"already-collected", "collected-during-append", "write-during-append"} {
		t.Run(phase, func(t *testing.T) { checkStaleChild(t, phase) })
	}
}

func checkStaleChild(t *testing.T, phase string) {
	t.Helper()
	fakeScopeManager(t, "gone")
	job := testJob("daemon", []string{"/bin/true"})
	job.LogPath = filepath.Join(t.TempDir(), "heartbeat.log")
	writeRT03File(t, job.LogPath, "")
	job.Heartbeat.MaxAgeSeconds = 5
	sup, clk := stopSupervisor(t, job)
	child, _ := recordedScopeChild(t, sup)
	start := statusOne(t, sup, job.Name)
	appendHistory(t, sup, "job.started", job.Name, map[string]any{
		"state": "running", "pid": start.PID, "shim_pid": start.ShimPID, "since": start.Since,
	})
	clk.Advance(time.Minute)
	if phase == "already-collected" {
		collectScopeChild(t, child)
	}
	pause := stopPollPause
	t.Cleanup(func() { stopPollPause = pause })
	stopPollPause = func(context.Context, time.Duration) bool { return false }
	signals := withStopSignaller(t, unixEPERMOnAnySignal)
	attempted := false
	beforeAppendCheck(t, func() {
		attempted = true
		switch phase {
		case "collected-during-append":
			collectScopeChild(t, child)
		case "write-during-append":
			setBeat(t, sup, clk.Now())
		}
	})
	ended, err := sup.endIfStale(testContext(t), job, eventlogJob(t, sup, job.Name))
	n := countEvents(t, sup.cfg.EventLog.Dir, "job.stale")
	if err != nil || ended || n != 0 || len(*signals) != 0 || attempted != (phase != "already-collected") {
		t.Fatalf("append attempted = %t, stale events = %d, signals = %v, err = %v", attempted, n, *signals, err)
	}
	if status := statusOne(t, sup, job.Name); status.State != StateRunning {
		t.Fatalf("lost busy status: %+v", status)
	}
}

// Finish a pending change after the writer takes the lock, immediately
// before it evaluates the condition for the append.
func beforeAppendCheck(t *testing.T, change func()) {
	t.Helper()
	original := appendEvent
	t.Cleanup(func() { appendEvent = original })
	appendEvent = func(w *eventlog.Writer, ctx context.Context, check func(context.Context) (eventlog.Event, error)) (eventlog.Record, error) {
		return original(w, ctx, func(locked context.Context) (eventlog.Event, error) {
			change()
			return check(locked)
		})
	}
}

func TestShimStartTicks(t *testing.T) {
	const prefix = "42 (worker ) two) S 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 21 "
	const ticks = "9007199254740993"
	if got, err := parseStartTicks(prefix + ticks + " 23"); err != nil || got != ticks {
		t.Errorf("starttime = %q, %v, want %s", got, err, ticks)
	}
	for _, bad := range []string{"", prefix, prefix + "-1", prefix + "18446744073709551616"} {
		if got, err := parseStartTicks(bad); err == nil {
			t.Errorf("accepted %q as starttime in %q", got, bad)
		}
	}
}

func TestShimRecordStartIdentity(t *testing.T) {
	sup, clk := heartbeatSupervisor(t, 5, "always")
	job := sup.cfg.Jobs[0]
	rec, err := loadJobRecord(sup.recordPath(job.Name))
	if err != nil || rec.ShimStartTicks == "" {
		t.Fatalf("missing shim start ticks: %+v, %v", rec, err)
	}
	target := sup.recordTarget(job.Name, rec)
	if err = validateSignalTarget(target); err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Minute)
	rec.ShimStartTicks += "0"
	replaceRunRecord(t, rec)
	signals := withStopSignaller(t, unixEPERMOnAnySignal)
	if target.current() || !recordShimStale(sup.recordTarget(job.Name, rec)) {
		t.Error("changed shim start ticks matched")
	}
	if status := statusOne(t, sup, job.Name); status != (JobStatus{Name: job.Name, State: StateRunning, Sandbox: "unknown"}) {
		t.Errorf("reused shim reported as live: %+v", status)
	}
	reconcileOnce(t, sup, "expired heartbeat from reused shim")
	sup.cfg.Jobs[0].Heartbeat.MaxAgeSeconds = 0
	reconcileOnce(t, sup, "adoption of reused shim")
	for _, typ := range []string{"job.stale", "job.adopted", "job.restarted"} {
		if n := countEvents(t, sup.cfg.EventLog.Dir, typ); n != 0 {
			t.Errorf("%s count = %d", typ, n)
		}
	}
	// End the retry wait as soon as stop has read the live identity.
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	read := procStatReadFile
	t.Cleanup(func() { procStatReadFile = read })
	procStatReadFile = func(path string) ([]byte, error) {
		cancel()
		return read(path)
	}
	err = sup.Stop(ctx, job.Name)
	assertRefusedWithoutSignal(t, err, "shim start time mismatch", signals)
}

func TestShimStatUnavailableAndLegacyRecord(t *testing.T) {
	sup, _ := heartbeatSupervisor(t, 0, "never")
	job := sup.cfg.Jobs[0]
	rec, err := loadJobRecord(sup.recordPath(job.Name))
	if err != nil {
		t.Fatal(err)
	}
	read := procStatReadFile
	t.Cleanup(func() { procStatReadFile = read })
	procStatReadFile = func(string) ([]byte, error) { return nil, os.ErrPermission }
	signals := withRecordingSignaller(t)
	err = signalProcessGroup(sup.recordTarget(job.Name, rec), "TERM")
	if !errors.Is(err, os.ErrPermission) || len(*signals) != 0 || statusOne(t, sup, job.Name).PID != 0 {
		t.Errorf("unreadable stat: err = %v, signals = %v", err, *signals)
	}
	rec.ShimStartTicks = ""
	replaceRunRecord(t, rec)
	if err = validateSignalTarget(sup.recordTarget(job.Name, rec)); err != nil || statusOne(t, sup, job.Name).PID != rec.PID {
		t.Fatalf("legacy record was not identified: %v", err)
	}
}

// Only an absent identity gets the legacy command-line check.
func TestShimRecordRejectsEmptyIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.json")
	for _, value := range []string{`""`, "null"} {
		writeRT03File(t, path, `{"name":"job","pid":42,"scope":"","shim_start_ticks":`+value+`}`)
		if _, ok := readJobRecord(path); ok {
			t.Errorf("accepted shim_start_ticks = %s as a legacy record", value)
		}
	}
}
