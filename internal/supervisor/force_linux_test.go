// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func fakeKillControl(t *testing.T, group string, missing bool) string {
	t.Helper()
	root, read := guardCgroupRoot, procCgroupReadFile
	t.Cleanup(func() { guardCgroupRoot, procCgroupReadFile = root, read })
	guardCgroupRoot = t.TempDir()
	procCgroupReadFile = func(string) ([]byte, error) { return []byte("0::" + group + "\n"), nil }
	path := filepath.Join(guardCgroupRoot, group, "cgroup.kill")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if !missing {
		writeRT03File(t, path, "")
	}
	return path
}

func TestStopKillsRecordedScope(t *testing.T) {
	fakeScopeManager(t, "gone")
	for _, tc := range []struct {
		name, group       string
		missing, fallback bool
	}{
		{"inside", "/app.slice/" + oldScope, false, false},
		{"missing", "/app.slice/" + oldScope, true, true},
		{"wrong", "/app.slice/epitrop-job-fedcba9876543210.scope", false, true},
		{"relative", "app.slice/" + oldScope, false, true},
		{"unclean", "/other/../app.slice/" + oldScope, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := fakeKillControl(t, tc.group, tc.missing)
			job := testJob("daemon", longJobCommand(t))
			sup := testSupervisor(t, job)
			pid := sleeper(t, true)
			cfg := shimConfig{Name: job.Name, RecordPath: sup.recordPath(job.Name)}
			lock, err := holdLock(sup.lockPath(job.Name))
			if err != nil {
				t.Fatal(err)
			}
			defer closeTestHeldLock(t, lock)
			if err := writeTestRecord(cfg, pid, "now", oldScope); err != nil {
				t.Fatal(err)
			}
			target, err := sup.signalTarget(job)
			if err != nil {
				t.Fatal(err)
			}
			withProcCmdline(t, []string{"__job-shim", "--name", job.Name, "--record", target.RecordPath, "--lock", target.LockPath})
			signals := withRecordingSignaller(t)
			if err = killProcess(target); err != nil {
				t.Fatal(err)
			}
			checkScopeKill(t, path, tc.missing, tc.fallback, pid, *signals)
		})
	}
}

func checkScopeKill(t *testing.T, path string, missing, fallback bool, pid int, signals []recordedSignal) {
	t.Helper()
	var body []byte
	if missing {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("missing kill control was created: %v", err)
		}
	} else {
		body = mustReadLogFile(t, path)
	}
	if fallback {
		if len(body) != 0 || len(signals) != 1 || signals[0] != (recordedSignal{-pid, unix.SIGKILL}) {
			t.Fatalf("fallback: kill file %q, signals %v", body, signals)
		}
	} else if string(body) != "1" || len(signals) != 0 {
		t.Fatalf("kill file %q, signals %v, want scope kill first", body, signals)
	}
}

func TestGuardForcedKillOrder(t *testing.T) {
	for _, phase := range []string{"deadline", "grace", "failed-start"} {
		t.Run(phase, func(t *testing.T) { checkForceOrder(t, phase) })
	}
}

func guardKillFIFO(t *testing.T) string {
	t.Helper()
	path := fakeKillControl(t, "/app.slice/"+oldScope, true)
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	// Keep a reader open even if a regression kills the stand-in first.
	// #nosec G304 -- path is the FIFO this helper made below a test folder
	// nosemgrep: go_filesystem_rule-fileread -- the path is the FIFO this helper made for the test
	reader, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reader.Close(); err != nil {
			t.Error(err)
		}
	})
	return path
}

func checkForceOrder(t *testing.T, phase string) {
	t.Helper()
	fakeScopeManager(t, "gone")
	path := guardKillFIFO(t)
	cfg := validShimConfig(t, "forced")
	cfg.StopSignal = "TERM"
	if phase == "grace" {
		cfg.StopGraceSeconds = 1
	}
	log := mustOpenRotatingLog(t, cfg.LogPath, cfg.LogRotation)
	defer closeLogForShim(log)
	// The stand-in reads cgroup.kill through a FIFO. Only a guard still
	// alive when the write arrives can acknowledge it before dying by signal.
	const script = `trap '' TERM
exec 3<>"$1" || exit 2
read -r -t 10 -n 1 release || exit 3
printf +
read -r -t 10 -n 1 request <&3 || exit 4
printf %s "$request" > "$1.seen" || exit 5
test "$$" -gt 1 && kill -KILL "$$"`
	command := jobCommand{Argv: []string{"/bin/bash", "-c", script, "guard", path}, Scope: oldScope}
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	out, cmd, _, err := startConfirmedJob(ctx, cfg, command, log)
	defer func() {
		out.abort()
		if _, err := cmd.finishScope(); err != nil {
			t.Error(err)
		}
	}()
	if err != nil {
		t.Fatal(err)
	}
	if phase == "failed-start" {
		cause := errors.New("append failed")
		if err = killAndCollect(cmd, cause); !errors.Is(err, cause) {
			t.Fatal(err)
		}
	} else {
		cancel()
		if err = cmd.waitUncollected(); err != nil {
			t.Error(err)
		}
		if err = cmd.Wait(); exitCode(err) != -1 {
			t.Errorf("guard status = %v, want a signal", err)
		}
	}
	if !fileHas(t, path+".seen", "1") {
		t.Fatalf("%s: guard died before scope kill", phase)
	}
}

