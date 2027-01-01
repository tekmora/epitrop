// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

//go:build linux

package supervisor

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestProcessGoneCountsAZombie uses a real zombie: a child that has exited and is not yet
// collected still answers signal 0, which is why the tests no longer ask that way.
func TestProcessGoneCountsAZombie(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "/usr/bin/sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start(sleep) = %v, want nil", err)
	}
	pid := cmd.Process.Pid
	checkRunningChildState(t, pid)
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("Kill(child) = %v, want nil", err)
	}
	checkZombieChildState(t, pid)
	checkCollectedChildState(t, cmd, pid)
}

func checkRunningChildState(t *testing.T, pid int) {
	t.Helper()
	if gone, err := processGone(pid); err != nil || gone {
		t.Fatalf("processGone(running child) = %v, %v, want false", gone, err)
	}
	if !processExists(pid) {
		t.Fatalf("processExists(running child) = false, want true")
	}
}

func checkZombieChildState(t *testing.T, pid int) {
	t.Helper()
	zombie := false
	for i := 0; i < 200 && !zombie; i++ {
		// nosemgrep: go_filesystem_rule-fileread -- the path is the proc status file of a process this test started
		body, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "status"))
		zombie = err == nil && strings.HasPrefix(procStatusField(string(body), "State:"), "Z")
		time.Sleep(5 * time.Millisecond)
	}
	if !zombie {
		t.Fatalf("child %d never became a zombie", pid)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("signal 0 to zombie %d = %v, want nil: the zombie must still be in the process table here", pid, err)
	}
	if gone, err := processGone(pid); err != nil || !gone {
		t.Fatalf("processGone(zombie) = %v, %v, want true", gone, err)
	}
	if processExists(pid) {
		t.Fatalf("processExists(zombie) = true, want false")
	}
}

func checkCollectedChildState(t *testing.T, cmd *exec.Cmd, pid int) {
	t.Helper()
	var killed *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &killed) {
		t.Fatalf("Wait(killed child) = %v, want its kill status: processGone must not collect the child", err)
	}
	if gone, err := processGone(pid); err != nil || !gone {
		t.Fatalf("processGone(collected child) = %v, %v, want true", gone, err)
	}
}

func TestProcessGoneReportsUnreadableState(t *testing.T) {
	old := procStatusReadFile
	t.Cleanup(func() { procStatusReadFile = old })
	notAChild(t)
	procStatusReadFile = func(string) ([]byte, error) { return nil, fs.ErrPermission }
	if gone, err := processGone(4242); gone || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("processGone(unreadable) = %v, %v, want false and the read error", gone, err)
	}
	if shimExited(4242) {
		t.Fatalf("shimExited(unreadable) = true, want a shim of unknown state taken as alive")
	}
	procStatusReadFile = func(string) ([]byte, error) { return nil, syscall.ESRCH }
	if gone, err := processGone(4242); !gone || err != nil {
		t.Fatalf("processGone(ESRCH) = %v, %v, want true", gone, err)
	}
	procStatusReadFile = func(string) ([]byte, error) { return []byte("Name:\tx\nState:\tX (dead)\nThreads:\t1\n"), nil }
	if gone, err := processGone(4242); !gone || err != nil {
		t.Fatalf("processGone(dead) = %v, %v, want true", gone, err)
	}
	checkProcessGoneThreadsLeft(t)
	checkProcessGoneKernelOverrides(t)
}

func checkProcessGoneThreadsLeft(t *testing.T) {
	t.Helper()
	for _, status := range []string{"State:\tZ (zombie)\nThreads:\t3\n", "State:\tZ (zombie)\nThreads:\t0\n", "State:\tZ (zombie)\n", "State:\tX (dead)\nThreads:\t2\n"} {
		procStatusReadFile = func(string) ([]byte, error) { return []byte("Name:\tx\n" + status), nil }
		if gone, err := processGone(4242); gone || err != nil {
			t.Fatalf("processGone(%q) = %v, %v, want false: threads are left", status, gone, err)
		}
	}
}

