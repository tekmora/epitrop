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
// that routes to it, and while it has not, which sources have given their start point.
type destinationState struct {
	Started bool     `json:"started"`
	Sources []string `json:"sources,omitempty"`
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
		return nil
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

func (s *State) dropTargetEverywhereLocked(target string) []droppedDelivery {
	var dropped []droppedDelivery
	for id := range s.pending {
		dropped = append(dropped, s.dropTargetFromPendingLocked(id, "", target)...)
	}
	return dropped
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
	if !slices.Equal(kept, dest.Sources) {
		return destinationState{Started: false, Sources: kept}, true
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

// startDestinations records items as the start point of src for each unstarted destination
// on route that has not polled src yet, logs one line per destination, and saves once before
// any delivery runs.
func (s *Service) startDestinations(route config.ReleaseWatchRoute, src config.ReleaseWatchSource, items []ReleaseItem) error {
	key := sourceKey(src)
	if key == "" {
		return nil
	}
	started := s.state.recordStartPoint(s.routeTargets(route), key, items, s.destinationSources())
	if len(started) == 0 {
		return nil
	}
	sourceID := sourceIdentifier(src)
	for i := 0; i < len(started); i++ {
		s.client.Logf("release-watch: destination %s starts now: %d releases of %s recorded as seen, nothing filed\n",
			started[i], len(items), sourceID)
	}
	return s.state.Save()
}

func (s *State) recordStartPoint(targets []string, key string, items []ReleaseItem, byTarget map[string][]string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var started []string
	for i := 0; i < len(targets); i++ {
		target := targets[i]
		dest, ok := s.destinations[target]
		if !ok || dest.Started || slices.Contains(dest.Sources, key) {
			continue
		}
		for j := 0; j < len(items); j++ {
			s.touchSeenLocked(items[j].ID)
			s.addDeliveredLocked(items[j].ID, target)
		}
		s.advanceDestinationLocked(target, dest, key, byTarget[target])
		started = append(started, target)
	}
	if len(started) > 0 {
		s.unsaved = true
	}
	return started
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
