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
	_, ok := slices.BinarySearch(s.held[id][canonicalTarget(target)], srcKey)
	return ok
}

func (p pendingDelivery) keyFiltered(key string) bool {
	return p.Filtered && !slices.Contains(p.Unfiltered, key)
}

func (p pendingDelivery) keyOpen(key string, item ReleaseItem) bool {
	return item.Filtered || !p.keyFiltered(key)
}

func (p pendingDelivery) hasTarget(target string) bool {
	canon := canonicalTarget(target)
	return canon != "" && slices.ContainsFunc(p.Sinks, func(key string) bool {
		return canonicalTarget(sinkKeyTarget(key)) == canon
	})
}

func (p pendingDelivery) sinkOpen(o openSink, item ReleaseItem) (matched, open bool) {
	for i := 0; i < len(p.Sinks); i++ {
		if !o.answers(p.Sinks[i]) {
			continue
		}
		if !matched {
			matched, open = true, true
		}
		if !p.keyOpen(p.Sinks[i], item) {
			open = false
		}
	}
	return matched, open
}

func (p pendingDelivery) withSinks(sinks []string) pendingDelivery {
	return buildPendingDelivery(sinks, p.keyFiltered)
}

func buildPendingDelivery(sinks []string, isFiltered func(string) bool) pendingDelivery {
	if len(sinks) == 0 {
		return pendingDelivery{}
	}
	var clean, unfiltered []string
	hasFiltered := false
	for i := 0; i < len(sinks); i++ {
		key := sinks[i]
		if key == "" || slices.Contains(clean, key) {
			continue
		}
		clean = append(clean, key)
		if isFiltered(key) {
			hasFiltered = true
		} else {
			unfiltered = append(unfiltered, key)
		}
	}
	if len(clean) == 0 {
		return pendingDelivery{}
	}
	if !hasFiltered {
		return pendingDelivery{Sinks: clean}
	}
	return pendingDelivery{Sinks: clean, Filtered: true, Unfiltered: unfiltered}
}

func normalizePending(left pendingDelivery) pendingDelivery {
	return buildPendingDelivery(left.Sinks, left.keyFiltered)
}

func pendingEqual(a, b pendingDelivery) bool {
	return a.Filtered == b.Filtered &&
		slices.Equal(a.Sinks, b.Sinks) &&
		slices.Equal(a.Unfiltered, b.Unfiltered)
}

// dueSinks returns the sinks of a route to try for item and srcKey: open pending sinks that
// item may finish, and sinks outside that open delivery whose destination is not in the open
// delivery and either holds item.ID for srcKey or has neither delivered nor held it.
func (s *Service) dueSinks(sinks []config.ReleaseWatchSink, srcKey string, item ReleaseItem, saved, orig pendingDelivery) []openSink {
	all := openSinks(s.client.sinkServers(), sinks, nil)
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	out := make([]openSink, 0, len(all))
	for i := 0; i < len(all); i++ {
		if o, ok := s.classifyDueSinkLocked(all[i], srcKey, item, saved, orig); ok {
			out = append(out, o)
		}
	}
	return out
}

func (s *Service) classifyDueSinkLocked(o openSink, srcKey string, item ReleaseItem, saved, orig pendingDelivery) (openSink, bool) {
	if matched, open := saved.sinkOpen(o, item); matched {
		return o, open
	}
	if saved.hasTarget(o.target) || orig.hasTarget(o.target) {
		return openSink{}, false
	}
	if s.state.isHeldDueLocked(item.ID, o.target, srcKey) {
		o.held = true
		return o, true
	}
	if s.state.isUnheldDueLocked(item.ID, o.target) {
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
	missing        []string
	orig           pendingDelivery
	committed      pendingDelivery
	unheldFallback pendingDelivery
	heldByTarget   map[string][]string
	unheldByTarget map[string][]string
	anyDelivered   bool
	dirty          bool
}

func newPendingProgress(state *State, item ReleaseItem, open []openSink, halfDelivered bool, saved pendingDelivery) pendingProgress {
	p := pendingProgress{heldByTarget: heldSinksByTarget(open)}
	if halfDelivered {
		p.missing = slices.Clone(saved.Sinks)
		p.orig = saved
		p.committed = saved
		p.unheldByTarget = outsideSinksByTarget(open, saved.Sinks)
		return p
	}
	p.missing = pendingSinkKeys(open)
	if state.Has(item.ID) {
		p.unheldFallback = buildPendingDelivery(p.missing, func(string) bool { return item.Filtered })
	}
	return p
}

func heldSinksByTarget(open []openSink) map[string][]string {
	byTarget := make(map[string][]string)
	for i := 0; i < len(open); i++ {
		if open[i].held {
			byTarget[open[i].target] = append(byTarget[open[i].target], open[i].key)
		}
	}
	return byTarget
}

func outsideSinksByTarget(open []openSink, savedSinks []string) map[string][]string {
	byTarget := make(map[string][]string)
	for i := 0; i < len(open); i++ {
		if !open[i].held && !slices.ContainsFunc(savedSinks, open[i].answers) {
			byTarget[open[i].target] = append(byTarget[open[i].target], open[i].key)
		}
	}
	return byTarget
}

func appendOtherKeys(keys, siblings []string, skip string) []string {
	for i := 0; i < len(siblings); i++ {
		if siblings[i] != skip {
			keys = append(keys, siblings[i])
		}
	}
	return keys
}

func (p pendingProgress) buildPending(keys []string, item ReleaseItem) pendingDelivery {
	return buildPendingDelivery(keys, func(key string) bool {
		if slices.Contains(p.orig.Sinks, key) {
			return p.orig.keyFiltered(key)
		}
		return item.Filtered
	})
}

func (p pendingProgress) stage(state *State, routeName string, item ReleaseItem, sink openSink) ([]string, pendingDelivery) {
	rest := withoutKey(p.missing, sink.key)
	rest = appendOtherKeys(rest, p.heldByTarget[sink.target], sink.key)
	rest = appendOtherKeys(rest, p.unheldByTarget[sink.target], sink.key)
	next := p.buildPending(rest, item)
	state.SetPending(item.ID, routeName, next)
	return rest, next
}

func withoutKey(keys []string, drop string) []string {
	out := make([]string, 0, len(keys))
	for i := 0; i < len(keys); i++ {
		if keys[i] != drop {
			out = append(out, keys[i])
		}
	}
	return out
}

func (p *pendingProgress) revert(state *State, id, routeName string, item ReleaseItem, sink openSink) {
	if !p.anyDelivered && len(p.unheldFallback.Sinks) > 0 {
		p.committed = p.unheldFallback
		p.dirty = true
	}
	if siblings := p.unheldByTarget[sink.target]; len(siblings) > 0 {
		p.missing = append(p.missing, siblings...)
		p.committed = p.buildPending(p.missing, item)
		delete(p.unheldByTarget, sink.target)
		p.dirty = true
	}
	state.SetPending(id, routeName, p.committed)
}

func (p *pendingProgress) commit(target string, rest []string, next pendingDelivery) {
	p.dirty = false
	p.anyDelivered = true
	p.missing, p.committed = rest, next
	delete(p.heldByTarget, target)
	delete(p.unheldByTarget, target)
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
