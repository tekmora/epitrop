//go:build linux

package supervisor

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tekmora/epitrop/internal/config"
	"golang.org/x/sys/unix"
)

type recordedSignal struct {
	pid int
	sig unix.Signal
}

func TestShimClosesLockOnUnixLogOpenFailure(t *testing.T) {
	cfg := validShimConfig(t, "daemon")
	fileParent := filepath.Join(t.TempDir(), "state-file")
	if err := os.WriteFile(fileParent, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile(state-file) = %v, want nil", err)
	}
	cfg.LogPath = filepath.Join(fileParent, "daemon.log")
	err := errorWithoutPanic(t, "runShim", func() error { return runShim(cfg) })
	if err == nil || !strings.Contains(err.Error(), "mkdir log dir") {
		t.Fatalf("runShim(log) = %v, want mkdir log dir", err)
	}
	assertLockReleased(t, cfg.LockPath)
}

func TestSignalProcessGroupRefusesUnsafeRecordTargets(t *testing.T) {
	rec := withRecordingSignaller(t)
	tests := []struct {
		name   string
		target jobSignalTarget
		want   string
	}{
		{name: "pid zero", target: testSignalTarget(0, os.Getpid()), want: "pid 0 is not safe"},
		{name: "pid one", target: testSignalTarget(1, os.Getpid()), want: "pid 1 is not safe"},
		{name: "own pid", target: testSignalTarget(os.Getpid(), os.Getpid()), want: "targets supervisor"},
	}
	if unix.Getpgrp() > 1 {
		tests = append(tests, struct {
			name   string
			target jobSignalTarget
			want   string
		}{name: "own process group", target: testSignalTarget(unix.Getpgrp(), os.Getpid()), want: "targets supervisor"})
	}
	for i := 0; i < len(tests); i++ {
		t.Run(tests[i].name, func(t *testing.T) {
			err := signalProcessGroup(tests[i].target, "TERM")
			assertRefusedWithoutSignal(t, err, tests[i].want, rec)
		})
	}
}

func TestSignalProcessGroupRefusesParentMismatch(t *testing.T) {
	rec := withRecordingSignaller(t)
	cmd := startSleep(t, true)
	target := testSignalTarget(cmd.Process.Pid, 1)
	err := signalProcessGroup(target, "TERM")
	assertRefusedWithoutSignal(t, err, "does not match shim_pid 1", rec)
}

func TestSignalProcessGroupRefusesNonGroupLeader(t *testing.T) {
	rec := withRecordingSignaller(t)
	cmd := startSleep(t, false)
	target := testSignalTarget(cmd.Process.Pid, os.Getpid())
	err := signalProcessGroup(target, "TERM")
	assertRefusedWithoutSignal(t, err, "not a process-group leader", rec)
}

func TestSignalProcessGroupRefusesUnlockedMatchingParent(t *testing.T) {
	rec := withRecordingSignaller(t)
	cmd := startSleep(t, true)
	target := testSignalTarget(cmd.Process.Pid, os.Getpid())
	target.LockPath = filepath.Join(t.TempDir(), "free.lock")
	err := signalProcessGroup(target, "TERM")
	assertRefusedWithoutSignal(t, err, "job lock is not held", rec)
}

func TestSignalProcessGroupRefusesUnprovenShimAndLeavesDecoyAlive(t *testing.T) {
	rec := withRecordingSignaller(t)
	cmd := startSleep(t, true)
	lockPath := filepath.Join(t.TempDir(), "daemon.lock")
	lock, err := holdLock(lockPath)
	if err != nil {
		t.Fatalf("holdLock(%s) = %v, want nil", lockPath, err)
	}
	t.Cleanup(func() {
		if err := lock.Close(); err != nil {
			t.Fatalf("Close(lock) = %v, want nil", err)
		}
	})
	target := testSignalTarget(cmd.Process.Pid, os.Getpid())
	target.LockPath = lockPath
	err = signalProcessGroup(target, "TERM")
	assertRefusedWithoutSignal(t, err, "__job-shim missing", rec)
	if !processExists(cmd.Process.Pid) {
		t.Fatalf("decoy pid %d exited, want alive after refused signal", cmd.Process.Pid)
	}
}

