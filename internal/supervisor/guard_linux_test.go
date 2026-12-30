// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

//go:build linux

package supervisor

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Only the proc read and the kernel control file are stand-ins. Each guard
// leads a fresh process group, so even the fallback sends real signals.
func TestHelperProcessGuard(t *testing.T) {
	args := argsAfterDash(os.Args)
	if len(args) == 0 {
		return
	}
	group := "/app.slice/" + oldScope
	if args[0] == "outside" || args[0] == "wrong-outside" {
		group = "/app.slice/session-3.scope"
	}
	procCgroupReadFile = func(string) ([]byte, error) { return []byte("0::" + group + "\n"), nil }
	writeGroupKill = func(path string, data []byte, _ fs.FileMode) error {
		if args[0] == "failed" || args[0] == "orphan" {
			return fs.ErrPermission
		}
		_, err := fmt.Fprintf(os.Stdout, "write %s %s\n", path, data)
		return err
	}
	os.Exit(RunJobGuard(args[1:]))
}

func testGuard(t *testing.T, mode string, script string, extra ...string) *exec.Cmd {
	t.Helper()
	parent := os.Getpid()
	if mode == "wrong" || mode == "wrong-outside" || mode == "failed" {
		parent++
	}
	args := []string{"-test.run=TestHelperProcessGuard", "--", mode, "--scope", oldScope, "--parent", strconv.Itoa(parent), "--", "/bin/sh", "-c", script, "child"}
	cmd := exec.CommandContext(testContext(t), os.Args[0], append(args, extra...)...)
	cmd.Env = guardEnv([]string{"PATH=/usr/bin:/bin"})
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
	return cmd
}

func TestGuardChecksParentAndScope(t *testing.T) {
	for _, tc := range []struct {
		mode, want string
		code       int
	}{
		{"wrong", "write /sys/fs/cgroup/app.slice/" + oldScope + "/cgroup.kill 1", 0},
		{"outside", "outside scope " + oldScope, 125},
		{"wrong-outside", "outside scope " + oldScope, 125},
		{"failed", "cgroup.kill failed: permission denied, killing process group", -1},
	} {
		cmd := testGuard(t, tc.mode, "echo unexpected")
		output, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.code || !bytes.Contains(output, []byte(tc.want)) || bytes.Contains(output, []byte("unexpected")) {
			t.Errorf("%s: %v, %q, want %d and %q without child", tc.mode, err, output, tc.code, tc.want)
		}
		if tc.code == 125 && bytes.Contains(output, []byte("write ")) {
			t.Errorf("wrong scope targeted: %s", output)
		}
		if tc.mode == "failed" {
			assertGuardSignal(t, err, unix.SIGKILL)
		}
	}
}

func assertGuardSignal(t *testing.T, err error, want unix.Signal) {
	t.Helper()
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("guard exit = %v, want %v", err, want)
	}
	status, ok := exit.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != want {
		t.Fatalf("guard status = %v, want %v", status, want)
	}
}

func TestGuardPassesThroughChildStatus(t *testing.T) {
	for _, code := range []int{0, 7} {
		cmd := testGuard(t, "inside", `test -z "${GOMAXPROCS+x}" || exit 99; exit "$1"`, strconv.Itoa(code))
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != code {
			t.Errorf("guard exit = %v, %q, want %d", err, out, code)
		}
	}
	for _, sig := range []unix.Signal{unix.SIGTERM, unix.SIGKILL, unix.SIGUSR1} {
		cmd := testGuard(t, "inside", `test "$$" -gt 1 && kill -"$1" "$$"`, strconv.Itoa(int(sig)))
		assertGuardSignal(t, cmd.Run(), sig)
	}
}

func TestGuardRestoresOnlyExplicitJobProcs(t *testing.T) {
	for _, env := range [][]string{{"PATH=/bin"}, {"PATH=/bin", "GOMAXPROCS=8"}, {"GOMAXPROCS="}} {
		guarded := guardEnv(slices.Clone(env))
		if !slices.Contains(guarded, "GOMAXPROCS=2") {
			t.Fatalf("guard env = %q", guarded)
		}
		if got := guardChildEnv(guarded); !slices.Equal(got, env) {
			t.Errorf("child env = %q, want %q", got, env)
		}
	}
}

