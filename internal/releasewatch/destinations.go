package releasewatch

import (
	"cmp"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/tekmora/epitrop/internal/config"
)

// destinationState records whether a destination has had a complete poll from every source
// that routes to it, and while it has not, which sources have given their start point and
// which releases those sources already owe it.
type destinationState struct {
	Started bool     `json:"started"`
	Sources []string `json:"sources,omitempty"`
	Owed    []string `json:"owed,omitempty"`
}

func mergeDestinationState(prev, next destinationState) destinationState {
	if prev.Started || next.Started {
		return destinationState{Started: true}
	}
	return destinationState{
		Started: false,
		Sources: mergeSortedStrings(prev.Sources, next.Sources),
		Owed:    mergeSortedStrings(prev.Owed, next.Owed),
	}
}

func mergeSortedStrings(first, second []string) []string {
	var out []string
	for i := 0; i < len(first); i++ {
		out = insertSorted(out, first[i])
	}
	for i := 0; i < len(second); i++ {
		out = insertSorted(out, second[i])
	}
	return out
}

func (s *State) dropOwedFromTargetLocked(target, id string) {
	dest, ok := s.destinations[target]
	if !ok || len(dest.Owed) == 0 {
		return
	}
	if pos, found := slices.BinarySearch(dest.Owed, id); found {
		dest.Owed = slices.Delete(dest.Owed, pos, pos+1)
		if len(dest.Owed) == 0 {
			dest.Owed = nil
		}
		s.destinations[target] = dest
	}
}

func (s *State) pruneOwedLocked() {
	for target, dest := range s.destinations {
		if dest.Started || len(dest.Sources) == 0 {
			if len(dest.Owed) > 0 {
				dest.Owed = nil
				s.destinations[target] = dest
			}
			continue
		}
		dest.Owed = slices.DeleteFunc(dest.Owed, func(id string) bool {
			return s.hasDeliveredLocked(id, target)
		})
		if len(dest.Owed) == 0 {
			dest.Owed = nil
		}
		s.destinations[target] = dest
	}
}

// sourceKey identifies a source by its kind and settings without its route name, so renaming
// a route does not restart an unstarted destination while changing a filter or source does.
func sourceKey(src config.ReleaseWatchSource) string {
	switch {
	case src.GitHub != "":
		return "github:" + src.GitHub
	case src.HuggingFaceOrg != "":
		return "huggingface_org:" + src.HuggingFaceOrg
	case src.HuggingFace != nil:
		data, err := json.Marshal(src.HuggingFace)
		if err != nil {
			return ""
		}
		return "hf:" + string(data)
	}
	return ""
}

func insertSorted(list []string, val string) []string {
	if val == "" {
		return list
	}
	if pos, ok := slices.BinarySearch(list, val); !ok {
		return slices.Insert(list, pos, val)
	}
	return list
}

func coversSorted(have, want []string) bool {
	if len(want) == 0 {
		return false
	}
	for i := 0; i < len(want); i++ {
		if _, ok := slices.BinarySearch(have, want[i]); !ok {
			return false
		}
	}
	return true
}

func routeSourceKeys(sources []config.ReleaseWatchSource) []string {
	var keys []string
	for i := 0; i < len(sources); i++ {
		keys = insertSorted(keys, sourceKey(sources[i]))
	}
	return keys
}

// destinationSources maps each configured target to the sorted source keys of all routes
// that deliver to it.
func (s *Service) destinationSources() map[string][]string {
	servers := s.client.sinkServers()
	byTarget := make(map[string][]string)
	for r := 0; r < len(s.cfg.ReleaseWatch.Routes); r++ {
		route := s.cfg.ReleaseWatch.Routes[r]
		keys := routeSourceKeys(route.Sources)
		for k := 0; k < len(route.Sinks); k++ {
			target := servers.target(route.Sinks[k])
			if target == "" {
				continue
			}
			cur := byTarget[target]
			for i := 0; i < len(keys); i++ {
				cur = insertSorted(cur, keys[i])
			}
			byTarget[target] = cur
		}
	}
	return byTarget
}

func (s *Service) routeTargets(route config.ReleaseWatchRoute) []string {
	servers := s.client.sinkServers()
	var targets []string
	for i := 0; i < len(route.Sinks); i++ {
		target := servers.target(route.Sinks[i])
		if target != "" && !slices.Contains(targets, target) {
			targets = append(targets, target)
		}
	}
	return targets
}

// syncDestinations reconciles the state's destinations with the configured routes at the
// start of a pass or seed, after tests may have pointed the client at stand-in servers,
// and logs open deliveries dropped with removed destinations outside the state lock.
func (s *Service) syncDestinations() {
	if s.state.stateDir == "" {
		return
	}
	var byTarget map[string][]string
	if len(s.cfg.ReleaseWatch.Routes) > 0 {
		byTarget = s.destinationSources()
	}
	dropped := s.state.syncDestinations(byTarget)
	for i := 0; i < len(dropped); i++ {
		s.logDroppedDelivery(dropped[i].id, dropped[i].sink, dropped[i].route)
	}
}