func TestStopDoesNotEscalateWhenTermStopsWithinGrace(t *testing.T) {
	rec := withPassthroughSignaller(t)
	job := testJob("gentle", []string{os.Args[0], "-test.run=TestHelperProcessJob"})
	job.Stop = config.JobStopConfig{Signal: "TERM", GraceSeconds: 1}
	sup := testSupervisor(t, job)
	t.Setenv("EPITROP_TEST_JOB", "sleep")
	if err := sup.Start(testContext(t), "gentle"); err != nil {
		t.Fatalf("Start() = %v, want nil", err)
	}
	pid := eventlogJob(t, sup, job.Name).PID
	if err := sup.Stop(testContext(t), "gentle"); err != nil {
		t.Fatalf("Stop() = %v, want nil", err)
	}
	if len(*rec) != 1 || (*rec)[0] != (recordedSignal{pid: -pid, sig: unix.SIGTERM}) {
		t.Fatalf("signals = %+v, want one SIGTERM to group %d", *rec, pid)
	}
}

func TestHoldLockErrorAndStateBranches(t *testing.T) {
	checkHoldLockInvalidPathErrors(t)
	lockPath := filepath.Join(t.TempDir(), "daemon.lock")
	lock, err := holdLock(lockPath)
	if err != nil {
		t.Fatalf("holdLock(first) = %v, want nil", err)
	}
	defer func() {
		if closeErr := lock.Close(); closeErr != nil {
			t.Fatalf("Close(lock) = %v, want nil", closeErr)
		}
	}()
	done := make(chan error, 1)
	go func() {
		_, err := holdLock(lockPath)
		done <- err
	}()
	select {
	case err = <-done:
		checkHoldLockContendedResult(t, err)
	case <-time.After(200 * time.Millisecond):
		if closeErr := lock.Close(); closeErr != nil {
			t.Fatalf("Close(lock after blocked contender) = %v, want nil", closeErr)
		}
		err = <-done
		t.Fatalf("holdLock(contended) = %v after blocking wait, want nonblocking flock error", err)
	}
}

func checkHoldLockInvalidPathErrors(t *testing.T) {
	t.Helper()
	fileParent := filepath.Join(t.TempDir(), "state-file")
	if err := os.WriteFile(fileParent, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile(state-file) = %v, want nil", err)
	}
	if _, err := holdLock(filepath.Join(fileParent, "daemon.lock")); err == nil || !strings.Contains(err.Error(), "mkdir lock dir") {
		t.Fatalf("holdLock(file parent) = %v, want mkdir error", err)
	}
	dirPath := t.TempDir()
	if _, err := holdLock(dirPath); err == nil || !strings.Contains(err.Error(), "open lock") {
		t.Fatalf("holdLock(directory) = %v, want open error", err)
	}
}

func checkHoldLockContendedResult(t *testing.T, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "flock") {
		t.Fatalf("holdLock(contended) = %v, want flock error", err)
	}
}

func TestLockHeldReportsFreeHeldAndMissingParent(t *testing.T) {
	freePath := filepath.Join(t.TempDir(), "free.lock")
	held, err := lockHeld(freePath)
	if err != nil || held {
		t.Fatalf("lockHeld(free) = %v, %v, want false nil", held, err)
	}
	lockPath := filepath.Join(t.TempDir(), "held.lock")
	lock, err := holdLock(lockPath)
	if err != nil {
		t.Fatalf("holdLock(held) = %v, want nil", err)
	}
	defer func() {
		if closeErr := lock.Close(); closeErr != nil {
			t.Fatalf("Close(lock) = %v, want nil", closeErr)
		}
	}()
	held, err = lockHeld(lockPath)
	if err != nil || !held {
		t.Fatalf("lockHeld(held) = %v, %v, want true nil", held, err)
	}
}

func TestSignalValidationAndDeliveryErrors(t *testing.T) {
	rec := withRecordingSignaller(t)
	if _, err := signalFromName("INT"); err != nil {
		t.Fatalf("signalFromName(INT) = %v, want nil", err)
	}
	if _, err := signalFromName("HUP"); err != nil {
		t.Fatalf("signalFromName(HUP) = %v, want nil", err)
	}
	err := signalProcessGroup(testSignalTarget(0, os.Getpid()), "BOGUS")
	assertRefusedWithoutSignal(t, err, "unsupported signal", rec)
	checkSignalTargetValidation(t)
	checkArgHelpers(t)
}

