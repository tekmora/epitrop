//go:build linux

package supervisor

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tekmora/epitrop/internal/config"
)

func TestSandboxedJobKilledShimReleasesLock(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux parent-death signal required")
	}
	requireSystemdUserScope(t)
	job := sandboxedSupervisorJob(t, "sandbox-kill", "trap : TERM; "+untilStopped("", time.Second))
	sup := testSupervisor(t, job)
	if err := sup.Start(testContext(t), job.Name); err != nil {
		t.Fatalf("Start() = %v, want nil", err)
	}
	before := statusOne(t, sup, job.Name)
	assertSafeSignalPID(t, before.ShimPID)
	proc := os.Process{Pid: before.ShimPID}
	if err := proc.Signal(os.Kill); err != nil {
		t.Fatalf("SIGKILL shim %d = %v, want nil", before.ShimPID, err)
	}
	waitForProcessGone(t, before.PID)
	waitForUnlock(t, sup, job)
}

func TestSandboxedJobStopGraceReachesChild(t *testing.T) {
	requireSystemdUserScope(t)
	// A TERM that lands before the trap is installed either kills the job at its default
	// action or, before the inner env restores the default, is ignored and escalated after
	// the grace period. Stop only once the job reports its trap installed.
	script := `trap 'printf term > "$MARKER"; exit 0' TERM; printf ready > "$PWD/ready"; ` + untilStopped("", time.Second)
	job := sandboxedSupervisorJob(t, "sandbox-term", script)
	marker := filepath.Join(job.Sandbox.Workspace, "term-marker")
	ready := filepath.Join(job.Sandbox.Workspace, "ready")
	job.Sandbox.EnvAllow = append(job.Sandbox.EnvAllow, "MARKER")
	t.Setenv("MARKER", marker)
	sup := testSupervisor(t, job)
	if err := sup.Start(testContext(t), job.Name); err != nil {
		t.Fatalf("Start() = %v, want nil", err)
	}
	if !waitUntil(func() bool { return fileSize(ready) != 0 }) {
		t.Fatalf("job never reported its TERM trap installed (%s missing)", ready)
	}
	if err := sup.Stop(testContext(t), job.Name); err != nil {
		t.Fatalf("Stop() = %v, want nil", err)
	}
	if !fileHas(t, marker, "term") {
		// nosemgrep: go_filesystem_rule-fileread -- the path is the log of a job this test configured in a test folder
		body, err := os.ReadFile(job.LogPath)
		if err != nil {
			body = []byte(err.Error())
		}
		t.Fatalf("marker %s missing, want graceful TERM, log=%s", marker, body)
	}
}

func TestSandboxedJobCgroupMemoryMax(t *testing.T) {
	requireSystemdUserScope(t)
	job := sandboxedSupervisorJob(t, "sandbox-cgroup", untilStopped("", time.Second))
	sup := testSupervisor(t, job)
	if err := sup.Start(testContext(t), job.Name); err != nil {
		t.Fatalf("Start() = %v, want nil", err)
	}
	st := statusOne(t, sup, job.Name)
	cgroup, memoryMax, err := jobCgroupMemoryMax(st.PID)
	if err != nil {
		t.Skipf("cgroup memory.max unavailable: %v", err)
	}
	if unit := filepath.Base(cgroup); !strings.HasPrefix(unit, scopeNamePrefix) || !strings.HasSuffix(unit, ".scope") {
		t.Fatalf("cgroup = %q, want the job's own %s*.scope", cgroup, scopeNamePrefix)
	}
	if memoryMax != "268435456" {
		t.Fatalf("memory.max = %q, want 268435456", memoryMax)
	}
	if high := cgroupValue(t, cgroup, "memory.high"); high != "max" {
		t.Fatalf("memory.high = %q without a soft limit, want max", high)
	}
}

