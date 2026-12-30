//go:build linux

package supervisor

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A job's lock is opened close-on-exec: the job a shim starts does not inherit it, so the
// lock ends with the shim even while the job lives on.
func TestJobLockIsNotInheritedByAStartedProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.lock")
	lock, err := holdLock(path)
	if err != nil {
		t.Fatalf("holdLock(%s) = %v, want nil", path, err)
	}
	cmd := startSleep(t, true)
	if fd := descriptorNaming(t, strconv.Itoa(cmd.Process.Pid), path); fd >= 0 {
		t.Fatalf("started process %d holds the job lock as descriptor %d, want it not inherited", cmd.Process.Pid, fd)
	}
	if err = lock.Close(); err != nil {
		t.Fatalf("Close(lock) = %v, want nil", err)
	}
	if held, err := lockHeld(path); err != nil || held {
		t.Fatalf("lockHeld() after Close = %v, %v, want false nil", held, err)
	}
	// A second Close of a released lock is no error.
	if err = lock.Close(); err != nil {
		t.Fatalf("Close(released lock) = %v, want nil", err)
	}
}

func TestLockCloseReportsAFailedUnlock(t *testing.T) {
	if err := unlockFailingLock(t).Close(); err == nil || !strings.Contains(err.Error(), "unlock") {
		t.Fatalf("heldLock.Close(unlock fails) = %v, want unlock error", err)
	}
}

// unlockFailingLock holds a lock whose descriptor is then replaced by an O_PATH one on the
// same number, which flock(2) refuses with EBADF, so its Close fails to unlock. The number
// stays open, so the lock's file closes it later without touching another file.
func unlockFailingLock(t *testing.T) *heldLock {
	t.Helper()
	path := filepath.Join(t.TempDir(), "unlock-fails.lock")
	lock, err := holdLock(path)
	if err != nil {
		t.Fatalf("holdLock(%s) = %v, want nil", path, err)
	}
	fd := descriptorNaming(t, "self", path)
	if fd < 0 {
		t.Fatalf("no descriptor of this process names %s", path)
	}
	pathFD, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Open(%s, O_PATH) = %v, want nil", path, err)
	}
	defer func() {
		if err := unix.Close(pathFD); err != nil {
			t.Errorf("Close(O_PATH) = %v, want nil", err)
		}
	}()
	if err = unix.Dup3(pathFD, fd, unix.O_CLOEXEC); err != nil {
		t.Fatalf("Dup3(O_PATH, %d) = %v, want nil", fd, err)
	}
	return lock
}

// descriptorNaming returns the descriptor of process pid ("self" for this one) that names
// path, or -1 when it has none.
func descriptorNaming(t *testing.T, pid, path string) int {
	t.Helper()
	dir := filepath.Join("/proc", pid, "fd")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s) = %v, want nil", dir, err)
	}
	for i := 0; i < len(entries); i++ {
		target, linkErr := os.Readlink(filepath.Join(dir, entries[i].Name()))
		if linkErr != nil || target != path {
			continue
		}
		fd, convErr := strconv.Atoi(entries[i].Name())
		if convErr != nil {
			t.Fatalf("descriptor name %q: %v", entries[i].Name(), convErr)
		}
		return fd
	}
	return -1
}

func withRecordingSignaller(t *testing.T) *[]recordedSignal {
	t.Helper()
	records := []recordedSignal{}
	old := processSignaller
	processSignaller = func(pid int, sig unix.Signal) error {
		records = append(records, recordedSignal{pid: pid, sig: sig})
		return nil
	}
	t.Cleanup(func() {
		processSignaller = old
	})
	return &records
}

func withPassthroughSignaller(t *testing.T) *[]recordedSignal {
	t.Helper()
	records := []recordedSignal{}
	old := processSignaller
	processSignaller = func(pid int, sig unix.Signal) error {
		records = append(records, recordedSignal{pid: pid, sig: sig})
		if err := guardedKill(pid, sig, unix.Kill); err != nil {
			t.Errorf("passthrough signaller: %v", err)
			return err
		}
		return nil
	}
	t.Cleanup(func() {
		processSignaller = old
	})
	return &records
}

func withProcessGroupID(t *testing.T, err error) {
	t.Helper()
	old := processGroupID
	processGroupID = func(pid int) (int, error) {
		if err != nil {
			return 0, err
		}
		return pid, nil
	}
	t.Cleanup(func() { processGroupID = old })
}

func withShimProbe(t *testing.T, err error) {
	t.Helper()
	old := shimProcessProbe
	shimProcessProbe = func(pid int, sig unix.Signal) error {
		return err
	}
	t.Cleanup(func() { shimProcessProbe = old })
}

