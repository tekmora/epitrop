package releasewatch

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tekmora/epitrop/internal/config"
)

func mustFailPass(t *testing.T, svc *Service) {
	t.Helper()
	if err := svc.RunPass(context.Background()); err == nil {
		t.Fatal("RunPass = nil, want the failed delivery")
	}
}

// A sink that works again gets everything it missed, while another one stays down with more
// open releases than the cap.
func TestDownSinkDoesNotHoldUpRetriesOfAnother(t *testing.T) {
	for _, ntfyFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("ntfy first %t", ntfyFirst), func(t *testing.T) { checkRetriesBesideDownSink(t, ntfyFirst) })
	}
}

func checkRetriesBesideDownSink(t *testing.T, ntfyFirst bool) {
	t.Helper()
	cfg := hubConfig(t, rerankSource())
	twoSinks(cfg, ntfyFirst)
	cfg.ReleaseWatch.PerSourceCap = 2
	older := model("a/2", "text-ranking", 1, apache) + "," + model("a/1", "text-ranking", 1, apache)
	newer := model("a/4", "text-ranking", 1, apache) + "," + model("a/3", "text-ranking", 1, apache)
	hub := &fakeHub{models: "[" + older + "]", failPushes: true}
	svc, stdout := hubService(t, hub, cfg)
	mustFailPass(t, svc)

	// Now the issue sink misses two, and the push sink still misses the first two.
	hub.models, hub.failIssues, hub.failPushes = "["+newer+","+older+"]", true, false
	svc.cfg.ReleaseWatch.MaxActionsPerRun = 2
	mustFailPass(t, svc)
	svc.cfg.ReleaseWatch.MaxActionsPerRun = 0

	hub.failIssues, hub.failPushes = false, true
	mustFailPass(t, svc)
	if len(hub.issues) != 4 || len(hub.pushes) != 2 {
		t.Errorf("%d issues and %d pushes, want 4 and 2", len(hub.issues), len(hub.pushes))
	}

	hub.failPushes = false
	mustPass(t, svc)
	if state := seenFile(t, cfg); len(hub.pushes) != 4 || strings.Contains(state, `"pending"`) {
		t.Errorf("%d pushes, state = %s, want 4 and nothing pending", len(hub.pushes), state)
	}
	if strings.Contains(stdout.String(), "deferred hf:a/3") {
		t.Errorf("log = %s, want a/3 never deferred", stdout)
	}
}

// Failed retries use up no cap, so the failures of the sink bound them.
func TestFailedRetriesAreBounded(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	twoSinks(cfg, false)
	hub := &fakeHub{failPushes: true}
	svc, stdout := hubService(t, hub, cfg)
	models := make([]string, 0, 5)
	for i := 1; i <= 5; i++ {
		models = append(models, model(fmt.Sprintf("a/%d", i), "text-ranking", 1, apache))
	}
	hub.models = "[" + strings.Join(models, ",") + "]"
	svc.cfg.ReleaseWatch.PerSourceCap = 5
	mustFailPass(t, svc)
	svc.cfg.ReleaseWatch.PerSourceCap = 2
	stdout.Reset()
	mustFailPass(t, svc)
	if failed := strings.Count(stdout.String(), "release-watch: delivery hf:"); failed != 2 || !strings.Contains(stdout.String(), "0 filed, 3 deferred") {
		t.Errorf("%d failed retries, want the cap of 2 and 3 deferred:\n%s", failed, stdout)
	}
}

// A retry that only finds the issue there already files nothing and still uses up the cap.
func TestRetryThatFindsTheIssueUsesUpTheCap(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	twoSinks(cfg, true)
	models := make([]string, 0, 3)
	issues := make([]string, 0, 3)
	for i := 1; i <= 3; i++ {
		models = append(models, model(fmt.Sprintf("a/%d", i), "text-ranking", 1, apache))
		issues = append(issues, fmt.Sprintf(`{"number":%d,"body":"<!-- release-watch: hf:a/%d -->"}`, i, i))
	}
	hub := &fakeHub{models: "[" + strings.Join(models, ",") + "]", failIssues: true}
	svc, stdout := hubService(t, hub, cfg)
	svc.cfg.ReleaseWatch.PerSourceCap = 3
	mustFailPass(t, svc)
	hub.listed = "[" + strings.Join(issues, ",") + "]"
	svc.cfg.ReleaseWatch.PerSourceCap = 2
	stdout.Reset()
	mustPass(t, svc)
	if !strings.Contains(stdout.String(), "releases 0 new, 0 filed, 1 deferred") {
		t.Errorf("log = %s, want the cap of 2 used up and 1 deferred", stdout)
	}
}

