package releasewatch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/tekmora/epitrop/internal/config"
)

// errUnsaved is the cause of a delivery whose sink has the item while the state file does
// not say so.
var errUnsaved = errors.New("sink has the item, but the seen-set was not saved")

// markDelivered saves that a sink with target took the item, clears any open delivery to
// that target on other routes, and writes the seen-set once.
func markDelivered(state *State, id string, routeName, target string) error {
	if err := state.recordDelivery(id, routeName, target); err != nil {
		return fmt.Errorf("%w: %w", errUnsaved, err)
	}
	return nil
}

func (s *State) recordDelivery(id string, routeName, target string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markSeenLocked(id)
	s.addDeliveredLocked(id, target)
	s.dropTargetFromPendingLocked(id, routeName, target)
	err := s.saveLocked()
	s.unsaved = err != nil
	return err
}

func sinkKeyTarget(key string) string {
	target, _, _ := strings.Cut(key, "@")
	return target
}

// droppedDelivery names one open sink delivery ended because its route or destination left.
type droppedDelivery struct {
	id, route, sink string
}

func (s *Service) logDroppedDelivery(id, sinkKey, routeName string) {
	s.client.Logf("release-watch: dropped the open delivery of %s to %s: route %s no longer has that sink\n", id, sinkKey, routeName)
}

func splitTargetSinks(sinks []string, target string) (kept, dropped []string) {
	for i := 0; i < len(sinks); i++ {
		if sinkKeyTarget(sinks[i]) == target {
			dropped = append(dropped, sinks[i])
		} else {
			kept = append(kept, sinks[i])
		}
	}
	return kept, dropped
}

// dropTargetFromPendingLocked removes every sink with target from the open deliveries of id,
// except on keepRoute when set, and returns what it removed.
func (s *State) dropTargetFromPendingLocked(id, keepRoute, target string) []droppedDelivery {
	if target == "" {
		return nil
	}
	var out []droppedDelivery
	for route, left := range s.pending[id] {
		if keepRoute != "" && route == keepRoute {
			continue
		}
		kept, dropped := splitTargetSinks(left.Sinks, target)
		if len(dropped) == 0 {
			continue
		}
		for i := 0; i < len(dropped); i++ {
			out = append(out, droppedDelivery{id: id, route: route, sink: dropped[i]})
		}
		s.setPendingLocked(id, route, left.withSinks(kept))
	}
	return out
}

// sinkFailures counts the failed deliveries of one source in one pass by the key of the sink.
// A sink that failed limit times gets nothing more of that source in the pass. A retry that
// fails at every sink uses up no room under the caps, so this is what bounds those.
type sinkFailures struct {
	count map[string]int
	limit int
}

func (f sinkFailures) spent(sink openSink) bool {
	return f.count[sink.key] >= f.limit
}

// deliverItem delivers the item to every sink of the route that it is open or held-due for and
// that has failures left. It reports whether it filed anything, also when a sink failed. Each
// sink that takes the item saves its target in delivered together with any remaining open or
// same-target sinks on the route; a held destination where no sink takes the item keeps its
// held entry and leaves pending untouched.
func (s *Service) deliverItem(ctx context.Context, route config.ReleaseWatchRoute, srcKey string, item ReleaseItem, failures sinkFailures) (bool, error) {
	saved := s.state.Pending(item.ID, route.Name)
	halfDelivered := len(saved.Sinks) > 0
	if halfDelivered && saved.open(item) {
		var err error
		saved, err = s.dropRemovedSinks(route, item)
		if err != nil {
			return false, err
		}
	}
	open := s.dueSinks(route.Sinks, srcKey, item, halfDelivered, saved)
	if len(open) == 0 {
		return false, nil
	}
	return s.deliverOpenSinks(ctx, route.Name, item, open, halfDelivered, saved, failures)
}

