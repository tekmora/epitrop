// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

//go:build linux

package supervisor

import (
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func shortLogWait(t *testing.T) {
	t.Helper()
	original := shimLogTimeout
	t.Cleanup(func() { shimLogTimeout = original })
	shimLogTimeout = 100 * time.Millisecond
}

func checkLogTimeout(t *testing.T, err error, path string) {
	t.Helper()
	if timeout, ok := errors.AsType[*jobLogTimeout](err); !ok || !strings.Contains(timeout.Error(), path) {
		t.Fatalf("expected job log timeout naming %s, got %v", path, err)
	}
}

func runWithBlockedLog(t *testing.T, cfg shimConfig, command jobCommand, line string) error {
	t.Helper()
	shortLogWait(t)
	log, r, size := fullGuardLog(t, nil)
	log.path = cfg.LogPath
	// Keep the pipe full through the event and scope assertions.
	t.Cleanup(func() {
		drainGuardLog(t, r, size)
		checkGuardLogLine(t, log, r, line)
	})
	return runBuiltJob(testContext(t), cfg, command, log)
}

func TestGuardKillBeforeBlockedLog(t *testing.T) {
	cfg := validShimConfig(t, "blocked")
	fakeScopeManager(t, "gone")
	command := silentGuard(guardKillFIFO(t))
	timeout := guardStartTimeout
	t.Cleanup(func() { guardStartTimeout = timeout })
	guardStartTimeout = scopeConfirmInterval
	checkLogTimeout(t, runWithBlockedLog(t, cfg, command, "This run counts as started."), cfg.LogPath)
	checkGuardExit(t, cfg, -1)
}

func TestGuardCleanupBeforeBlockedLog(t *testing.T) {
	for _, manager := range []string{"unreachable", "present"} {
		t.Run(manager, func(t *testing.T) {
			cfg := validShimConfig(t, "cleanup")
			fakeScopeManager(t, manager)
			control := fakeKillControl(t, "/app.slice/"+oldScope, false)
			command := scopedTestCommand(t, "inside", cfg.Command)
			want := "epitrop: cleared leftover job scope " + oldScope
			if manager == "unreachable" {
				want = "epitrop: cleanup: "
			}
			err := runWithBlockedLog(t, cfg, command, want)
			checkLogTimeout(t, err, cfg.LogPath)
			checkGuardExit(t, cfg, 0)
			if manager == "unreachable" && !strings.Contains(err.Error(), "cannot query user manager") {
				t.Fatalf("cleanup = %v, want manager error", err)
			}
			if manager == "present" && !fileHas(t, control, "") {
				t.Error("log timeout triggered a scope kill after successful cleanup")
			}
		})
	}
}

func TestScopeBlockedLogBeforeStart(t *testing.T) {
	cfg := validShimConfig(t, "previous")
	dir := fakeScopeManager(t, "present")
	marker := filepath.Join(dir, "started")
	cfg.Command = []string{"/bin/sh", "-c", `: > "$1"`, "job", marker}
	if err := writeTestRecord(cfg, 42, "previous", oldScope); err != nil {
		t.Fatal(err)
	}
	shortLogWait(t)
	pipe, r, size := fullGuardLog(t, nil)
	var log *rotatingLog
	open := openShimLog
	t.Cleanup(func() { openShimLog = open })
	openShimLog = func(l *rotatingLog) error {
		l.file = pipe.file
		log = l
		return nil
	}
	start := time.Now()
	err := runShim(cfg)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("shim held lock for %s with blocked log", elapsed)
	}
	checkLogTimeout(t, err, cfg.LogPath)
	assertLockReleased(t, cfg.LockPath)
	assertPathMissing(t, filepath.Join(dir, "live"))
	checkBlockedRefusal(t, cfg, cfg.LogPath)
	drainGuardLog(t, r, size)
	checkGuardLogLine(t, log, r, "cleared leftover job scope")
	assertPathMissing(t, marker)
}

func checkBlockedRefusal(t *testing.T, cfg shimConfig, reason string) {
	t.Helper()
	got := replayGuardJob(t, cfg)
	if !strings.Contains(got.LastReason, reason) || got.LastEvent != "job.refused" || countEvents(t, cfg.EventLogDir, "job.started") != 0 {
		t.Fatalf("want refusal containing %q and no start, got %+v", reason, got)
	}
}