func checkSignalTargetValidation(t *testing.T) {
	t.Helper()
	cmd := startSleep(t, true)
	target := testSignalTarget(cmd.Process.Pid, cmd.Process.Pid)
	err := validateSignalTarget(target)
	if err == nil || !strings.Contains(err.Error(), "pid equals shim_pid") {
		t.Fatalf("validateSignalTarget(pid equals shim) = %v, want refusal", err)
	}
	target.ShimPID = 99999999
	err = validateSignalTarget(target)
	if err == nil || !strings.Contains(err.Error(), "does not match shim_pid") {
		t.Fatalf("validateSignalTarget(bad shim parent) = %v, want parent refusal", err)
	}
	if _, err = linuxProcessParent(99999999); err == nil {
		t.Fatal("linuxProcessParent(missing) = nil, want error")
	}
}

func checkArgHelpers(t *testing.T) {
	t.Helper()
	args := []string{"__job-shim", "--name", "daemon", "--lock", "/lock", "--record", "/record"}
	if !hasArg(args, "__job-shim") || hasArg(args, "missing") {
		t.Fatalf("hasArg(%q) returned wrong membership", args)
	}
	if !hasArgPair(args, "--name", "daemon") || hasArgPair(args, "--name", "other") {
		t.Fatalf("hasArgPair(%q) returned wrong membership", args)
	}
	if hasArgPair([]string{"--name"}, "--name", "daemon") {
		t.Fatal("hasArgPair(key without value) = true, want false")
	}
	if !hasArgPair([]string{"__job-shim", "--name", "daemon"}, "--name", "daemon") {
		t.Fatal("hasArgPair(final pair) = false, want true")
	}
	if hasArgPair([]string{"--other", "daemon"}, "--name", "daemon") {
		t.Fatal("hasArgPair(value without key) = true, want false")
	}
}

func TestLinuxCmdlineShimChecksEveryRequiredArg(t *testing.T) {
	rec := withRecordingSignaller(t)
	target := testSignalTarget(123, 456)
	// A lock of this test's own: the helper's path is the same for every test process on the
	// machine, and two of them holding it at once would refuse each other.
	target.LockPath = filepath.Join(t.TempDir(), "daemon.lock")
	lock, err := holdLock(target.LockPath)
	if err != nil {
		t.Fatalf("holdLock(%s) = %v, want nil", target.LockPath, err)
	}
	t.Cleanup(func() {
		if closeErr := lock.Close(); closeErr != nil {
			t.Fatalf("Close(lock) = %v, want nil", closeErr)
		}
	})
	withShimProbe(t, nil)
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "sentinel", args: []string{"--name", "daemon", "--lock", target.LockPath, "--record", target.RecordPath}, want: "__job-shim missing"},
		{name: "name", args: []string{"__job-shim", "--name", "other", "--lock", target.LockPath, "--record", target.RecordPath}, want: "--name mismatch"},
		{name: "lock", args: []string{"__job-shim", "--name", target.Name, "--lock", "/bad", "--record", target.RecordPath}, want: "--lock mismatch"},
		{name: "record", args: []string{"__job-shim", "--name", target.Name, "--lock", target.LockPath, "--record", "/bad"}, want: "--record mismatch"},
	}
	for i := 0; i < len(tests); i++ {
		t.Run(tests[i].name, func(t *testing.T) {
			withProcCmdline(t, tests[i].args)
			err := validateSignalShim(target)
			assertRefusedWithoutSignal(t, err, tests[i].want, rec)
		})
	}
}

