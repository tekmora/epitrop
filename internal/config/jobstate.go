// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

package config

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// JobRecordPath names the run record published by the job shim.
func (log EventLogConfig) JobRecordPath(name string) string {
	return filepath.Join(log.Dir, "jobs", name+".json")
}

// JobLockPath names the lock held for the lifetime of the job.
func (log EventLogConfig) JobLockPath(name string) string {
	return filepath.Join(log.Dir, "jobs", name+".lock")
}

var foldedJobNamePattern = regexp.MustCompile("(?i)" + routeNamePattern.String())

// IsJobStateName reports whether a file could hold a job record or lock, ignoring case.
func IsJobStateName(name string) bool {
	job, ext, ok := strings.Cut(name, ".")
	return ok && (strings.EqualFold(ext, "json") || strings.EqualFold(ext, "lock")) && foldedJobNamePattern.MatchString(job)
}

type jobStateRecord struct {
	name, kind, path string
	record           jobLogRecord
}

func (folds *logFoldTable) buildJobStateRecords(jobs []JobConfig, eventLog EventLogConfig) ([]jobStateRecord, error) {
	states := make([]jobStateRecord, 0, 2*len(jobs))
	if len(jobs) == 0 {
		return states, nil
	}
	dir, err := unresolvedAbs(filepath.Dir(eventLog.JobRecordPath(jobs[0].Name)))
	if err != nil {
		return nil, fmt.Errorf("config: job %q record: %w", jobs[0].Name, err)
	}
	parent := walkAbsoluteLogPath(dir, folds.step)
	// Every state file has this prefix. Check its rotated names with the
	// first record, then resume at the leaf with the same remaining budgets.
	for i := range jobs {
		name := jobs[i].Name
		for _, file := range [...]jobStateRecord{
			{name: name, kind: "record", path: eventLog.JobRecordPath(name)},
			{name: name, kind: "lock", path: eventLog.JobLockPath(name)},
		} {
			base := filepath.Base(file.path)
			open := parent.walk([]string{base}, folds.step)
			if err := open.limitError(); err != nil {
				return states, fmt.Errorf("config: job %q %s: %w", name, file.kind, err)
			}
			file.record = folds.logRecord(open.key, filepath.Join(parent.key, base), open.walked)
			parent.walked = nil
			states = append(states, file)
		}
	}
	return states, nil
}

func conflictingJobLog(state jobLogRecord, logs []jobLogRecord) (int, bool) {
	if j, ok := duplicateJobLogOpen(state, logs); ok {
		return j, true
	}
	for j := 0; j < len(logs); j++ {
		// A state symlink reserves its own name as well as its target.
		if state.entry != state.open && sameFoldedLogPath(logs[j].openFold, state.entryFold) {
			return j, true
		}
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

func validateReservedLogNames(jobs []JobConfig, records []jobLogRecord, dir *logDir) error {
	for i := range records {
		if name := records[i].reservedName(dir); name != "" {
			return fmt.Errorf("config: jobs/%d/log_path: job %q log %q uses reserved job state name %q", i, jobs[i].Name, jobs[i].LogPath, name)
		}
	}
	return nil
}

func (rec *jobLogRecord) reservedName(dir *logDir) string {
	for _, paths := range [...][]foldedLogPath{{rec.openFold, rec.entryFold}, rec.dirs} {
		for _, path := range paths {
			if IsJobStateName(path.base) && sameLogDir(path.dir, dir) {
				return path.base
			}
		}
	}
	return ""
}
