package releasewatch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tekmora/epitrop/internal/config"
)

const (
	maxWatchLoopIterations = 1000000
	// passTimeout bounds one pass: every source, issue search and delivery it makes.
	passTimeout = 10 * time.Minute
)

type Service struct {
	cfg    config.Config
	client *Client
	state  *State
}

func NewService(cfg config.Config, clientOpts ClientOptions) (*Service, error) {
	stateDir := cfg.ReleaseWatch.StateDir
	if stateDir == "" && len(cfg.ReleaseWatch.Routes) > 0 {
		return nil, errors.New("state_dir is required when routes are configured")
	}
	var state *State
	var err error
	if stateDir != "" {
		state, err = LoadState(stateDir)
		if err != nil {
			return nil, fmt.Errorf("load state: %w", err)
		}
	} else {
		state = newState("")
	}

	if clientOpts.RateLimitFloor <= 0 {
		clientOpts.RateLimitFloor = cfg.ReleaseWatch.RateLimitFloor
	}
	client, err := NewClient(clientOpts)
	if err != nil {
		return nil, fmt.Errorf("create client: %w", err)
	}

	return &Service{
		cfg:    cfg,
		client: client,
		state:  state,
	}, nil
}

func (s *Service) State() *State {
	return s.state
}

// Run makes one pass with once, else a pass every interval until ctx ends. A supervisor
// stop cancels ctx; that ends the loop cleanly and is not an error. Reaching ctx's runtime
// bound is an error, so a restart policy starts a fresh process. A failed pass is logged
// and the loop goes on: upstream outages are expected to pass.
func (s *Service) Run(ctx context.Context, once bool, interval time.Duration) error {
	if once {
		return s.timedPass(ctx)
	}
	if interval <= 0 {
		interval = time.Hour
	}
	for iter := 0; iter < maxWatchLoopIterations; iter++ {
		if err := s.timedPass(ctx); err != nil {
			s.client.Logf("release-watch: pass error: %v\n", err)
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("release-watch: runtime bound reached: %w", ctx.Err())
			}
			return nil
		case <-time.After(interval):
		}
	}
	return nil
}

func (s *Service) timedPass(ctx context.Context) error {
	passCtx, cancel := context.WithTimeout(ctx, passTimeout)
	defer cancel()
	return s.RunPass(passCtx)
}

// passTally counts what one pass did, for its summary line and its error.
type passTally struct {
	// start is the time of the pass. Poll times are taken from it, so the length of a pass
	// does not move the next due time.
	start                                                  time.Time
	polled, failedPolls, notDue, newItems, filed, deferred int
	failed                                                 []string
}

// RunPass makes one pass over every route and ends it with one summary line, so a pass
// that finds nothing new still leaves a line in the job log (#271). The rate-limit
// throttle belongs to one pass: a later pass asks GitHub again.
func (s *Service) RunPass(ctx context.Context) error {
	s.client.ResetThrottle()
	s.syncDestinations()
	tally := passTally{start: time.Now()}
	maxActions := s.cfg.ReleaseWatch.MaxActionsPerRun
	if maxActions <= 0 {
		maxActions = config.DefaultMaxActionsPerRun
	}

	throttled := false
	for r := 0; r < len(s.cfg.ReleaseWatch.Routes); r++ {
		err := s.processRoute(ctx, s.cfg.ReleaseWatch.Routes[r], &tally, maxActions)
		if err != nil && errors.Is(err, ErrThrottled) {
			throttled = true
			break
		}
	}
	s.trimPending()
	s.saveAgain(&tally)
	s.logPassSummary(tally, throttled)

	if len(tally.failed) > 0 {
		return fmt.Errorf("release-watch pass failed: %s", strings.Join(tally.failed, ", "))
	}
	return nil
}

// saveAgain saves the seen-set once more when the file is behind at the end of a pass. Without it a
// delivery that could not be saved stays out of the file until something else is saved, and a
// restart before that repeats it.
func (s *Service) saveAgain(tally *passTally) {
	if !s.state.Unsaved() {
		return
	}
	if err := s.state.Save(); err != nil {
		s.client.Logf("release-watch: save seen-set failed: %v\n", err)
		if !slices.Contains(tally.failed, "seen-set") {
			tally.failed = append(tally.failed, "seen-set")
		}
	}
}

