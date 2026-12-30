// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

package config

import (
	"fmt"
	"path/filepath"
)

// JobRecordPath names the run record published by the job shim.
func (log EventLogConfig) JobRecordPath(name string) string {
	return filepath.Join(log.Dir, "jobs", name+".json")
}

// JobLockPath names the lock held for the lifetime of the job.
func (log EventLogConfig) JobLockPath(name string) string {
	return filepath.Join(log.Dir, "jobs", name+".lock")
}

func validateJobStatePaths(jobs []JobConfig, logs []jobLogRecord, eventLog EventLogConfig) error {
	for i := 0; i < len(jobs); i++ {
		name := jobs[i].Name
		for _, file := range [...]struct{ kind, path string }{
			{"record", eventLog.JobRecordPath(name)}, {"lock", eventLog.JobLockPath(name)},
		} {
			state, err := buildJobLogRecord(file.path, false)
			if err != nil {
				return fmt.Errorf("config: job %q %s: %w", name, file.kind, err)
			}
			if j, ok := conflictingJobLog(state, logs); ok {
				return fmt.Errorf("config: jobs/%d/log_path: job %q log %q or its rotations conflict with job %q %s %q", j, jobs[j].Name, jobs[j].LogPath, name, file.kind, file.path)
			}
		}
	}
	return nil
}

func conflictingJobLog(state jobLogRecord, logs []jobLogRecord) (int, bool) {
	if j, ok := duplicateJobLogOpen(state, logs); ok {
		return j, true
	}
	for j := 0; j < len(logs); j++ {
		for _, dir := range logs[j].dirs {
			if sameFoldedLogPath(dir, state.entryFold) || sameFoldedLogPath(dir, state.openFold) {
				return j, true
			}
		}
	}
	// The walk lists every name the state path steps through, its target included.
	// Rotation renames or removes backup entries without opening their targets.
	_, j, ok := rotatedLogViaOwner(state.rotVia, logs)
	return j, ok
}