// TestSandboxedJobCgroupMemoryHigh: the soft limit of the job's config is the memory.high of
// the job's own scope.
func TestSandboxedJobCgroupMemoryHigh(t *testing.T) {
	requireSystemdUserScope(t)
	job := sandboxedSupervisorJob(t, "sandbox-soft", untilStopped("", time.Second))
	job.Sandbox.MemoryHigh = "128M"
	sup := testSupervisor(t, job)
	if err := sup.Start(testContext(t), job.Name); err != nil {
		t.Fatalf("Start() = %v, want nil", err)
	}
	cgroup, memoryMax, err := jobCgroupMemoryMax(statusOne(t, sup, job.Name).PID)
	if err != nil {
		t.Skipf("cgroup memory.max unavailable: %v", err)
	}
	if high := cgroupValue(t, cgroup, "memory.high"); high != "134217728" || memoryMax != "268435456" {
		t.Fatalf("memory.high = %q, memory.max = %q, want 134217728 and 268435456", high, memoryMax)
	}
}

func cgroupValue(t *testing.T, cgroup string, file string) string {
	t.Helper()
	// nosemgrep: go_filesystem_rule-fileread -- the path is a control group file of the child under test
	body, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", cgroup, file)) // #nosec G304 -- cgroup path comes from /proc for the child under test.
	if err != nil {
		t.Fatalf("ReadFile(%s of %s) = %v, want nil", file, cgroup, err)
	}
	return strings.TrimSpace(string(body))
}

// TestScopeArgumentsCarryTheSoftLimitOnlyWhenSet pins the argv: MemoryHigh appears between
// MemoryMax and CPUWeight when the job has a soft limit, and not at all otherwise.
func TestScopeArgumentsCarryTheSoftLimitOnlyWhenSet(t *testing.T) {
	sandbox := config.SandboxConfig{MemoryMax: "2G", CPUWeight: 100, TasksMax: 512}
	without := strings.Join(systemdRunArgs("/usr/bin/systemd-run", "x.scope", sandbox), " ")
	if strings.Contains(without, "MemoryHigh") || !strings.HasSuffix(without, "-p MemoryMax=2G -p CPUWeight=100 -p TasksMax=512 --") {
		t.Fatalf("systemd-run args without a soft limit = %q, want no MemoryHigh", without)
	}
	sandbox.MemoryHigh = "1536M"
	with := strings.Join(systemdRunArgs("/usr/bin/systemd-run", "x.scope", sandbox), " ")
	if !strings.HasSuffix(with, "-p MemoryMax=2G -p MemoryHigh=1536M -p CPUWeight=100 -p TasksMax=512 --") {
		t.Fatalf("systemd-run args with a soft limit = %q, want MemoryHigh=1536M after MemoryMax", with)
	}
	// The shim reads back what the supervisor hands it.
	job := testJob("handover", []string{"/bin/true"})
	job.Sandbox = config.SandboxConfig{Mode: "enforce", Workspace: t.TempDir(), Network: "none", MemoryMax: "2G", MemoryHigh: "1536M", CPUWeight: 100, TasksMax: 512}
	sup := testSupervisor(t, job)
	cmd := sup.shimCmd(testContext(t), job)
	cfg, err := parseShimArgs(cmd.Args[lastArgIndex(cmd.Args, "__job-shim"):])
	if err != nil || cfg.Sandbox.MemoryHigh != "1536M" || cfg.Sandbox.MemoryMax != "2G" {
		t.Fatalf("shim config = %+v, %v, want memory_high 1536M and memory_max 2G", cfg.Sandbox, err)
	}
}

// requireSystemdUserScope stops a test that needs a systemd user scope where there is none.
// The check is the shim's own: a process started the way the shim starts a job must end up
// in a scope of its own; systemd-run exiting 0 is no such proof. Under CI the scope is part
// of what the runner must provide, so its absence fails the test; elsewhere it skips.
func requireSystemdUserScope(t *testing.T) {
	t.Helper()
	latency, err := systemdUserScopeProbe(t)
	if err != nil {
		reportMissingScope(t, os.Getenv("CI") == "true", err)
		return
	}
	scopeFactsOnce.Do(func() {
		t.Logf("scope probe: %s; a job entered its scope %s after systemd-run started (the shim waits up to %s)", systemdVersion(t), latency.Round(time.Millisecond), scopeConfirmPolls*scopeConfirmInterval)
	})
}

