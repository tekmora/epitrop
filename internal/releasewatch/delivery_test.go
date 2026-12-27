package releasewatch

import (
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tekmora/epitrop/internal/config"
)

// twoSinks gives the first route an issue sink and an ntfy sink, in that order or reversed.
func twoSinks(cfg config.Config, ntfyFirst bool) {
	sinks := []config.ReleaseWatchSink{
		{GitHubIssue: &config.GitHubIssueSink{Repo: "owner/consumer"}},
		{Ntfy: &config.NtfySink{Topic: "topic"}},
	}
	if ntfyFirst {
		slices.Reverse(sinks)
	}
	cfg.ReleaseWatch.Routes[0].Sinks = sinks
}

func seenFile(t *testing.T, cfg config.Config) string {
	t.Helper()
	data, err := fs.ReadFile(os.DirFS(cfg.ReleaseWatch.StateDir), SeenFileName)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A sink that failed gets the item on the next pass, also of a new process and with an
// interval set; the sink that has it does not get it again.
func TestFailedSinkIsRetriedAlone(t *testing.T) {
	for _, ntfyFirst := range []bool{false, true} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("ntfy first %t, restart %t", ntfyFirst, restart), func(t *testing.T) { checkFailedSinkRetry(t, ntfyFirst, restart) })
		}
	}
}

func checkFailedSinkRetry(t *testing.T, ntfyFirst, restart bool) {
	t.Helper()
	src := rerankSource()
	src.IntervalHours = 24
	cfg := hubConfig(t, src)
	twoSinks(cfg, ntfyFirst)
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]", failPushes: !ntfyFirst, failIssues: ntfyFirst}
	svc, _ := hubService(t, hub, cfg)
	if err := svc.RunPass(context.Background()); err == nil || !strings.Contains(err.Error(), "delivery:hf:a/m") {
		t.Fatalf("RunPass = %v, want the failed delivery", err)
	}
	// Older binaries refuse version 3 rather than dropping pending or destination records.
	checkSeenFile(t, cfg, []string{`"pending"`, `"version": 3`}, []string{`"polled"`, "ntfy:topic"})

	hub.failPushes, hub.failIssues = false, false
	if restart {
		svc, _ = hubService(t, hub, cfg)
	}
	mustPass(t, svc)
	checkSeenFile(t, cfg, []string{`"polled"`, `"version": 3`}, []string{`"pending"`})
	mustPass(t, svc)
	if len(hub.issues) != 1 || len(hub.pushes) != 1 || len(hub.queries) != 2 {
		t.Errorf("%d issues, %d pushes, %d polls, want 1, 1 and 2", len(hub.issues), len(hub.pushes), len(hub.queries))
	}
}

// checkSeenFile checks what the seen-set file holds and what it does not.
func checkSeenFile(t *testing.T, cfg config.Config, held, absent []string) {
	t.Helper()
	state := seenFile(t, cfg)
	for _, text := range held {
		if !strings.Contains(state, text) {
			t.Errorf("state = %s, want it to hold %s", state, text)
		}
	}
	for _, text := range absent {
		if strings.Contains(state, text) {
			t.Errorf("state = %s, want it without %s", state, text)
		}
	}
}

// A half delivered item whose missing sink left the configuration is done.
func TestPendingItemWithoutItsSinkIsDone(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	twoSinks(cfg, false)
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]", failPushes: true}
	svc, _ := hubService(t, hub, cfg)
	if err := svc.RunPass(context.Background()); err == nil {
		t.Fatal("RunPass passed, want the failed delivery")
	}
	cfg.ReleaseWatch.Routes[0].Sinks = cfg.ReleaseWatch.Routes[0].Sinks[:1]
	svc, _ = hubService(t, hub, cfg)
	mustPass(t, svc)
	if state := seenFile(t, cfg); len(hub.issues) != 1 || strings.Contains(state, `"pending"`) {
		t.Errorf("%d issues, state = %s, want one issue and nothing pending", len(hub.issues), state)
	}
}

// A route that takes the name of another one does not take over its open delivery: the sink it
// brings was not on the route when the item came.
func TestReusedRouteNameDoesNotAdoptAnOpenDelivery(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	twoSinks(cfg, false)
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]", failPushes: true}
	svc, _ := hubService(t, hub, cfg)
	mustFailPass(t, svc)
	hub.failPushes = false
	cfg.ReleaseWatch.Routes[0].Sinks = []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "other"}}}
	svc, _ = hubService(t, hub, cfg)
	mustPass(t, svc)
	if len(hub.pushes) != 0 {
		t.Errorf("pushes = %q, want none for the new sink", hub.pushes)
	}
	checkSeenFile(t, cfg, []string{"hf:a/m", `"version": 3`}, []string{`"pending"`})
}