func (s *State) syncDestinations(byTarget map[string][]string) []droppedDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(byTarget) == 0 && s.loadedVersion != destinationsFileVersion {
		return nil
	}
	targets := slices.Sorted(maps.Keys(byTarget))
	switch s.loadedVersion {
	case 0:
		s.initStartedDestinationsLocked(targets, false)
		return nil
	case seenFileVersion, pendingFileVersion:
		s.initStartedDestinationsLocked(targets, true)
		dropped := s.dropUnconfiguredPendingLocked(byTarget)
		sortDroppedDeliveries(dropped)
		return dropped
	default:
		dropped, changed := s.reconcileDestinationsLocked(byTarget)
		if changed {
			s.unsaved = true
		}
		sortDroppedDeliveries(dropped)
		return dropped
	}
}

func sortDroppedDeliveries(dropped []droppedDelivery) {
	slices.SortFunc(dropped, func(a, b droppedDelivery) int {
		return cmp.Or(
			strings.Compare(a.id, b.id),
			strings.Compare(a.route, b.route),
			strings.Compare(a.sink, b.sink),
		)
	})
}

func (s *State) initStartedDestinationsLocked(targets []string, markSeenDelivered bool) {
	s.destinations = make(map[string]destinationState, len(targets))
	for i := 0; i < len(targets); i++ {
		s.destinations[targets[i]] = destinationState{Started: true}
	}
	if markSeenDelivered {
		for id := range s.seen {
			s.addDeliveredLocked(id, targets...)
		}
	}
	if markSeenDelivered || len(targets) > 0 {
		s.unsaved = true
	}
	s.loadedVersion = destinationsFileVersion
}

func (s *State) reconcileDestinationsLocked(byTarget map[string][]string) ([]droppedDelivery, bool) {
	var dropped []droppedDelivery
	changed := false
	for target := range s.destinations {
		if _, ok := byTarget[target]; !ok {
			delete(s.destinations, target)
			dropped = append(dropped, s.dropTargetEverywhereLocked(target)...)
			changed = true
		}
	}
	for target, want := range byTarget {
		dest, ok := s.destinations[target]
		if !ok {
			s.destinations[target] = destinationState{Started: false}
			changed = true
			continue
		}
		if next, updated := trimUnstartedSources(dest, want); updated {
			s.destinations[target] = next
			changed = true
		}
	}
	return dropped, changed
}

func (s *State) dropUnconfiguredPendingLocked(byTarget map[string][]string) []droppedDelivery {
	var out []droppedDelivery
	for id, routes := range s.pending {
		for route, left := range routes {
			kept, dropped := splitConfiguredSinks(left.Sinks, byTarget)
			if len(dropped) == 0 {
				continue
			}
			for i := 0; i < len(dropped); i++ {
				out = append(out, droppedDelivery{id: id, route: route, sink: dropped[i]})
			}
			s.setPendingLocked(id, route, pendingDelivery{Sinks: kept, Filtered: left.Filtered})
		}
	}
	return out
}

func splitConfiguredSinks(sinks []string, byTarget map[string][]string) (kept, dropped []string) {
	for i := 0; i < len(sinks); i++ {
		if _, ok := byTarget[canonicalTarget(sinkKeyTarget(sinks[i]))]; ok {
			kept = append(kept, sinks[i])
		} else {
			dropped = append(dropped, sinks[i])
		}
	}
	return kept, dropped
}

func (s *State) dropTargetEverywhereLocked(target string) []droppedDelivery {
	var dropped []droppedDelivery
	for id := range s.pending {
		dropped = append(dropped, s.dropTargetFromPendingLocked(id, "", target)...)
	}
	s.dropTargetFromDeliveredLocked(target)
	return dropped
}

func (s *State) dropTargetFromDeliveredLocked(target string) {
	canon := canonicalTarget(target)
	for id, list := range s.delivered {
		pos, ok := slices.BinarySearch(list, canon)
		if !ok {
			continue
		}
		list = slices.Delete(list, pos, pos+1)
		if len(list) == 0 {
			delete(s.delivered, id)
		} else {
			s.delivered[id] = list
		}
	}
}

func trimUnstartedSources(dest destinationState, want []string) (destinationState, bool) {
	if dest.Started {
		return dest, false
	}
	var kept []string
	for i := 0; i < len(dest.Sources); i++ {
		if _, ok := slices.BinarySearch(want, dest.Sources[i]); ok {
			kept = append(kept, dest.Sources[i])
		}
	}
	if coversSorted(kept, want) {
		return destinationState{Started: true}, true
	}
	owed := dest.Owed
	if len(kept) == 0 {
		owed = nil
	}
	if !slices.Equal(kept, dest.Sources) || len(owed) != len(dest.Owed) {
		return destinationState{Started: false, Sources: kept, Owed: owed}, true
	}
	return dest, false
}

// needsStartPoint reports whether any destination on route still waits for a start point
// from src, which makes an interval source due before its interval passes.
func (s *Service) needsStartPoint(route config.ReleaseWatchRoute, src config.ReleaseWatchSource) bool {
	key := sourceKey(src)
	if key == "" {
		return false
	}
	return s.state.anyWaitingForSource(s.routeTargets(route), key)
}