// A release open for a spent sink and for one that works goes to the second only.
func TestSpentSinkIsSkippedInARetry(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "c", "a", "b")
	cfg.ReleaseWatch.PerSourceCap = 4
	hub := &fakeHub{}
	svc, _ := hubService(t, hub, cfg)
	down := map[string]bool{"/a": true}
	tries := topicServer(t, hub, svc, down)

	older := model("a/2", "text-ranking", 1, apache) + "," + model("a/1", "text-ranking", 1, apache)
	newer := model("a/4", "text-ranking", 1, apache) + "," + model("a/3", "text-ranking", 1, apache)
	hub.models = "[" + older + "]"
	mustFailPass(t, svc)
	hub.models, down["/b"] = "["+newer+","+older+"]", true
	mustFailPass(t, svc)

	svc.cfg.ReleaseWatch.PerSourceCap = 2
	down["/b"] = false
	clear(tries)
	mustFailPass(t, svc)
	if want := map[string]int{"/a": 2, "/b": 2}; !maps.Equal(tries, want) {
		t.Errorf("tries = %v, want %v", tries, want)
	}
	down["/a"] = false
	clear(tries)
	mustPass(t, svc)
	mustPass(t, svc)
	if want := map[string]int{"/a": 4}; !maps.Equal(tries, want) {
		t.Errorf("tries once the sink works = %v, want %v", tries, want)
	}
	if state := seenFile(t, cfg); strings.Contains(state, `"pending"`) {
		t.Errorf("state = %s, want nothing pending", state)
	}
}

// An item whose only sink has no failures left is not tried, so its record is not saved.
func TestSpentSinksSaveNothing(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "a")
	svc, _ := hubService(t, &fakeHub{}, cfg)
	item := ReleaseItem{ID: "hf:a/m"}
	svc.state.MarkSeen(item.ID)
	route := cfg.ReleaseWatch.Routes[0]
	filed, err := svc.deliverItem(context.Background(), route, sourceKey(route.Sources[0]), item, sinkFailures{count: map[string]int{}, limit: 0})
	if filed || err != nil {
		t.Fatalf("deliverItem = %t, %v, want false, nil", filed, err)
	}
	if _, err := os.Stat(filepath.Join(cfg.ReleaseWatch.StateDir, SeenFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Stat(seen-set file) = %v, want no file", err)
	}
}

// New items use up the cap also when every sink refuses them.
func TestFailedNewItemsUseUpTheCap(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	twoSinks(cfg, false)
	cfg.ReleaseWatch.PerSourceCap = 2
	hub := &fakeHub{models: "[" + strings.Join([]string{
		model("a/3", "text-ranking", 1, apache), model("a/2", "text-ranking", 1, apache), model("a/1", "text-ranking", 1, apache),
	}, ",") + "]", failIssues: true, failPushes: true}
	svc, stdout := hubService(t, hub, cfg)
	mustFailPass(t, svc)
	if !strings.Contains(stdout.String(), "3 new, 0 filed, 1 deferred") {
		t.Errorf("log = %s, want 1 of 3 new releases deferred", stdout)
	}
}

// A source that defers does not keep the next one from recording its poll.
func TestDeferringSourceLeavesTheNextOneAlone(t *testing.T) {
	first, second := rerankSource(), rerankSource()
	first.IntervalHours, second.IntervalHours = 24, 24
	second.Org = "other"
	cfg := hubConfig(t, first)
	route := &cfg.ReleaseWatch.Routes[0]
	route.Sources = append(route.Sources, config.ReleaseWatchSource{HuggingFace: &second})
	cfg.ReleaseWatch.PerSourceCap = 1
	hub := &fakeHub{models: "[" + model("a/2", "text-ranking", 1, apache) + "," + model("a/1", "text-ranking", 1, apache) + "]"}
	svc, stdout := hubService(t, hub, cfg)
	mustPass(t, svc)
	stdout.Reset()
	mustPass(t, svc)
	if !strings.Contains(stdout.String(), "; 1 sources not due") {
		t.Errorf("log = %s, want the second source not due", stdout)
	}
}

