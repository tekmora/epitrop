// SPDX-FileCopyrightText: 2026 lusoris <lusoris@pm.me>
// SPDX-License-Identifier: EUPL-1.2

package config

import (
	"os"
	"path/filepath"
	"strings"
)

// A validation shares directory lookups across logs, rotations and state files.
type logFoldTable struct {
	dirs    map[string]*logDir
	stat    func(string) os.FileInfo
	steps   map[string]logPathStep
	resolve func(string) logPathStep
}

// A depth-zero node holds an existing prefix or the name of a missing volume root.
// Each missing directory adds one name to its parent's depth.
type logDir struct {
	prefix os.FileInfo
	name   string
	parent *logDir
	depth  int
}

type foldedLogPath struct {
	dir  *logDir
	base string
}

func newLogFoldTable(stat func(string) os.FileInfo) *logFoldTable {
	return &logFoldTable{
		dirs: make(map[string]*logDir), stat: stat,
		steps: make(map[string]logPathStep), resolve: resolveLogPathStep,
	}
}

// Cache filesystem results only. Each walk spends its own link and step budgets.
func (folds *logFoldTable) step(candidate string) logPathStep {
	if step, ok := folds.steps[candidate]; ok {
		return step
	}
	step := folds.resolve(candidate)
	folds.steps[candidate] = step
	return step
}

// Only ancestors contribute file identity. A volume root has no final name.
func (folds *logFoldTable) foldLogPath(key string) foldedLogPath {
	key = filepath.Clean(key)
	dir := filepath.Dir(key)
	node := folds.directory(dir)
	if dir == key {
		return foldedLogPath{dir: node}
	}
	return foldedLogPath{dir: node, base: filepath.Base(key)}
}

func (folds *logFoldTable) directory(path string) *logDir {
	var pending *logDir
	node := folds.dirs[path]
	count := 0
	// Each step removes at least one byte or reaches a root.
	for bound := len(path); node == nil && count <= bound; count++ {
		info := folds.stat(path)
		parent := filepath.Dir(path)
		if info != nil || parent == path {
			node = &logDir{prefix: info, name: path}
			folds.dirs[path] = node
			break
		}
		// Stack the uncached paths in the nodes that will hold their names.
		pending = &logDir{name: path, parent: pending}
		path = parent
		node = folds.dirs[path]
	}
	for i := 0; i < count; i++ {
		child := pending
		path, pending = child.name, child.parent
		*child = logDir{name: filepath.Base(path), parent: node, depth: node.depth + 1}
		folds.dirs[path] = child
		node = child
	}
	return node
}

// Rule (B) compares missing names from the leaf up to the shared or existing prefix.
func sameFoldedLogPath(first, second foldedLogPath) bool {
	return strings.EqualFold(first.base, second.base) && sameLogDir(first.dir, second.dir)
}

func sameLogDir(a, b *logDir) bool {
	if a.depth != b.depth {
		return false
	}
	for depth := a.depth; depth > 0 && a != b; depth-- {
		if !strings.EqualFold(a.name, b.name) {
			return false
		}
		a, b = a.parent, b.parent
	}
	if a == b {
		return true
	}
	if a.prefix == nil && b.prefix == nil {
		return strings.EqualFold(a.name, b.name)
	}
	return sameExistingFile(a.prefix, b.prefix)
}

func (folds *logFoldTable) foldRotatedCandidates(open, entry string) []foldedLogPath {
	var out []foldedLogPath
	if base, ok := rotatedLogBase(open); ok {
		out = append(out, folds.foldLogPath(base))
	}
	if entry != open {
		if base, ok := rotatedLogBase(entry); ok {
			out = append(out, folds.foldLogPath(base))
		}
	}
	return out
}

func (folds *logFoldTable) foldRotatedVia(via []string) []rotatedLogVia {
	var out []rotatedLogVia
	for i := 0; i < len(via); i++ {
		if base, ok := rotatedLogBase(via[i]); ok {
			out = append(out, rotatedLogVia{walked: via[i], baseFold: folds.foldLogPath(base)})
		}
	}
	return out
}
