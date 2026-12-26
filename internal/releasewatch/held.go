package releasewatch

import "slices"

func (s *State) setHeldLocked(id, target string, sources []string) {
	if id == "" || target == "" || len(sources) == 0 {
		return
	}
	if s.held[id] == nil {
		s.held[id] = make(map[string][]string)
	}
	s.held[id][target] = sources
}

func (s *State) dropHeldLocked(id, target string) {
	targets, ok := s.held[id]
	if !ok {
		return
	}
	delete(targets, target)
	if len(targets) == 0 {
		delete(s.held, id)
	}
}

func (s *State) dropTargetFromHeldLocked(target string) {
	canon := canonicalTarget(target)
	if canon == "" {
		return
	}
	for id := range s.held {
		s.dropHeldLocked(id, canon)
	}
}

func (s *State) hasHeldTargetLocked(id, target string) bool {
	return len(s.held[id][target]) > 0
}

// isDueLocked reports whether id is due for target through srcKey: target does not have id in
// delivered, and either id has no held entry for target or srcKey is in it.
func (s *State) isDueLocked(id, target, srcKey string) bool {
	canon := canonicalTarget(target)
	if canon == "" || s.hasDeliveredLocked(id, canon) {
		return false
	}
	sources, held := s.held[id][canon]
	if !held {
		return true
	}
	_, ok := slices.BinarySearch(sources, srcKey)
	return ok
}

func (s *State) loadHeldLocked(raw map[string]map[string][]string) {
	for id, targets := range raw {
		for target, keys := range targets {
			canon := canonicalTarget(target)
			if canon == "" || s.hasDeliveredLocked(id, canon) {
				continue
			}
			merged := mergeSortedStrings(s.held[id][canon], keys)
			if len(merged) > 0 {
				s.setHeldLocked(id, canon, merged)
			}
		}
	}
}

// pruneHeldLocked drops held entries of ids no longer in seen, empty lists and targets that
// already have id in delivered.
func (s *State) pruneHeldLocked() {
	for id, targets := range s.held {
		if _, ok := s.seen[id]; !ok {
			delete(s.held, id)
			continue
		}
		for target, sources := range targets {
			if len(sources) == 0 || s.hasDeliveredLocked(id, target) {
				delete(targets, target)
			}
		}
		if len(targets) == 0 {
			delete(s.held, id)
		}
	}
}

// reconcileHeldLocked trims held source keys against the configured sources of each target. An
// unconfigured target loses its held entries; a configured target whose held entry loses every
// source key gets id in delivered so a changed filter or removed source does not file old items.
func (s *State) reconcileHeldLocked(byTarget map[string][]string) bool {
	changed := false
	for id, targets := range s.held {
		for target, sources := range targets {
			if s.reconcileHeldEntryLocked(id, target, sources, byTarget) {
				changed = true
			}
		}
	}
	return changed
}

func (s *State) reconcileHeldEntryLocked(id, target string, sources []string, byTarget map[string][]string) bool {
	want, configured := byTarget[target]
	if !configured {
		s.dropHeldLocked(id, target)
		return true
	}
	kept := keepSortedStrings(sources, want)
	if len(kept) == 0 {
		s.addDeliveredLocked(id, target)
		return true
	}
	if len(kept) != len(sources) {
		s.setHeldLocked(id, target, kept)
		return true
	}
	return false
}

func keepSortedStrings(have, allow []string) []string {
	var kept []string
	for i := 0; i < len(have); i++ {
		if _, ok := slices.BinarySearch(allow, have[i]); ok {
			kept = append(kept, have[i])
		}
	}
	return kept
}

func (s *State) hasPendingTargetLocked(id, target string) bool {
	canon := canonicalTarget(target)
	if canon == "" {
		return false
	}
	for _, left := range s.pending[id] {
		for i := 0; i < len(left.Sinks); i++ {
			if canonicalTarget(sinkKeyTarget(left.Sinks[i])) == canon {
				return true
			}
		}
	}
	return false
}
