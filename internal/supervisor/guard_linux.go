// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

//go:build linux

package supervisor

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/tekmora/epitrop/internal/egressproxy"
	"golang.org/x/sys/unix"
)

// RunJobGuard runs as the scope's first process, before any program that can
// discard the parent-death signal or leave the job's process group.
func RunJobGuard(args []string) int {
	// Keep SIGPIPE separate from pending stops through the final reply.
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, unix.SIGPIPE)
	defer signal.Stop(pipe)
	code, err := runGuard(args)
	if err == nil {
		return code
	}
	// The shim can kill the guard as soon as it sees the refusal.
	logErr := logGuardError(err)
	if _, refused := errors.AsType[noChild](err); refused {
		if _, writeErr := os.Stdout.WriteString(guardNotStarted); writeErr != nil {
			logErr = errors.Join(logErr, logGuardError(writeErr))
		}
	}
	if logErr != nil {
		return 1
	}
	return 125
}

func logGuardError(err error) error {
	_, writeErr := fmt.Fprintf(os.Stderr, "epitrop: job guard: %s\n", egressproxy.ErrorLine(err))
	return writeErr
}

func runGuard(args []string) (int, error) {
	fs := flag.NewFlagSet(GuardCommand, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	scope := fs.String("scope", "", "")
	parent := fs.Int("parent", 0, "")
	err := fs.Parse(args)
	if err == nil {
		err = validateScopeName(*scope)
	}
	if err == nil && (*parent <= 1 || fs.NArg() == 0) {
		err = errors.New("expected a shim pid above 1 and a command")
	}
	if err != nil {
		return 0, noChild{err}
	}
	return guardJob(*scope, *parent, fs.Args())
}

var guardPrctl = unix.Prctl

func guardJob(scope string, parent int, argv []string) (int, error) {
	// The child's Pdeathsig belongs to the thread that starts it.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// Caught signals revert to their default actions on exec. Ignored signals
	// would stay ignored in the child. A broken log pipe must not stop cleanup.
	drop := make(chan os.Signal, 1)
	signal.Notify(drop, unix.SIGTERM, unix.SIGINT, unix.SIGHUP)
	defer signal.Stop(drop)
	death := make(chan os.Signal, 1)
	signal.Notify(death, unix.SIGUSR1)
	defer signal.Stop(death)
	if err := guardPrctl(unix.PR_SET_PDEATHSIG, uintptr(unix.SIGUSR1), 0, 0, 0); err != nil {
		return 0, noChild{fmt.Errorf("set parent-death signal: %w", err)}
	}
	return guardCommand(scope, parent, argv, drop, death)
}

var guardCgroupRoot = "/sys/fs/cgroup"
var guardReleasePolls = scopeConfirmPolls
var startGuardChild = (*exec.Cmd).Start
var acknowledgeGuard = func() error {
	_, err := os.Stdout.WriteString(guardStarted)
	return err
}

func guardCommand(scope string, parent int, argv []string, drop, death <-chan os.Signal) (code int, err error) {
	kill, err := openScopeKill(os.Getpid(), scope)
	if err != nil {
		return 0, noChild{err}
	}
	defer func() { err = errors.Join(err, kill.Close()) }()
	if os.Getppid() != parent {
		return 0, endGuardScope(kill)
	}
	ctx, cancel := context.WithTimeout(context.Background(), egressproxy.MaxRelayLife)
	defer cancel()
	// #nosec G204 G702 -- the guard runs the command it is given, as its caller: the shim passes the job command
	// nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command -- the guard runs the job command its shim passes on, without a shell
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) // nosemgrep: go_subproc_rule-subproc -- the guard runs the job command its shim passes on, without a shell
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	cmd.Env = guardChildEnv(os.Environ())
	cmd.SysProcAttr = &unix.SysProcAttr{Pdeathsig: unix.SIGKILL}
	return launchGuardChild(cmd, parent, drop, death, kill)
}

func launchGuardChild(cmd *exec.Cmd, parent int, drop, death <-chan os.Signal, kill *os.File) (int, error) {
	sig, err := waitGuardRelease(drop, guardReleasePolls)
	if sig != 0 {
		return guardSignalExit(sig)
	}
	if err != nil {
		return 0, noChild{fmt.Errorf("wait for shim: %w", err)}
	}
	if os.Getppid() != parent {
		return 0, endGuardScope(kill)
	}
	if sig = pendingGuardStop(drop); sig != 0 {
		return guardSignalExit(sig)
	}
	if err = startGuardChild(cmd); err != nil {
		return 0, noChild{fmt.Errorf("start %s: %w", cmd.Args[0], err)}
	}
	if pendingGuardStop(drop) != 0 {
		return 0, endGuardScope(kill)
	}
	if err = acknowledgeGuard(); err != nil {
		return 0, errors.Join(err, endGuardScope(kill))
	}
	// After + the sender owns escalation. A queued group stop must allow grace.
	return waitGuardChild(cmd, parent, death, kill)
}

