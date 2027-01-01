// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

//go:build linux

package supervisor

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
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
	installGuardCgroup(args[0], args[1])
	if args[0] == "moved" {
		runtime.LockOSThread()
		if unix.Gettid() == os.Getpid() {
			t.Fatal("guard stayed on the initial thread")
		}
	}
	installGuardLaunch(args[0])
	if args[0] == "stop-at-ack" {
		stopDuringAck(t, args[2:])
		return
	}
	if name, ok := strings.CutPrefix(args[0], "pending-"); ok {
		pendingGuardSignal(t, name, args[2:])
	}
	os.Exit(RunJobGuard(args[2:]))
}

func installGuardCgroup(mode, root string) {
	guardCgroupRoot = root
	group := "/app.slice/" + oldScope
	if mode == "outside" || mode == "wrong-outside" {
		group = "/app.slice/session-3.scope"
	}
	procCgroupReadFile = func(string) ([]byte, error) { return []byte("0::" + group + "\n"), nil }
	if mode == "unreadable" || mode == "subgroup" {
		startGuardChild = func(cmd *exec.Cmd) error {
			if err := cmd.Start(); err != nil {
				return err
			}
			if mode == "unreadable" {
				procCgroupReadFile = func(string) ([]byte, error) { return nil, os.ErrPermission }
			} else {
				group += "/child"
			}
			return nil
		}
	}
}

func pendingGuardSignal(t *testing.T, name string, args []string) {
	t.Helper()
	drop := make(chan os.Signal, 1)
	if name == "fork" {
		startGuardChild = func(cmd *exec.Cmd) error {
			err := cmd.Start()
			drop <- unix.SIGTERM
			return err
		}
	} else {
		drop <- unix.SignalNum("SIG" + name)
	}
	code, err := guardCommand(oldScope, os.Getppid(), argsAfterDash(args), drop, nil)
	if err != nil {
		t.Fatal(err)
	}
	os.Exit(code)
}

func testGuard(t *testing.T, mode string, script string, extra ...string) *exec.Cmd {
	t.Helper()
	return testGuardIn(t, t.TempDir(), mode, script, extra...)
}

func guardControl(root string) string {
	return filepath.Join(root, "app.slice", oldScope, "cgroup.kill")
}

func testGuardIn(t *testing.T, root, mode, script string, extra ...string) *exec.Cmd {
	t.Helper()
	control := guardControl(root)
	if err := os.MkdirAll(filepath.Dir(control), 0o700); err != nil {
		t.Fatal(err)
	}
	switch mode {
	case "missing":
	case "failed", "orphan":
		if err := os.Symlink("/dev/full", control); err != nil {
			t.Fatal(err)
		}
	default:
		writeRT03File(t, control, "")
	}
	parent := os.Getpid()
	if mode == "wrong" || mode == "wrong-outside" || mode == "failed" {
		parent++
	}
	args := []string{"-test.run=TestHelperProcessGuard", "--", mode, root, "--scope", oldScope, "--parent", strconv.Itoa(parent), "--", "/bin/sh", "-c", script, "child"}
	// #nosec G204 G702 -- the test binary runs itself with arguments of the test
	// nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command -- the test binary runs itself with arguments the test chose
	cmd := exec.CommandContext(testContext(t), os.Args[0], append(args, extra...)...) // nosemgrep: go_subproc_rule-subproc -- the test binary runs itself with arguments the test chose
	cmd.Env = guardEnv([]string{"PATH=/usr/bin:/bin"})
	cmd.Stdin = strings.NewReader(guardRelease)
	prepareProcess(cmd, true)
	if mode == "moved" {
		// init pins the initial goroutine to the exec thread.
		cmd.Env = append(cmd.Env, fakeScopeEnv+"=1")
	}
	return cmd
}

