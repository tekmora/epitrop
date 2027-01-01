// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

//go:build linux

package supervisor_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/tekmora/epitrop/internal/slot"
	"github.com/tekmora/epitrop/internal/supervisor"
)

func TestGuardLostAckSlotStartOnce(t *testing.T) {
	sup, job, path := supervisor.GuardWithLostAck(t)
	run := slot.NewSupervised(sup, job, time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	// Only ErrNotStarted sends the runner down the OutcomeRefused path.
	if err := run.Start(ctx); err != nil {
		t.Fatalf("slot start = %v, want nil", err)
	}
	end, err := run.Wait(ctx)
	if err != nil || !end.Recorded || end.Code == nil || *end.Code != 125 {
		t.Fatalf("slot end = %+v, %v, want recorded guard failure", end, err)
	}
	marker, err := os.ReadFile(path) // #nosec G304 -- path is the marker file of this test
	if err != nil || string(marker) != "done" {
		t.Fatalf("child work = %q, %v", marker, err)
	}
}
