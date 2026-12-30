package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// MaxLogBackupIndex is the highest rotated index the job shim creates or prunes.
const MaxLogBackupIndex = MaxLogKeepFiles + 1

const (
	maxLogPathResolveSteps = 4096
	maxLogPathLinkHops     = 40
)

type rotatedLogVia struct {
	walked   string
	baseFold foldedLogPath
}

type existingLogFile struct {
	path string
	info os.FileInfo
}

type jobLogRecord struct {
	open         string
	entry        string
	openInfo     os.FileInfo
	openFold     foldedLogPath
	entryFold    foldedLogPath
	dirs         []foldedLogPath
	rotBases     []foldedLogPath
	rotVia       []rotatedLogVia
	rotatedFiles []existingLogFile
}

// validateJobNamesAndLogPaths checks job names and reserves records and locks before launch.
func validateJobNamesAndLogPaths(jobs []JobConfig, eventLog EventLogConfig) error {
	if err := validateJobNames(jobs); err != nil {
		return err
	}
	return validateJobLogPaths(jobs, eventLog)
}

// validateJobLogPaths resolves each job's log_path through symlinks in order,
// so on Unix a .. after a symlink climbs from the link target, as the shim's
// open does (on Windows .. is already gone after normalization). A symlink
// whose target does not exist yet is followed to its target, because the shim's
// O_CREATE open creates that target; at most 40 links are followed, the Linux
// limit for one path. A missing component is kept so a later .. can return
// to an existing directory. Two paths name one file when (A) os.Stat succeeds on both
// and os.SameFile reports one file (hard links, and existing case aliases on a
// case-folding volume), or (B) walking up from filepath.Dir reaches deepest
// existing prefixes that satisfy os.SameFile (or, when neither path has an
// existing ancestor, volume roots that match under strings.EqualFold) and the
// remaining missing directories and base name match one by one under
// strings.EqualFold; (B) applies on every volume, refusing case-only names on a
// case-sensitive volume too, because the case rule of a volume holding a
// missing file is not known at load. Names differing only by Unicode
// normalization (APFS) or full case folding ("ß" vs "SS"), and aliases created
// after load, are not refused. Job i is refused when its open target matches an
// earlier job's open target under (A) or (B), when rotatedLogBase of its open,
// entry, or walked via paths matches any job's entry under (B), or when its
// existing open target matches an existing entry.1 to entry.101 of any job
// under (A).
func validateJobLogPaths(jobs []JobConfig, eventLog EventLogConfig) error {
	return newLogFoldTable(statExisting).validateJobLogPaths(jobs, eventLog)
}

func (folds *logFoldTable) validateJobLogPaths(jobs []JobConfig, eventLog EventLogConfig) error {
	states, stateErr := folds.buildJobStateRecords(jobs, eventLog)
	records := make([]jobLogRecord, 0, len(jobs))
	for i := 0; i < len(jobs); i++ {
		rec, err := folds.buildJobLogRecord(jobs[i].LogPath, len(states) != 0)
		if err != nil {
			return fmt.Errorf("config: jobs/%d/log_path: %w", i, err)
		}
		if first, ok := duplicateJobLogOpen(rec, records); ok {
			return fmt.Errorf("config: jobs/%d/log_path: %q names the same file as jobs/%d (%q)", i, jobs[i].LogPath, first, jobs[first].LogPath)
		}
		records = append(records, rec)
	}
	for _, state := range states {
		if j, ok := conflictingJobLog(state.record, records); ok {
			return fmt.Errorf("config: jobs/%d/log_path: job %q log %q or its rotations conflict with job %q %s %q", j, jobs[j].Name, jobs[j].LogPath, state.name, state.kind, state.path)
		}
	}
	// Log errors and conflicts with earlier state files take precedence.
	if stateErr != nil {
		return stateErr
	}
	if len(states) != 0 {
		if err := validateReservedLogNames(jobs, records, states[0].record.entryFold.dir); err != nil {
			return err
		}
	}
	return validateJobLogRotatedNames(jobs, records)
}

func (folds *logFoldTable) buildJobLogRecord(path string, collectDirs bool) (jobLogRecord, error) {
	open, entry, via, err := folds.jobLogKeys(path)
	if err != nil {
		return jobLogRecord{}, err
	}
	rec := folds.logRecord(open, entry, via)
	rec.rotBases = folds.foldRotatedCandidates(open, entry)
	if collectDirs {
		rec.dirs, err = folds.jobLogDirs(path, via)
	}
	return rec, err
}

