// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

//go:build linux

package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os/exec"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/tekmora/epitrop/internal/egressproxy"
	"golang.org/x/sys/unix"
)

var jobScopeName = regexp.MustCompile("^" + scopeNamePrefix + `[0-9a-fA-F]{16}\.scope$`)

var scopeCollectGrace = 250 * time.Millisecond

func validateScopeName(scope string) error {
	if !jobScopeName.MatchString(scope) {
		return fmt.Errorf("invalid job scope %q", scope)
	}
	return nil
}

// The lock may have been released before the kernel notified the old guard.
// Keep the old record until its scope is gone, even when the new job runs bare.
func clearPreviousScope(record string, log io.Writer) error {
	return clearRecordedScope(context.Background(), record, "", log, true)
}

// Stop only acts on named scopes. A legacy pid may have been reused.
func clearStoppedScope(ctx context.Context, record, lastScope string) error {
	return clearRecordedScope(ctx, record, lastScope, io.Discard, false)
}

func clearRecordedScope(ctx context.Context, record, lastScope string, log io.Writer, checkLegacy bool) error {
	rec, err := loadJobRecord(record)
	if errors.Is(err, fs.ErrNotExist) {
		if lastScope != "" {
			return clearJobScopeWithin(ctx, lastScope, log)
		}
		return nil
	}
	action := "read"
	if err == nil {
		action = "check"
		switch {
		case rec.Scope != "":
			err = clearJobScopeWithin(ctx, rec.Scope, log)
		case checkLegacy && !rec.scopeRecorded:
			err = checkLegacyPID(rec.PID)
		}
	}
	if err != nil {
		return fmt.Errorf("%s previous job record %s: %w. Check that no copy of the job is running before removing the file", action, record, err)
	}
	return nil
}

// Old records identify only a pid. It may now belong to another job.
func checkLegacyPID(pid int) error {
	gone, err := processGone(pid)
	if err != nil || gone {
		return err
	}
	group, err := processCgroup(pid)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ESRCH) {
		return nil
	}
	if err != nil {
		return err
	}
	unit := path.Base(strings.TrimSuffix(group, " (deleted)"))
	if !jobScopeName.MatchString(unit) {
		return nil
	}
	return fmt.Errorf("old record pid %d is in %s, check ownership before running systemctl --user kill --signal=KILL %s", pid, unit, unit)
}

// The shim's stderr is discarded. Keep a cleanup failure in the job log as
// well as returning it, and leave the record for the next start to check.
func (job *jobProcess) finishScope(log io.Writer) error {
	if job.scope == "" {
		return nil
	}
	cleared, err := removeJobScope(context.Background(), job.scope)
	if job.kill != nil {
		if err != nil && !job.scopeKilled {
			err = errors.Join(err, killScope(job.kill))
		}
		err = errors.Join(err, job.kill.Close())
	}
	if cleared {
		err = errors.Join(err, logScopeRemoval(log, job.scope))
	}
	if err == nil {
		return nil
	}
	_, writeErr := fmt.Fprintf(log, "epitrop: cleanup: %s\n", egressproxy.ErrorLine(err))
	return errors.Join(err, writeErr)
}

func clearJobScope(scope string, log io.Writer) error {
	return clearJobScopeWithin(context.Background(), scope, log)
}

func clearJobScopeWithin(parent context.Context, scope string, log io.Writer) error {
	cleared, err := removeJobScope(parent, scope)
	if cleared {
		return logScopeRemoval(log, scope)
	}
	return err
}

// Report a manager kill separately from a logging failure. Once absence
// is confirmed, a failed diagnostic must never trigger cgroup.kill.
func removeJobScope(parent context.Context, scope string) (bool, error) {
	if err := validateScopeName(scope); err != nil {
		return false, err
	}
	ctl, err := resolveExecutable("systemctl")
	if err != nil {
		return false, fmt.Errorf("scope %s: systemctl: %w", scope, err)
	}
	ctx, cancel := context.WithTimeout(parent, scopeCleanupTimeout)
	defer cancel()
	// The manager can still list an empty scope while collecting it. If the
	// grace period interrupts a query, confirm presence again before killing.
	grace, stop := context.WithTimeout(ctx, scopeCollectGrace)
	defer stop()
	if err = waitScopeGone(grace, ctl, scope); !errors.Is(err, context.DeadlineExceeded) {
		return false, err
	}
	present, err := scopePresent(ctx, ctl, scope)
	if err != nil || !present {
		return false, err
	}
	// A concurrent guard may empty the scope between the query and the kill.
	// Only a second successful query can establish that a failed kill was benign.
	_, killErr := scopeControl(ctx, ctl, "kill", "--signal=KILL", scope)
	if err = waitScopeGone(ctx, ctl, scope); err != nil {
		return false, errors.Join(err, killErr)
	}
	return true, nil
}

func logScopeRemoval(log io.Writer, scope string) error {
	_, err := fmt.Fprintf(log, "epitrop: cleared leftover job scope %s\n", scope)
	return err
}

func waitScopeGone(ctx context.Context, ctl, scope string) error {
	for i := 0; i < 100; i++ {
		present, err := scopePresent(ctx, ctl, scope)
		if err != nil || !present {
			return err
		}
		if !sleepContext(ctx, scopeConfirmInterval) {
			return fmt.Errorf("scope %s still present: %w", scope, ctx.Err())
		}
	}
	return fmt.Errorf("scope %s still present after polling", scope)
}

// list-units returns an empty list for a collected scope. A failed request
// must never count as absence, regardless of the manager's diagnostic text.
func scopePresent(ctx context.Context, ctl, scope string) (bool, error) {
	out, err := scopeControl(ctx, ctl, "list-units", "--all", "--plain", "--no-legend", "--no-pager", scope)
	if err != nil {
		return false, fmt.Errorf("cannot query user manager: %w", err)
	}
	if out == "" {
		return false, nil
	}
	if strings.Fields(out)[0] != scope {
		return false, fmt.Errorf("unexpected systemctl response for scope %s: %q", scope, out)
	}
	return true, nil
}

func scopeControl(ctx context.Context, ctl string, args ...string) (string, error) {
	call, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	// The command is resolved on PATH. Only validated unit names follow fixed switches.
	cmd := exec.CommandContext(call, ctl, append([]string{"--user"}, args...)...)
	cmd.WaitDelay = scopeCommandWaitDelay
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("systemctl --user %s for scope %s: %w", args[0], args[len(args)-1], errors.Join(err, call.Err()))
	}
	return strings.TrimSpace(string(out)), nil
}
