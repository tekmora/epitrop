package releasewatch

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tekmora/epitrop/internal/atomicfile"
	"github.com/tekmora/epitrop/internal/config"
)

// seenFileVersion and pendingFileVersion are older seen-set formats this code reads and
// upgrades on save.
const (
	seenFileVersion    = 1
	pendingFileVersion = 2
	// destinationsFileVersion is the format this code always writes. Older builds refuse it
	// rather than dropping per-destination delivery and start-point records.
	destinationsFileVersion = 3
)

type SeenFile struct {
	Version int               `json:"version"`
	Seen    map[string]string `json:"seen"`
	// Listed holds, for each release id recorded by a start point or seed, when that last
	// happened (RFC 3339 with nanoseconds, UTC), so seen keeps the first-seen time while
	// pruning keeps listed releases ahead of unlisted ones from the same second.
	Listed map[string]string `json:"listed,omitempty"`
	// Delivered holds, for each release id, the sorted targets that already have it.
	Delivered map[string][]string `json:"delivered,omitempty"`
	// Held holds, for each release id and target, the sorted source keys for which the release
	// is still due after another source recorded its start point on that target.
	Held map[string]map[string][]string `json:"held,omitempty"`
	// Destinations holds each configured target and whether its start point is set.
	Destinations map[string]destinationState `json:"destinations,omitempty"`
	// Polled holds when a source with an interval was last polled to the end.
	Polled map[string]string `json:"polled,omitempty"`
	// Pending holds, for an item only some sinks of a route have, what is left to deliver, by
	// item and route.
	Pending map[string]map[string]pendingDelivery `json:"pending,omitempty"`
}

type State struct {
	mu            sync.Mutex
	stateDir      string
	seen          map[string]string
	listed        map[string]string
	delivered     map[string][]string
	held          map[string]map[string][]string
	destinations  map[string]destinationState
	polled        map[string]string
	pending       map[string]map[string]pendingDelivery
	loadedVersion int
	backupVersion int
	backupBytes   []byte
	// unsaved says that the file is behind: the last save failed, or a change is not saved yet.
	unsaved bool
	// unsavedStart says that a start point recorded in this process has not been saved yet.
	unsavedStart bool
}

func newState(stateDir string) *State {
	return &State{
		stateDir:     stateDir,
		seen:         make(map[string]string),
		listed:       make(map[string]string),
		delivered:    make(map[string][]string),
		held:         make(map[string]map[string][]string),
		destinations: make(map[string]destinationState),
		polled:       make(map[string]string),
		pending:      make(map[string]map[string]pendingDelivery),
	}
}

func LoadState(stateDir string) (*State, error) {
	if stateDir == "" {
		return nil, errors.New("state_dir is required")
	}
	s := newState(stateDir)
	filePath := filepath.Join(stateDir, SeenFileName)
	// #nosec G304 -- path is derived from operator-configured state directory and fixed filename.
	data, err := os.ReadFile(filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, fmt.Errorf("read seen-set %s: %w", filePath, err)
	}
	var sf SeenFile
	if err = json.Unmarshal(data, &sf); err != nil {
		return nil, fmt.Errorf("parse seen-set %s: %w", filePath, err)
	}
	if sf.Version != seenFileVersion && sf.Version != pendingFileVersion && sf.Version != destinationsFileVersion {
		return nil, fmt.Errorf("seen-set %s has version %d, want %d, %d or %d",
			filePath, sf.Version, seenFileVersion, pendingFileVersion, destinationsFileVersion)
	}
	s.applySeenFileLocked(sf, data)
	return s, nil
}

func (s *State) applySeenFileLocked(sf SeenFile, raw []byte) {
	s.loadedVersion = sf.Version
	if sf.Version == seenFileVersion || sf.Version == pendingFileVersion {
		s.backupVersion = sf.Version
		s.backupBytes = raw
	}
	if sf.Seen != nil {
		s.seen = sf.Seen
	}
	if sf.Listed != nil {
		s.listed = sf.Listed
	}
	if sf.Polled != nil {
		s.polled = sf.Polled
	}
	s.loadPendingLocked(sf.Pending)
	for id, targets := range sf.Delivered {
		s.addDeliveredLocked(id, targets...)
	}
	s.loadHeldLocked(sf.Held)
	s.loadDestinationsLocked(sf.Destinations)
	// An id removed from the file by hand is new again: what was recorded for it must not
	// keep it from any sink.
	s.prunePendingLocked()
	s.pruneDeliveredLocked()
	s.pruneHeldLocked()
	s.pruneListedLocked()
}

// canonicalTarget lower-cases the repository part of a GitHub issue target so state files
// written with mixed-case repository names match the current target key.
func canonicalTarget(target string) string {
	rest, ok := strings.CutPrefix(target, "github_issue:")
	if !ok {
		return target
	}
	repo, server, hasServer := strings.Cut(rest, ":")
	if !hasServer {
		return "github_issue:" + strings.ToLower(repo)
	}
	return "github_issue:" + strings.ToLower(repo) + ":" + server
}