// An organization source that lists the same model does not finish the delivery of a filtered
// one, since its message would not say what is unknown. A filtered one can finish either.
func TestOrganizationSourceLeavesAFilteredDeliveryOpen(t *testing.T) {
	src := rerankSource()
	filtered := config.ReleaseWatchSource{HuggingFace: &src}
	org := config.ReleaseWatchSource{HuggingFaceOrg: "a"}
	for _, tc := range []struct {
		name          string
		first, second config.ReleaseWatchSource
		wantPushes    int
	}{
		{"filtered, then organization", filtered, org, 0},
		{"organization, then filtered", org, filtered, 1},
		{"organization twice", org, org, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := hubConfig(t, rerankSource())
			twoSinks(cfg, false)
			hub := &fakeHub{models: `[{"id":"a/m","pipeline_tag":"text-ranking"}]`, failPushes: true}
			cfg.ReleaseWatch.Routes[0].Sources = []config.ReleaseWatchSource{tc.first}
			svc, _ := hubService(t, hub, cfg)
			mustFailPass(t, svc)
			hub.failPushes = false
			cfg.ReleaseWatch.Routes[0].Sources = []config.ReleaseWatchSource{tc.second}
			svc, _ = hubService(t, hub, cfg)
			mustPass(t, svc)
			if len(hub.issues) != 1 || len(hub.pushes) != tc.wantPushes {
				t.Fatalf("%d issues and %d pushes, want 1 and %d", len(hub.issues), len(hub.pushes), tc.wantPushes)
			}
			if tc.wantPushes > 0 {
				return
			}
			cfg.ReleaseWatch.Routes[0].Sources = []config.ReleaseWatchSource{tc.second, tc.first}
			svc, _ = hubService(t, hub, cfg)
			mustPass(t, svc)
			if len(hub.pushes) != 1 || !strings.Contains(hub.pushes[0], "unknown: parameter count, license") {
				t.Errorf("pushes = %q, want one that names what is unknown", hub.pushes)
			}
		})
	}
}

// Seeding marks a half delivered item as seen for good.
func TestSeedDropsAPendingItem(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	twoSinks(cfg, false)
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]", failPushes: true}
	svc, _ := hubService(t, hub, cfg)
	if err := svc.RunPass(context.Background()); err == nil {
		t.Fatal("RunPass passed, want the failed delivery")
	}
	if err := svc.Seed(context.Background()); err != nil {
		t.Fatal(err)
	}
	hub.failPushes = false
	mustPass(t, svc)
	if state := seenFile(t, cfg); len(hub.pushes) != 0 || strings.Contains(state, `"pending"`) {
		t.Errorf("%d pushes, state = %s, want none and nothing pending", len(hub.pushes), state)
	}
}

// A push that went out and could not be saved is not sent again: not by the same process, and
// once the state directory works again, not after a restart either.
func TestUnsavedDeliveryIsNotRepeated(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	twoSinks(cfg, false)
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, cfg)
	broken := unwritableDir(t)
	hub.onPush = func() { svc.state.stateDir = broken }
	if err := svc.RunPass(context.Background()); !strings.Contains(fmt.Sprint(err), "delivery:hf:a/m") {
		t.Fatalf("RunPass = %v, want the failed save", err)
	}
	if err := svc.RunPass(context.Background()); !strings.Contains(fmt.Sprint(err), "seen-set") {
		t.Fatalf("RunPass = %v, want the seen-set that is still not saved", err)
	}
	svc.state.stateDir = cfg.ReleaseWatch.StateDir
	mustPass(t, svc)
	if svc.state.Unsaved() {
		t.Error("the state still counts as unsaved after a save that worked")
	}
	checkSeenFile(t, cfg, []string{"hf:a/m"}, []string{`"pending"`})
	svc, _ = hubService(t, hub, cfg)
	mustPass(t, svc)
	if len(hub.issues) != 1 || len(hub.pushes) != 1 {
		t.Errorf("%d issues and %d pushes, want 1 each", len(hub.issues), len(hub.pushes))
	}
}