// A bare job has no scope to clear. Its leader may obey the stop signal
// within the grace while a child in the same group ignores it.
func TestDeadlineKillsGroupAfterLeaderExit(t *testing.T) {
	const script = `trap 'exit 0' TERM
(trap '' TERM; echo "$BASHPID"; exec sleep 30) &
wait`
	ctx, cancel := context.WithCancel(testContext(t))
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/bash", "-c", script)
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	job := watchJob(ctx, cmd, shimConfig{StopSignal: "TERM", StopGraceSeconds: 20}, "")
	if err = job.Start(); err != nil {
		t.Fatal(err)
	}
	var child int
	_, scanErr := fmt.Fscan(out, &child)
	cancel()
	if err = job.waitUncollected(); err != nil {
		t.Errorf("collect after deadline: %v", err)
	}
	if err = job.Wait(); scanErr != nil || !job.ProcessState.Success() {
		t.Fatalf("leader = %v, child pid read = %v, want a clean exit on TERM", err, scanErr)
	}
	waitProcessGone(t, child)
}

// A real job can join the shim's group. Its own timer bounds the negative
// case where the shim never reaches the child after the group refusal.
func TestForceChildOutsideGroup(t *testing.T) {
	if args := argsAfterDash(os.Args); len(args) == 1 && args[0] == "join-parent" {
		runMovedChild(t, "moved\n")
		return
	}
	for _, grace := range []int{0, 1} {
		t.Run(strconv.Itoa(grace), func(t *testing.T) {
			job := testJob("moved", []string{os.Args[0], "-test.run=^TestForceChildOutsideGroup$", "--", "join-parent"})
			job.LogPath = filepath.Join(t.TempDir(), "moved.log")
			job.MaxRuntimeSeconds, job.Stop.GraceSeconds = 1, grace
			sup := testSupervisor(t, job)
			if err := sup.Start(testContext(t), job.Name); err != nil {
				t.Fatal(err)
			}
			exit := waitForExited(t, sup, job.Name)
			if !jobLogHasLines(job.LogPath, "moved") || exit.LastReason != "deadline" || exit.LastExitCode == nil || *exit.LastExitCode != -1 {
				t.Fatalf("moved child: want deadline kill, got %+v", exit)
			}
			waitForUnlock(t, sup, job)
		})
	}
}

func runMovedChild(t *testing.T, ready string) {
	group, err := unix.Getpgid(os.Getppid())
	if err != nil {
		t.Fatal(err)
	}
	if err = unix.Setpgid(0, group); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stdout.WriteString(ready); err != nil {
		t.Fatal(err)
	}
	<-time.After(6 * time.Second)
}

func TestForceRefusesChangedIdentity(t *testing.T) {
	fakeScopeManager(t, "gone")
	job := testJob("daemon", longJobCommand(t))
	sup := testSupervisor(t, job)
	lock, err := holdLock(sup.lockPath(job.Name))
	if err != nil {
		t.Fatal(err)
	}
	defer closeTestHeldLock(t, lock)
	cfg := shimConfig{Name: job.Name, RecordPath: sup.recordPath(job.Name)}
	if err = writeTestRecord(cfg, sleeper(t, true), "now", oldScope); err != nil {
		t.Fatal(err)
	}
	target, err := sup.signalTarget(job)
	if err != nil {
		t.Fatal(err)
	}
	withProcCmdline(t, []string{"__job-shim", "--name", job.Name, "--record", target.RecordPath, "--lock", target.LockPath})
	signals := withRecordingSignaller(t)
	read := procCgroupReadFile
	t.Cleanup(func() { procCgroupReadFile = read })
	procCgroupReadFile = func(string) ([]byte, error) {
		withProcStatusBody(t, "PPid:\t1\n")
		return []byte("0::/different.scope\n"), nil
	}
	err = killProcess(target)
	assertRefusedWithoutSignal(t, err, "does not match shim_pid", signals)
}

// Hold the old group open with another process before the leader moves.
// Return the group observed before the move, then send a real group kill.
func TestForceMovedLeaderAfterSuccessfulGroupKill(t *testing.T) {
	if args := argsAfterDash(os.Args); len(args) == 1 && args[0] == "move" {
		if _, err := waitGuardRelease(nil, scopeConfirmPolls); err != nil {
			t.Fatal(err)
		}
		runMovedChild(t, guardStarted)
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	// #nosec G204 G702 -- the test binary runs itself with constant arguments
	// nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command -- the test binary runs itself with arguments the test chose
	leader := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestForceMovedLeaderAfterSuccessfulGroupKill$", "--", "move") // nosemgrep: go_subproc_rule-subproc -- the test binary runs itself with arguments the test chose
	leader.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
	member := exec.CommandContext(ctx, "sleep", "15")
	err := startScopedJob(leader, func() error {
		member.SysProcAttr = &unix.SysProcAttr{Setpgid: true, Pgid: leader.Process.Pid}
		return member.Start()
	})
	if err != nil {
		t.Fatal(err)
	}
	withProcessGroupID(t, nil)
	signals := withPassthroughSignaller(t)
	if err = newJobProcess(leader, "").force(); err != nil {
		t.Error(err)
	}
	memberErr, leaderErr := member.Wait(), leader.Wait()
	if len(*signals) != 1 || (*signals)[0] != (recordedSignal{-leader.Process.Pid, unix.SIGKILL}) {
		t.Fatalf("group signals = %v", *signals)
	}
	assertGuardSignal(t, memberErr, unix.SIGKILL)
	if leaderErr == nil || ctx.Err() != nil {
		t.Fatalf("leader survived group kill, exit = %v, context = %v", leaderErr, ctx.Err())
	}
	checkKilledJobState(t, leader)
}
