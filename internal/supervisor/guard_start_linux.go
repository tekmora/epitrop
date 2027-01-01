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
	guardRelease    = "1"
	guardStarted    = "+"
	guardNotStarted = "-"
)

var guardStartTimeout = scopeConfirmPolls * scopeConfirmInterval

// Only the guard uses stdin and stdout for the handshake. Both job streams
// go to the shim's log pipe on stderr. A successful write alone could reach
// systemd-run before the guard has even opened cgroup.kill.
func startScopedJob(cmd *exec.Cmd, publish func() error) (err error) {
	ack, child, err := os.Pipe()
	if err != nil {
		return noChild{err}
	}
	defer func() { err = errors.Join(err, ack.Close()) }()
	cmd.Stdout = child
	release, err := cmd.StdinPipe()
	if err != nil {
		return noChild{errors.Join(err, child.Close())}
	}
	// Start closes both ends of StdinPipe on failure. Its writer is
	// close-on-exec and belongs only to the shim after a successful start.
	if err = cmd.Start(); err != nil {
		return errors.Join(err, child.Close())
	}
	defer func() {
		// Wait already closed stdin if the control open forced collection.
		if cmd.ProcessState == nil {
			err = errors.Join(err, release.Close())
		}
	}()
	if err = child.Close(); err != nil {
		return noChild{err}
	}
	if err = publish(); err != nil {
		if errors.Is(err, errGuardStartUnknown) {
			return unreleasedGuardAnswer(ack, err)
		}
		return err
	}
	return releaseGuard(release, ack)
}

// Never release a guard without a kill control. It may have already
// explained a launch failure before the manager removed the scope.
func unreleasedGuardAnswer(ack *os.File, cause error) error {
	answer, err := guardAnswer(ack)
	if err == nil && answer == guardNotStarted {
		return noChild{errGuardRefused}
	}
	return errors.Join(cause, err)
}

func releaseGuard(release io.Writer, ack *os.File) error {
	// Even a guard that closed stdin can have left a refusal in the pipe.
	_, writeErr := io.WriteString(release, guardRelease)
	answer, err := guardAnswer(ack)
	if err == nil {
		switch answer {
		case guardStarted:
			return nil
		case guardNotStarted:
			return noChild{errors.Join(errGuardRefused, writeErr)}
		default:
			err = errors.New("invalid guard handshake")
		}
	}
	return fmt.Errorf("%w: %w (see the job log for the guard's reason)", errGuardStartUnknown, errors.Join(err, writeErr))
}

func guardAnswer(ack *os.File) (string, error) {
	if err := ack.SetReadDeadline(time.Now().Add(guardStartTimeout)); err != nil {
		return "", fmt.Errorf("set guard acknowledgment deadline: %w", err)
	}
	return readGuardByte(ack)
}

func readGuardByte(f *os.File) (string, error) {
	var b [1]byte
	_, err := io.ReadFull(f, b[:])
	return string(b[:]), err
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
			release, err := readGuardByte(os.Stdin)
			if err == nil && release != guardRelease {
				err = errors.New("invalid guard handshake")
			}
			return 0, err
		}
	}
	return 0, errors.New("guard timed out waiting for the shim")
}
