// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

//go:build !linux

package supervisor

import (
	"context"
	"fmt"
	"os"
	"os/exec"
)

const guardStartTimeout = 0

// RunJobGuard requires Linux parent-death signals and a unified cgroup.
func RunJobGuard([]string) int {
	if _, err := fmt.Fprintln(os.Stderr, platformSupported()); err != nil {
		return 1
	}
	return 125
}

func clearPreviousScope(string) (string, error)  { return "", platformSupported() }
func (*jobProcess) finishScope() (string, error) { return "", platformSupported() }

func startScopedJob(*exec.Cmd, func() error) error                      { return platformSupported() }
func clearStoppedScope(context.Context, string, string) (string, error) { return "", nil }

func openScopeKill(int, string) (*os.File, error) { return nil, platformSupported() }
func killScope(*os.File) error                    { return platformSupported() }