func TestSignalValidationPropagatesWrapperErrors(t *testing.T) {
	rec := withRecordingSignaller(t)
	target := testSignalTarget(123, 456)
	withProcessGroupID(t, unix.EPERM)
	err := signalProcessGroup(target, "TERM")
	assertRefusedWithoutSignal(t, err, "getpgid 123", rec)
	withProcStatusError(t, os.ErrPermission)
	target = testSignalTarget(os.Getpid()+100000, 456)
	err = validateSignalParent(target)
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("validateSignalParent(read error) = %v, want permission error", err)
	}
	withShimProbe(t, unix.EPERM)
	err = validateSignalShim(target)
	if err == nil || !strings.Contains(err.Error(), "shim_pid 456 is not alive") {
		t.Fatalf("validateSignalShim(probe error) = %v, want shim liveness error", err)
	}
}

func TestLockAndProcReadersPropagateExactErrors(t *testing.T) {
	target := testSignalTarget(123, 456)
	target.LockPath = filepath.Join(t.TempDir(), "state-file", "daemon.lock")
	if err := os.WriteFile(filepath.Dir(target.LockPath), []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile(lock parent) = %v, want nil", err)
	}
	withShimProbe(t, nil)
	err := validateSignalShim(target)
	if err == nil || !strings.Contains(err.Error(), "mkdir lock dir") {
		t.Fatalf("validateSignalShim(lock error) = %v, want lock error", err)
	}
	checkProcReadersPropagateErrors(t, target)
	target.LockPath = filepath.Join(t.TempDir(), "daemon.lock")
	lock, err := holdLock(target.LockPath)
	if err != nil {
		t.Fatalf("holdLock(%s) = %v, want nil", target.LockPath, err)
	}
	defer func() {
		if closeErr := lock.Close(); closeErr != nil {
			t.Fatalf("Close(lock) = %v, want nil", closeErr)
		}
	}()
	if err = validateSignalShim(target); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("validateSignalShim(cmdline read error) = %v, want permission error", err)
	}
}

func checkProcReadersPropagateErrors(t *testing.T, target jobSignalTarget) {
	t.Helper()
	withProcStatusBody(t, "Name:\ttest\n")
	if _, err := linuxProcessParent(123); err == nil || !strings.Contains(err.Error(), "PPid missing") {
		t.Fatalf("linuxProcessParent(missing PPid) = %v, want missing PPid", err)
	}
	withProcCmdlineError(t, os.ErrPermission)
	if _, err := shimCmdlineMismatch(target); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("shimCmdlineMismatch(read error) = %v, want permission error", err)
	}
}

func TestShimCmdlineMismatchTrimsTrailingNULAndRefusesEmpty(t *testing.T) {
	target := testSignalTarget(123, 456)
	withProcCmdline(t, []string{"__job-shim", "--name", target.Name, "--lock", target.LockPath, "--record", target.RecordPath})
	if reason, err := shimCmdlineMismatch(target); err != nil || reason != "" {
		t.Fatalf("shimCmdlineMismatch(valid trailing NUL) = %q, %v, want match", reason, err)
	}
	withProcCmdline(t, nil)
	if reason, err := shimCmdlineMismatch(target); err == nil || !strings.Contains(err.Error(), "is empty") {
		t.Fatalf("shimCmdlineMismatch(empty cmdline) = %q, %v, want empty-cmdline error", reason, err)
	}
}

func TestKillProcessRefusesInvalidTargetWithoutSignal(t *testing.T) {
	rec := withRecordingSignaller(t)
	target := testSignalTarget(0, os.Getpid())
	err := killProcess(target)
	assertRefusedWithoutSignal(t, err, "pid 0 is not safe", rec)
	cmd := startSleep(t, true)
	target = testSignalTarget(cmd.Process.Pid, cmd.Process.Pid)
	err = killProcess(target)
	assertRefusedWithoutSignal(t, err, "pid equals shim_pid", rec)
}

func TestSignalAndKillIgnoreMissingProcessGroup(t *testing.T) {
	job := testJob("daemon", longJobCommand(t))
	sup := testSupervisor(t, job)
	if err := sup.Start(testContext(t), "daemon"); err != nil {
		t.Fatalf("Start() = %v, want nil", err)
	}
	target, err := sup.signalTarget(job)
	if err != nil {
		t.Fatalf("signalTarget() = %v, want nil", err)
	}
	old := processSignaller
	processSignaller = func(pid int, sig unix.Signal) error {
		if pid != -target.PID {
			t.Fatalf("signal pid = %d, want process group %d", pid, -target.PID)
		}
		return unix.ESRCH
	}
	t.Cleanup(func() {
		processSignaller = old
	})
	if err = signalProcessGroup(target, "TERM"); err != nil {
		t.Fatalf("signalProcessGroup(ESRCH) = %v, want nil", err)
	}
	if err = killProcess(target); err != nil {
		t.Fatalf("killProcess(ESRCH) = %v, want nil", err)
	}
}