func TestGuardBlockedRefusalOutput(t *testing.T) {
	cfg := validShimConfig(t, "refusal")
	dir := fakeScopeManager(t, "present")
	fakeKillControl(t, "/app.slice/"+oldScope, false)
	command := scopedTestCommand(t, "fork-error", cfg.Command)
	err := runWithBlockedLog(t, cfg, command, "start /bin/sh")
	checkLogTimeout(t, err, cfg.LogPath)
	if !errors.Is(err, errGuardRefused) {
		t.Fatalf("missing guard refusal: %v", err)
	}
	assertPathMissing(t, filepath.Join(dir, "live"))
	checkBlockedRefusal(t, cfg, errGuardRefused.Error())
}

func TestGuardBlockedJobOutput(t *testing.T) {
	cfg := validShimConfig(t, "output")
	fakeScopeManager(t, "gone")
	control := fakeKillControl(t, "/app.slice/"+oldScope, false)
	command := scopedTestCommand(t, "inside", []string{"/bin/sh", "-c", "echo final; exit 37"})
	checkLogTimeout(t, runWithBlockedLog(t, cfg, command, "final"), cfg.LogPath)
	checkGuardExit(t, cfg, 37)
	if !fileHas(t, control, "") {
		t.Error("blocked job output triggered a scope kill")
	}
}

func TestGuardBlockedLogAbort(t *testing.T) {
	shortLogWait(t)
	entered := make(chan struct{}, 1)
	log, r, size := fullGuardLog(t, entered)
	log.path = "abort.log"
	out, w, err := startJobOutput(log)
	if err != nil {
		t.Fatal(err)
	}
	defer closeJobPipe(w)
	if _, err = w.WriteString("pending\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("copier never reached the log")
	}
	// The copier owns the log mutex. Waiting for it counts against
	// the same limit as the write itself.
	_, err = log.lineWriter().Write([]byte("cleanup"))
	checkLogTimeout(t, err, log.path)
	err = out.abort()
	checkLogTimeout(t, err, log.path)
	if !errors.Is(out.drain(time.Second), err) {
		t.Fatal("second drain lost the abort result")
	}
	drainGuardLog(t, r, size)
	checkGuardLogLine(t, log, r, "pending")
}

func TestGuardBlockedLogLine(t *testing.T) {
	shortLogWait(t)
	log, r, size := fullGuardLog(t, nil)
	log.path = "line.log"
	line := []byte("original\n")
	_, err := log.lineWriter().Write(line)
	checkLogTimeout(t, err, log.path)
	copy(line, "modified")
	drainGuardLog(t, r, size)
	body := make([]byte, len(line))
	if _, err = io.ReadFull(r, body); err != nil || string(body) != "original\n" {
		t.Fatalf("pending write = %q, %v", body, err)
	}
	// Even with room again, later diagnostics must fail on this log.
	_, err = log.lineWriter().Write(line)
	checkLogTimeout(t, err, log.path)
}

func TestGuardCleanupPrecedesExit(t *testing.T) {
	cfg := validShimConfig(t, "order")
	fakeScopeManager(t, "present")
	fakeKillControl(t, "/app.slice/"+oldScope, false)
	command := scopedTestCommand(t, "inside", cfg.Command)
	ctx := testContext(t)
	err := withBlockedGuardLog(t, "cleared leftover job scope", func(log *rotatingLog) error {
		return runBuiltJob(ctx, cfg, command, log)
	}, func() {
		if got := countEvents(t, cfg.EventLogDir, "job.exited"); got != 0 {
			t.Errorf("job.exited count before cleanup write completed = %d", got)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	checkGuardExit(t, cfg, 0)
}

func TestGuardBlockedLogOpen(t *testing.T) {
	cfg := validShimConfig(t, "open")
	shortLogWait(t)
	open := openShimLog
	t.Cleanup(func() { openShimLog = open })
	release := make(chan struct{})
	defer close(release)
	openShimLog = func(*rotatingLog) error {
		select {
		case <-release:
			return errors.New("open released")
		case <-time.After(5 * time.Second):
			return errors.New("open still blocked")
		}
	}
	checkLogTimeout(t, runShim(cfg), cfg.LogPath)
	assertLockReleased(t, cfg.LockPath)
	assertPathMissing(t, cfg.RecordPath)
}
