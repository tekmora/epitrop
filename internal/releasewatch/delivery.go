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

// deliverItem delivers the item to every sink of the route that does not have it yet and has
// failures left. It reports whether it filed anything, also when a sink failed. The first sink
// that takes the item marks it seen, so until every sink has it the state holds which ones are
// done; each delivery saves both together. A sink that fails is left to a later pass and does
// not keep the item from the sinks after it.
func (s *Service) deliverItem(ctx context.Context, route config.ReleaseWatchRoute, item ReleaseItem, failures sinkFailures) (bool, error) {
	done := s.state.Pending(item.ID, route.Name)
	open := openSinks(route.Sinks, done)
	if len(open) == 0 {
		// The sink that was missing is no longer configured.
		s.state.SetPending(item.ID, route.Name, nil)
		return false, s.state.Save()
	}
	anyFiled, missed := false, false
	var failed error
	for i := 0; i < len(open); i++ {
		if failures.spent(open[i]) {
			missed = true
			continue
		}
		next := append(slices.Clone(done), open[i].key)
		if i == len(open)-1 && !missed {
			next = nil
		}
		s.state.SetPending(item.ID, route.Name, next)
		filed, err := s.deliverToSink(ctx, open[i].sink, item)
		anyFiled = anyFiled || filed
		if errors.Is(err, errUnsaved) {
			// The sink has the item and is not sent it again only because saving failed.
			return anyFiled, joinFailure(failed, err)
		}
		if err != nil {
			missed = true
			failures.count[open[i].key]++
			s.state.SetPending(item.ID, route.Name, done)
			failed = joinFailure(failed, err)
			continue
		}
		done = next
	}
	return anyFiled, failed
}

// canRetry reports whether a half delivered item is worth another delivery in this pass: one
// of the sinks it is open for has failures left. An item with no open sink only has its record
// removed.
func (s *Service) canRetry(route config.ReleaseWatchRoute, item ReleaseItem, failures sinkFailures) bool {
	open := openSinks(route.Sinks, s.state.Pending(item.ID, route.Name))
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

// openSink is a sink that does not have the item yet and its name in the state.
type openSink struct {
	sink config.ReleaseWatchSink
	key  string
}

// openSinks returns the sinks that are not in done. Sinks with one target are told apart by
// their place among each other: the second has the key of the first with #2 added. Removing or
// swapping such sinks while a delivery is open can send the item to that target twice.
func openSinks(sinks []config.ReleaseWatchSink, done []string) []openSink {
	open := make([]openSink, 0, len(sinks))
	count := make(map[string]int, len(sinks))
	for i := 0; i < len(sinks); i++ {
		key := sinkTarget(sinks[i])
		count[key]++
		if n := count[key]; n > 1 {
			key += "#" + strconv.Itoa(n)
		}
		if !slices.Contains(done, key) {
			open = append(open, openSink{sink: sinks[i], key: key})
		}
	}
	return open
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

// Pending returns the sinks of the route that have the item while another one does not;
// nil when the item is not half delivered.
func (s *State) Pending(id, route string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.pending[id][route])
}

// SetPending records the sinks of the route that have the item; none removes the record.
func (s *State) SetPending(id, route string, done []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(done) > 0 {
		if s.pending[id] == nil {
			s.pending[id] = make(map[string][]string)
		}
		s.pending[id][route] = done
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
