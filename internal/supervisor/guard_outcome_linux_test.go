// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

//go:build linux

package supervisor

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tekmora/epitrop/internal/config"
	"github.com/tekmora/epitrop/internal/eventlog"
	"golang.org/x/sys/unix"
)

func installGuardLaunch(mode string) {
	switch mode {
	case "prctl-error":
		guardPrctl = func(int, uintptr, uintptr, uintptr, uintptr) error { return unix.EPERM }
	case "timeout":
		guardReleasePolls = 2
	case "no-release":
		guardReleasePolls = 0
	case "fork-error":
		startGuardChild = func(*exec.Cmd) error { return os.ErrPermission }
	case "ack-after-exit":
		// Let the child write its marker before a failed start append can kill it.
		startGuardChild = func(cmd *exec.Cmd) error {
			if err := cmd.Start(); err != nil {
				return err
			}
			return guardExitReady(cmd.Process.Pid, 5*time.Second)
		}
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
	for _, text := range []string{"epitrop: guard did not confirm child start", "run counts as started"} {
		if bytes.Contains(log, []byte(text)) {
			t.Errorf("shim start diagnostic %q leaked into job log", text)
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
	checkGuardStopDuringReconcile(t, sup, job, func() {
		if !waitUntil(func() bool { return jobLogHasLines(job.LogPath, "ready") }) {
			t.Fatal("guard never reached acknowledgment")
		}
	})
	if !bytes.Contains(mustReadLogFile(t, job.LogPath), []byte("stopped before acknowledgment")) {
		t.Fatal("missing guard stop diagnostic")
	}
}

func checkGuardStopDuringReconcile(t *testing.T, sup *Supervisor, job config.JobConfig, ready func()) {
	t.Helper()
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
	ready()
	if err := sup.Stop(ctx, job.Name); err != nil {
		t.Fatal(err)
	}
	checkGuardRuns(t, sup.cfg.EventLog.Dir, job.LogPath, 1)
	got := eventlogJob(t, sup, job.Name)
	if !checked || got.LastEvent != "job.stopped" {
		t.Fatalf("checked=%t, last event=%q, want final stop marker", checked, got.LastEvent)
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
	command := silentGuard(path)
	log := mustOpenRotatingLog(t, cfg.LogPath, cfg.LogRotation)
	defer closeLogForShim(log)
	if err := runBuiltJob(testContext(t), cfg, command, log, ""); err != nil {
		t.Fatal(err)
	}
	checkGuardRuns(t, cfg.EventLogDir, cfg.LogPath, 1)
	checkUnknownStart(t, cfg)
	got := eventlogJob(t, sup, cfg.Name)
	if got.LastEvent != "job.exited" || got.LastExitCode == nil || *got.LastExitCode != -1 {
		t.Fatalf("silent guard = %+v, want exit -1", got)
	}
	rec, err := loadJobRecord(cfg.RecordPath)
	if err != nil || rec.PID <= 1 || processExists(rec.PID) {
		t.Fatalf("guard pid %d not collected: %v", rec.PID, err)
	}
}

func silentGuard(path string) jobCommand {
	// Model cgroup.kill with a FIFO. A guard that never gets a kill exits 4.
	const script = `exec 3<>"$1" || exit 2
read -r -t 5 -n 1 release || exit 3
read -r -t 5 -n 1 request <&3 || exit 4
test "$request" = 1 && test "$$" -gt 1 && kill -KILL "$$"`
	return jobCommand{Argv: []string{"/bin/bash", "-c", script, "guard", path}, Scope: oldScope}
}

// A pidfd becomes readable on exit and leaves the leader for the shim to collect.
func guardExitReady(pid int, timeout time.Duration) (err error) {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unix.Close(fd)) }()
	if fd < 0 || fd > math.MaxInt32 {
		return errors.New("invalid pidfd")
	}
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	until := time.Now().Add(timeout)
	for i := 0; i < maxWaitRetries && time.Now().Before(until); i++ {
		_, err = unix.Poll(fds, max(0, int(time.Until(until).Milliseconds())))
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if fds[0].Revents&unix.POLLIN != 0 {
			return nil
		}
		break
	}
	return errors.New("guard still alive")
}

func removeControlOnExit(t *testing.T, path, ready string) {
	t.Helper()
	open := openJobScopeKill
	t.Cleanup(func() { openJobScopeKill = open })
	openJobScopeKill = func(pid int, scope string) (*os.File, error) {
		if ready != "" {
			if err := os.WriteFile(ready, []byte("1"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := guardExitReady(pid, 5*time.Second); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		return open(pid, scope)
	}
}

func guardSyncFIFO(t *testing.T, path string) *os.File {
	t.Helper()
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G304 G703 -- path is the FIFO this helper just made for the test
	// nosemgrep: go_filesystem_rule-fileread -- the path is the FIFO this helper made for the test
	f, err := os.OpenFile(path, os.O_RDWR|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeJobPipe(f) })
	if err := f.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestGuardStopBeforeScopeOpen(t *testing.T) {
	sup, job := guardSupervisor(t, "stop-before-open", []string{"/bin/true"})
	ready := guardSyncFIFO(t, job.LogPath+".ready")
	checkGuardStopDuringReconcile(t, sup, job, func() {
		if b, err := readGuardByte(ready); err != nil || b != "1" {
			t.Fatalf("scope confirmation = %q, %v", b, err)
		}
	})
}

func TestGuardMissingScopeControl(t *testing.T) {
	for _, mode := range []string{"alive", "refused", "exited-during-kill", "killed-before-check"} {
		t.Run(mode, func(t *testing.T) {
			cfg := validShimConfig(t, "missing-control")
			dir := fakeScopeManager(t, "gone")
			control := fakeKillControl(t, "/app.slice/"+oldScope, mode == "alive" || mode == "exited-during-kill")
			command := scopedTestCommand(t, "inside", cfg.Command)
			switch mode {
			case "refused":
				removeControlOnExit(t, control, "")
				command = scopedTestCommand(t, "missing", cfg.Command)
			case "exited-during-kill":
				command = exitBeforeGroupKill(t)
			case "killed-before-check":
				// The kill of a concurrent stop looks like the shim's own.
				path := filepath.Join(t.TempDir(), "confirmed")
				guardSyncFIFO(t, path)
				removeControlOnExit(t, control, path)
				script := `read -r -t 8 -n 1 < "$1" || exit 2; test "$$" -gt 1 && kill -KILL "$$"`
				command = jobCommand{Argv: []string{"/bin/bash", "-c", script, "guard", path}, Scope: oldScope}
			}
			log := mustOpenRotatingLog(t, cfg.LogPath, cfg.LogRotation)
			defer closeLogForShim(log)
			err := runBuiltJob(testContext(t), cfg, command, log, "")
			checkMissingControl(t, cfg, mode, err)
			checkScopeCleanup(t, dir, 0)
		})
	}
}

func checkMissingControl(t *testing.T, cfg shimConfig, mode string, err error) {
	t.Helper()
	rec, readErr := loadJobRecord(cfg.RecordPath)
	if readErr != nil || rec.PID <= 1 || processExists(rec.PID) {
		t.Fatalf("guard pid %d not collected: %v", rec.PID, readErr)
	}
	if code, ran := map[string]int{"exited-during-kill": 7, "killed-before-check": -1}[mode]; ran {
		if err != nil {
			t.Fatal(err)
		}
		checkGuardRuns(t, cfg.EventLogDir, cfg.LogPath, 1)
		checkGuardExit(t, cfg, code)
		checkUnknownStart(t, cfg)
		return
	}
	checkControlRefusal(t, cfg, mode, err)
}

func checkControlRefusal(t *testing.T, cfg shimConfig, mode string, err error) {
	t.Helper()
	if !strings.HasSuffix(string(mustReadLogFile(t, cfg.LogPath)), "epitrop: job-shim: missing-control refused: see the job.refused event\n") {
		t.Errorf("%s: missing refusal pointer", mode)
	}
	want := os.ErrNotExist
	if mode == "refused" {
		want = errGuardRefused
	}
	if !errors.Is(err, want) || countEvents(t, cfg.EventLogDir, "job.refused") != 1 || countEvents(t, cfg.EventLogDir, "job.started") != 0 {
		t.Fatalf("%s: expected one refusal with %v and no start, got %v", mode, want, err)
	}
}

func exitBeforeGroupKill(t *testing.T) jobCommand {
	t.Helper()
	path := filepath.Join(t.TempDir(), "exit")
	ready := guardSyncFIFO(t, path)
	signal := processSignaller
	t.Cleanup(func() { processSignaller = signal })
	processSignaller = func(group int, sig unix.Signal) error {
		if group >= -1 || sig != unix.SIGKILL {
			return errors.New("expected a group kill")
		}
		if _, err := ready.WriteString("1"); err != nil {
			return err
		}
		if err := guardExitReady(-group, 5*time.Second); err != nil {
			return err
		}
		return signal(group, sig)
	}
	return jobCommand{Argv: []string{"/bin/bash", "-c", `read -r -t 8 -n 1 < "$1" || exit 2; exit 7`, "guard", path}, Scope: oldScope}
}

func checkUnknownStart(t *testing.T, cfg shimConfig) {
	t.Helper()
	note := eventField(t, cfg, "job.exited", "start")
	if !strings.Contains(note, errGuardStartUnknown.Error()) || !strings.Contains(note, "counts as started") || !fileHas(t, cfg.LogPath, "") {
		t.Errorf("unknown start = %q, log = %q", note, mustReadLogFile(t, cfg.LogPath))
	}
}
