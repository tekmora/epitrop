package releasewatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/tekmora/epitrop/internal/atomicfile"
	"github.com/tekmora/epitrop/internal/config"
)

// seenFileVersion is the format of the seen-set file this code reads and writes. A file
// of another version is refused, not read as this one: a newer binary's file could hold
// fields this one would drop on its next save.
const seenFileVersion = 1

// pendingFileVersion is the format of a file that holds a half delivered item. A binary that
// does not know those records would drop them and leave the missing sinks without the item, so
// the file has a version such a binary refuses until every delivery is finished.
const pendingFileVersion = 2

type SeenFile struct {
	Version int               `json:"version"`
	Seen    map[string]string `json:"seen"`
	// Polled holds when a source with an interval was last polled to the end. A binary that
	// does not know it drops it, which costs one early poll, so the version stays the same.
	Polled map[string]string `json:"polled,omitempty"`
	// Pending holds, for an item only some sinks of a route have, what is left to deliver, by
	// item and route.
	Pending map[string]map[string]pendingDelivery `json:"pending,omitempty"`
}

type State struct {
	mu       sync.Mutex
	stateDir string
	seen     map[string]string
	polled   map[string]string
	pending  map[string]map[string]pendingDelivery
	// unsaved says that the last save failed, so the file is behind.
	unsaved bool
}

func newState(stateDir string) *State {
	return &State{
		stateDir: stateDir,
		seen:     make(map[string]string),
		polled:   make(map[string]string),
		pending:  make(map[string]map[string]pendingDelivery),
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
	if sf.Version != seenFileVersion && sf.Version != pendingFileVersion {
		return nil, fmt.Errorf("seen-set %s has version %d, want %d or %d", filePath, sf.Version, seenFileVersion, pendingFileVersion)
	}
	if sf.Seen != nil {
		s.seen = sf.Seen
	}
	if sf.Polled != nil {
		s.polled = sf.Polled
	}
	if sf.Pending != nil {
		s.pending = sf.Pending
	}
	// An id removed from the file by hand is new again: what was left of its delivery must not
	// keep it from the other sinks.
	s.prunePendingLocked()
	return s, nil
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
	if _, ok := s.seen[id]; !ok {
		s.seen[id] = time.Now().UTC().Format(time.RFC3339)
	}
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

// Unsaved reports whether the last save failed.
func (s *State) Unsaved() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unsaved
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
	s.pruneSeenLocked()
	s.prunePolledLocked(time.Now())
	s.prunePendingLocked()

	sf := SeenFile{
		Version: seenFileVersion,
		Seen:    s.seen,
		Polled:  s.polled,
		Pending: s.pending,
	}
	if len(s.pending) > 0 {
		sf.Version = pendingFileVersion
	}
	data, err := json.MarshalIndent(sf, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal seen-set: %w", err)
	}
	data = append(data, '\n')
	return atomicfile.Replace(filepath.Join(s.stateDir, SeenFileName), data, 0o600)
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

func (s *State) pruneSeenLocked() {
	if len(s.seen) <= MaxSeenRecords {
		return
	}
	type entry struct {
		id   string
		seen time.Time
	}
	entries := make([]entry, 0, len(s.seen))
	for id, tsStr := range s.seen {
		t, err := time.Parse(time.RFC3339, tsStr)
		if err != nil {
			t = time.Unix(0, 0)
		}
		entries = append(entries, entry{id: id, seen: t})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].seen.Before(entries[j].seen)
	})
	dropCount := len(entries) - MaxSeenRecords
	for i := 0; i < dropCount; i++ {
		delete(s.seen, entries[i].id)
	}
}
