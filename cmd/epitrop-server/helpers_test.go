//go:build linux

// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

package main

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/tekmora/epitrop/internal/egressproxy"
	"github.com/tekmora/epitrop/internal/supervisor"
)

func TestHelperHandlesGuard(t *testing.T) {
	if code, handled := helper([]string{supervisor.GuardCommand, "--bad"}); !handled || code != 125 {
		t.Fatalf("guard = %d, handled=%t, want 125 and handled", code, handled)
	}
}

// Either executable can be the shim. Exercise the actual re-exec entry points.
func TestShimBinariesDispatchAllHelpers(t *testing.T) {
	cli := filepath.Join(t.TempDir(), "epitropctl")
	ctx, cancel := context.WithTimeout(t.Context(), serverBuildTimeout)
	defer cancel()
	// #nosec G204 -- fixed go build; only the output path in t.TempDir varies
	build := exec.CommandContext(ctx, "go", "build", "-o", cli, "../epitropctl")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v, %s", err, out)
	}
	for _, bin := range []string{buildServer(t), cli} {
		for _, tc := range []struct {
			arg, diagnostic string
			code            int
		}{
			{jobShimCommand, "job-shim:", 2},
			{supervisor.GuardCommand, "job guard:", 125},
			{egressproxy.RelayCommand, "egress relay:", egressproxy.RelayFailed},
		} {
			// #nosec G204 -- bin is one of the two binaries this test built; the arguments are constants
			// nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command -- bin is a program this test built; the argument is a constant
			cmd := exec.CommandContext(testContext(t), bin, tc.arg) // nosemgrep: go_subproc_rule-subproc -- bin is a program this test built; the argument is a constant
			out, err := cmd.CombinedOutput()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.code || !bytes.Contains(out, []byte(tc.diagnostic)) {
				t.Errorf("%s %s: %v, %q, want %d reporting %q", bin, tc.arg, err, out, tc.code, tc.diagnostic)
			}
		}
	}
}