func TestGuardDropsGroupStopsAndChecksParentOnUSR1(t *testing.T) {
	for _, name := range []string{"TERM", "INT", "HUP"} {
		t.Run(name, func(t *testing.T) {
			sig, err := signalFromName(name)
			if err != nil {
				t.Fatal(err)
			}
			ready := filepath.Join(t.TempDir(), "ready")
			cmd := testGuard(t, "inside", `trap 'exit 7' "$1"; echo ready > "$2"; `+boundedLoop("", 10*time.Millisecond, 500), name, ready)
			if err = cmd.Start(); err != nil {
				t.Fatal(err)
			}
			pid := cmd.Process.Pid
			if !waitUntil(func() bool { return fileSize(ready) > 0 }) {
				t.Fatal("child did not install its trap")
			}
			logGuardThreads(t, pid)
			if err = guardedKill(pid, unix.SIGUSR1, unix.Kill); err != nil {
				t.Fatal(err)
			}
			if err = guardedKill(-pid, sig, unix.Kill); err != nil {
				t.Fatal(err)
			}
			if err = cmd.Wait(); exitCode(err) != 7 {
				t.Fatalf("guard exit = %v, want child trap's 7", err)
			}
		})
	}
}

func logGuardThreads(t *testing.T, pid int) {
	t.Helper()
	status, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "status"))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("guard %d, GOMAXPROCS=2, threads = %s", pid, procStatusField(string(status), "Threads:"))
}

func TestConfirmJobScopeRefusesGuardImageImmediately(t *testing.T) {
	world := scopeWorld{cgroups: []string{"/outside"}, states: []string{"R (running)"}, images: []string{starter}}
	world.install(t)
	original := procCmdlineReadFile
	t.Cleanup(func() { procCmdlineReadFile = original })
	procCmdlineReadFile = func(string) ([]byte, error) {
		return []byte(starter + "\x00" + GuardCommand + "\x00--scope\x00" + oldScope + "\x00"), nil
	}
	err := confirmJobScope(4242, oldScope, starter)
	if err == nil || !strings.Contains(err.Error(), "outside scope "+oldScope) || world.sleeps != 0 {
		t.Fatalf("confirm = %v after %d sleeps, want immediate refusal", err, world.sleeps)
	}
}

// Exit with a running child so Linux, not a test double, delivers SIGUSR1.
// The guard and its child inherit the output pipe. Both must die for EOF.
func TestHelperGuardParent(t *testing.T) {
	args := argsAfterDash(os.Args)
	if len(args) == 0 {
		return
	}
	cmd := testGuard(t, "orphan", `echo "$$" > "$1"; exec sleep 15`, args[0])
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if !waitUntil(func() bool { return fileSize(args[0]) > 0 }) {
		t.Fatal("guard child never started")
	}
	os.Exit(0)
}

func TestGuardKillsGroupAfterParentDeath(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "child")
	cmd := exec.CommandContext(testContext(t), os.Args[0], "-test.run=TestHelperGuardParent", "--", marker)
	cmd.WaitDelay = 3 * time.Second
	out, err := cmd.CombinedOutput()
	if err != nil || bytes.Count(out, []byte("cgroup.kill failed: permission denied, killing process group")) != 1 {
		t.Fatalf("guard after parent exit = %q, %v, want one group kill and closed pipe", out, err)
	}
	body, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(body)))
	if err != nil || pid <= 1 {
		t.Fatalf("invalid child pid %q", body)
	}
	waitForProcessGone(t, pid)
}

func assertGuardArgv(t *testing.T, built jobCommand) {
	t.Helper()
	self, err := sandboxProgram()
	if err != nil {
		t.Fatal(err)
	}
	sep := slices.Index(built.Argv, "--")
	want := []string{self, "__job-guard", "--scope", built.Scope, "--parent", strconv.Itoa(os.Getpid()), "--", "/usr/bin/env", "--ignore-signal=TERM"}
	if sep < 0 || len(built.Argv) <= sep+len(want) || !slices.Equal(built.Argv[sep+1:sep+1+len(want)], want) {
		t.Fatalf("argv = %q, want %q immediately after scope options", built.Argv, want)
	}
	if !slices.Contains(built.Env, "GOMAXPROCS=2") {
		t.Fatal("guard processor limit missing")
	}
}
