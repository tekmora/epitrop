package releasewatch

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/tekmora/epitrop/internal/config"
)

func twoTopicRoutesConfig(t *testing.T, src config.ReleaseWatchSource, reverse bool) config.Config {
	t.Helper()
	cfg := config.Default()
	routes := []config.ReleaseWatchRoute{
		{
			Name:    "route-a",
			Sources: []config.ReleaseWatchSource{src},
			Sinks:   []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "topic-a"}}},
		},
		{
			Name:    "route-b",
			Sources: []config.ReleaseWatchSource{src},
			Sinks:   []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "topic-b"}}},
		},
	}
	if reverse {
		slices.Reverse(routes)
	}
	cfg.ReleaseWatch = config.ReleaseWatchConfig{
		StateDir: t.TempDir(), RateLimitFloor: 100, MaxActionsPerRun: 12, PerSourceCap: 3,
		Routes: routes,
	}
	return cfg
}

// Each destination whose route lists a release gets it once, in either route order, and
// neither in-process passes nor a restarted service deliver it again.
func TestOverlappingRoutesDeliverToEachDestination(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reverse_%t", reverse), func(t *testing.T) {
			src := rerankSource()
			cfg := twoTopicRoutesConfig(t, config.ReleaseWatchSource{HuggingFace: &src}, reverse)
			hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]"}
			svc, _ := hubService(t, hub, cfg)
			tries := topicServer(t, hub, svc, nil)
			mustPass(t, svc)
			if want := map[string]int{"/topic-a": 1, "/topic-b": 1}; !maps.Equal(tries, want) {
				t.Fatalf("pass 1 deliveries = %v, want %v", tries, want)
			}
			clear(tries)
			mustPass(t, svc)
			restarted, _ := hubService(t, hub, cfg)
			tries = topicServer(t, hub, restarted, nil)
			mustPass(t, restarted)
			if len(tries) != 0 {
				t.Fatalf("deliveries after restart = %v, want none", tries)
			}
		})
	}
}

// When one destination takes a release and the other route's destination is down, the next
// pass (with or without a restart) delivers only to the second destination, in either order.
func TestSecondDestinationDownGetsReleaseOnNextPass(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("reverse_%t_restart_%t", reverse, restart), func(t *testing.T) {
				checkSecondDestinationDown(t, reverse, restart)
			})
		}
	}
}

func checkSecondDestinationDown(t *testing.T, reverse, restart bool) {
	t.Helper()
	src := rerankSource()
	cfg := twoTopicRoutesConfig(t, config.ReleaseWatchSource{HuggingFace: &src}, reverse)
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	down := map[string]bool{"/topic-b": true}
	tries := topicServer(t, hub, svc, down)
	mustFailPass(t, svc)
	if want := map[string]int{"/topic-a": 1, "/topic-b": 1}; !maps.Equal(tries, want) {
		t.Fatalf("pass 1 tries = %v, want %v", tries, want)
	}
	if !reverse {
		// topic-a ran first and put hf:a/m in seen, so route-b recorded pending.
		checkSeenFile(t, cfg, []string{`"pending"`, `"route-b"`}, nil)
	}

	down["/topic-b"] = false
	if restart {
		svc, _ = hubService(t, hub, cfg)
	}
	tries = topicServer(t, hub, svc, down)
	mustPass(t, svc)
	if want := map[string]int{"/topic-b": 1}; !maps.Equal(tries, want) {
		t.Fatalf("pass 2 deliveries = %v, want %v", tries, want)
	}
	clear(tries)
	mustPass(t, svc)
	if len(tries) != 0 {
		t.Fatalf("pass 3 deliveries = %v, want none", tries)
	}
}

// Two routes that share a destination deliver a release there once, whichever comes first.
func TestSharedDestinationDeliversOnce(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reverse_%t", reverse), func(t *testing.T) {
			src := rerankSource()
			cfg := twoTopicRoutesConfig(t, config.ReleaseWatchSource{HuggingFace: &src}, reverse)
			cfg.ReleaseWatch.Routes[0].Sinks = []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "shared", Priority: 3}}}
			cfg.ReleaseWatch.Routes[1].Sinks = []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "shared", Priority: 5}}}
			hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]"}
			svc, _ := hubService(t, hub, cfg)
			tries := topicServer(t, hub, svc, nil)
			mustPass(t, svc)
			if want := map[string]int{"/shared": 1}; !maps.Equal(tries, want) {
				t.Fatalf("deliveries = %v, want %v", tries, want)
			}
			restarted, _ := hubService(t, hub, cfg)
			tries = topicServer(t, hub, restarted, nil)
			mustPass(t, restarted)
			if len(tries) != 0 {
				t.Fatalf("deliveries after restart = %v, want none", tries)
			}
		})
	}
}