func withProcStatusError(t *testing.T, err error) {
	t.Helper()
	old := procStatusReadFile
	procStatusReadFile = func(path string) ([]byte, error) {
		return nil, err
	}
	t.Cleanup(func() { procStatusReadFile = old })
}

func withProcStatusBody(t *testing.T, body string) {
	t.Helper()
	old := procStatusReadFile
	procStatusReadFile = func(path string) ([]byte, error) {
		return []byte(body), nil
	}
	t.Cleanup(func() { procStatusReadFile = old })
}

func withProcCmdline(t *testing.T, args []string) {
	t.Helper()
	old := procCmdlineReadFile
	procCmdlineReadFile = func(path string) ([]byte, error) {
		return []byte(strings.Join(args, "\x00") + "\x00"), nil
	}
	t.Cleanup(func() { procCmdlineReadFile = old })
}

func withProcCmdlineError(t *testing.T, err error) {
	t.Helper()
	old := procCmdlineReadFile
	procCmdlineReadFile = func(path string) ([]byte, error) {
		return nil, err
	}
	t.Cleanup(func() { procCmdlineReadFile = old })
}

func testSignalTarget(pid int, shimPID int) jobSignalTarget {
	return jobSignalTarget{
		Name:       "daemon",
		PID:        pid,
		ShimPID:    shimPID,
		RecordPath: filepath.Join(testScratch(), fmt.Sprintf("daemon-%d.json", pid)),
		LockPath:   filepath.Join(testScratch(), fmt.Sprintf("daemon-%d.lock", pid)),
	}
}

func assertRefusedWithoutSignal(t *testing.T, err error, want string, records *[]recordedSignal) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("signalProcessGroup() = %v, want %q", err, want)
	}
	if len(*records) != 0 {
		t.Fatalf("recorded signals = %+v, want none", *records)
	}
}

func startSleep(t *testing.T, setpgid bool) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, "sleep", "30")
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: setpgid}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep = %v, want nil", err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			if err := cmd.Process.Kill(); err != nil {
				t.Logf("cleanup kill sleep pid %d = %v", cmd.Process.Pid, err)
			}
		}
		done := make(chan error, 1)
		go func() {
			done <- cmd.Wait()
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Logf("wait sleep pid %d = %v", cmd.Process.Pid, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("sleep pid %d did not exit after cleanup kill", cmd.Process.Pid)
		}
	})
	return cmd
}

