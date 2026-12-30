// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

//go:build linux

package supervisor

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	guardRelease      = "1"
	guardStarted      = "+"
	guardStartTimeout = scopeConfirmPolls * scopeConfirmInterval
)

// Only the guard uses stdin and stdout for the handshake. Both job streams
// go to the shim's log pipe on stderr. A successful write alone could reach
// systemd-run before the guard has even opened cgroup.kill.
func startScopedJob(cmd *exec.Cmd, publish func() error) (err error) {
	ack, child, err := os.Pipe()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, ack.Close()) }()
	cmd.Stdout = child
	release, err := cmd.StdinPipe()
	if err != nil {
		return errors.Join(err, child.Close())
	}
	// Start closes both ends of StdinPipe on failure. Its writer is
	// close-on-exec and belongs only to the shim after a successful start.
	if err = cmd.Start(); err != nil {
		return errors.Join(err, child.Close())
	}
	defer func() { err = errors.Join(err, release.Close()) }()
	if err = child.Close(); err != nil {
		return err
	}
	if err = publish(); err != nil {
		return err
	}
	return releaseGuard(release, ack)
}

func releaseGuard(release io.Writer, ack *os.File) error {
	if _, err := io.WriteString(release, guardRelease); err != nil {
		return fmt.Errorf("release guard: %w (see the job log for the guard's reason)", err)
	}
	if err := ack.SetReadDeadline(time.Now().Add(guardStartTimeout)); err != nil {
		return fmt.Errorf("set guard acknowledgment deadline: %w (see the job log for the guard's reason)", err)
	}
	if err := readGuardByte(ack, guardStarted); err != nil {
		return fmt.Errorf("guard did not confirm child start: %w (see the job log for the guard's reason)", err)
	}
	return nil
}

func readGuardByte(f *os.File, want string) error {
	var b [1]byte
	if _, err := f.Read(b[:]); err != nil {
		return err
	}
	if string(b[:]) != want {
		return errors.New("invalid guard handshake")
	}
	return nil
}

func pendingGuardStop(drop <-chan os.Signal) syscall.Signal {
	select {
	case pending := <-drop:
		if sig, ok := pending.(syscall.Signal); ok && sig != unix.SIGPIPE {
			return sig
		}
	default:
	}
	return 0
}

// Inherited stdin is a blocking pipe. Poll in bounded slices so a caught
// stop also ends the wait when the shim still holds the writer.
func waitGuardRelease(drop <-chan os.Signal, polls int) (syscall.Signal, error) {
	fds := []unix.PollFd{{Fd: 0, Events: unix.POLLIN}}
	for i := 0; i < polls; i++ {
		if sig := pendingGuardStop(drop); sig != 0 {
			return sig, nil
		}
		n, err := unix.Poll(fds, int(scopeConfirmInterval.Milliseconds()))
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if n > 0 {
			return 0, readGuardByte(os.Stdin, guardRelease)
		}
	}
	return 0, errors.New("guard timed out waiting for the shim")
}