func (s *Service) deliverOpenSinks(ctx context.Context, routeName string, item ReleaseItem, open []openSink, halfDelivered bool, saved pendingDelivery, failures sinkFailures) (bool, error) {
	progress := newPendingProgress(s.state, item, open, halfDelivered, saved)
	anyFiled := false
	var failed error
	for i := 0; i < len(open); i++ {
		if failures.spent(open[i]) {
			continue
		}
		rest, next := progress.stage(s.state, routeName, item, open[i])
		filed, err := s.deliverToSink(ctx, routeName, open[i].sink, item)
		if filed {
			anyFiled = true
		}
		if errors.Is(err, errUnsaved) {
			// The sink has the item, and the pass tries to save that again at its end.
			return anyFiled, joinFailure(failed, err)
		}
		if err != nil {
			failures.count[open[i].key]++
			progress.revert(s.state, item.ID, routeName)
			failed = joinFailure(failed, err)
			continue
		}
		progress.commit(open[i].target, rest, next)
	}
	return anyFiled, s.saveNewPending(progress.dirty, failed)
}

// saveNewPending saves a newly created pending record when every unheld sink failed after any
// earlier save.
func (s *Service) saveNewPending(dirty bool, failed error) error {
	if !dirty {
		return failed
	}
	if err := s.state.Save(); err != nil {
		return joinFailure(failed, err)
	}
	return failed
}

// onlyDrops reports whether delivering the item only removes an open delivery whose sinks left
// the route and tries no sink.
func (s *Service) onlyDrops(route config.ReleaseWatchRoute, srcKey string, item ReleaseItem) bool {
	saved := s.state.Pending(item.ID, route.Name)
	return saved.open(item) && len(s.dueSinks(route.Sinks, srcKey, item, true, saved)) == 0
}

// dropRemovedSinks ends the open delivery of the item to each open sink the route no longer has
// and returns what is left of it. A changed repository, topic or server makes another sink, so
// a line in the log names what is dropped: nothing else would say that the release does not
// reach it. Sinks that item may not finish stay untouched.
func (s *Service) dropRemovedSinks(route config.ReleaseWatchRoute, item ReleaseItem) (pendingDelivery, error) {
	saved := s.state.Pending(item.ID, route.Name)
	if !saved.open(item) {
		return saved, nil
	}
	all := openSinks(s.client.sinkServers(), route.Sinks, nil)
	next := s.rewriteOpenPending(route.Name, item, all, saved)
	if pendingEqual(next, saved) {
		return saved, nil
	}
	s.state.SetPending(item.ID, route.Name, next)
	return next, s.state.Save()
}

func (s *Service) rewriteOpenPending(routeName string, item ReleaseItem, all []openSink, saved pendingDelivery) pendingDelivery {
	nextSinks := make([]string, 0, len(saved.Sinks))
	filtered := make(map[string]bool, len(saved.Sinks))
	for i := 0; i < len(saved.Sinks); i++ {
		oldKey := saved.Sinks[i]
		oldFiltered := saved.keyFiltered(oldKey)
		if !saved.keyOpen(oldKey, item) {
			nextSinks = append(nextSinks, oldKey)
			filtered[oldKey] = true
			continue
		}
		idx := slices.IndexFunc(all, func(o openSink) bool { return o.answers(oldKey) })
		if idx < 0 {
			s.logDroppedDelivery(item.ID, oldKey, routeName)
			continue
		}
		newKey := all[idx].key
		nextSinks = append(nextSinks, newKey)
		filtered[newKey] = filtered[newKey] || oldFiltered
	}
	return buildPendingDelivery(nextSinks, func(key string) bool { return filtered[key] })
}

// canRetry reports whether a retry or held item is worth another delivery in this pass: one of
// the sinks due for it has failures left, or an open delivery whose sinks left the route only
// needs its record removed.
func (s *Service) canRetry(route config.ReleaseWatchRoute, srcKey string, item ReleaseItem, failures sinkFailures) bool {
	saved := s.state.Pending(item.ID, route.Name)
	pendingOpen := saved.open(item)
	open := s.dueSinks(route.Sinks, srcKey, item, len(saved.Sinks) > 0, saved)
	if pendingOpen && len(open) == 0 {
		return true
	}
	return slices.ContainsFunc(open, func(o openSink) bool { return !failures.spent(o) })
}

// joinFailure adds the failure of one sink to those before it. A throttle ends the pass
// without failing it, so it gives way to any other cause; otherwise it would hide that one.
func joinFailure(failed, err error) error {
	if failed == nil || errors.Is(failed, ErrThrottled) {
		return err
	}
	if errors.Is(err, ErrThrottled) {
		return failed
	}
	return errors.Join(failed, err)
}