// canonicalSinkKey lower-cases the repository in a GitHub target before "@" and leaves the
// settings behind "@" unchanged.
func canonicalSinkKey(key string) string {
	target, settings, hasSettings := strings.Cut(key, "@")
	if !hasSettings {
		return canonicalTarget(target)
	}
	return canonicalTarget(target) + "@" + settings
}

func canonicalSinkKeys(sinks []string) []string {
	out := make([]string, 0, len(sinks))
	for i := 0; i < len(sinks); i++ {
		key := canonicalSinkKey(sinks[i])
		if key != "" && !slices.Contains(out, key) {
			out = append(out, key)
		}
	}
	return out
}

func (s *State) loadPendingLocked(raw map[string]map[string]pendingDelivery) {
	allowUnfiltered := s.loadedVersion >= destinationsFileVersion
	for id, routes := range raw {
		for route, left := range routes {
			var unfiltered []string
			if allowUnfiltered {
				unfiltered = canonicalSinkKeys(left.Unfiltered)
			}
			s.setPendingLocked(id, route, pendingDelivery{
				Sinks:      canonicalSinkKeys(left.Sinks),
				Filtered:   left.Filtered,
				Unfiltered: unfiltered,
			})
		}
	}
}

func (s *State) loadDestinationsLocked(raw map[string]destinationState) {
	for target, dest := range raw {
		canon := canonicalTarget(target)
		if canon == "" {
			continue
		}
		s.destinations[canon] = mergeDestinationState(s.destinations[canon], dest)
	}
}

func (s *State) Has(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.seen[id]
	return ok
}

func (s *State) MarkSeen(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markSeenLocked(id)
}

// markSeenLocked records id when it is new and keeps an existing time: a delivery must not
// move an older release ahead of newer ones when the seen-set is pruned.
func (s *State) markSeenLocked(id string) {
	if _, ok := s.seen[id]; !ok {
		s.seen[id] = time.Now().UTC().Format(time.RFC3339)
	}
}

// touchSeenLocked marks id seen when it is new and sets its listed time to now, so seen keeps
// the first-seen time while saving a start point or seed over a full seen-set prunes unlisted
// ids instead of listed ones.
func (s *State) touchSeenLocked(id string) {
	now := time.Now().UTC()
	if _, ok := s.seen[id]; !ok {
		s.seen[id] = now.Format(time.RFC3339)
	}
	s.listed[id] = now.Format(time.RFC3339Nano)
}

func (s *State) addDeliveredLocked(id string, targets ...string) {
	list := s.delivered[id]
	for i := 0; i < len(targets); i++ {
		canon := canonicalTarget(targets[i])
		list = insertSorted(list, canon)
		s.dropHeldLocked(id, canon)
	}
	if len(list) > 0 {
		s.delivered[id] = list
	}
}

func (s *State) hasDeliveredLocked(id, target string) bool {
	_, ok := slices.BinarySearch(s.delivered[id], canonicalTarget(target))
	return ok
}

// DeliveredTargets returns the sorted targets recorded as having id.
func (s *State) DeliveredTargets(id string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.delivered[id])
}

// PollDue reports whether interval has passed since the last recorded poll under key. A poll
// time that does not parse or lies after now counts as no poll.
func (s *State) PollDue(key string, interval time.Duration, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	last, err := time.Parse(time.RFC3339, s.polled[key])
	return err != nil || last.After(now) || now.Sub(last) >= interval
}

// RecordPoll saves a poll under key at now. A poll time that could not be saved is taken
// back, so the source stays due and the next pass tries to save again.
func (s *State) RecordPoll(key string, now time.Time) error {
	last := s.setPolled(key, now.UTC().Format(time.RFC3339))
	if err := s.Save(); err != nil {
		s.setPolled(key, last)
		return err
	}
	return nil
}

// setPolled sets the poll time under key and returns the one before. An empty one is no poll
// and leaves with the next save.
func (s *State) setPolled(key, at string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	last := s.polled[key]
	s.polled[key] = at
	return last
}

func (s *State) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.seen)
}

// Unsaved reports whether the file is behind the state.
func (s *State) Unsaved() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unsaved
}

func (s *State) hasUnsavedStart() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unsavedStart
}

func (s *State) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.saveLocked()
	s.unsaved = err != nil
	return err
}