func (s *Service) logPassSummary(tally passTally, throttled bool) {
	end := ""
	if tally.notDue > 0 {
		end = fmt.Sprintf("; %d sources not due", tally.notDue)
	}
	if throttled {
		end += "; stopped early by the rate-limit throttle"
	}
	s.client.Logf("release-watch: pass done: sources %d polled, %d failed; releases %d new, %d filed, %d deferred%s\n",
		tally.polled, tally.failedPolls, tally.newItems, tally.filed, tally.deferred, end)
}

func (s *Service) processRoute(ctx context.Context, route config.ReleaseWatchRoute, tally *passTally, maxActions int) error {
	for i := 0; i < len(route.Sources); i++ {
		if !s.pollDue(route, route.Sources[i], tally.start) {
			tally.notDue++
			continue
		}
		if err := s.processSource(ctx, route, route.Sources[i], tally, maxActions); err != nil {
			return err
		}
	}
	return nil
}

// processSource polls one source and delivers what is new. It returns only ErrThrottled; any
// other failure is logged and counted, and the pass goes on.
func (s *Service) processSource(ctx context.Context, route config.ReleaseWatchRoute, src config.ReleaseWatchSource, tally *passTally, maxActions int) error {
	sourceID := sourceIdentifier(src)
	items, err := FetchSource(ctx, s.client, src)
	if errors.Is(err, ErrThrottled) {
		return ErrThrottled
	}
	tally.polled++
	if err != nil {
		s.client.Logf("release-watch: source %s failed: %v\n", sourceID, err)
		tally.failedPolls++
		tally.failed = append(tally.failed, sourceID)
		return nil
	}
	if err = s.startDestinations(route, src, items); err != nil {
		s.client.Logf("release-watch: save seen-set failed: %v\n", err)
		tally.failed = append(tally.failed, "seen-set")
		return nil
	}
	open := tally.deferred + len(tally.failed)
	if err = s.processSourceItems(ctx, route, sourceKey(src), items, tally, maxActions); err != nil {
		return err
	}
	// A deferred or failed item is tried on the next pass, so its source stays due.
	if tally.deferred+len(tally.failed) > open {
		return nil
	}
	if err = s.recordPoll(route.Name, src, tally.start); err != nil {
		s.client.Logf("release-watch: record poll of %s failed: %v\n", sourceID, err)
		tally.failed = append(tally.failed, "poll-time:"+sourceID)
	}
	return nil
}

// pollDue reports whether the source is to be polled on this pass. A source without an
// interval, one whose route has a destination waiting for a start point from it, or one whose
// key cannot be built always is.
func (s *Service) pollDue(route config.ReleaseWatchRoute, src config.ReleaseWatchSource, now time.Time) bool {
	if s.needsStartPoint(route, src) {
		return true
	}
	interval := pollInterval(src)
	if interval <= 0 {
		return true
	}
	key, err := pollKey(route.Name, src)
	return err != nil || s.state.PollDue(key, interval, now)
}

// recordPoll saves now as the poll time of a source with an interval; for any other it does nothing.
func (s *Service) recordPoll(routeName string, src config.ReleaseWatchSource, now time.Time) error {
	if pollInterval(src) <= 0 {
		return nil
	}
	key, err := pollKey(routeName, src)
	if err != nil {
		return err
	}
	return s.state.RecordPoll(key, now)
}

func (s *Service) processSourceItems(ctx context.Context, route config.ReleaseWatchRoute, srcKey string, items []ReleaseItem, tally *passTally, maxActions int) error {
	todo, unseen := s.itemsToDeliver(route, srcKey, items)
	tally.newItems += unseen
	perCap := s.perSourceCap()
	used := 0
	failures := sinkFailures{count: make(map[string]int, len(route.Sinks)), limit: perCap}
	for i := 0; i < len(todo); i++ {
		item := todo[i]
		isNew := i < unseen
		if used >= perCap || tally.filed >= maxActions || (!isNew && !s.canRetry(route, srcKey, item, failures)) {
			s.client.Logf("release-watch: deferred %s (cap)\n", item.ID)
			tally.deferred++
			continue
		}
		drops := s.onlyDrops(route, srcKey, item)
		filed, err := s.deliverItem(ctx, route, srcKey, item, failures)
		if isNew || filed || usesRoom(drops, err) {
			used++
		}
		if err = s.tallyDelivery(tally, item, filed, err); err != nil {
			return err
		}
	}
	return nil
}

// usesRoom reports whether a retry that filed nothing counts against the cap: it does when a
// sink answered that it already has the item, and not when it failed or only dropped a sink.
func usesRoom(drops bool, err error) bool {
	return err == nil && !drops
}

