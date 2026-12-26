package releasewatch

import (
	"slices"

	"github.com/tekmora/epitrop/internal/config"
)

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

// isUnheldDueLocked reports whether target has neither received id nor held it for a start
// point.
func (s *State) isUnheldDueLocked(id, target string) bool {
	canon := canonicalTarget(target)
	return canon != "" && !s.hasDeliveredLocked(id, canon) && !s.hasHeldTargetLocked(id, canon)
}

// isHeldDueLocked reports whether target holds id for a start point that still owes srcKey.
func (s *State) isHeldDueLocked(id, target, srcKey string) bool {
	canon := canonicalTarget(target)
	if canon == "" || s.hasDeliveredLocked(id, canon) {
		return false
	}
	_, ok := slices.BinarySearch(s.held[id][canon], srcKey)
	return ok
}

// dueSinks returns the sinks of a route to try for id and srcKey: open pending sinks when item
// may finish the open delivery, sinks outside that open delivery whose destination holds id for
// srcKey, and unheld unserved sinks when the route has no open delivery.
func (s *Service) dueSinks(sinks []config.ReleaseWatchSink, id, srcKey string, halfDelivered, pendingOpen bool, pendingKeys []string) []openSink {
	all := openSinks(s.client.sinkServers(), sinks, nil)
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	out := make([]openSink, 0, len(all))
	for i := 0; i < len(all); i++ {
		if o, ok := s.classifyDueSinkLocked(all[i], id, srcKey, halfDelivered, pendingOpen, pendingKeys); ok {
			out = append(out, o)
		}
	}
	return out
}

func (s *Service) classifyDueSinkLocked(o openSink, id, srcKey string, halfDelivered, pendingOpen bool, pendingKeys []string) (openSink, bool) {
	if halfDelivered && slices.ContainsFunc(pendingKeys, o.answers) {
		return o, pendingOpen
	}
	if s.state.isHeldDueLocked(id, o.target, srcKey) {
		o.held = true
		return o, true
	}
	if !halfDelivered && s.state.isUnheldDueLocked(id, o.target) {
		return o, true
	}
	return openSink{}, false
}

func pendingSinkKeys(sinks []openSink) []string {
	keys := make([]string, 0, len(sinks))
	for i := 0; i < len(sinks); i++ {
		if !sinks[i].held {
			keys = append(keys, sinks[i].key)
		}
	}
	return keys
}

type pendingProgress struct {
	missing       []string
	saved         pendingDelivery
	halfDelivered bool
	anyDelivered  bool
	dirty         bool
}

func (p pendingProgress) stage(state *State, routeName string, item ReleaseItem, sink openSink) ([]string, pendingDelivery) {
	if sink.held {
		return p.missing, p.saved
	}
	rest := slices.DeleteFunc(slices.Clone(p.missing), func(k string) bool { return k == sink.key })
	next := pendingDelivery{Sinks: rest, Filtered: recordFiltered(item, p.halfDelivered, p.saved)}
	state.SetPending(item.ID, routeName, next)
	return rest, next
}

func (p *pendingProgress) revert(state *State, id, routeName string, sink openSink) {
	if sink.held {
		return
	}
	state.SetPending(id, routeName, p.saved)
	if !p.halfDelivered && !p.anyDelivered && len(p.saved.Sinks) > 0 {
		p.dirty = true
	}
}

func (p *pendingProgress) commit(sink openSink, rest []string, next pendingDelivery) {
	p.dirty = false
	if !sink.held {
		p.anyDelivered = true
		p.missing, p.saved = rest, next
	}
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