// An issue that exists already and a failed save leave the item open for the other sink.
func TestUnsavedExistingIssueKeepsTheOtherSinkOpen(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	twoSinks(cfg, false)
	hub := &fakeHub{
		models: "[" + model("a/m", "text-ranking", 1, apache) + "]",
		listed: `[{"number":1,"body":"<!-- release-watch: hf:a/m -->"}]`,
	}
	svc, _ := hubService(t, hub, cfg)
	svc.state.stateDir = unwritableDir(t)
	if err := svc.RunPass(context.Background()); !strings.Contains(fmt.Sprint(err), "delivery:hf:a/m") {
		t.Fatalf("RunPass = %v, want the failed save", err)
	}
	svc.state.stateDir = cfg.ReleaseWatch.StateDir
	mustPass(t, svc)
	if len(hub.issues) != 0 || len(hub.pushes) != 1 {
		t.Errorf("%d issues and %d pushes, want 0 and 1", len(hub.issues), len(hub.pushes))
	}
}

// An issue that exists already counts as delivered when the push fails: only the push is retried.
func TestExistingIssueAndAFailedPush(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	twoSinks(cfg, false)
	hub := &fakeHub{
		models:     "[" + model("a/m", "text-ranking", 1, apache) + "]",
		listed:     `[{"number":1,"body":"<!-- release-watch: hf:a/m -->"}]`,
		failPushes: true,
	}
	svc, _ := hubService(t, hub, cfg)
	mustFailPass(t, svc)
	// The search no longer finds the issue, so a second delivery to that sink would file one.
	hub.listed, hub.failPushes = "", false
	mustPass(t, svc)
	if len(hub.issues) != 0 || len(hub.pushes) != 1 {
		t.Errorf("%d issues and %d pushes, want 0 and 1", len(hub.issues), len(hub.pushes))
	}
}

// unwritableDir is a file where a state directory should be: every save fails on every platform.
func unwritableDir(t *testing.T) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// A sink that stays down does not keep new items from the sink that works, whichever of the
// two the route names first.
func TestDownSinkDoesNotHoldUpTheOthers(t *testing.T) {
	for _, ntfyFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("ntfy first %t", ntfyFirst), func(t *testing.T) { checkDownSink(t, ntfyFirst) })
	}
}

func checkDownSink(t *testing.T, ntfyFirst bool) {
	t.Helper()
	cfg := hubConfig(t, rerankSource())
	twoSinks(cfg, ntfyFirst)
	older := []string{model("a/3", "text-ranking", 1, apache), model("a/2", "text-ranking", 1, apache), model("a/1", "text-ranking", 1, apache)}
	newer := []string{model("a/6", "text-ranking", 1, apache), model("a/5", "text-ranking", 1, apache), model("a/4", "text-ranking", 1, apache)}
	hub := &fakeHub{models: "[" + strings.Join(older, ",") + "]", failIssues: true}
	svc, stdout := hubService(t, hub, cfg)
	if err := svc.RunPass(context.Background()); err == nil {
		t.Fatal("RunPass passed, want the failed issues")
	}
	if !strings.Contains(stdout.String(), "releases 3 new, 3 filed, 0 deferred") {
		t.Errorf("log = %s, want what the working sink took counted as filed", stdout)
	}
	hub.models = "[" + strings.Join(append(newer, older...), ",") + "]"
	if err := svc.RunPass(context.Background()); err == nil {
		t.Fatal("RunPass passed, want the failed issues")
	}
	if len(hub.pushes) != 6 {
		t.Errorf("%d pushes, want 6: %q", len(hub.pushes), hub.pushes)
	}
	hub.failIssues = false
	stdout.Reset()
	mustPass(t, svc)
	mustPass(t, svc)
	if len(hub.issues) != 6 || len(hub.pushes) != 6 {
		t.Errorf("%d issues and %d pushes, want 6 each", len(hub.issues), len(hub.pushes))
	}
	if !strings.Contains(stdout.String(), "releases 0 new, 3 filed, 3 deferred") {
		t.Errorf("log = %s, want retried items not counted as new", stdout)
	}
}

// The rate-limit throttle of one sink does not keep the item at hand from the other sink. It
// ends the pass after that item, so the third one waits for a later pass, unless the other sink
// failed: then the pass goes on and names the failures.
func TestThrottledSinkBesideAnother(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		ntfyFirst, failPushes bool
	}{
		{"works, throttled first", false, false},
		{"works, throttled last", true, false},
		{"down, throttled first", false, true},
		{"down, throttled last", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) { checkThrottledSink(t, tc.ntfyFirst, tc.failPushes) })
	}
}