// When route A has an open delivery to a shared destination and route B finishes delivering to
// that destination, route A's pending entry for it is removed so A does not deliver it again.
func TestSharedDestinationFinishedByAnotherRouteClearsPending(t *testing.T) {
	srcA, srcB := rerankSource(), rerankSource()
	srcA.Org = "a"
	cfg := twoTopicRoutesConfig(t, config.ReleaseWatchSource{HuggingFace: &srcA}, false)
	cfg.ReleaseWatch.Routes[0].Sinks = []config.ReleaseWatchSink{
		{Ntfy: &config.NtfySink{Topic: "only-a"}},
		{Ntfy: &config.NtfySink{Topic: "shared"}},
	}
	cfg.ReleaseWatch.Routes[1].Sources = []config.ReleaseWatchSource{{HuggingFace: &srcB}}
	cfg.ReleaseWatch.Routes[1].Sinks = []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "shared"}}}

	listed := "[" + model("a/m", "text-ranking", 1, apache) + "]"
	hub := &fakeHub{models: listed}
	svc, _ := hubService(t, hub, cfg)
	down := map[string]bool{"/shared": true}
	topicServer(t, hub, svc, down)
	mustFailPass(t, svc)
	if len(svc.state.Pending("hf:a/m", "route-a").Sinks) != 1 {
		t.Fatalf("route-a pending = %+v, want shared sink open", svc.state.Pending("hf:a/m", "route-a"))
	}

	// Put route-b ahead of route-a and bring shared back up: route-b finishes shared first.
	slices.Reverse(cfg.ReleaseWatch.Routes)
	down["/shared"] = false
	svc, _ = hubService(t, hub, cfg)
	tries := topicServer(t, hub, svc, down)
	mustPass(t, svc)
	if want := map[string]int{"/shared": 1}; !maps.Equal(tries, want) {
		t.Fatalf("pass 2 deliveries = %v, want %v", tries, want)
	}
	checkSeenFile(t, cfg, []string{`"version": 3`}, []string{`"pending"`})
}

// A pending record refused by the filtered rule blocks the route and does not fall through to
// unservedSinks even while the missing sink's target is absent from delivered.
func TestFilteredPendingBlocksUnfilteredFallbackOnRoute(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "taken", "missing")
	hub := &fakeHub{models: `[{"id":"a/m","pipeline_tag":"text-ranking"}]`}
	svc, _ := hubService(t, hub, cfg)
	down := map[string]bool{"/missing": true}
	topicServer(t, hub, svc, down)
	mustFailPass(t, svc)

	down["/missing"] = false
	cfg.ReleaseWatch.Routes[0].Sources = []config.ReleaseWatchSource{{HuggingFaceOrg: "a"}}
	svc, _ = hubService(t, hub, cfg)
	tries := topicServer(t, hub, svc, down)
	mustPass(t, svc)
	if len(tries) != 0 || len(svc.state.Pending("hf:a/m", "rt").Sinks) != 1 {
		t.Fatalf("tries = %v, pending = %+v, want blocked route with pending kept", tries, svc.state.Pending("hf:a/m", "rt"))
	}
}

// A new or renamed destination on a version 3 file records its first complete poll as its
// start point without filing old releases, logs one line without the topic in clear, and files
// the next new release.
func TestNewDestinationStartsFromFirstCompletePoll(t *testing.T) {
	for _, shape := range []string{"added_sink", "new_route", "renamed_topic", "returned_destination"} {
		t.Run(shape, func(t *testing.T) { checkNewDestinationShape(t, shape) })
	}
}

func checkNewDestinationShape(t *testing.T, shape string) {
	t.Helper()
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "known-topic")
	if shape == "returned_destination" {
		pushSinks(cfg, "known-topic", "secret-new-topic")
	}
	oldModels := model("a/2", "text-ranking", 1, apache) + "," + model("a/1", "text-ranking", 1, apache)
	hub := &fakeHub{models: "[" + oldModels + "]"}
	svc, _ := hubService(t, hub, cfg)
	topicServer(t, hub, svc, nil)
	mustPass(t, svc)

	if shape == "returned_destination" {
		// Remove secret-new-topic for one pass so it leaves destinations, then publish a/3.
		pushSinks(cfg, "known-topic")
		hub.models = "[" + model("a/3", "text-ranking", 1, apache) + "," + oldModels + "]"
		svc, _ = hubService(t, hub, cfg)
		topicServer(t, hub, svc, nil)
		mustPass(t, svc)
	}
	applyNewDestinationShape(&cfg, shape)
	wantOldCount := 2
	if shape == "added_sink" || shape == "returned_destination" {
		hub.models = "[" + model("a/3", "text-ranking", 1, apache) + "," + oldModels + "]"
		wantOldCount = 3
	}
	assertNewDestinationStartAndNextPass(t, hub, cfg, shape, wantOldCount)
}