// openSink is a sink an item is still to be delivered to and its name in the state. The name
// holds the target, a hash of the other settings and, when the route has more than one sink
// with the target, a number that is above 1 only for a repeated identical sink:
// "target@settings" or "target@settings#1". It does not depend on the order of the sinks.
type openSink struct {
	sink   config.ReleaseWatchSink
	target string
	// key is the name of the sink in the state.
	key string
	// alone says that no other sink of the route has the target.
	alone bool
	// held says that target owes the item through a held start point outside pending.
	held bool
}

// answers reports whether the sink is the one the state recorded under key. A sink that has
// been the only one with its target since then stays the same when its labels or priority change.
// Among several with one target those settings are what tells them apart.
func (o openSink) answers(key string) bool {
	if strings.TrimSuffix(key, "#1") == strings.TrimSuffix(o.key, "#1") {
		return true
	}
	target, _, _ := strings.Cut(key, "@")
	return o.alone && !strings.Contains(key, "#") && target == o.target
}

// openSinks returns the sinks named in missing, or every sink when missing is empty: the item
// is new then. A sink the route got after a half delivery is not in missing, so it does not get
// that item.
func openSinks(servers sinkServers, sinks []config.ReleaseWatchSink, missing []string) []openSink {
	targets := make(map[string]int, len(sinks))
	for i := 0; i < len(sinks); i++ {
		targets[servers.target(sinks[i])]++
	}
	open := make([]openSink, 0, len(sinks))
	same := make(map[string]int, len(sinks))
	for i := 0; i < len(sinks); i++ {
		o := openSink{sink: sinks[i], target: servers.target(sinks[i])}
		o.key = o.target + "@" + sinkSettings(sinks[i])
		o.alone = targets[o.target] == 1
		if !o.alone {
			same[o.key]++
			o.key += "#" + strconv.Itoa(same[o.key])
		}
		if len(missing) == 0 || slices.ContainsFunc(missing, o.answers) {
			open = append(open, o)
		}
	}
	return open
}

func sinkKeys(sinks []openSink) []string {
	keys := make([]string, 0, len(sinks))
	for i := 0; i < len(sinks); i++ {
		keys = append(keys, sinks[i].key)
	}
	return keys
}

// sinkServers are the servers the sinks of a pass deliver to.
type sinkServers struct {
	gitHub, ntfy string
}

func (c *Client) sinkServers() sinkServers {
	return sinkServers{gitHub: serverName(c.gitHubBaseURL), ntfy: serverName(c.ntfyBaseURL)}
}

// serverName is what tells one server from another: a login in the address, the case of the
// host and a slash at the end do not.
func serverName(base *url.URL) string {
	return strings.ToLower(base.Scheme+"://"+base.Host) + strings.TrimRight(base.Path, "/")
}

// target names where a sink delivers to. GitHub ignores repository case, whereas ntfy topics
// keep theirs. The same repository or topic on another server is another target, and a topic
// key holds only its hash because the topic alone lets a reader read its notifications.
func (s sinkServers) target(sink config.ReleaseWatchSink) string {
	if sink.GitHubIssue != nil {
		return "github_issue:" + strings.ToLower(sink.GitHubIssue.Repo) + ":" + shortHash(s.gitHub)
	}
	if sink.Ntfy != nil {
		return "ntfy:" + shortHash(s.ntfy+"/"+sink.Ntfy.Topic)
	}
	return ""
}

func shortHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:8])
}

// sinkSettings is a hash of what a sink has besides its target: labels or priority.
func sinkSettings(sink config.ReleaseWatchSink) string {
	settings := ""
	if sink.GitHubIssue != nil {
		settings = fmt.Sprintf("%q", sink.GitHubIssue.Labels)
	}
	if sink.Ntfy != nil {
		settings = strconv.Itoa(sink.Ntfy.Priority)
	}
	return shortHash(settings)
}

// deliverToSink delivers the item to the one sink kind the entry names and reports whether
// it filed anything.
func (s *Service) deliverToSink(ctx context.Context, routeName string, sink config.ReleaseWatchSink, item ReleaseItem) (bool, error) {
	if sink.GitHubIssue != nil {
		return deliverGitHubIssue(ctx, s.client, s.state, routeName, sink.GitHubIssue, item)
	}
	if sink.Ntfy != nil {
		return deliverNtfy(ctx, s.client, s.state, routeName, sink.Ntfy, item)
	}
	return false, nil
}