// TestWaitStoppedCanceledContextProbesOnce pins that a canceled context ends the wait
// after the first lock probe. The lock stays held throughout, so the result does not
// depend on timing; inotify counts the probes, because each one opens the lock file.
func TestWaitStoppedCanceledContextProbesOnce(t *testing.T) {
	job := testJob("held", []string{"/bin/true"})
	job.Stop.GraceSeconds = 300
	sup := testSupervisor(t, job)
	lockPath := sup.lockPath(job.Name)
	lock, err := holdLock(lockPath)
	if err != nil {
		t.Fatalf("holdLock(%s) = %v, want nil", lockPath, err)
	}
	t.Cleanup(func() {
		if err := lock.Close(); err != nil {
			t.Errorf("Close(lock) = %v, want nil", err)
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	stopped := true
	opens := countFileOpens(t, lockPath, func() { stopped = sup.waitStopped(ctx, job, jobSignalTarget{}) })
	if stopped {
		t.Fatal("waitStopped(canceled ctx, held lock) = true, want false")
	}
	if opens != 1 {
		t.Fatalf("waitStopped(canceled ctx) probed the lock %d times, want 1", opens)
	}
}

// countFileOpens returns how often path is opened while fn runs. A queue overflow
// counts as more opens than any caller expects.
func countFileOpens(t *testing.T, path string, fn func()) int {
	t.Helper()
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		t.Fatalf("InotifyInit1() = %v, want nil", err)
	}
	t.Cleanup(func() {
		if err := unix.Close(fd); err != nil {
			t.Errorf("Close(inotify) = %v, want nil", err)
		}
	})
	// Watch closes too: the kernel merges identical consecutive unread events, so with
	// IN_OPEN alone any number of probes would read back as one.
	if _, err = unix.InotifyAddWatch(fd, path, unix.IN_OPEN|unix.IN_CLOSE); err != nil {
		t.Fatalf("InotifyAddWatch(%s) = %v, want nil", path, err)
	}
	fn()
	buf := make([]byte, 64*1024)
	opens := 0
	for i := 0; i < 1024; i++ {
		n, err := unix.Read(fd, buf)
		if errors.Is(err, unix.EAGAIN) {
			return opens
		}
		if err != nil {
			t.Fatalf("Read(inotify) = %v, want nil or EAGAIN", err)
		}
		opens += countInotifyOpens(buf[:n])
	}
	t.Fatalf("inotify queue still had events after 1024 reads")
	return opens
}

// countInotifyOpens counts IN_OPEN events in one read of inotify events.
func countInotifyOpens(events []byte) int {
	opens := 0
	for off := 0; off+unix.SizeofInotifyEvent <= len(events); {
		mask := binary.NativeEndian.Uint32(events[off+4:])
		nameLen := int(binary.NativeEndian.Uint32(events[off+12:]))
		if mask&unix.IN_Q_OVERFLOW != 0 {
			return 1 << 20
		}
		if mask&unix.IN_OPEN != 0 {
			opens++
		}
		off += unix.SizeofInotifyEvent + nameLen
	}
	return opens
}

// TestValidateSignalShimProbesWithSignalZero pins that the liveness probe is signal 0
// (an existence check): any real signal here would hit the shim during validation.
func TestValidateSignalShimProbesWithSignalZero(t *testing.T) {
	target := testSignalTarget(123, 456)
	var probed []unix.Signal
	old := shimProcessProbe
	shimProcessProbe = func(pid int, sig unix.Signal) error {
		probed = append(probed, sig)
		return unix.ESRCH
	}
	t.Cleanup(func() { shimProcessProbe = old })
	if err := validateSignalShim(target); err == nil || !strings.Contains(err.Error(), "is not alive") {
		t.Fatalf("validateSignalShim(dead shim) = %v, want not-alive error", err)
	}
	if len(probed) != 1 || probed[0] != 0 {
		t.Fatalf("shim probe signals = %v, want exactly [0]", probed)
	}
}

// TestSignalAndKillTreatVanishedTargetAsDone pins that a job which exits on its own while
// Stop runs is not an error: nothing is signalled and the call succeeds.
func TestSignalAndKillTreatVanishedTargetAsDone(t *testing.T) {
	rec := withRecordingSignaller(t)
	cmd := exec.CommandContext(testContext(t), "/bin/true")
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}
	if err := cmd.Run(); err != nil {
		t.Fatalf("Run(/bin/true) = %v, want nil", err)
	}
	gone := cmd.Process.Pid
	target := testSignalTarget(gone, os.Getpid())
	if err := signalProcessGroup(target, "TERM"); err != nil {
		t.Fatalf("signalProcessGroup(vanished pid %d) = %v, want nil", gone, err)
	}
	if err := killProcess(target); err != nil {
		t.Fatalf("killProcess(vanished pid %d) = %v, want nil", gone, err)
	}
	if err := killStartedProcessGroup(gone); err != nil {
		t.Fatalf("killStartedProcessGroup(vanished pid %d) = %v, want nil", gone, err)
	}
	if len(*rec) != 0 {
		t.Fatalf("signals = %+v, want none for a vanished target", *rec)
	}
}

// TestValidateSignalParentTreatsMissingProcStatusAsGone pins that a target whose
// /proc entry disappeared between checks is treated as gone, and nothing is signalled.
// The entry is missing for a process that ended before the status file was opened
// (ENOENT), and the read fails with ESRCH for one that ended after the open.
func TestValidateSignalParentTreatsMissingProcStatusAsGone(t *testing.T) {
	gone := []struct {
		name string
		err  error
	}{
		{name: "ended before the open", err: os.ErrNotExist},
		{name: "ended between the open and the read", err: &os.PathError{Op: "read", Path: "/proc/1/status", Err: unix.ESRCH}},
	}
	for i := 0; i < len(gone); i++ {
		t.Run(gone[i].name, func(t *testing.T) {
			rec := withRecordingSignaller(t)
			cmd := startSleep(t, true)
			withProcStatusError(t, gone[i].err)
			target := testSignalTarget(cmd.Process.Pid, os.Getpid())
			if err := signalProcessGroup(target, "TERM"); err != nil {
				t.Fatalf("signalProcessGroup(status gone) = %v, want nil", err)
			}
			if err := killProcess(target); err != nil {
				t.Fatalf("killProcess(status gone) = %v, want nil", err)
			}
			if len(*rec) != 0 {
				t.Fatalf("signals = %+v, want none when the target's /proc entry is gone", *rec)
			}
			if !processExists(cmd.Process.Pid) {
				t.Fatalf("sleep pid %d exited, want it untouched", cmd.Process.Pid)
			}
		})
	}
}

// TestValidateSignalParentRefusesAStatusItCannotRead pins the other side: an error that
// does not say the process is gone refuses the signal and names the record.
func TestValidateSignalParentRefusesAStatusItCannotRead(t *testing.T) {
	rec := withRecordingSignaller(t)
	cmd := startSleep(t, true)
	withProcStatusError(t, &os.PathError{Op: "read", Path: "/proc/1/status", Err: unix.EIO})
	target := testSignalTarget(cmd.Process.Pid, os.Getpid())
	err := signalProcessGroup(target, "TERM")
	assertRefusedWithoutSignal(t, err, "input/output error", rec)
}