func (s *State) anyWaitingForSource(targets []string, key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := 0; i < len(targets); i++ {
		dest, ok := s.destinations[targets[i]]
		if ok && !dest.Started && !slices.Contains(dest.Sources, key) {
			return true
		}
	}
	return false
}

type startedDestination struct {
	target   string
	recorded int
}

// startDestinations records items as the start point of src for each unstarted destination
// on route that has not polled src yet, logs one line per destination, and saves once before
// any delivery runs. When an earlier start point in this process is still unsaved, it retries
// that save before allowing delivery even if nothing starts now.
func (s *Service) startDestinations(route config.ReleaseWatchRoute, src config.ReleaseWatchSource, items []ReleaseItem) error {
	var started []startedDestination
	if key := sourceKey(src); key != "" {
		started = s.state.recordStartPoint(s.routeTargets(route), key, items, s.destinationSources())
	}
	if len(started) == 0 {
		if s.state.hasUnsavedStart() {
			return s.state.Save()
		}
		return nil
	}
	sourceID := sourceIdentifier(src)
	for i := 0; i < len(started); i++ {
		s.client.Logf("release-watch: destination %s starts now: %d releases of %s recorded as seen, nothing filed\n",
			started[i].target, started[i].recorded, sourceID)
	}
	return s.state.Save()
}

func (s *State) recordStartPoint(targets []string, key string, items []ReleaseItem, byTarget map[string][]string) []startedDestination {
	s.mu.Lock()
	defer s.mu.Unlock()
	var started []startedDestination
	for i := 0; i < len(targets); i++ {
		target := targets[i]
		dest, ok := s.destinations[target]
		if !ok || dest.Started || slices.Contains(dest.Sources, key) {
			continue
		}
		recorded := s.recordTargetStartItemsLocked(target, dest.Owed, items)
		s.advanceDestinationLocked(target, dest, key, byTarget[target])
		started = append(started, startedDestination{target: target, recorded: recorded})
	}
	if len(started) > 0 {
		s.unsaved = true
		s.unsavedStart = true
	}
	return started
}

func (s *State) recordTargetStartItemsLocked(target string, owed []string, items []ReleaseItem) int {
	recorded := 0
	for i := 0; i < len(items); i++ {
		if _, ok := slices.BinarySearch(owed, items[i].ID); ok {
			continue
		}
		s.touchSeenLocked(items[i].ID)
		s.addDeliveredLocked(items[i].ID, target)
		recorded++
	}
	return recorded
}

// oweUnstartedDestinations marks items as owed on each unstarted destination of route for
// which src has already given its start point and the item is not delivered yet, so a later
// start point from another source does not swallow a release that is already due.
func (s *Service) oweUnstartedDestinations(route config.ReleaseWatchRoute, src config.ReleaseWatchSource, items []ReleaseItem) {
	key := sourceKey(src)
	if key == "" || len(items) == 0 {
		return
	}
	s.state.recordOwed(s.routeTargets(route), key, items)
}

func (s *State) recordOwed(targets []string, key string, items []ReleaseItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := 0; i < len(targets); i++ {
		target := targets[i]
		dest, ok := s.destinations[target]
		if !ok || dest.Started || !slices.Contains(dest.Sources, key) {
			continue
		}
		if owed, changed := s.addOwedItemsLocked(target, dest.Owed, items); changed {
			dest.Owed = owed
			s.destinations[target] = dest
			s.unsaved = true
		}
	}
}

func (s *State) addOwedItemsLocked(target string, owed []string, items []ReleaseItem) ([]string, bool) {
	changed := false
	for i := 0; i < len(items); i++ {
		id := items[i].ID
		if id == "" || s.hasDeliveredLocked(id, target) {
			continue
		}
		if pos, ok := slices.BinarySearch(owed, id); !ok {
			owed = slices.Insert(owed, pos, id)
			changed = true
		}
	}
	return owed, changed
}

func (s *State) advanceDestinationLocked(target string, dest destinationState, key string, want []string) {
	dest.Sources = insertSorted(dest.Sources, key)
	if coversSorted(dest.Sources, want) {
		dest = destinationState{Started: true}
	}
	s.destinations[target] = dest
}

func (s *Service) seedSourceStartPoint(src config.ReleaseWatchSource, items []ReleaseItem) {
	s.state.recordSeededSource(sourceKey(src), items, s.destinationSources())
}

func (s *State) recordSeededSource(key string, items []ReleaseItem, byTarget map[string][]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	targets := slices.Sorted(maps.Keys(byTarget))
	for i := 0; i < len(items); i++ {
		s.touchSeenLocked(items[i].ID)
		s.addDeliveredLocked(items[i].ID, targets...)
	}
	if key == "" {
		return
	}
	for i := 0; i < len(targets); i++ {
		target := targets[i]
		want := byTarget[target]
		dest, ok := s.destinations[target]
		if !ok || dest.Started || !slices.Contains(want, key) || slices.Contains(dest.Sources, key) {
			continue
		}
		s.advanceDestinationLocked(target, dest, key, want)
	}
}
