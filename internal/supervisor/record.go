// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
//
// SPDX-License-Identifier: EUPL-1.2

package supervisor

import (
	"encoding/json"
	"os"
)

type jobRecord struct {
	Name      string `json:"name"`
	PID       int    `json:"pid"`
	ShimPID   int    `json:"shim_pid"`
	StartedAt string `json:"started_at"`
	LogPath   string `json:"log_path"`
	Scope     string `json:"scope,omitempty"`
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
	var rec jobRecord
	if err = json.Unmarshal(body, &rec); err != nil {
		return jobRecord{}, err
	}
	return rec, nil
}