func (s *State) saveLocked() error {
	if err := os.MkdirAll(s.stateDir, 0o750); err != nil {
		return fmt.Errorf("create state_dir %s: %w", s.stateDir, err)
	}
	if err := s.writeBackupLocked(); err != nil {
		return err
	}
	s.prunePendingLocked()
	s.pruneSeenLocked()
	s.pruneDeliveredLocked()
	s.pruneHeldLocked()
	s.pruneListedLocked()
	s.prunePolledLocked(time.Now())

	sf := SeenFile{
		Version:      destinationsFileVersion,
		Seen:         s.seen,
		Listed:       s.listed,
		Delivered:    s.delivered,
		Held:         s.held,
		Destinations: s.destinations,
		Polled:       s.polled,
		Pending:      s.pending,
	}
	data, err := json.MarshalIndent(sf, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal seen-set: %w", err)
	}
	data = append(data, '\n')
	if err := atomicfile.Replace(filepath.Join(s.stateDir, SeenFileName), data, 0o600); err != nil {
		return err
	}
	s.backupVersion = 0
	s.backupBytes = nil
	s.unsavedStart = false
	return nil
}

// writeBackupLocked copies a version 1 or 2 file before the first save replaces it, so an
// older build can be restored. A failed copy stops the save before the old file is touched.
func (s *State) writeBackupLocked() error {
	if s.backupVersion == 0 {
		return nil
	}
	backupPath := filepath.Join(s.stateDir, fmt.Sprintf("%s.v%d", SeenFileName, s.backupVersion))
	if err := atomicfile.Replace(backupPath, s.backupBytes, 0o600); err != nil {
		return fmt.Errorf("back up version %d seen-set to %s: %w", s.backupVersion, backupPath, err)
	}
	return nil
}

// pruneDeliveredLocked drops delivered entries of ids that are no longer in seen.
func (s *State) pruneDeliveredLocked() {
	for id, targets := range s.delivered {
		if _, ok := s.seen[id]; !ok || len(targets) == 0 {
			delete(s.delivered, id)
		}
	}
}

// pruneListedLocked drops listed entries of ids that are no longer in seen.
func (s *State) pruneListedLocked() {
	for id := range s.listed {
		if _, ok := s.seen[id]; !ok {
			delete(s.listed, id)
		}
	}
}

// prunePolledLocked drops poll times older than the longest interval: they decide nothing any
// more, and a changed filter leaves its old one behind.
func (s *State) prunePolledLocked(now time.Time) {
	for key, at := range s.polled {
		last, err := time.Parse(time.RFC3339, at)
		if err != nil || now.Sub(last) > config.MaxHuggingFaceIntervalHours*time.Hour {
			delete(s.polled, key)
		}
	}
}

// pruneSeenLocked drops the oldest ids beyond MaxSeenRecords. One with an open delivery stays:
// a sink still waits for it, and without the id the others would get the item again.
func (s *State) pruneSeenLocked() {
	over := len(s.seen) - MaxSeenRecords
	if over <= 0 {
		return
	}
	ids := s.oldestFirstLocked(func(id string) bool { return len(s.pending[id]) == 0 })
	for i := 0; i < min(over, len(ids)); i++ {
		delete(s.seen, ids[i])
	}
}

// oldestFirstLocked returns the seen ids that keep holds for, the oldest first. An id counts
// with the later of its seen and listed times, and on equal times one with a valid listed
// time counts as newer than one without. A seen time that does not parse counts as the oldest;
// a listed time that does not parse counts as absent.
func (s *State) oldestFirstLocked(keep func(id string) bool) []string {
	type entry struct {
		id     string
		at     time.Time
		listed bool
	}
	entries := make([]entry, 0, len(s.seen))
	for id, raw := range s.seen {
		if !keep(id) {
			continue
		}
		at, listed := s.effectiveTimeLocked(id, raw)
		entries = append(entries, entry{id: id, at: at, listed: listed})
	}
	slices.SortFunc(entries, func(a, b entry) int {
		return cmp.Or(
			a.at.Compare(b.at),
			compareListedAge(a.listed, b.listed),
			strings.Compare(a.id, b.id),
		)
	})
	ids := make([]string, 0, len(entries))
	for i := 0; i < len(entries); i++ {
		ids = append(ids, entries[i].id)
	}
	return ids
}

func (s *State) effectiveTimeLocked(id, seenRaw string) (time.Time, bool) {
	seenAt, seenErr := time.Parse(time.RFC3339Nano, seenRaw)
	if seenErr != nil {
		seenAt = time.Unix(0, 0)
	}
	listedRaw, ok := s.listed[id]
	if !ok {
		return seenAt, false
	}
	listedAt, err := time.Parse(time.RFC3339Nano, listedRaw)
	if err != nil {
		return seenAt, false
	}
	if seenErr != nil || listedAt.After(seenAt) {
		return listedAt, true
	}
	return seenAt, true
}

func compareListedAge(aListed, bListed bool) int {
	switch {
	case aListed == bListed:
		return 0
	case !aListed:
		return -1
	default:
		return 1
	}
}