func applyNewDestinationShape(cfg *config.Config, shape string) {
	switch shape {
	case "added_sink", "returned_destination":
		pushSinks(*cfg, "known-topic", "secret-new-topic")
	case "new_route":
		second := cfg.ReleaseWatch.Routes[0]
		second.Name = "second"
		second.Sinks = []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "secret-new-topic"}}}
		cfg.ReleaseWatch.Routes = append(cfg.ReleaseWatch.Routes, second)
	case "renamed_topic":
		pushSinks(*cfg, "secret-new-topic")
	}
}

func assertNewDestinationStartAndNextPass(t *testing.T, hub *fakeHub, cfg config.Config, shape string, wantCount int) {
	t.Helper()
	svc, stdout := hubService(t, hub, cfg)
	tries := topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	if tries["/secret-new-topic"] != 0 {
		t.Fatalf("new destination deliveries on start pass = %d, want 0", tries["/secret-new-topic"])
	}
	if shape == "added_sink" && tries["/known-topic"] != 1 {
		t.Fatalf("known destination deliveries on start pass = %d, want 1 for a/3", tries["/known-topic"])
	}
	target := svc.client.sinkServers().target(config.ReleaseWatchSink{Ntfy: &config.NtfySink{Topic: "secret-new-topic"}})
	wantLine := fmt.Sprintf("release-watch: destination %s starts now: %d releases of hf:text-ranking recorded as seen, nothing filed\n", target, wantCount)
	if strings.Count(stdout.String(), wantLine) != 1 {
		t.Fatalf("log = %s, want one line %q", stdout, wantLine)
	}
	if strings.Contains(stdout.String(), "secret-new-topic") || strings.Contains(seenFile(t, cfg), "secret-new-topic") {
		t.Fatalf("ntfy topic leaked in log or state file")
	}

	hub.models = "[" + model("a/next", "text-ranking", 1, apache) + "," + strings.Trim(hub.models, "[]") + "]"
	clear(tries)
	mustPass(t, svc)
	if tries["/secret-new-topic"] != 1 {
		t.Fatalf("new destination deliveries on next release = %d, want 1", tries["/secret-new-topic"])
	}
}

// A failed or throttled poll sets no start point; with two sources, the working one keeps its
// start point across restarts and route renames while a changed filter waits for a new poll.
func TestNewDestinationWaitsForCompletePollOfEachSource(t *testing.T) {
	t.Run("failed_or_throttled_first_poll", checkFailedAndThrottledFirstPoll)
	t.Run("two_sources_one_fails_then_recovers", checkTwoSourcesPartialStartPoint)
}

// pollStandIn stands in for GitHub and ntfy: it answers a release list with releases, status
// and the rate limit left, and counts the notifications.
type pollStandIn struct {
	status    int
	remaining string
	releases  string
	pushes    int
}

func (p *pollStandIn) serveReleases(w http.ResponseWriter, _ *http.Request) {
	if p.remaining != "" {
		w.Header().Set("X-RateLimit-Remaining", p.remaining)
	}
	if p.status != 0 {
		w.WriteHeader(p.status)
		return
	}
	testWrite(w, p.releases)
}

// startPollStandIn starts p and returns a function that runs one pass of a new process and
// returns its log.
func startPollStandIn(t *testing.T, p *pollStandIn) func(cfg config.Config) (string, error) {
	t.Helper()
	gh := httptest.NewServer(http.HandlerFunc(p.serveReleases))
	t.Cleanup(gh.Close)
	ntfy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { p.pushes++ }))
	t.Cleanup(ntfy.Close)
	return func(cfg config.Config) (string, error) {
		var out bytes.Buffer
		svc, err := NewService(cfg, ClientOptions{GitHubBase: gh.URL, NtfyBase: ntfy.URL, Stdout: &out})
		if err != nil {
			t.Fatal(err)
		}
		err = svc.RunPass(context.Background())
		return out.String(), err
	}
}

