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

type SeenFile struct {
	Version int               `json:"version"`
	Seen    map[string]string `json:"seen"`
	// Polled holds when a source with an interval was last polled to the end. A binary that
	// does not know it drops it, which costs one early poll, so the version stays the same.
	Polled map[string]string `json:"polled,omitempty"`
}

type State struct {
	mu       sync.Mutex
	stateDir string
	seen     map[string]string
	polled   map[string]string
}

func LoadState(stateDir string) (*State, error) {
	if stateDir == "" {
		return nil, errors.New("state_dir is required")
	}
	s := &State{
		stateDir: stateDir,
		seen:     make(map[string]string),
		polled:   make(map[string]string),
	}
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
	if sf.Version != seenFileVersion {
		return nil, fmt.Errorf("seen-set %s has version %d, want %d", filePath, sf.Version, seenFileVersion)
	}
	if sf.Seen != nil {
		s.seen = sf.Seen
	}
	if sf.Polled != nil {
		s.polled = sf.Polled
	}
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

// MarkPolled records a poll under key at now.
func (s *State) MarkPolled(key string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.polled[key] = now.UTC().Format(time.RFC3339)
}

func (s *State) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.seen)
}

func (s *State) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(s.stateDir, 0o750); err != nil {
		return fmt.Errorf("create state_dir %s: %w", s.stateDir, err)
	}
	s.pruneSeenLocked()
	s.prunePolledLocked(time.Now())

	sf := SeenFile{
		Version: seenFileVersion,
		Seen:    s.seen,
		Polled:  s.polled,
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