func waitGuardChild(cmd *exec.Cmd, parent int, death <-chan os.Signal, kill *os.File) (int, error) {
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for i := 0; i < maxWaitRetries; i++ {
		select {
		case err := <-done:
			if os.Getppid() != parent {
				return 0, endGuardScope(kill)
			}
			return guardExit(cmd, err)
		case <-death:
			if os.Getppid() != parent {
				return 0, endGuardScope(kill)
			}
		}
	}
	return 0, errors.New("too many unrelated parent-death signals")
}

// Go catches signals such as USR1 even after signal.Reset. Exec replaces those
// handlers with the kernel defaults while keeping the pid the shim waits for.
func guardExit(cmd *exec.Cmd, err error) (int, error) {
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return 0, fmt.Errorf("wait for guarded job: %w", err)
	}
	status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ok {
		return 0, errors.New("missing guarded job wait status")
	}
	if !status.Signaled() {
		return status.ExitStatus(), nil
	}
	return guardSignalExit(status.Signal())
}

func guardSignalExit(sig syscall.Signal) (int, error) {
	pid := os.Getpid()
	if pid <= 1 {
		return 0, fmt.Errorf("unsafe guard pid %d", pid)
	}
	kill, err := resolveGuardKill()
	if err != nil {
		return 0, fmt.Errorf("resolve kill: %w", err)
	}
	return 0, unix.Exec(kill, []string{"kill", "-s", strconv.Itoa(int(sig)), strconv.Itoa(pid)}, nil)
}

func guardCgroup(pid int, scope string) (string, error) {
	if err := validateScopeName(scope); err != nil {
		return "", err
	}
	group, err := processCgroup(pid)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(group) || filepath.Clean(group) != group || !cgroupInScope(group, scope) {
		return "", fmt.Errorf("guard in cgroup %s outside scope %s", group, scope)
	}
	return group, nil
}

func openScopeKill(pid int, scope string) (*os.File, error) {
	group, err := guardCgroup(pid, scope)
	if err != nil {
		return nil, err
	}
	// Never create a missing kernel control file. OpenFile sets close-on-exec.
	// #nosec G304 -- the path is a control file below the cgroup mount; guardCgroup checks the group against the scope
	// nosemgrep: go_filesystem_rule-fileread -- the group is read from the kernel and checked against the scope; the file is never created
	kill, err := os.OpenFile(filepath.Join(guardCgroupRoot, group, "cgroup.kill"), os.O_WRONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("open scope kill control: %w", err)
	}
	return kill, nil
}

func killScope(kill *os.File) error {
	_, err := kill.WriteString("1")
	return err
}

// The descriptor pins the scope checked before launch, even if the guard moves.
func endGuardScope(kill *os.File) error {
	err := killScope(kill)
	if err == nil {
		return nil
	}
	pgid := unix.Getpgrp()
	if pgid <= 1 || pgid != os.Getpid() {
		return fmt.Errorf("unsafe guard group %d after cgroup.kill: %w", pgid, err)
	}
	_, logErr := fmt.Fprintf(os.Stderr, "epitrop: job guard: cgroup.kill failed: %s, killing process group %d\n", egressproxy.ErrorLine(err), pgid)
	return errors.Join(logErr, unix.Kill(-pgid, unix.SIGKILL))
}

// env_allow accepts only upper-case names. Hide the job's Go settings from
// the guard runtime so its diagnostics cannot refresh a stale job's log.
const savedJobPrefix = "epitrop_job_"

func guardEnv(env []string) []string {
	for i := 0; i < len(env); i++ {
		if strings.HasPrefix(env[i], "GO") {
			env[i] = savedJobPrefix + env[i]
		}
	}
	return append(env, relayProcsEnv+"="+strconv.Itoa(egressproxy.RelayProcs))
}

func guardChildEnv(env []string) []string {
	out := env[:0]
	for i := 0; i < len(env); i++ {
		if strings.HasPrefix(env[i], relayProcsEnv+"=") {
			continue
		}
		out = append(out, strings.TrimPrefix(env[i], savedJobPrefix))
	}
	return out
}