func (folds *logFoldTable) logRecord(open, entry string, via []string) jobLogRecord {
	openFold := folds.foldLogPath(open)
	entryFold := openFold
	if entry != open {
		entryFold = folds.foldLogPath(entry)
	}
	return jobLogRecord{
		open:      open,
		entry:     entry,
		openInfo:  statExisting(open),
		openFold:  openFold,
		entryFold: entryFold,
		rotVia:    folds.foldRotatedVia(via),
	}
}

// A link before .. can send the open outside the cleaned directory.
func (folds *logFoldTable) jobLogDirs(path string, via []string) ([]foldedLogPath, error) {
	dir, err := unresolvedAbs(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	mkdir := walkAbsoluteLogPath(dir, folds.step)
	if err := mkdir.limitError(); err != nil {
		return nil, err
	}
	openDirs := via[:max(0, len(via)-1)]
	seen := make(map[string]bool)
	var dirs []foldedLogPath
	for _, walk := range [...][]string{openDirs, mkdir.walked} {
		for _, name := range walk {
			if seen[name] {
				continue
			}
			seen[name] = true
			dirs = append(dirs, folds.foldLogPath(name))
		}
	}
	return dirs, nil
}

func duplicateJobLogOpen(rec jobLogRecord, earlier []jobLogRecord) (int, bool) {
	for j := 0; j < len(earlier); j++ {
		if sameExistingFile(rec.openInfo, earlier[j].openInfo) || sameFoldedLogPath(rec.openFold, earlier[j].openFold) {
			return j, true
		}
	}
	return 0, false
}

// validateJobLogRotatedNames refuses any job whose open target, directory
// entry, or resolution walk hits a rotated name or existing rotated file of any job.
func validateJobLogRotatedNames(jobs []JobConfig, records []jobLogRecord) error {
	populateExistingRotatedFiles(records)
	for i := 0; i < len(records); i++ {
		if j, ok := rotatedLogOwner(records[i], records); ok {
			return fmt.Errorf("config: jobs/%d/log_path: %q is a rotated name of jobs/%d (%q)", i, jobs[i].LogPath, j, jobs[j].LogPath)
		}
		if walked, j, ok := rotatedLogViaOwner(records[i].rotVia, records); ok {
			return fmt.Errorf("config: jobs/%d/log_path: %q passes through %q, a rotated name of jobs/%d (%q)", i, jobs[i].LogPath, walked, j, jobs[j].LogPath)
		}
		if rotPath, j, ok := rotatedLogFileOwner(records[i].openInfo, records); ok {
			return fmt.Errorf("config: jobs/%d/log_path: %q names the same file as %q, a rotated name of jobs/%d (%q)", i, jobs[i].LogPath, rotPath, j, jobs[j].LogPath)
		}
	}
	return nil
}

func populateExistingRotatedFiles(records []jobLogRecord) {
	if !anyOpenFileExists(records) {
		return
	}
	for i := 0; i < len(records); i++ {
		records[i].rotatedFiles = existingRotatedLogFiles(records[i].entry)
	}
}

func anyOpenFileExists(records []jobLogRecord) bool {
	for i := 0; i < len(records); i++ {
		if records[i].openInfo != nil {
			return true
		}
	}
	return false
}

func existingRotatedLogFiles(entry string) []existingLogFile {
	var found []existingLogFile
	for n := 1; n <= MaxLogBackupIndex; n++ {
		rotPath := entry + "." + strconv.Itoa(n)
		if info := statExisting(rotPath); info != nil {
			found = append(found, existingLogFile{path: rotPath, info: info})
		}
	}
	return found
}

// rotatedLogOwner checks open and entry rotated bases against every job's entry under (B).
func rotatedLogOwner(rec jobLogRecord, records []jobLogRecord) (int, bool) {
	for k := 0; k < len(rec.rotBases); k++ {
		if owner, ok := matchEntryFold(rec.rotBases[k], records); ok {
			return owner, true
		}
	}
	return 0, false
}

// rotatedLogViaOwner checks each rotated path the open walk stepped through against every job's entry under (B).
func rotatedLogViaOwner(rotVia []rotatedLogVia, records []jobLogRecord) (string, int, bool) {
	for k := 0; k < len(rotVia); k++ {
		if owner, ok := matchEntryFold(rotVia[k].baseFold, records); ok {
			return rotVia[k].walked, owner, true
		}
	}
	return "", 0, false
}

func matchEntryFold(candidate foldedLogPath, records []jobLogRecord) (int, bool) {
	for j := 0; j < len(records); j++ {
		if sameFoldedLogPath(candidate, records[j].entryFold) {
			return j, true
		}
	}
	return 0, false
}

func rotatedLogFileOwner(openInfo os.FileInfo, records []jobLogRecord) (string, int, bool) {
	if openInfo == nil {
		return "", 0, false
	}
	for j := 0; j < len(records); j++ {
		if rotPath, ok := matchExistingRotatedFile(openInfo, records[j].rotatedFiles); ok {
			return rotPath, j, true
		}
	}
	return "", 0, false
}

func matchExistingRotatedFile(openInfo os.FileInfo, files []existingLogFile) (string, bool) {
	for k := 0; k < len(files); k++ {
		if sameExistingFile(openInfo, files[k].info) {
			return files[k].path, true
		}
	}
	return "", false
}

func statExisting(path string) os.FileInfo {
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	return info
}

// sameExistingFile checks rule (A): both paths exist and os.SameFile reports one file.
func sameExistingFile(first, second os.FileInfo) bool {
	return first != nil && second != nil && os.SameFile(first, second)
}

// jobLogKeys returns open, the file the shim's open writes, entry, the
// directory entry its rotation renames, so a log_path that is itself a symlink
// keeps its own name as entry, and via, the paths the open walk steps through.
// A base of "", "." or ".." needs no special case, because the join cleans it
// to the key the open resolves.
func (folds *logFoldTable) jobLogKeys(path string) (string, string, []string, error) {
	abs, err := unresolvedAbs(path)
	if err != nil {
		return "", "", nil, err
	}
	dir, base := filepath.Split(abs)
	parent := walkAbsoluteLogPath(dir, folds.step)
	entry := filepath.Join(parent.key, base)
	open := parent.walk(splitLogPathComponents(base), folds.step)
	return open.key, entry, open.walked, open.limitError()
}

// rotatedLogBase strips a canonical decimal suffix in 1..MaxLogBackupIndex.
func rotatedLogBase(key string) (string, bool) {
	dot := strings.LastIndexByte(key, '.')
	if dot <= 0 {
		return "", false
	}
	suffix := key[dot+1:]
	n, err := strconv.Atoi(suffix)
	if err != nil || n < 1 || n > MaxLogBackupIndex || strconv.Itoa(n) != suffix {
		return "", false
	}
	return key[:dot], true
}

// On Unix a relative open starts in the working directory. Resolve that
// directory separately so links in PWD cost no hops and an inaccessible
// ancestor cannot force the walk into lexical mode. Preserve .. in the path
// for the walk. Windows normalizes the whole path before opening it.
func unresolvedAbs(path string) (string, error) {
	if runtime.GOOS == "windows" {
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", fmt.Errorf("config: abs %s: %w", path, err)
		}
		return abs, nil
	}
	if filepath.IsAbs(path) {
		return path, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("config: abs %s: %w", path, err)
	}
	resolved, err := filepath.EvalSymlinks(wd)
	if err != nil {
		return "", fmt.Errorf("config: cannot resolve working directory %q for %q: %w", wd, path, err)
	}
	return resolved + string(filepath.Separator) + path, nil
}