// pendingDelivery is what is left of a delivery that only some sinks of a route took.
type pendingDelivery struct {
	// Sinks are the keys of the sinks that do not have the item yet.
	Sinks []string `json:"sinks"`
	// Filtered says that at least one sink in Sinks came from a filtered source. A source that
	// does not know what the filter could not check must not finish such a sink without saying so.
	Filtered bool `json:"filtered,omitempty"`
	// Unfiltered names the keys in Sinks that any source may finish while Filtered is true.
	Unfiltered []string `json:"unfiltered,omitempty"`
}

// open reports whether the item, as its source lists it now, can finish at least one sink in
// the delivery.
func (p pendingDelivery) open(item ReleaseItem) bool {
	if len(p.Sinks) == 0 {
		return false
	}
	if item.Filtered || !p.Filtered {
		return true
	}
	return slices.ContainsFunc(p.Sinks, func(key string) bool { return slices.Contains(p.Unfiltered, key) })
}

// Pending returns what is left of the delivery of the item on the route; it names no sink
// when the item is not half delivered.
func (s *State) Pending(id, route string) pendingDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending[id][route]
}

// SetPending records what is left of a delivery; one without sinks removes the record.
func (s *State) SetPending(id, route string, left pendingDelivery) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setPendingLocked(id, route, left)
}

func (s *State) setPendingLocked(id, route string, left pendingDelivery) {
	left = normalizePending(left)
	if len(left.Sinks) > 0 {
		if s.pending[id] == nil {
			s.pending[id] = make(map[string]pendingDelivery)
		}
		s.pending[id][route] = left
		return
	}
	delete(s.pending[id], route)
	if len(s.pending[id]) == 0 {
		delete(s.pending, id)
	}
}

// ClearPending ends the open delivery of the item on every route, marks its targets delivered
// so a later pass does not deliver it again, and returns what it ended, by route.
func (s *State) ClearPending(id string) map[string]pendingDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	ended := s.pending[id]
	s.markEndedDeliveredLocked(id, ended)
	delete(s.pending, id)
	return ended
}

func (s *State) markEndedDeliveredLocked(id string, routes map[string]pendingDelivery) {
	if len(routes) == 0 {
		return
	}
	s.markSeenLocked(id)
	for _, left := range routes {
		for i := 0; i < len(left.Sinks); i++ {
			s.addDeliveredLocked(id, sinkKeyTarget(left.Sinks[i]))
		}
	}
}

// prunePendingLocked drops the records of items the seen-set does not hold: those are new.
func (s *State) prunePendingLocked() {
	for id, routes := range s.pending {
		if _, ok := s.seen[id]; !ok {
			delete(s.pending, id)
			continue
		}
		for route, left := range routes {
			if len(left.Sinks) == 0 {
				delete(routes, route)
			}
		}
		if len(routes) == 0 {
			delete(s.pending, id)
		}
	}
}

// TrimPending ends the open deliveries of the oldest items beyond limit and returns what it
// ended, by item and route. Each given-up target is added to delivered so a later pass does
// not deliver it as new. The caller saves; until then the file counts as behind.
func (s *State) TrimPending(limit int) map[string]map[string]pendingDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := s.oldestFirstLocked(func(id string) bool { return len(s.pending[id]) > 0 })
	if len(ids) <= limit {
		return nil
	}
	ids = ids[:len(ids)-limit]
	ended := make(map[string]map[string]pendingDelivery, len(ids))
	for i := 0; i < len(ids); i++ {
		ended[ids[i]] = s.pending[ids[i]]
		s.markEndedDeliveredLocked(ids[i], s.pending[ids[i]])
		delete(s.pending, ids[i])
	}
	s.unsaved = true
	return ended
}

// trimPending keeps the number of open deliveries bounded. A sink that is down for long enough
// to pass the bound loses the oldest ones, so each gets a line in the log.
func (s *Service) trimPending() {
	for id, routes := range s.state.TrimPending(MaxPendingRecords) {
		for route, left := range routes {
			s.client.Logf("release-watch: gave up the open delivery of %s to %s: route %s: more than %d releases have one\n", id, strings.Join(left.Sinks, ", "), route, MaxPendingRecords)
		}
	}
}
