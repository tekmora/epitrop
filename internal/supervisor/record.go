// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
//
// SPDX-License-Identifier: EUPL-1.2

package supervisor

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/tekmora/epitrop/internal/config"
	"github.com/tekmora/epitrop/internal/eventlog"
)

type jobRecord struct {
	Name           string `json:"name"`
	PID            int    `json:"pid"`
	ShimPID        int    `json:"shim_pid"`
	ShimStartTicks string `json:"shim_start_ticks,omitempty"`
	StartedAt      string `json:"started_at"`
	LogPath        string `json:"log_path"`
	Scope          string `json:"scope"`
	scopeRecorded  bool
}

const maxJobRecordBytes = eventlog.MaxRecordBytes

var jobRecordReadFile = readJobRecordFile

func readJobRecordFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("job record is not a regular file")
	}
	f, err := os.Open(path) // #nosec G304 -- path is derived from configured state dir plus checked job name.
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(io.LimitReader(f, maxJobRecordBytes+1))
	if err = errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	if len(body) > maxJobRecordBytes {
		return nil, fmt.Errorf("job record exceeds %d bytes", maxJobRecordBytes)
	}
	return body, nil
}

func readJobRecord(path string) (jobRecord, bool) {
	rec, err := loadJobRecord(path)
	return rec, err == nil
}

// A start must distinguish a missing record from one it cannot check.
func loadJobRecord(path string) (jobRecord, error) {
	body, err := jobRecordReadFile(path)
	if err != nil {
		return jobRecord{}, err
	}
	rec, err := decodeJobRecord(body)
	if err != nil {
		return jobRecord{}, err
	}
	name := strings.TrimSuffix(filepath.Base(path), ".json")
	if rec.Name == "" || rec.Name != name {
		return jobRecord{}, fmt.Errorf("record belongs to another job %q, expected %q", rec.Name, name)
	}
	return rec, nil
}

func decodeJobRecord(body []byte) (jobRecord, error) {
	// Only records written before the guard lack a scope key. An explicit
	// empty string identifies a bare job, even if its pid has been reused.
	var wire struct {
		jobRecord
		Scope          json.RawMessage `json:"scope"`
		ShimStartTicks json.RawMessage `json:"shim_start_ticks"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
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
		if err := json.Unmarshal(wire.Scope, &rec.Scope); err != nil {
			return jobRecord{}, err
		}
	}
	if wire.ShimStartTicks != nil {
		if err := json.Unmarshal(wire.ShimStartTicks, &rec.ShimStartTicks); err != nil {
			return jobRecord{}, err
		}
		if rec.ShimStartTicks == "" {
			return jobRecord{}, errors.New("empty shim start time")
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

// Cleanup keeps the lock after collection. A bare child can still be
// running after leaving its group, so check parentage alone here.
func staleChild(status JobStatus, target jobSignalTarget) bool {
	return status.Stale && validateSignalParent(target) == nil
}

func (s *Supervisor) recordTarget(name string, rec jobRecord) jobSignalTarget {
	return jobSignalTarget{Name: name, PID: rec.PID, ShimPID: rec.ShimPID, Since: rec.StartedAt,
		RecordPath: s.recordPath(name), LockPath: s.lockPath(name), Scope: rec.Scope, ShimStartTicks: rec.ShimStartTicks}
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
	return ok && target.matches(rec)
}

func (target jobSignalTarget) replaced() bool {
	rec, ok := readJobRecord(target.RecordPath)
	return ok && !target.matches(rec)
}

func (target jobSignalTarget) matches(rec jobRecord) bool {
	return rec.PID == target.PID && rec.ShimPID == target.ShimPID && rec.StartedAt == target.Since &&
		rec.Scope == target.Scope && rec.ShimStartTicks == target.ShimStartTicks
}

// The append can wait behind another writer while a shim exits and
// its successor publishes a new record.
func (s *Supervisor) sameLiveStart(status JobStatus, validate func(jobSignalTarget) error) bool {
	rec, ok := readJobRecord(s.recordPath(status.Name))
	target := s.recordTarget(status.Name, rec)
	return ok && target.PID == status.PID && target.ShimPID == status.ShimPID && target.Since == status.Since && validate(target) == nil
}