func checkFailedAndThrottledFirstPoll(t *testing.T) {
	server := &pollStandIn{releases: `[{"tag_name":"v1.0.0"}]`}
	run := startPollStandIn(t, server)
	cfg := testGitHubNtfyConfig(t, "o/r", 3)
	if _, err := run(cfg); err != nil || server.pushes != 1 {
		t.Fatalf("initial pass = %v, pushes = %d, want nil and 1", err, server.pushes)
	}

	// Rename the topic on the existing file: the first poll fails, the second is throttled.
	server.pushes = 0
	cfg.ReleaseWatch.Routes[0].Sinks = []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "renamed"}}}
	server.status = http.StatusServiceUnavailable
	if log, err := run(cfg); err == nil || server.pushes != 0 || strings.Contains(log, "starts now:") {
		t.Fatalf("503 pass = %v, pushes = %d, log = %s, want an error, 0 and no start point", err, server.pushes, log)
	}
	server.status, server.remaining = 0, "5"
	throttled := cfg
	throttled.ReleaseWatch.Routes = append([]config.ReleaseWatchRoute{{
		Name: "throttle-first", Sources: []config.ReleaseWatchSource{{GitHub: "o/first"}},
		Sinks: []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "top"}}},
	}}, cfg.ReleaseWatch.Routes...)
	if log, err := run(throttled); err != nil || server.pushes != 0 || strings.Contains(log, "github:o/r recorded") {
		t.Fatalf("throttled pass = %v, pushes = %d, log = %s, want nil, 0 and no start point of o/r", err, server.pushes, log)
	}
	server.remaining = ""
	checkStartAfterRecovery(t, server, func() (string, error) { return run(cfg) })
}

// checkStartAfterRecovery checks that the first complete poll sets the start point and the
// next release is delivered.
func checkStartAfterRecovery(t *testing.T, server *pollStandIn, run func() (string, error)) {
	t.Helper()
	server.releases = `[{"tag_name":"v2.0.0"},{"tag_name":"v1.0.0"}]`
	log, err := run()
	if err != nil || server.pushes != 0 || !strings.Contains(log, "starts now: 2 releases of github:o/r recorded as seen") {
		t.Fatalf("recovery pass = %v, pushes = %d, log = %s, want nil, 0 and 2 releases at the start point", err, server.pushes, log)
	}
	server.releases = `[{"tag_name":"v3.0.0"},{"tag_name":"v2.0.0"},{"tag_name":"v1.0.0"}]`
	if _, err := run(); err != nil || server.pushes != 1 {
		t.Fatalf("pass on v3.0.0 = %v, pushes = %d, want nil and 1", err, server.pushes)
	}
}