func TestGuardChecksParentAndScope(t *testing.T) {
	for _, tc := range []struct {
		mode, want, control string
		code                int
	}{
		{"wrong", "", "1", 0},
		{"outside", "outside scope " + oldScope, "", 125},
		{"wrong-outside", "outside scope " + oldScope, "", 125},
		{"failed", "no space left on device, killing process group", "", -1},
	} {
		root := t.TempDir()
		cmd := testGuardIn(t, root, tc.mode, "echo unexpected")
		output, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.code || !bytes.Contains(output, []byte(tc.want)) || bytes.Contains(output, []byte("unexpected")) {
			t.Errorf("%s: %v, %q, want %d and %q without child", tc.mode, err, output, tc.code, tc.want)
		}
		if tc.mode == "failed" {
			assertGuardSignal(t, err, unix.SIGKILL)
		} else if got := string(mustReadLogFile(t, guardControl(root))); got != tc.control {
			t.Errorf("%s: cgroup.kill = %q, want %q", tc.mode, got, tc.control)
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
		t.Run(name, func(t *testing.T) { checkGuardDropsStop(t, name) })
	}
}

func checkGuardDropsStop(t *testing.T, name string) {
	t.Helper()
	sig, err := signalFromName(name)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	ready := guardSyncFIFO(t, filepath.Join(root, "ready"))
	wait := guardSyncFIFO(t, filepath.Join(root, "wait"))
	const script = `trap 'exit 7' "$1"; printf r > "$2" && read -r -t 8 -n 1 < "$3"`
	cmd := testGuard(t, "inside", `exec "$@"`, "/bin/bash", "-c", script, "child", name, ready.Name(), wait.Name())
	startReadyGuard(t, cmd, ready)
	pid := cmd.Process.Pid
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
}

// The child can be ready before the guard checks for a stop during fork.
func startReadyGuard(t *testing.T, cmd *exec.Cmd, ready *os.File) {
	t.Helper()
	ack := guardSyncFIFO(t, ready.Name()+".ack")
	cmd.Stdout = ack
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	requireGuardByte(t, ack, guardStarted)
	requireGuardByte(t, ready, "r")
}

func logGuardThreads(t *testing.T, pid int) {
	t.Helper()
	// nosemgrep: go_filesystem_rule-fileread -- the path is the proc status file of a process this test started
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

// The grandchild has no parent-death signal. Open both FIFOs read-write
// so losing the helper cannot block either open before the timed read.
const guardGrandchild = `exec 3<>"$1.release" || exit 1
exec 4<>"$3" || exit 1
echo "$$" > "$1.grandchild" && printf r >&4 && read -r -t 15 -n 1 <&3`

// Exit with a running child so Linux, not a test double, delivers SIGUSR1.
// The guard and its descendants inherit the stderr pipe. All must exit for EOF.
func TestHelperGuardParent(t *testing.T) {
	args := argsAfterDash(os.Args)
	if len(args) == 0 {
		return
	}
	root := filepath.Dir(args[0])
	script := `for fd in /proc/self/fd/*; do
  if test "$fd" -ef "$2"; then echo leaked; exit 1; fi
done
echo "$$" > "$1" || exit 1
`
	if args[1] != "orphan" {
		// A regular file cannot kill a cgroup. End the child on either
		// write so the test can check which file received it.
		script += `printf r > "$3"; ` + boundedLoop(`if test -s "$2.opened" || test -s "$2"; then exit 0; fi;`, testPollInterval, 1500)
	} else {
		script += `/bin/bash -c '` + guardGrandchild + `' grandchild "$@" &
wait "$!"`
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	ready := guardSyncFIFO(t, filepath.Join(root, "ready"))
	cmd := testGuardIn(t, root, args[1], script, args[0], guardControl(root), ready.Name())
	cmd.Stderr = os.Stderr
	startReadyGuard(t, cmd, ready)
	if args[1] != "orphan" {
		control := guardControl(root)
		if err := os.Rename(control, control+".opened"); err != nil {
			t.Fatal(err)
		}
		writeRT03File(t, control, "")
	}
	os.Exit(0)
}

func TestGuardKillsGroupAfterParentDeath(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "child")
	release := guardSyncFIFO(t, marker+".release")
	// #nosec G204 G702 -- the test binary runs itself; marker lies in t.TempDir
	// nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command -- the test binary runs itself with arguments the test chose
	cmd := exec.CommandContext(testContext(t), os.Args[0], "-test.run=TestHelperGuardParent", "--", marker, "orphan") // nosemgrep: go_subproc_rule-subproc -- the test binary runs itself with arguments the test chose
	cmd.WaitDelay = 3 * time.Second
	out, err := cmd.CombinedOutput()
	if err != nil || bytes.Count(out, []byte("no space left on device, killing process group")) != 1 {
		t.Errorf("guard after parent exit = %q, %v, want one group kill and closed pipe", out, err)
		if _, writeErr := release.WriteString("1"); writeErr != nil {
			t.Errorf("release grandchild: %v", writeErr)
		}
	}
	for _, path := range []string{marker, marker + ".grandchild"} {
		body := mustReadLogFile(t, path)
		pid, parseErr := strconv.Atoi(strings.TrimSpace(string(body)))
		if parseErr != nil || pid <= 1 {
			t.Fatalf("invalid pid in %s: %q", path, body)
		}
		waitForProcessGone(t, pid)
	}
}

func TestGuardUsesOpenedKillFileAfterParentDeath(t *testing.T) {
	for _, mode := range []string{"pinned", "moved", "unreadable", "subgroup"} {
		t.Run(mode, func(t *testing.T) { checkOpenedKillFile(t, mode) })
	}
}

func checkOpenedKillFile(t *testing.T, mode string) {
	t.Helper()
	root := t.TempDir()
	marker := filepath.Join(root, "child")
	// #nosec G204 G702 -- the test binary runs itself; marker lies in t.TempDir
	// nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command -- the test binary runs itself with arguments the test chose
	cmd := exec.CommandContext(testContext(t), os.Args[0], "-test.run=TestHelperGuardParent", "--", marker, mode) // nosemgrep: go_subproc_rule-subproc -- the test binary runs itself with arguments the test chose
	cmd.WaitDelay = 3 * time.Second
	out, err := cmd.CombinedOutput()
	control := guardControl(root)
	opened := mustReadLogFile(t, control+".opened")
	replaced := mustReadLogFile(t, control)
	if err != nil || len(out) != 0 {
		t.Fatalf("guard after parent exit = %q, %v", out, err)
	}
	if string(opened) != "1" || len(replaced) != 0 {
		t.Fatalf("cgroup.kill opened = %q, replacement = %q", opened, replaced)
	}
}

func TestGuardRefusesMissingKillFile(t *testing.T) {
	root := t.TempDir()
	cmd := testGuardIn(t, root, "missing", "echo started")
	out, err := cmd.CombinedOutput()
	if exitCode(err) != 125 || !bytes.Contains(out, []byte(guardControl(root))) || bytes.Contains(out, []byte("started")) {
		t.Fatalf("missing cgroup.kill: %v, %q, want path and no child", err, out)
	}
}

func TestGuardPendingStopBeforeStart(t *testing.T) {
	for _, name := range []string{"TERM", "INT", "HUP", "PIPE"} {
		t.Run(name, func(t *testing.T) {
			cmd := testGuard(t, "pending-"+name, "echo started")
			out, err := cmd.CombinedOutput()
			if name == "PIPE" {
				if err != nil || strings.Replace(string(out), guardStarted, "", 1) != "started\n" {
					t.Fatalf("PIPE blocked start: %v, %q", err, out)
				}
				return
			}
			if len(out) != 0 {
				t.Errorf("pending %s: unexpected output %q", name, out)
			}
			assertGuardSignal(t, err, unix.SignalNum("SIG"+name))
		})
	}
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

func stopDuringAck(t *testing.T, args []string) {
	t.Helper()
	drop := make(chan os.Signal, 1)
	signal.Notify(drop, unix.SIGTERM)
	received := make(chan os.Signal, 1)
	signal.Notify(received, unix.SIGTERM)
	defer signal.Stop(received)
	ack := acknowledgeGuard
	acknowledgeGuard = func() error {
		if err := ack(); err != nil {
			return err
		}
		select {
		case <-received:
			// Wait for delivery to finish without consuming the guard's copy.
			signal.Stop(drop)
			return nil
		case <-time.After(5 * time.Second):
			return errors.New("TERM did not arrive")
		}
	}
	code, err := guardCommand(oldScope, os.Getppid(), argsAfterDash(args), drop, nil)
	if err != nil {
		t.Fatal(err)
	}
	os.Exit(code)
}
