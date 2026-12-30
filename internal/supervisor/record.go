// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
//
// SPDX-License-Identifier: EUPL-1.2

package supervisor

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/tekmora/epitrop/internal/config"
	"github.com/tekmora/epitrop/internal/eventlog"
)

type jobRecord struct {
	Name          string `json:"name"`
	PID           int    `json:"pid"`
	ShimPID       int    `json:"shim_pid"`
	StartedAt     string `json:"started_at"`
	LogPath       string `json:"log_path"`
	Scope         string `json:"scope"`
	scopeRecorded bool
}

var jobRecordReadFile = os.ReadFile

func readJobRecord(path string) (jobRecord, bool) {
	rec, err := loadJobRecord(path)
	return rec, err == nil
}

// A start must distinguish a missing record from one it cannot check.
func loadJobRecord(path string) (jobRecord, error) {
	body, err := jobRecordReadFile(path) // #nosec G304 -- path is derived from configured state dir plus checked job name.
	if err != nil {
		return jobRecord{}, err
	}
	// Only records written before the guard lack a scope key. An explicit
	// empty string identifies a bare job, even if its pid has been reused.
	var wire struct {
		jobRecord
		Scope json.RawMessage `json:"scope"`
	}
	if err = json.Unmarshal(body, &wire); err != nil {
		return jobRecord{}, err
	}
	rec := wire.jobRecord
	if wire.Scope == nil && rec.PID <= 1 {
		return jobRecord{}, errors.New("legacy job record requires a pid above 1")
	}
	if wire.Scope != nil {
		rec.scopeRecorded = true
		if string(wire.Scope) == "null" {
			return jobRecord{}, errors.New("null job scope")
		}
		if err = json.Unmarshal(wire.Scope, &rec.Scope); err != nil {
			return jobRecord{}, err
		}
	}
	return rec, nil
}

// A new shim holds the lock while clearing the previous scope. Keep the
// job busy, but report no run details until its own shim is identifiable.
func (s *Supervisor) statusAndTarget(job config.JobConfig, replayed eventlog.Job) (JobStatus, jobSignalTarget) {
	status := JobStatus{Name: job.Name, State: StateRunning, Restarts: replayed.Restarts, Sandbox: "unknown"}
	rec, ok := readJobRecord(s.recordPath(job.Name))
	if ok {
		target := s.recordTarget(job.Name, rec)
		if validateSignalShim(target) == nil {
			status.PID, status.ShimPID, status.Since = rec.PID, rec.ShimPID, rec.StartedAt
			status.Sandbox = runningSandbox(rec, replayed)
			s.checkHeartbeat(job, rec, &status)
			return status, target
		}
	}
	if held, err := s.isRunning(job); err == nil && held {
		return status, jobSignalTarget{}
	}
	status.State, status.Sandbox = StateDead, sandboxStatus(job.Sandbox)
	if replayed.State == string(StateStopped) {
		status.State = StateStopped
	}
	return status, jobSignalTarget{}
}

func (s *Supervisor) recordTarget(name string, rec jobRecord) jobSignalTarget {
	return jobSignalTarget{Name: name, PID: rec.PID, ShimPID: rec.ShimPID, Since: rec.StartedAt,
		RecordPath: s.recordPath(name), LockPath: s.lockPath(name), Scope: rec.Scope}
}

func (s *Supervisor) signalTarget(job config.JobConfig) (jobSignalTarget, error) {
	rec, ok := readJobRecord(s.recordPath(job.Name))
	if !ok {
		return jobSignalTarget{}, fmt.Errorf("supervisor: record %s: missing or invalid", s.recordPath(job.Name))
	}
	return s.recordTarget(job.Name, rec), nil
}

func (target jobSignalTarget) current() bool {
	rec, ok := readJobRecord(target.RecordPath)
	return ok && rec.PID == target.PID && rec.ShimPID == target.ShimPID && rec.StartedAt == target.Since && rec.Scope == target.Scope
}

// The append can wait behind another writer while a shim exits and
// its successor publishes a new record.
func (s *Supervisor) sameLiveStart(job config.JobConfig, status JobStatus) bool {
	target, err := s.signalTarget(job)
	return err == nil && target.PID == status.PID && target.ShimPID == status.ShimPID &&
		target.Since == status.Since && validateSignalShim(target) == nil
}
