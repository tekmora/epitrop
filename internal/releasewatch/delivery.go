package releasewatch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"

	"github.com/tekmora/epitrop/internal/config"
)

// deliverItem delivers the item to every sink of the route that does not have it yet and
// reports whether it filed anything. The first sink that takes the item marks it seen, so
// until the last one has it the state holds which sinks are done; each delivery saves both
// together. A failure leaves the rest to the next pass.
func (s *Service) deliverItem(ctx context.Context, route config.ReleaseWatchRoute, item ReleaseItem) (bool, error) {
	done := s.state.Pending(item.ID, route.Name)
	open := openSinks(route.Sinks, done)
	if len(open) == 0 {
		// The sink that was missing is no longer configured.
		s.state.SetPending(item.ID, route.Name, nil)
		return false, s.state.Save()
	}
	anyFiled := false
	for i := 0; i < len(open); i++ {
		next := append(slices.Clone(done), sinkKey(open[i]))
		if i == len(open)-1 {
			next = nil
		}
		s.state.SetPending(item.ID, route.Name, next)
		filed, err := s.deliverToSink(ctx, open[i], item)
		if err != nil {
			// A sink that has the item and only failed to save is not sent it again.
			if !filed {
				s.state.SetPending(item.ID, route.Name, done)
			}
			return false, err
		}
		done = next
		anyFiled = anyFiled || filed
	}
	return anyFiled, nil
}

// openSinks returns the sinks whose key is not in done.
func openSinks(sinks []config.ReleaseWatchSink, done []string) []config.ReleaseWatchSink {
	open := make([]config.ReleaseWatchSink, 0, len(sinks))
	for i := 0; i < len(sinks); i++ {
		if !slices.Contains(done, sinkKey(sinks[i])) {
			open = append(open, sinks[i])
		}
	}
	return open
}

// sinkKey names a sink in the state. A topic is all a reader needs to read its
// notifications, so the key holds only its hash.
func sinkKey(sink config.ReleaseWatchSink) string {
	if sink.GitHubIssue != nil {
		return "github_issue:" + sink.GitHubIssue.Repo + " " + strings.Join(sink.GitHubIssue.Labels, ",")
	}
	if sink.Ntfy != nil {
		sum := sha256.Sum256([]byte(sink.Ntfy.Topic))
		return "ntfy:" + hex.EncodeToString(sum[:8])
	}
	return ""
}

// deliverToSink delivers the item to the one sink kind the entry names and reports whether
// it filed anything, also when saving that failed.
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