// protectedPathForms returns the resolved forms of path that the sandbox guard
// protects: the open reaches the physical form; a writer that joins onto the
// path (the event log writer joins events with filepath.Join) reaches the
// lexical form, so both are protected.
func protectedPathForms(path string) ([]string, error) {
	physical, err := resolvePossiblyMissingAbs(path)
	if err != nil {
		return nil, err
	}
	cleaned, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("config: abs %s: %w", path, err)
	}
	lexical := resolveExistingAncestor(cleaned)
	if lexical == physical {
		return []string{physical}, nil
	}
	return []string{physical, lexical}, nil
}

// resolveExistingAncestor resolves each component of abs through symlinks in
// order, so on Unix a .. after a symlink climbs from the link target, as the
// shim's open does (on Windows .. is already gone after normalization). A
// symlink whose target does not exist yet is followed to its target, because
// the shim's O_CREATE open creates that target; at most 40 such symlinks are
// followed, the Linux limit for one path. Every link of the walk counts toward
// the 40-link cap, existing or dangling, as the Linux open counts them. From
// the first error other than a missing component, or past the link or step
// limit, the rest joins on lexically. Links created after load are not seen.
func resolveExistingAncestor(abs string) string {
	key, _ := walkLogPath(abs)
	return key
}

// walkLogPath resolves abs component by component and records every symlink,
// existing entry, and missing component the walk steps through.
func walkLogPath(abs string) (string, []string) {
	w := walkAbsoluteLogPath(abs, resolveLogPathStep)
	return w.key, w.walked
}