func TestSignalAndKillReturnUnexpectedSignallerError(t *testing.T) {
	job := testJob("daemon", longJobCommand(t))
	sup := testSupervisor(t, job)
	if err := sup.Start(testContext(t), "daemon"); err != nil {
		t.Fatalf("Start() = %v, want nil", err)
	}
	target, err := sup.signalTarget(job)
	if err != nil {
		t.Fatalf("signalTarget() = %v, want nil", err)
	}
	old := processSignaller
	processSignaller = func(pid int, sig unix.Signal) error {
		if pid != -target.PID {
			t.Fatalf("signal pid = %d, want process group %d", pid, -target.PID)
		}
		return unix.EPERM
	}
	t.Cleanup(func() {
		processSignaller = old
	})
	err = signalProcessGroup(target, "TERM")
	if err == nil || !strings.Contains(err.Error(), "signal TERM") {
		t.Fatalf("signalProcessGroup(EPERM) = %v, want signal error", err)
	}
	err = killProcess(target)
	if err == nil || !strings.Contains(err.Error(), "SIGKILL") {
		t.Fatalf("killProcess(EPERM) = %v, want SIGKILL error", err)
	}
	if err = killStartedProcessGroup(0); err == nil || !strings.Contains(err.Error(), "pid 0 is not safe") {
		t.Fatalf("killStartedProcessGroup(0) = %v, want safety error", err)
	}
}

func TestKillAndCollectJoinsKillFailure(t *testing.T) {
	cmd := startSleep(t, true)
	cause := errors.New("write failed")
	old := processSignaller
	processSignaller = func(pid int, sig unix.Signal) error {
		if pid != -cmd.Process.Pid {
			t.Fatalf("signal pid = %d, want process group %d", pid, -cmd.Process.Pid)
		}
		return unix.EPERM
	}
	t.Cleanup(func() { processSignaller = old })
	err := killAndCollect(newJobProcess(cmd, ""), cause)
	if err == nil || !strings.Contains(err.Error(), "write failed") || !strings.Contains(err.Error(), "operation not permitted") {
		t.Fatalf("killAndCollect(EPERM) = %v, want joined cause and kill error", err)
	}
	if cmd.ProcessState != nil {
		t.Fatalf("killAndCollect(EPERM) waited for a job it could not kill, want no wait")
	}
}

// TestKillAndCollectLeavesNoZombie: a job the shim started and then gives up is killed with
// its group and collected, so that nothing of it is left, not even its exit status. The job
// here would exit with status 0 by itself after a second: only a kill ends it by a signal.
func TestKillAndCollectLeavesNoZombie(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "sleep 1")
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start(sh) = %v, want nil", err)
	}
	cause := errors.New("record failed")
	if err := killAndCollect(newJobProcess(cmd, ""), cause); !errors.Is(err, cause) || err.Error() != cause.Error() {
		t.Fatalf("killAndCollect() = %v, want the cause and nothing added", err)
	}
	checkKilledJobState(t, cmd)
	// A job that was collected already cannot be collected again: that is reported, joined
	// with the cause.
	err := killAndCollect(newJobProcess(cmd, ""), cause)
	if !errors.Is(err, cause) || !strings.Contains(err.Error(), "job-shim: collect the killed job: ") {
		t.Fatalf("killAndCollect(collected job) = %v, want the cause joined with the wait error", err)
	}
}

func checkKilledJobState(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if cmd.ProcessState == nil {
		t.Fatalf("killAndCollect() did not collect the job, want its exit status taken")
	}
	if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("job ended as %v, want it killed, not left to finish", cmd.ProcessState)
	}
	if _, err := os.Stat(filepath.Join("/proc", strconv.Itoa(cmd.Process.Pid))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("/proc entry of the killed job: %v, want it gone", err)
	}
}
