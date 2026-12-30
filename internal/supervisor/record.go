// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
//
// SPDX-License-Identifier: EUPL-1.2

package supervisor

import (
	"encoding/json"
	"errors"
	"os"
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