func checkTwoSourcesPartialStartPoint(t *testing.T) {
	failGH := true
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if failGH {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		testWrite(w, `[{"tag_name":"v1.0.0"}]`)
	}))
	t.Cleanup(gh.Close)

	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "first-topic")
	hub := &fakeHub{models: "[" + model("a/1", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	topicServer(t, hub, svc, nil)
	mustPass(t, svc)

	// Add a new destination watched by both HF (working) and GitHub (failing).
	cfg.ReleaseWatch.Routes[0].Sources = append(cfg.ReleaseWatch.Routes[0].Sources, config.ReleaseWatchSource{GitHub: "o/r"})
	pushSinks(cfg, "two-source-topic")
	svc, stdout := hubService(t, hub, cfg)
	svc.client.gitHubBaseURL = mustParseURL(t, gh.URL)
	tries := topicServer(t, hub, svc, nil)
	mustFailPass(t, svc)
	if tries["/two-source-topic"] != 0 || strings.Count(stdout.String(), "starts now: 1 releases of hf:text-ranking") != 1 {
		t.Fatalf("tries = %v, log = %s, want HF start point only", tries, stdout)
	}
	checkSeenFile(t, cfg, []string{`"started": false`, `"sources"`}, nil)

	// Rename the route and restart: HF keeps its start point and delivers new models, GitHub still waits.
	cfg.ReleaseWatch.Routes[0].Name = "renamed-route"
	hub.models = "[" + model("a/2", "text-ranking", 1, apache) + "," + model("a/1", "text-ranking", 1, apache) + "]"
	svc, stdout = hubService(t, hub, cfg)
	svc.client.gitHubBaseURL = mustParseURL(t, gh.URL)
	tries = topicServer(t, hub, svc, nil)
	mustFailPass(t, svc)
	if tries["/two-source-topic"] != 1 || strings.Contains(stdout.String(), "starts now") {
		t.Fatalf("after restart: tries = %v, log = %s, want a/2 delivered and no second HF start", tries, stdout)
	}

	// Changing a filter while still unstarted requires a new start-point poll for that source.
	cfg.ReleaseWatch.Routes[0].Sources[0].HuggingFace.MaxParameters = 2000
	failGH = false
	svc, stdout = hubService(t, hub, cfg)
	svc.client.gitHubBaseURL = mustParseURL(t, gh.URL)
	tries = topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	if tries["/two-source-topic"] != 0 || strings.Count(stdout.String(), "starts now:") != 2 {
		t.Fatalf("recovery pass: tries = %v, log = %s, want 0 deliveries and 2 start lines", tries, stdout)
	}
	checkSeenFile(t, cfg, []string{`"started": true`}, []string{`"sources"`})
}

// A new destination on a route with an interval source makes that source due at once.
func TestNewDestinationMakesIntervalSourceDue(t *testing.T) {
	src := rerankSource()
	src.IntervalHours = 24
	cfg := hubConfig(t, src)
	pushSinks(cfg, "topic-a")
	hub := &fakeHub{models: "[" + model("a/1", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	mustPass(t, svc)
	if len(hub.queries) != 1 {
		t.Fatalf("queries before new destination = %d, want 1", len(hub.queries))
	}

	pushSinks(cfg, "topic-a", "topic-b")
	svc, stdout := hubService(t, hub, cfg)
	tries := topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	if len(hub.queries) != 2 || tries["/topic-b"] != 0 || !strings.Contains(stdout.String(), "starts now: 1 releases") {
		t.Fatalf("queries = %d, tries = %v, log = %s, want immediate start poll without filing", len(hub.queries), tries, stdout)
	}
	mustPass(t, svc)
	if len(hub.queries) != 2 {
		t.Fatalf("queries on next pass within interval = %d, want still 2", len(hub.queries))
	}
}

// Adding a source to a route whose destination is already started delivers its releases up to
// the caps, as does a state directory without a seen-set file.
func TestAddedSourceOnStartedDestinationDelivers(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		testWrite(w, `[{"tag_name":"v2.0.0"},{"tag_name":"v1.0.0"}]`)
	}))
	t.Cleanup(gh.Close)

	cfg := hubConfig(t, rerankSource())
	cfg.ReleaseWatch.PerSourceCap = 1
	pushSinks(cfg, "known-topic")
	hub := &fakeHub{models: "[" + model("a/1", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	tries := topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	if tries["/known-topic"] != 1 {
		t.Fatalf("pass 1 without seen-set file: tries = %v, want 1", tries)
	}

	cfg.ReleaseWatch.Routes[0].Sources = append(cfg.ReleaseWatch.Routes[0].Sources, config.ReleaseWatchSource{GitHub: "o/added"})
	svc, _ = hubService(t, hub, cfg)
	svc.client.gitHubBaseURL = mustParseURL(t, gh.URL)
	tries = topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	if tries["/known-topic"] != 1 {
		t.Fatalf("added source on started destination: tries = %v, want 1 (capped)", tries)
	}
}

// Adding a destination that one route already started to a further route delivers what that
// route lists, as far as the caps leave room, and sets no new start point.
func TestStartedDestinationOnAnotherRouteDelivers(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		testWrite(w, `[{"tag_name":"v2.0.0"},{"tag_name":"v1.0.0"}]`)
	}))
	t.Cleanup(gh.Close)
	src := rerankSource()
	cfg := twoTopicRoutesConfig(t, config.ReleaseWatchSource{HuggingFace: &src}, false)
	cfg.ReleaseWatch.Routes[1].Sources = []config.ReleaseWatchSource{{GitHub: "o/listed"}}
	hub := &fakeHub{models: "[" + model("a/1", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	svc.client.gitHubBaseURL = mustParseURL(t, gh.URL)
	tries := topicServer(t, hub, svc, nil)
	mustPass(t, svc)
	if want := map[string]int{"/topic-a": 1, "/topic-b": 2}; !maps.Equal(tries, want) {
		t.Fatalf("pass 1 deliveries = %v, want %v", tries, want)
	}

	cfg.ReleaseWatch.PerSourceCap = 1
	cfg.ReleaseWatch.Routes[1].Sinks = append(cfg.ReleaseWatch.Routes[1].Sinks, cfg.ReleaseWatch.Routes[0].Sinks...)
	svc, stdout := hubService(t, hub, cfg)
	svc.client.gitHubBaseURL = mustParseURL(t, gh.URL)
	tries = topicServer(t, hub, svc, nil)
	for i, want := range []map[string]int{{"/topic-a": 1}, {"/topic-a": 2}, {"/topic-a": 2}} {
		mustPass(t, svc)
		if !maps.Equal(tries, want) {
			t.Fatalf("deliveries after %d passes = %v, want %v", i+1, tries, want)
		}
	}
	if strings.Contains(stdout.String(), "starts now:") {
		t.Fatalf("log = %s, want no new start point", stdout)
	}
}
