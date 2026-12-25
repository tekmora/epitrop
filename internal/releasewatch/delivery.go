package releasewatch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/tekmora/epitrop/internal/config"
)

// errUnsaved is the cause of a delivery whose sink has the item while the state file does
// not say so.
var errUnsaved = errors.New("sink has the item, but the seen-set was not saved")

// markDelivered saves that a sink has the item.
func markDelivered(state *State, id string) error {
	state.MarkSeen(id)
	if err := state.Save(); err != nil {
		return fmt.Errorf("%w: %w", errUnsaved, err)
	}
	return nil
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

// deliverItem delivers the item to every sink of the route that it is open for and that has
// failures left. It reports whether it filed anything, also when a sink failed. The first sink
// that takes the item marks it seen, so until every sink has it the state holds which ones are
// missing; each delivery saves both together. A sink that fails is left to a later pass and
// does not keep the item from the sinks after it.
func (s *Service) deliverItem(ctx context.Context, route config.ReleaseWatchRoute, item ReleaseItem, failures sinkFailures) (bool, error) {
	halfDelivered := len(s.state.Pending(item.ID, route.Name).Sinks) > 0
	saved, err := s.dropRemovedSinks(route, item.ID)
	if err != nil || (halfDelivered && len(saved.Sinks) == 0) {
		return false, err
	}
	open := openSinks(route.Sinks, saved.Sinks)
	missing := sinkKeys(open)
	anyFiled := false
	var failed error
	for i := 0; i < len(open); i++ {
		key := open[i].key
		if failures.spent(open[i]) {
			continue
		}
		rest := slices.DeleteFunc(slices.Clone(missing), func(k string) bool { return k == key })
		next := pendingDelivery{Sinks: rest, Filtered: recordFiltered(item, halfDelivered, saved)}
		s.state.SetPending(item.ID, route.Name, next)
		filed, err := s.deliverToSink(ctx, open[i].sink, item)
		anyFiled = anyFiled || filed
		if errors.Is(err, errUnsaved) {
			// The sink has the item, and the pass tries to save that again at its end.
			return anyFiled, joinFailure(failed, err)
		}
		if err != nil {
			failures.count[key]++
			s.state.SetPending(item.ID, route.Name, saved)
			failed = joinFailure(failed, err)
			continue
		}
		missing, saved = rest, next
	}
	return anyFiled, failed
}

// recordFiltered reports whether an open delivery of the item is left to filtered sources only.
// A retry keeps what the first delivery recorded, so whoever could finish it still can.
func recordFiltered(item ReleaseItem, halfDelivered bool, saved pendingDelivery) bool {
	return item.Filtered && (!halfDelivered || saved.Filtered)
}

// onlyDrops reports whether the item has an open delivery and the route no longer has any sink
// of it, so delivering the item sends nothing.
func (s *Service) onlyDrops(route config.ReleaseWatchRoute, id string) bool {
	saved := s.state.Pending(id, route.Name).Sinks
	return len(saved) > 0 && len(openSinks(route.Sinks, saved)) == 0
}

// dropRemovedSinks ends the open delivery of the item to each sink the route no longer has and
// returns what is left of it. A changed repository or topic makes another sink, so a line in
// the log names what is dropped: nothing else would say that the release does not reach it.
func (s *Service) dropRemovedSinks(route config.ReleaseWatchRoute, id string) (pendingDelivery, error) {
	saved := s.state.Pending(id, route.Name)
	if len(saved.Sinks) == 0 {
		return saved, nil
	}
	left := sinkKeys(openSinks(route.Sinks, saved.Sinks))
	if len(left) == len(saved.Sinks) {
		return saved, nil
	}
	for i := 0; i < len(saved.Sinks); i++ {
		if !slices.Contains(left, saved.Sinks[i]) {
			s.client.Logf("release-watch: dropped the open delivery of %s to %s: route %s no longer has that sink\n", id, saved.Sinks[i], route.Name)
		}
	}
	saved.Sinks = left
	s.state.SetPending(id, route.Name, saved)
	return saved, s.state.Save()
}

// canRetry reports whether a half delivered item is worth another delivery in this pass: one
// of the sinks it is open for has failures left. An item with no open sink only has its record
// removed.
func (s *Service) canRetry(route config.ReleaseWatchRoute, item ReleaseItem, failures sinkFailures) bool {
	open := openSinks(route.Sinks, s.state.Pending(item.ID, route.Name).Sinks)
	return len(open) == 0 || slices.ContainsFunc(open, func(o openSink) bool { return !failures.spent(o) })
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

// openSink is a sink an item is still to be delivered to and its name in the state.
type openSink struct {
	sink config.ReleaseWatchSink
	key  string
}

// openSinks returns the sinks named in missing, or every sink when missing is empty: the item
// is new then. A sink the route got after a half delivery is not in missing, so it does not get
// that item. Sinks with one target are told apart by their place among each other: the second
// has the key of the first with #2 added. Changing the order or number of such sinks while a
// delivery is open can finish it at the wrong one of them, or end it.
func openSinks(sinks []config.ReleaseWatchSink, missing []string) []openSink {
	open := make([]openSink, 0, len(sinks))
	count := make(map[string]int, len(sinks))
	for i := 0; i < len(sinks); i++ {
		key := sinkTarget(sinks[i])
		count[key]++
		if n := count[key]; n > 1 {
			key += "#" + strconv.Itoa(n)
		}
		if len(missing) == 0 || slices.Contains(missing, key) {
			open = append(open, openSink{sink: sinks[i], key: key})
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

// sinkTarget names where a sink delivers to. A topic is all a reader needs to read its
// notifications, so the key holds only its hash. Labels and priority are left out: changing
// them does not make another sink.
func sinkTarget(sink config.ReleaseWatchSink) string {
	if sink.GitHubIssue != nil {
		return "github_issue:" + sink.GitHubIssue.Repo
	}
	if sink.Ntfy != nil {
		sum := sha256.Sum256([]byte(sink.Ntfy.Topic))
		return "ntfy:" + hex.EncodeToString(sum[:8])
	}
	return ""
}

// deliverToSink delivers the item to the one sink kind the entry names and reports whether
// it filed anything.
func (s *Service) deliverToSink(ctx context.Context, sink config.ReleaseWatchSink, item ReleaseItem) (bool, error) {
	if sink.GitHubIssue != nil {
		return DeliverGitHubIssue(ctx, s.client, s.state, sink.GitHubIssue, item)
	}
	if sink.Ntfy != nil {
		return DeliverNtfy(ctx, s.client, s.state, sink.Ntfy, item)
	}
	return false, nil
}

// pendingDelivery is what is left of a delivery that only some sinks of a route took.
type pendingDelivery struct {
	// Sinks are the keys of the sinks that do not have the item yet.
	Sinks []string `json:"sinks"`
	// Filtered says that the item came from a filtered source. A source that does not know
	// what the filter could not check must not finish the delivery without saying so.
	Filtered bool `json:"filtered,omitempty"`
}

// open reports whether the item, as its source lists it now, can finish the delivery.
func (p pendingDelivery) open(item ReleaseItem) bool {
	return len(p.Sinks) > 0 && (item.Filtered || !p.Filtered)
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

// prunePendingLocked drops the records of items the seen-set no longer holds: those are
// new again, and it bounds the records by the seen-set.
func (s *State) prunePendingLocked() {
	for id := range s.pending {
		if _, ok := s.seen[id]; !ok {
			delete(s.pending, id)
		}
	}
}
