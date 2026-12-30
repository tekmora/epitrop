// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

package supervisor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/tekmora/epitrop/internal/config"
)

// Keep the trailing separator. Cleaning a path like link/../job.json would
// climb from the link's parent instead of from its target.
func splitLogPath(path string) (dir, name string) {
	dir, name = filepath.Split(path)
	if dir == "" {
		dir = "." + string(filepath.Separator)
	}
	return dir, name
}

func (l *rotatingLog) stateConflict(name string) error {
	return fmt.Errorf("conflicts with job state file %s%s; choose another log_path", l.stateDir, name)
}

// Check every reopen too. A link can change while the log is closed for rotation.
func (l *rotatingLog) checkLogFile(log os.FileInfo) error {
	entries, err := os.ReadDir(l.stateDir)
	if err != nil {
		return fmt.Errorf("read previous job record directory %s: %w", l.stateDir, err)
	}
	for _, entry := range entries {
		if !config.IsJobStateName(entry.Name()) {
			continue
		}
		state, err := os.Stat(l.stateDir + entry.Name())
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("stat job state file: %w", err)
		}
		if os.SameFile(log, state) {
			return l.stateConflict(entry.Name())
		}
	}
	return nil
}

func (l *rotatingLog) openLogFile() (*os.File, error) {
	// #nosec G304 -- the configured log is checked by descriptor before use.
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_WRONLY, 0)
	if err == nil {
		return f, nil
	}
	if errors.Is(err, syscall.ENOTDIR) {
		return nil, fmt.Errorf("cannot mkdir log dir: %w", err)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := l.prepareLogCreation(); err != nil {
		return nil, err
	}
	return openAppendLog(l.path)
}

func (l *rotatingLog) prepareLogCreation() error {
	state, err := os.Stat(l.stateDir)
	if err != nil {
		return fmt.Errorf("read previous job record directory %s: %w", l.stateDir, err)
	}
	err = l.checkLogDestination(state)
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := l.createLogDirs(state); err != nil {
		return err
	}
	// Creating a missing component can make a later .. reach the state directory.
	return l.checkLogDestination(state)
}

// Create one directory at a time. A path with a missing part can lead back
// into the state directory, where a directory must not take a record's name.
func (l *rotatingLog) createLogDirs(state os.FileInfo) error {
	for i := len(filepath.VolumeName(l.path)) + 1; i < len(l.path); i++ {
		if !os.IsPathSeparator(l.path[i]) {
			continue
		}
		if err := l.createLogDir(l.path[:i], state); err != nil {
			return err
		}
	}
	return nil
}

func (l *rotatingLog) createLogDir(path string, state os.FileInfo) error {
	_, err := os.Stat(path)
	if err == nil {
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("mkdir log dir: %w", err)
	}
	dir, name := splitLogPath(path)
	parent, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("mkdir log dir %s: %w", path, err)
	}
	if os.SameFile(parent, state) && config.IsJobStateName(name) {
		return l.stateConflict(name)
	}
	if err := os.Mkdir(path, 0o750); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("mkdir log dir: %w", err)
	}
	return nil
}

// The kernel resolves the parent, including mounts and /proc links. Only
// a dangling final link needs another step. A missing parent is reported to the caller.
func (l *rotatingLog) checkLogDestination(state os.FileInfo) error {
	const maxLinks = 40
	path := l.path
	for hops := 0; hops <= maxLinks; hops++ {
		dir, name := splitLogPath(path)
		parent, err := os.Stat(dir)
		if err != nil {
			return err
		}
		if os.SameFile(parent, state) && config.IsJobStateName(name) {
			return l.stateConflict(name)
		}
		target, err := logLinkTarget(path)
		if err != nil || target == "" {
			return err
		}
		if filepath.IsAbs(target) {
			path = target
		} else {
			path = dir + target
		}
	}
	return fmt.Errorf("more than %d symbolic links", maxLinks)
}

// Creating a parent can expose an existing file. Reopen checks its descriptor.
func logLinkTarget(path string) (string, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return "", err
	}
	return os.Readlink(path)
}