func checkThrottledSink(t *testing.T, ntfyFirst, failPushes bool) {
	t.Helper()
	cfg := hubConfig(t, rerankSource())
	twoSinks(cfg, ntfyFirst)
	models := make([]string, 0, 3)
	for _, id := range []string{"a/3", "a/2", "a/1"} {
		models = append(models, model(id, "text-ranking", 1, apache))
	}
	hub := &fakeHub{models: "[" + strings.Join(models, ",") + "]", remaining: "1", failPushes: failPushes}
	svc, stdout := hubService(t, hub, cfg)
	// The throttle covers the address of GitHub, so ntfy needs its own.
	ntfy := httptest.NewServer(hub)
	t.Cleanup(ntfy.Close)
	base, err := url.Parse(ntfy.URL)
	if err != nil {
		t.Fatal(err)
	}
	svc.client.ntfyBaseURL = base
	err = svc.RunPass(context.Background())
	if named := strings.Contains(fmt.Sprint(err), "delivery:hf:a/1, delivery:hf:a/2, delivery:hf:a/3"); named != failPushes {
		t.Errorf("RunPass = %v, want all failed deliveries named: %t\n%s", err, failPushes, stdout)
	}
	if !failPushes && (len(hub.pushes) != 2 || !strings.Contains(stdout.String(), "3 new, 2 filed")) {
		t.Errorf("%d pushes beside a throttled sink, log = %s, want 2 of 3 pushed and counted", len(hub.pushes), stdout)
	}
	hub.remaining, hub.failPushes = "", false
	mustPass(t, svc)
	if len(hub.issues) != 3 || len(hub.pushes) != 3 {
		t.Errorf("%d issues and %d pushes, want 3 each", len(hub.issues), len(hub.pushes))
	}
}

// Two sinks that are down leave the item new; no sink is recorded as having it.
func TestAllSinksDownLeavesTheItemNew(t *testing.T) {
	cfg := hubConfig(t, rerankSource())
	twoSinks(cfg, false)
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]", failIssues: true, failPushes: true}
	svc, stdout := hubService(t, hub, cfg)
	if err := svc.RunPass(context.Background()); err == nil {
		t.Fatal("RunPass passed, want the failed delivery")
	}
	for _, cause := range []string{"create issue in owner/consumer returned HTTP 500", "returned HTTP 502"} {
		if !strings.Contains(stdout.String(), cause) {
			t.Errorf("log = %s, want the cause of each sink: %s", stdout, cause)
		}
	}
	hub.failIssues, hub.failPushes = false, false
	mustPass(t, svc)
	if state := seenFile(t, cfg); len(hub.issues) != 1 || len(hub.pushes) != 1 || strings.Contains(state, `"pending"`) {
		t.Errorf("%d issues, %d pushes, state = %s, want one each and nothing pending", len(hub.issues), len(hub.pushes), state)
	}
}