type logPathStep struct {
	target, next string
	err          error
}

func resolveLogPathStep(candidate string) logPathStep {
	info, err := os.Lstat(candidate)
	if err != nil {
		return logPathStep{err: err}
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if target, err := os.Readlink(candidate); err == nil && target != "" {
			return logPathStep{target: target}
		}
	} else if runtime.GOOS != "windows" {
		// The walk resolves each parent, including components spliced from links.
		return logPathStep{next: candidate}
	}
	// Preserve Windows case and long names, and retry unreadable or empty links.
	next, err := filepath.EvalSymlinks(candidate)
	return logPathStep{next: next, err: err}
}

type logWalk struct {
	key                string
	walked             []string
	steps, hops        int
	lexical, overLimit bool
	tooLong            bool
}

func (w logWalk) limitError() error {
	if w.tooLong {
		return errors.New("path is too long to resolve")
	}
	if w.overLimit {
		return fmt.Errorf("path takes more than %d steps to resolve", maxLogPathResolveSteps)
	}
	return nil
}

func walkAbsoluteLogPath(abs string, resolve func(string) logPathStep) logWalk {
	vol := filepath.VolumeName(abs)
	pending := splitLogPathComponents(abs[len(vol):])
	w := logWalk{key: vol + string(filepath.Separator), walked: make([]string, 0, len(pending))}
	return w.walk(pending, resolve)
}

// A file continues its directory's walk, including any earlier switch to
// lexical joining. Protected paths keep the lexical tail even at the step cap.
func (w logWalk) walk(pending []string, resolve func(string) logPathStep) logWalk {
	for ; w.steps < maxLogPathResolveSteps && len(pending) > 0; w.steps++ {
		if w.lexical {
			break
		}
		candidate := filepath.Join(w.key, pending[0])
		pending = w.advance(candidate, resolve(candidate), pending)
	}
	if !w.lexical && len(pending) > 0 {
		w.overLimit = true
	}
	w.key = filepath.Clean(w.key)
	for i := 0; i < len(pending); i++ {
		w.key = filepath.Join(w.key, pending[i])
		w.walked = append(w.walked, w.key)
	}
	return w
}

func (w *logWalk) advance(candidate string, step logPathStep, pending []string) []string {
	switch {
	case step.target != "" && w.hops >= maxLogPathLinkHops:
		w.lexical = true
		return pending
	case step.target != "":
		w.hops++
		w.walked = append(w.walked, candidate)
		w.key, pending = spliceLogPathTarget(w.key, step.target, pending[1:])
		return pending
	case errors.Is(step.err, fs.ErrNotExist):
		w.key = candidate
	case step.err != nil:
		// A shorter relative open can still follow links in the lexical tail.
		w.tooLong = errors.Is(step.err, syscall.ENAMETOOLONG)
		w.lexical = true
		return pending
	default:
		w.key = step.next
	}
	w.walked = append(w.walked, w.key)
	return pending[1:]
}

// splitLogPathComponents splits path on forward slashes and the host path separator.
func splitLogPathComponents(path string) []string {
	return strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == filepath.Separator })
}

// spliceLogPathTarget prepends target's components before rest, restarting at
// target's own root when absolute, at the link's volume root when root-relative
// on Windows, or keeping the link's directory when relative.
func spliceLogPathTarget(resolved, target string, rest []string) (string, []string) {
	if filepath.IsAbs(target) {
		vol := filepath.VolumeName(target)
		resolved = vol + string(filepath.Separator)
		target = target[len(vol):]
	} else if target != "" && filepath.VolumeName(target) == "" && os.IsPathSeparator(target[0]) {
		resolved = filepath.VolumeName(resolved) + string(filepath.Separator)
	}
	return resolved, append(splitLogPathComponents(target), rest...)
}