func checkProcessGoneKernelOverrides(t *testing.T) {
	t.Helper()
	procStatusReadFile = func(string) ([]byte, error) { return []byte("Name:\tx\nState:\tZ (zombie)\nThreads:\t1\n"), nil }
	childExitProbe = func(int) (bool, bool, error) { return false, true, nil }
	if gone, err := processGone(4242); gone || err != nil {
		t.Fatalf("processGone(child the kernel calls running) = %v, %v, want false", gone, err)
	}
	childExitProbe = func(int) (bool, bool, error) { return true, true, nil }
	procStatusReadFile = func(string) ([]byte, error) { return []byte("Name:\tx\nState:\tS (sleeping)\nThreads:\t4\n"), nil }
	if gone, err := processGone(4242); !gone || err != nil {
		t.Fatalf("processGone(child the kernel calls exited) = %v, %v, want true", gone, err)
	}
	childExitProbe = func(int) (bool, bool, error) { return false, false, fs.ErrPermission }
	if gone, err := processGone(4242); gone || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("processGone(wait state unreadable) = %v, %v, want false and the error", gone, err)
	}
}

// TestProcessGoneIsNotFooledByAnExecWithThreads: a child with several threads that execs
// from a thread other than its first is shown as a zombie by /proc for a moment. It has not
// exited, and processGone must not say so at any point.
func TestProcessGoneIsNotFooledByAnExecWithThreads(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatalf("Executable() = %v, want nil", err)
	}
	sawZombieLine := 0
	for run := 0; run < 5; run++ {
		sawZombieLine += runExecWithThreadsIteration(t, self)
	}
	// Without this the test would prove nothing on a machine where the moment is never seen.
	t.Logf("/proc showed the running child as a zombie on %d polls over 5 runs", sawZombieLine)
	if sawZombieLine == 0 {
		t.Skipf("/proc never showed the zombie line during the exec; the case was not exercised here")
	}
}

func runExecWithThreadsIteration(t *testing.T, self string) int {
	t.Helper()
	// #nosec G204 -- the test binary as the stand-in scope command.
	// nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command -- the test binary runs itself with arguments the test chose
	cmd := exec.CommandContext(t.Context(), self, "--user", "--", "/usr/bin/sleep", "30") // nosemgrep: go_subproc_rule-subproc -- the test binary runs itself with arguments the test chose
	cmd.Env = append(os.Environ(), fakeScopeEnv+"=1")
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start(stand-in) = %v, want nil", err)
	}
	pid := cmd.Process.Pid
	status := filepath.Join("/proc", strconv.Itoa(pid), "status")
	sawZombie, becameSleep := pollProcessDuringExec(t, pid, status)
	if !becameSleep {
		t.Fatalf("stand-in %d never became sleep", pid)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("Kill(stand-in) = %v, want nil", err)
	}
	if err := awaitExitUncollected(pid); err != nil {
		t.Fatalf("awaitExitUncollected(killed stand-in) = %v, want nil", err)
	}
	if gone, goneErr := processGone(pid); !gone || goneErr != nil {
		t.Fatalf("processGone(killed, uncollected child) = %v, %v, want true", gone, goneErr)
	}
	// The check must leave the child for its parent to collect: a kill status, not "no child".
	var killed *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &killed) {
		t.Fatalf("Wait(killed stand-in) = %v, want its kill status: processGone must not collect the child", err)
	}
	return sawZombie
}

func pollProcessDuringExec(t *testing.T, pid int, status string) (int, bool) {
	t.Helper()
	sawZombie := 0
	execed := time.Time{}
	for i := 0; i < 2_000_000 && (execed.IsZero() || time.Since(execed) < 20*time.Millisecond); i++ {
		gone, goneErr := processGone(pid)
		if gone || goneErr != nil {
			t.Fatalf("processGone(child that only execs) = %v, %v on poll %d, want false: it never exited", gone, goneErr, i)
		}
		// nosemgrep: go_filesystem_rule-fileread -- the path is the proc status file of a process this test started
		if body, readErr := os.ReadFile(status); readErr == nil && strings.HasPrefix(procStatusField(string(body), "State:"), "Z") { // #nosec G304 -- status is the test child process proc status file
			sawZombie++
		}
		if execed.IsZero() && strings.HasSuffix(processImage(pid), "sleep") {
			execed = time.Now()
		}
	}
	return sawZombie, !execed.IsZero()
}