// tallyDelivery counts one delivery and logs its failure. It returns only an error that ends
// the pass.
func (s *Service) tallyDelivery(tally *passTally, item ReleaseItem, filed bool, err error) error {
	if filed {
		tally.filed++
	}
	if errors.Is(err, ErrThrottled) {
		return ErrThrottled
	}
	if err != nil {
		s.client.Logf("release-watch: delivery %s failed: %v\n", item.ID, err)
		tally.failed = append(tally.failed, fmt.Sprintf("delivery:%s", item.ID))
	}
	return nil
}

func (s *Service) perSourceCap() int {
	if limit := s.cfg.ReleaseWatch.PerSourceCap; limit > 0 {
		return limit
	}
	return config.DefaultPerSourceCap
}

type itemKind uint8

const (
	itemSkip itemKind = iota
	itemNew
	itemRetry
)

func (s *Service) classifyItem(route config.ReleaseWatchRoute, srcKey string, item ReleaseItem) itemKind {
	saved := s.state.Pending(item.ID, route.Name)
	halfDelivered := len(saved.Sinks) > 0
	pendingOpen := saved.open(item)
	open := s.dueSinks(route.Sinks, srcKey, item, saved, saved)
	if halfDelivered {
		if pendingOpen || len(open) > 0 {
			return itemRetry
		}
		return itemSkip
	}
	if slices.ContainsFunc(open, func(o openSink) bool { return !o.held }) {
		return itemNew
	}
	if len(open) > 0 {
		return itemRetry
	}
	return itemSkip
}

// itemsToDeliver returns the items to deliver and how many of them are new. New items have no
// pending record on the route and at least one unheld unserved sink; they come before retries
// (including open records also due for another destination) and held items so a sink that stays
// down does not use up the per-source cap of the others.
func (s *Service) itemsToDeliver(route config.ReleaseWatchRoute, srcKey string, items []ReleaseItem) ([]ReleaseItem, int) {
	unseen := make([]ReleaseItem, 0, len(items))
	var half []ReleaseItem
	for i := len(items) - 1; i >= 0; i-- {
		switch s.classifyItem(route, srcKey, items[i]) {
		case itemNew:
			unseen = append(unseen, items[i])
		case itemRetry:
			half = append(half, items[i])
		}
	}
	return append(unseen, half...), len(unseen)
}

func (s *Service) Seed(ctx context.Context) error {
	s.syncDestinations()
	var failedSources []string
	start := time.Now()
	for r := 0; r < len(s.cfg.ReleaseWatch.Routes); r++ {
		route := s.cfg.ReleaseWatch.Routes[r]
		for i := 0; i < len(route.Sources); i++ {
			src := route.Sources[i]
			if err := s.seedSource(ctx, src); err != nil {
				s.client.Logf("release-watch: source %s failed: %v\n", sourceIdentifier(src), err)
				failedSources = append(failedSources, sourceIdentifier(src))
				continue
			}
			if err := s.recordPoll(route.Name, src, start); err != nil {
				return fmt.Errorf("record poll of %s: %w", sourceIdentifier(src), err)
			}
		}
	}
	if err := s.state.Save(); err != nil {
		return fmt.Errorf("save state: %w", err)
	}
	if len(failedSources) > 0 {
		return fmt.Errorf("release-watch seed failed: %s", strings.Join(failedSources, ", "))
	}
	return nil
}

// seedSource marks everything the source lists now as delivered to every configured
// destination, counts as the start point of the source for each, and ends its open deliveries.
func (s *Service) seedSource(ctx context.Context, src config.ReleaseWatchSource) error {
	items, err := FetchSource(ctx, s.client, src)
	if err != nil {
		return err
	}
	for j := 0; j < len(items); j++ {
		for route, left := range s.state.ClearPending(items[j].ID) {
			s.client.Logf("release-watch: gave up the open delivery of %s to %s: route %s: seeded\n", items[j].ID, strings.Join(left.Sinks, ", "), route)
		}
		if !s.state.Has(items[j].ID) {
			s.state.MarkSeen(items[j].ID)
			s.client.Logf("release-watch: seeded %s\n", items[j].ID)
		}
	}
	s.seedSourceStartPoint(src, items)
	return nil
}

func sourceIdentifier(src config.ReleaseWatchSource) string {
	if src.GitHub != "" {
		return fmt.Sprintf("github:%s", src.GitHub)
	}
	return "hf:" + SourceName(src)
}