// What a sink took counts toward max_actions_per_run also when saving the state failed.
func TestUnsavedDeliveryCountsTowardTheActionCap(t *testing.T) {
	for _, ntfyOnly := range []bool{false, true} {
		cfg := hubConfig(t, rerankSource())
		twoSinks(cfg, ntfyOnly)
		cfg.ReleaseWatch.Routes[0].Sinks = cfg.ReleaseWatch.Routes[0].Sinks[:1]
		cfg.ReleaseWatch.MaxActionsPerRun = 1
		hub := &fakeHub{models: "[" + model("a/2", "text-ranking", 1, apache) + "," + model("a/1", "text-ranking", 1, apache) + "]"}
		svc, stdout := hubService(t, hub, cfg)
		svc.state.stateDir = unwritableDir(t)
		mustFailPass(t, svc)
		if sent := len(hub.issues) + len(hub.pushes); sent != 1 || !strings.Contains(stdout.String(), "2 new, 1 filed, 1 deferred") {
			t.Errorf("ntfy %t: %d sent, log = %s, want 1 filed and 1 deferred", ntfyOnly, sent, stdout)
		}
	}
}

// pushSinks gives the first route one ntfy sink for each topic, in that order.
func pushSinks(cfg config.Config, topics ...string) {
	sinks := make([]config.ReleaseWatchSink, 0, len(topics))
	for _, topic := range topics {
		sinks = append(sinks, config.ReleaseWatchSink{Ntfy: &config.NtfySink{Topic: topic}})
	}
	cfg.ReleaseWatch.Routes[0].Sinks = sinks
}

// topicServer stands in for ntfy: it refuses the paths in down and counts the tries of each.
// Every call for one hub answers at the same address, as the server of a restarted job does.
func topicServer(t *testing.T, hub *fakeHub, svc *Service, down map[string]bool) map[string]int {
	t.Helper()
	tries := map[string]int{}
	hub.topics = func(w http.ResponseWriter, r *http.Request) {
		tries[r.URL.Path]++
		if down[r.URL.Path] {
			http.Error(w, "down", http.StatusBadGateway)
		}
	}
	if hub.ntfy == nil {
		hub.ntfy = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hub.topics(w, r) }))
		t.Cleanup(hub.ntfy.Close)
	}
	svc.client.ntfyBaseURL = mustParseURL(t, hub.ntfy.URL)
	return tries
}

// A retry that one sink takes uses up the cap although another sink refused it.
func TestPartlyFiledRetryUsesUpTheCap(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "c", "a", "b")
	hub := &fakeHub{models: "[" + model("a/2", "text-ranking", 1, apache) + "," + model("a/1", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	down := map[string]bool{"/a": true, "/b": true}
	tries := topicServer(t, hub, svc, down)
	mustFailPass(t, svc)
	svc.cfg.ReleaseWatch.PerSourceCap = 1
	down["/b"] = false
	clear(tries)
	mustFailPass(t, svc)
	if want := map[string]int{"/a": 1, "/b": 1}; !maps.Equal(tries, want) {
		t.Errorf("tries = %v, want %v", tries, want)
	}
}

// A state file that cannot be saved ends the delivery, and the log still names the sink that
// failed before.
func TestUnsavedDeliveryStopsBeforeTheNextSink(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	pushSinks(cfg, "a", "c", "b")
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]"}
	svc, stdout := hubService(t, hub, cfg)
	tries := topicServer(t, hub, svc, map[string]bool{"/a": true})
	svc.state.stateDir = unwritableDir(t)
	mustFailPass(t, svc)
	if want := map[string]int{"/a": 1, "/c": 1}; !maps.Equal(tries, want) {
		t.Errorf("tries = %v, want %v", tries, want)
	}
	for _, cause := range []string{"returned HTTP 502", errUnsaved.Error()} {
		if !strings.Contains(stdout.String(), cause) {
			t.Errorf("log = %s, want the cause %q", stdout, cause)
		}
	}
}
