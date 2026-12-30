// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

//go:build linux

package supervisor

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"testing"
	"time"

	"github.com/tekmora/epitrop/internal/config"
	"github.com/tekmora/epitrop/internal/eventlog"
	"golang.org/x/sys/unix"
)

func installGuardLaunch(mode string) {
	switch mode {
	case "timeout":
		guardReleasePolls = 2
	case "no-release":
		guardReleasePolls = 0
	case "fork-error":
		startGuardChild = func(*exec.Cmd) error { return os.ErrPermission }
	case "lost-ack":
		startGuardChild = func(cmd *exec.Cmd) error {
			if err := cmd.Start(); err != nil {
				return err
			}
			acknowledgeGuard = func() error {
				return errors.Join(cmd.Wait(), errors.New("lost acknowledgment"))
			}
			return nil
		}
	case "stop-before-ack":
		acknowledgeGuard = awaitGuardStop
	}
}

// A ready line proves the guard received the release and started its child.
// Hold the reply until Stop signals the group.
func awaitGuardStop() error {
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, unix.SIGTERM)
	defer signal.Stop(stop)
	if _, err := os.Stderr.WriteString("ready\n"); err != nil {
		return err
	}
	select {
	case <-stop:
		return errors.New("stopped before acknowledgment")
	case <-time.After(5 * time.Second):
		return errors.New("missing stop")
	}
}

func checkGuardRuns(t *testing.T, dir, path string, runs int) {
	t.Helper()
	for typ, want := range map[string]int{"job.started": runs, "job.exited": runs, "job.refused": 0, "job.adopted": 0} {
		if got := countEvents(t, dir, typ); got != want {
			t.Errorf("%s count = %d, want %d", typ, got, want)
		}
	}
	log := mustReadLogFile(t, path)
	for _, text := range []string{"epitrop: guard did not confirm child start", "This run counts as started."} {
		if n := bytes.Count(log, []byte(text)); n != runs {
			t.Errorf("%q lines = %d, want %d", text, n, runs)
		}
	}
}

func guardSupervisor(t *testing.T, mode string, command []string) (*Supervisor, config.JobConfig) {
	t.Helper()
	job := stopJob("on-failure", 1, 0, command)
	job.LogPath = filepath.Join(fakeScopeManager(t, "gone"), "job.log")
	sup := testSupervisor(t, job)
	sup.shimCommand = []string{os.Args[0], "-test.run=TestHelperSlowScopeShim", "--", mode}
	return sup, job
}

// GuardWithLostAck exposes the test shim to the slot integration test.
func GuardWithLostAck(t *testing.T) (*Supervisor, config.JobConfig, string) {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "work")
	sup, job := guardSupervisor(t, "lost-ack", []string{"/bin/sh", "-c", `printf done > "$1"`, "child", marker})
	return sup, job, marker
}

func TestGuardLostAckRestartBound(t *testing.T) {
	sup, job, _ := GuardWithLostAck(t)
	if err := sup.Start(testContext(t), job.Name); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		waitForShimWaiters(t, sup, 0)
		got := eventlogJob(t, sup, job.Name)
		if got.LastEvent != "job.exited" || got.LastExitCode == nil || *got.LastExitCode != 125 {
			t.Fatalf("run %d: want guard exit 125, got %+v", i, got)
		}
		reconcileOnce(t, sup, "guard exit")
	}
	waitForShimWaiters(t, sup, 0)
	checkGuardRuns(t, sup.cfg.EventLog.Dir, job.LogPath, 2)
	if got := countEvents(t, sup.cfg.EventLog.Dir, "job.restarted"); got != 1 {
		t.Fatalf("restarts = %d, want 1", got)
	}
}

func TestGuardStopBeforeAckDuringReconcile(t *testing.T) {
	sup, job := guardSupervisor(t, "stop-before-ack", []string{"/bin/true"})
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	done := make(chan error, 1)
	checked := false
	interceptAppendEvent(t, func(_ context.Context, ev eventlog.Event) error {
		if ev.Type != "job.stopped" {
			return nil
		}
		select {
		case err := <-done:
			checked = true
			if err != nil {
				t.Errorf("reconcile before stop marker = %v", err)
			}
		case <-ctx.Done():
			return ctx.Err()
		}
		return nil
	})
	go func() { done <- sup.Reconcile(ctx) }()
	if !waitUntil(func() bool { return jobLogHasLines(job.LogPath, "ready") }) {
		t.Fatal("guard never reached acknowledgment")
	}
	if err := sup.Stop(ctx, job.Name); err != nil {
		t.Fatal(err)
	}
	checkGuardRuns(t, sup.cfg.EventLog.Dir, job.LogPath, 1)
	got := eventlogJob(t, sup, job.Name)
	if !checked || got.LastEvent != "job.stopped" || !bytes.Contains(mustReadLogFile(t, job.LogPath), []byte("stopped before acknowledgment")) {
		t.Fatalf("checked=%t, last event=%q, want stop before acknowledgment and final marker", checked, got.LastEvent)
	}
}

func TestGuardSilentTimeoutKillsScope(t *testing.T) {
	cfg := validShimConfig(t, "silent")
	sup := testSupervisor(t, testJob(cfg.Name, cfg.Command))
	cfg.EventLogDir, cfg.SigningKey = sup.cfg.EventLog.Dir, sup.cfg.EventLog.SigningKeyPath
	fakeScopeManager(t, "gone")
	path := guardKillFIFO(t)
	timeout := guardStartTimeout
	t.Cleanup(func() { guardStartTimeout = timeout })
	guardStartTimeout = scopeConfirmInterval
	// Model cgroup.kill with a FIFO. A guard that never gets a kill exits 4.
	const script = `exec 3<>"$1" || exit 2
read -r -t 5 -n 1 release || exit 3
read -r -t 5 -n 1 request <&3 || exit 4
test "$request" = 1 && test "$$" -gt 1 && kill -KILL "$$"`
	command := jobCommand{Argv: []string{"/bin/bash", "-c", script, "guard", path}, Scope: oldScope}
	log := mustOpenRotatingLog(t, cfg.LogPath, cfg.LogRotation)
	defer closeLogForShim(log)
	if err := runBuiltJob(testContext(t), cfg, command, log); err != nil {
		t.Fatal(err)
	}
	checkGuardRuns(t, cfg.EventLogDir, cfg.LogPath, 1)
	got := eventlogJob(t, sup, cfg.Name)
	if got.LastEvent != "job.exited" || got.LastExitCode == nil || *got.LastExitCode != -1 {
		t.Fatalf("silent guard = %+v, want exit -1", got)
	}
	rec, err := loadJobRecord(cfg.RecordPath)
	if err != nil || rec.PID <= 1 || processExists(rec.PID) {
		t.Fatalf("guard pid %d not collected: %v", rec.PID, err)
	}
}
