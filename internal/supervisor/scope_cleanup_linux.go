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
func clearPreviousScope(record string) (string, error) {
	return clearRecordedScope(context.Background(), record, "", true)
}

// Stop only acts on named scopes. A legacy pid may have been reused.
func clearStoppedScope(ctx context.Context, record, lastScope string) (string, error) {
	return clearRecordedScope(ctx, record, lastScope, false)
}

func clearRecordedScope(ctx context.Context, record, lastScope string, checkLegacy bool) (string, error) {
	rec, err := loadJobRecord(record)
	if errors.Is(err, fs.ErrNotExist) {
		if lastScope != "" {
			return removeJobScope(ctx, lastScope)
		}
		return "", nil
	}
	var cleared string
	action := "read"
	if err == nil {
		action = "check"
		switch {
		case rec.Scope != "":
			cleared, err = removeJobScope(ctx, rec.Scope)
		case checkLegacy && !rec.scopeRecorded:
			err = checkLegacyPID(rec.PID)
		}
	}
	if err != nil {
		return "", fmt.Errorf("%s previous job record %s: %w. %s", action, record, err, recordRecovery)
	}
	return cleared, nil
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

// Keep the record for the next start to check if the manager cannot confirm removal.
func (job *jobProcess) finishScope() (string, error) {
	if job.scope == "" {
		return "", nil
	}
	cleared, err := removeJobScope(context.Background(), job.scope)
	if job.kill != nil {
		if err != nil && !job.scopeKilled {
			err = errors.Join(err, killScope(job.kill))
		}
		err = errors.Join(err, job.kill.Close())
	}
	return cleared, err
}

// Return the scope name only if cleanup had to request a kill.
func removeJobScope(parent context.Context, scope string) (string, error) {
	if err := validateScopeName(scope); err != nil {
		return "", err
	}
	ctl, err := resolveExecutable("systemctl")
	if err != nil {
		return "", fmt.Errorf("scope %s: systemctl: %w", scope, err)
	}
	ctx, cancel := context.WithTimeout(parent, scopeCleanupTimeout)
	defer cancel()
	// The manager can still list an empty scope while collecting it. If the
	// grace period interrupts a query, confirm presence again before killing.
	grace, stop := context.WithTimeout(ctx, scopeCollectGrace)
	defer stop()
	if err = waitScopeGone(grace, ctl, scope); !errors.Is(err, context.DeadlineExceeded) {
		return "", err
	}
	present, err := scopePresent(ctx, ctl, scope)
	if err != nil || !present {
		return "", err
	}
	// A concurrent guard may empty the scope between the query and the kill.
	// Only a second successful query can establish that a failed kill was benign.
	_, killErr := scopeControl(ctx, ctl, "kill", "--signal=KILL", scope)
	if err = waitScopeGone(ctx, ctl, scope); err != nil {
		return "", errors.Join(err, killErr)
	}
	return scope, nil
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
		return false, fmt.Errorf("unexpected systemctl response for scope %s", scope)
	}
	return true, nil
}

var scopeControl = runScopeControl

func runScopeControl(ctx context.Context, ctl string, args ...string) (string, error) {
	call, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	// #nosec G204 -- ctl is the systemctl path resolved on PATH; only validated unit names follow fixed switches
	// nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command -- systemctl runs with fixed switches and a checked unit name, without a shell
	cmd := exec.CommandContext(call, ctl, append([]string{"--user"}, args...)...) // nosemgrep: go_subproc_rule-subproc -- systemctl runs with fixed switches and a checked unit name, without a shell
	cmd.WaitDelay = scopeCommandWaitDelay
	// Unit descriptions can include the job arguments. Keep stderr out
	// of exec.ExitError as well as stdout out of diagnostics.
	cmd.Stderr = io.Discard
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("systemctl --user %s for scope %s: %w", args[0], args[len(args)-1], errors.Join(err, call.Err()))
	}
	return strings.TrimSpace(string(out)), nil
}