func TestOpenSinks(t *testing.T) {
	issue := func(repo string, labels ...string) config.ReleaseWatchSink {
		return config.ReleaseWatchSink{GitHubIssue: &config.GitHubIssueSink{Repo: repo, Labels: labels}}
	}
	ntfy := func(topic string, priority int) config.ReleaseWatchSink {
		return config.ReleaseWatchSink{Ntfy: &config.NtfySink{Topic: topic, Priority: priority}}
	}
	type sinks = []config.ReleaseWatchSink
	cases := []struct {
		name     string
		before   sinks
		missing  []int // the sinks of before that do not have the item
		now      sinks
		wantOpen []int // the sinks of now that are still open
	}{
		{"new item", sinks{issue("o/a"), ntfy("t", 3)}, nil, sinks{issue("o/a"), ntfy("t", 3)}, []int{0, 1}},
		{"another repository", sinks{issue("o/a", "x"), issue("o/b", "x")}, []int{1}, sinks{issue("o/a", "x"), issue("o/b", "x")}, []int{1}},
		{"another topic", sinks{ntfy("t", 3), ntfy("u", 3)}, []int{0}, sinks{ntfy("t", 3), ntfy("u", 3)}, []int{0}},
		{"repository replaced", sinks{ntfy("t", 3), issue("o/a")}, []int{1}, sinks{ntfy("t", 3), issue("o/b")}, nil},
		{"topic replaced", sinks{issue("o/a"), ntfy("t", 3)}, []int{1}, sinks{issue("o/a"), ntfy("u", 3)}, nil},
		{"changed labels and a sink added", sinks{ntfy("t", 3), issue("o/a", "x")}, []int{1}, sinks{ntfy("t", 3), issue("o/a", "y"), issue("o/b", "x")}, []int{1}},
		{"one topic twice, first missing", sinks{ntfy("t", 3), ntfy("t", 5)}, []int{0}, sinks{ntfy("t", 3), ntfy("t", 5)}, []int{0}},
		{"one topic twice, second missing", sinks{ntfy("t", 3), ntfy("t", 5)}, []int{1}, sinks{ntfy("t", 3), ntfy("t", 5)}, []int{1}},
		{"one repository three times", sinks{issue("o/a", "x"), issue("o/a", "y"), issue("o/a", "z")}, []int{0, 2}, sinks{issue("o/a", "x"), issue("o/a", "y"), issue("o/a", "z")}, []int{0, 2}},
		{"one repository twice, swapped", sinks{issue("o/a", "x"), issue("o/a", "y")}, []int{1}, sinks{issue("o/a", "y"), issue("o/a", "x")}, []int{0}},
		{"one topic twice, swapped", sinks{ntfy("t", 3), ntfy("t", 5)}, []int{0}, sinks{ntfy("t", 5), ntfy("t", 3)}, []int{1}},
		{"one put before the missing sink", sinks{ntfy("t", 3), issue("o/a", "x")}, []int{1}, sinks{ntfy("t", 3), issue("o/a", "y"), issue("o/a", "x")}, []int{2}},
		{"the served one of two removed", sinks{issue("o/a", "x"), issue("o/a", "y")}, []int{1}, sinks{issue("o/a", "y")}, []int{0}},
		{"the missing one of two removed", sinks{issue("o/a", "x"), issue("o/a", "y")}, []int{1}, sinks{issue("o/a", "x")}, nil},
		{"the missing one of two changed", sinks{issue("o/a", "x"), issue("o/a", "y")}, []int{1}, sinks{issue("o/a", "x"), issue("o/a", "z")}, nil},
		{"the missing sink changed and one added", sinks{ntfy("t", 3), issue("o/a", "x")}, []int{1}, sinks{issue("o/a", "y"), issue("o/a", "z")}, nil},
		{"the same sink twice, second missing", sinks{ntfy("t", 3), ntfy("t", 3)}, []int{1}, sinks{ntfy("t", 3), ntfy("t", 3)}, []int{1}},
	}
	for _, tc := range cases {
		keys := sinkKeys(openSinks(sinkServers{}, tc.before, nil))
		var missing []string
		for _, i := range tc.missing {
			missing = append(missing, keys[i])
		}
		var got, want sinks
		for _, o := range openSinks(sinkServers{}, tc.now, missing) {
			got = append(got, o.sink)
		}
		for _, i := range tc.wantOpen {
			want = append(want, tc.now[i])
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: open = %+v, want %+v", tc.name, got, want)
		}
	}
}

// Two sinks with one topic each get the item once, whichever of them failed first.
func TestTwoSinksWithOneTopic(t *testing.T) {
	for _, failing := range []string{"5", "3"} {
		cfg := hubConfig(t, rerankSource())
		cfg.ReleaseWatch.Routes[0].Sinks = []config.ReleaseWatchSink{
			{Ntfy: &config.NtfySink{Topic: "topic", Priority: 5}},
			{Ntfy: &config.NtfySink{Topic: "topic", Priority: 3}},
		}
		svc, _ := hubService(t, &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]"}, cfg)
		down := failing
		var got []string
		ntfy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			priority := r.Header.Get("Priority")
			if priority == down {
				http.Error(w, "down", http.StatusBadGateway)
				return
			}
			got = append(got, priority)
		}))
		t.Cleanup(ntfy.Close)
		base, err := url.Parse(ntfy.URL)
		if err != nil {
			t.Fatal(err)
		}
		svc.client.ntfyBaseURL = base
		if err = svc.RunPass(context.Background()); err == nil {
			t.Errorf("priority %s down: RunPass = nil, want the failed delivery", failing)
		}
		down = ""
		mustPass(t, svc)
		mustPass(t, svc)
		slices.Sort(got)
		if !slices.Equal(got, []string{"3", "5"}) {
			t.Errorf("priority %s down first: delivered priorities %v, want 3 and 5 once each", failing, got)
		}
	}
}

func TestPendingPruning(t *testing.T) {
	state, err := LoadState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	state.MarkSeen("kept")
	left := pendingDelivery{Sinks: []string{"a"}, Filtered: true}
	state.SetPending("kept", "rt", left)
	state.SetPending("gone", "rt", left)
	if err = state.Save(); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadState(state.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.Pending("kept", "rt"); !reflect.DeepEqual(got, left) || len(loaded.pending) != 1 {
		t.Errorf("pending = %v, want only kept", loaded.pending)
	}
	if got := loaded.Pending("kept", "other"); len(got.Sinks) != 0 {
		t.Errorf("pending of another route = %v, want none", got)
	}
}