var scopeFactsOnce sync.Once

// scopeStopper is the part of testing.T that reportMissingScope uses.
type scopeStopper interface {
	Helper()
	Skipf(format string, args ...any)
	Fatalf(format string, args ...any)
}

func reportMissingScope(tb scopeStopper, underCI bool, cause error) {
	tb.Helper()
	if underCI {
		tb.Fatalf("no systemd user scope under CI, want the runner to provide one: %v", cause)
		return
	}
	tb.Skipf("sandbox supervisor integration skipped: %v", cause)
}

// systemdUserScopeProbe starts a process through the production scope arguments and reports
// how long it took to appear in its scope, or why it did not.
func systemdUserScopeProbe(t *testing.T) (time.Duration, error) {
	t.Helper()
	rt03LookPath(t, "systemd-run")
	runner, err := resolveExecutable("systemd-run")
	if err != nil {
		t.Fatalf("resolveExecutable(systemd-run) = %v, want nil", err)
	}
	scope, err := newScopeName()
	if err != nil {
		t.Fatalf("newScopeName() = %v, want nil", err)
	}
	args := append(systemdRunArgs(runner, scope, config.SandboxConfig{MemoryMax: "64M", CPUWeight: 100, TasksMax: 16}), "/usr/bin/sleep", "30")
	var out bytes.Buffer
	// #nosec G204 -- fixed probe through the production scope arguments.
	// nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command -- a fixed sleep probe behind the production scope arguments
	cmd := exec.CommandContext(t.Context(), args[0], args[1:]...) // nosemgrep: go_subproc_rule-subproc -- a fixed sleep probe behind the production scope arguments
	cmd.Stdout, cmd.Stderr = &out, &out
	began := time.Now()
	if err = cmd.Start(); err != nil {
		return 0, fmt.Errorf("systemd-run did not start: %w", err)
	}
	confirmErr := confirmJobScope(cmd.Process.Pid, scope, runner)
	latency := time.Since(began)
	if err = cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("Kill(scope probe %d) = %v, want nil", cmd.Process.Pid, err)
	}
	if err = cmd.Wait(); err == nil && confirmErr == nil {
		t.Fatalf("Wait(killed scope probe) = nil, want its kill status")
	}
	if confirmErr != nil {
		own, cgroupErr := processCgroup(os.Getpid())
		if cgroupErr != nil {
			own = "unknown: " + cgroupErr.Error()
		}
		return 0, fmt.Errorf("no systemd user scope for a job started from cgroup %q: %w: %s", own, confirmErr, strings.TrimSpace(out.String()))
	}
	return latency, nil
}

// systemdVersion returns the first line of systemd-run --version, for the test log.
func systemdVersion(t *testing.T) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "systemd-run", "--version").Output()
	if err != nil {
		return "systemd version unknown: " + err.Error()
	}
	first, _, _ := strings.Cut(string(out), "\n")
	return first
}

func jobCgroupMemoryMax(pid int) (string, string, error) {
	cgroup, err := processCgroup(pid)
	if err != nil {
		return "", "", err
	}
	// nosemgrep: go_filesystem_rule-fileread -- the path is a control group file of the child under test
	body, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", cgroup, "memory.max")) // #nosec G304 -- cgroup path comes from /proc for the child under test.
	if err != nil {
		return cgroup, "", err
	}
	return cgroup, strings.TrimSpace(string(body)), nil
}

func sandboxedSupervisorJob(t *testing.T, name string, script string) config.JobConfig {
	t.Helper()
	workspace := t.TempDir()
	job := testJob(name, []string{"/usr/bin/bash", "-c", script})
	// testJob's log is one file per job name for the whole test process; a sandbox failure
	// message must show this test's output only.
	job.LogPath = filepath.Join(t.TempDir(), name+".log")
	job.Sandbox = config.SandboxConfig{Mode: "enforce", Workspace: workspace, Network: "none", MemoryMax: "256M", CPUWeight: 100, TasksMax: 128}
	job.Stop.GraceSeconds = 2
	return job
}
