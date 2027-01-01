// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

//go:build linux

package supervisor

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestGuardOrphanWithoutReadyReader(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "child")
	ready := filepath.Join(dir, "ready")
	if err := unix.Mkfifo(ready, 0o600); err != nil {
		t.Fatal(err)
	}
	// A queued cleanup byte lets the grandchild exit as soon as it signals readiness.
	release := guardSyncFIFO(t, marker+".release")
	if _, err := release.WriteString("1"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// #nosec G204 -- the script is a constant; marker and ready are test paths
	// nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command -- the script is a constant; marker and ready are test paths
	cmd := exec.CommandContext(ctx, "/bin/bash", "-c", guardGrandchild, "grandchild", marker, "", ready)
	if err := cmd.Run(); err != nil {
		t.Fatalf("grandchild without ready reader: %v (context: %v)", err, ctx.Err())
	}
}

// Remove the marker in the first query before returning its deadline error.
// Only the fresh query needs to start the manager process.
func delayFirstScopeQuery(t *testing.T, dir string) {
	t.Helper()
	control := scopeControl
	queries := 0
	var first time.Time
	t.Cleanup(func() {
		scopeControl = control
		if queries != 2 {
			t.Errorf("manager queries = %d, want 2", queries)
		}
	})
	scopeControl = func(ctx context.Context, ctl string, args ...string) (string, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > scopeCleanupTimeout || args[0] != "list-units" {
			t.Fatalf("expected a bounded scope query, got %v", args)
		}
		queries++
		if queries == 1 {
			first = deadline
			if err := os.Remove(filepath.Join(dir, "live")); err != nil {
				t.Fatal(err)
			}
			<-ctx.Done()
			return "", ctx.Err()
		}
		if !deadline.After(first) || ctx.Err() != nil {
			t.Fatalf("second query reused expired deadline %v: %v", first, ctx.Err())
		}
		return control(ctx, ctl, args...)
	}
}

func TestSandboxScopeEndsWithShim(t *testing.T) {
	for _, network := range []string{"none", "egress", "proxy"} {
		for _, sig := range []unix.Signal{unix.SIGTERM, unix.SIGKILL} {
			t.Run(network+"/"+unix.SignalName(sig), func(t *testing.T) {
				checkScopeEndsWithShim(t, network, sig)
			})
		}
	}
}

func checkScopeEndsWithShim(t *testing.T, network string, sig unix.Signal) {
	t.Helper()
	job := sandboxedSupervisorJob(t, "guard-"+network, `printf ready > "$PWD/ready"; exec sleep 60`)
	job.Sandbox.Network = network
	if network == "proxy" {
		job.Sandbox.Destinations = []string{"gateway.example:443"}
	}
	requireSandboxToolchain(t, job.Sandbox)
	requireSystemdUserScope(t)
	sup := testSupervisor(t, job)
	if err := sup.Start(testContext(t), job.Name); err != nil {
		t.Fatal(err)
	}
	rec, ok := readJobRecord(sup.recordPath(job.Name))
	if !ok || !jobScopeName.MatchString(rec.Scope) {
		t.Fatalf("missing scope in record %+v", rec)
	}
	t.Cleanup(func() {
		if _, err := removeJobScope(context.Background(), rec.Scope); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	ready := filepath.Join(job.Sandbox.Workspace, "ready")
	if !waitUntil(func() bool { return fileSize(ready) > 0 }) {
		// nosemgrep: go_filesystem_rule-fileread -- the path is the log of a job this test configured in a test folder
		log, err := os.ReadFile(job.LogPath)
		t.Fatalf("job did not start, log %q (%v)", log, err)
	}
	group, err := processCgroup(rec.PID)
	if err != nil || !cgroupInScope(group, rec.Scope) {
		t.Fatalf("job cgroup = %q, %v, want %s", group, err, rec.Scope)
	}
	pids := scopePIDs(t, group, rec.PID)
	logGuardThreads(t, rec.PID)
	if err = guardedKill(rec.ShimPID, sig, unix.Kill); err != nil {
		t.Fatal(err)
	}
	checkScopeRemoved(t, group, rec.Scope, pids)
}

func scopePIDs(t *testing.T, group string, guard int) []int {
	t.Helper()
	fields := strings.Fields(cgroupValue(t, group, "cgroup.procs"))
	pids := make([]int, len(fields))
	for i := 0; i < len(fields); i++ {
		pid, err := strconv.Atoi(fields[i])
		if err != nil || pid <= 1 {
			t.Fatalf("unexpected scope pid %q", fields[i])
		}
		pids[i] = pid
	}
	if len(pids) < 3 || !slices.Contains(pids, guard) {
		t.Fatalf("scope pids = %v, want guard %d, bwrap and command", pids, guard)
	}
	t.Logf("scope %s pids %v", group, pids)
	return pids
}

func checkScopeRemoved(t *testing.T, group, unit string, pids []int) {
	t.Helper()
	if !waitUntil(func() bool {
		_, err := os.Stat(filepath.Join("/sys/fs/cgroup", group))
		return os.IsNotExist(err)
	}) {
		t.Fatalf("cgroup %s remains after shim exit", group)
	}
	for i := 0; i < len(pids); i++ {
		gone, err := processGone(pids[i])
		if err != nil || !gone {
			t.Errorf("scope pid %d remains after shim exit: %v", pids[i], err)
		}
	}
	ctl, err := resolveExecutable("systemctl")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err = waitScopeGone(ctx, ctl, unit); err != nil {
		t.Fatal(err)
	}
}
