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
	if err := l.prepareLogCreation(); err != nil {
		return nil, err
	}
	// Creating a directory can expose an existing file through a link or ..
	// #nosec G304 -- the configured log is checked by descriptor before use.
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_WRONLY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return openAppendLog(l.path)
	}
	if err != nil {
		return nil, fmt.Errorf("open log %s: %w", l.path, err)
	}
	return f, nil
}

func (l *rotatingLog) prepareLogCreation() error {
	state, err := os.Stat(l.stateDir)
	if err != nil {
		return fmt.Errorf("read previous job record directory %s: %w", l.stateDir, err)
	}
	err = l.checkLogDestination(state)
	if errors.Is(err, syscall.ENOTDIR) {
		return fmt.Errorf("cannot mkdir log dir: %w", err)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := l.createLogDirs(state); err != nil {
		return err
	}
	// The written path can still have a missing parent after cleaning.
	if err := l.checkLogDestination(state); err != nil {
		return fmt.Errorf("open log %s: %w", l.path, err)
	}
	return nil
}

// Only the open follows links before .. in the written path.
func (l *rotatingLog) createLogDirs(state os.FileInfo) error {
	dir := filepath.Dir(l.path)
	for i := len(filepath.VolumeName(dir)) + 1; i <= len(dir); i++ {
		if i < len(dir) && !os.IsPathSeparator(dir[i]) {
			continue
		}
		if err := l.createLogDir(dir[:i], state); err != nil {
			return err
		}
	}
	return nil
}

func (l *rotatingLog) createLogDir(path string, state os.FileInfo) error {
	info, err := os.Stat(path)
	if err == nil {
		if !info.IsDir() {
			return fmt.Errorf("mkdir log dir %s: %w", path, syscall.ENOTDIR)
		}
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
	if err := os.Mkdir(path, 0o750); err != nil {
		if info, statErr := os.Lstat(path); statErr == nil && info.IsDir() {
			return nil
		}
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
