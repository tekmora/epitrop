//go:build linux

// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
//
// SPDX-License-Identifier: EUPL-1.2

package supervisor

import (
	"errors"
	"testing"

	"go.opentelemetry.io/otel/codes"

	"github.com/tekmora/epitrop/internal/telemetry"
	"github.com/tekmora/epitrop/internal/telemetry/telemetrytest"
)

func TestSupervisorTelemetryCallSite(t *testing.T) {
	rec := telemetrytest.Install(t)

	sup := testSupervisor(t, testJob("daemon", []string{"/bin/true"}))
	if err := sup.Start(testContext(t), "daemon"); err != nil {
		t.Fatalf("Start() = %v, want nil", err)
	}
	if err := sup.Stop(testContext(t), "daemon"); err != nil {
		t.Fatalf("Stop() = %v, want nil", err)
	}

	spans := rec.Spans()
	found := false
	for _, s := range spans {
		if s.Name == "supervisor.job.start" {
			if val, ok := rec.SpanAttr(s, "epitrop.job"); ok && val == "daemon" {
				found = true
				break
			}
		}
	}
	if !found {
		t.Errorf("supervisor.job.start span with epitrop.job=daemon not found in %v", spans)
	}

	if val := rec.Value(t, telemetry.MetricJobRunsTotal, "outcome", "started"); val != 1 {
		t.Errorf("job runs started outcome = %d, want 1", val)
	}
}

func TestStartOnceBusyLockSpan(t *testing.T) {
	sup := testSupervisor(t, testJob("busy", longJobCommand(t)))
	if err := sup.Start(testContext(t), "busy"); err != nil {
		t.Fatal(err)
	}
	rec := telemetrytest.Install(t)
	if err := sup.Start(testContext(t), "busy"); err != nil {
		t.Fatal(err)
	}
	if err := sup.StartOnce(testContext(t), "busy"); !errors.Is(err, ErrRunning) {
		t.Fatalf("StartOnce = %v, want ErrRunning", err)
	}
	if starts := countEvents(t, sup.cfg.EventLog.Dir, "job.started"); starts != 1 {
		t.Fatalf("job.started = %d, want 1", starts)
	}
	count := 0
	for _, span := range rec.Spans() {
		if span.Name == "supervisor.job.start" {
			count++
			if span.Status.Code == codes.Error || len(span.Events) != 0 {
				t.Errorf("busy start recorded an error: %v, %v", span.Status, span.Events)
			}
		}
	}
	if count != 2 {
		t.Fatalf("start spans = %d, want 2", count)
	}
}

func TestStartBusyWithoutShimSpan(t *testing.T) {
	sup := supervisorWithBusyLock(t)
	rec := telemetrytest.Install(t)
	if err := sup.StartOnce(testContext(t), "daemon"); !errors.Is(err, ErrBusy) {
		t.Errorf("StartOnce = %v, want ErrBusy", err)
	}
	spans := rec.Spans()
	if len(spans) != 1 || spans[0].Name != "supervisor.job.start" || spans[0].Status.Code != codes.Error || len(spans[0].Events) == 0 {
		t.Errorf("want one failed start span with a recorded error, got %v", spans)
	}
	if got := rec.Value(t, telemetry.MetricJobRunsTotal, "outcome", "failed"); got != 1 {
		t.Errorf("failed starts = %d, want 1", got)
	}
}
