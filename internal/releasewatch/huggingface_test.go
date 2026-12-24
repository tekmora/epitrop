package releasewatch

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tekmora/epitrop/internal/config"
)

// fakeHub answers the model list, the issue endpoints and ntfy, and records what it was asked.
type fakeHub struct {
	models     string
	failIssues bool
	// remaining is the rate limit left that the answer to a filed issue names; empty names none.
	remaining string
	queries   []url.Values
	issues    []GitHubIssuePayload
	pushes    []string
}

func (h *fakeHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/api/models":
		h.queries = append(h.queries, r.URL.Query())
		testWrite(w, h.models)
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issues"):
		testWrite(w, `[]`)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/issues"):
		h.createIssue(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/topic":
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		h.pushes = append(h.pushes, string(data))
	default:
		http.NotFound(w, r)
	}
}

func (h *fakeHub) createIssue(w http.ResponseWriter, r *http.Request) {
	payload, ok := readIssuePayload(w, r)
	if !ok {
		return
	}
	if h.failIssues {
		http.Error(w, "down", http.StatusInternalServerError)
		return
	}
	h.issues = append(h.issues, payload)
	if h.remaining != "" {
		w.Header().Set("X-RateLimit-Remaining", h.remaining)
	}
	w.WriteHeader(http.StatusCreated)
	testWrite(w, `{"number":7}`)
}

func hubConfig(t *testing.T, src config.HuggingFaceSource) config.Config {
	t.Helper()
	cfg := oneRouteConfig(t, 100)
	cfg.ReleaseWatch.Routes[0].Sources = []config.ReleaseWatchSource{{HuggingFace: &src}}
	return cfg
}

func hubService(t *testing.T, hub *fakeHub, cfg config.Config) (*Service, *bytes.Buffer) {
	t.Helper()
	server := httptest.NewServer(hub)
	t.Cleanup(server.Close)
	var stdout bytes.Buffer
	svc, err := NewService(cfg, ClientOptions{
		GitHubBase: server.URL, HuggingFaceBase: server.URL, NtfyBase: server.URL, Stdout: &stdout,
		LookupEnv: func(string) (string, bool) { return "fake-token", true },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc, &stdout
}

func mustPass(t *testing.T, svc *Service) {
	t.Helper()
	if err := svc.RunPass(context.Background()); err != nil {
		t.Fatalf("RunPass: %v", err)
	}
}

func model(id, kind string, parameters int64, tags string) string {
	return fmt.Sprintf(`{"id":%q,"createdAt":"2026-12-01T00:00:00Z","pipeline_tag":%q,"tags":[%s],"safetensors":{"parameters":{"F16":%d},"total":%d}}`,
		id, kind, tags, parameters, parameters)
}

const apache = `"transformers","license:apache-2.0"`

func rerankSource() config.HuggingFaceSource {
	return config.HuggingFaceSource{
		PipelineTag: "text-ranking", Order: config.HuggingFaceOrderNewest,
		MaxParameters: 1000, Licenses: []string{"apache-2.0", "mit"},
	}
}

func TestFilteredSourceFilesOnlyTheMatch(t *testing.T) {
	hub := &fakeHub{models: "[" + strings.Join([]string{
		model("a/match", "text-ranking", 1000, apache),
		model("a/other-kind", "text-generation", 10, apache),
		model("a/too-large", "text-ranking", 1001, apache),
		model("a/other-license", "text-ranking", 10, `"license:cc-by-nc-4.0"`),
	}, ",") + "]"}
	svc, stdout := hubService(t, hub, hubConfig(t, rerankSource()))
	mustPass(t, svc)
	mustPass(t, svc)

	if len(hub.issues) != 1 {
		t.Fatalf("filed %d issues, want exactly 1: %+v", len(hub.issues), hub.issues)
	}
	if got, want := hub.issues[0].Title, "Upstream release: text-ranking a/match"; got != want {
		t.Errorf("title = %q, want %q", got, want)
	}
	want := "<!-- release-watch: hf:a/match -->\n\nhttps://huggingface.co/a/match\n\n```text\nkind: text-ranking\nparameters: 1000\nlicense: apache-2.0\n```"
	if got := hub.issues[0].Body; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	line := "release-watch: hf:text-ranking: 4 listed, 1 matched (0 with an unknown parameter count or license); left out: 1 other kind, 1 too large, 1 other license\n"
	if got := strings.Count(stdout.String(), line); got != 2 {
		t.Errorf("filter line appears %d times, want once per pass:\n%s", got, stdout)
	}
}

func TestFilteredSourceReportsUnknowns(t *testing.T) {
	cases := []struct {
		name, model, facts, push string
	}{
		{"no parameter count", `{"id":"a/m","pipeline_tag":"text-ranking","tags":["license:mit"]}`, "parameters: unknown\nlicense: mit", "unknown: parameter count"},
		{"zero parameter count", model("a/m", "text-ranking", 0, apache), "parameters: unknown\nlicense: apache-2.0", "unknown: parameter count"},
		{"negative parameter count", model("a/m", "text-ranking", -1, apache), "parameters: unknown\nlicense: apache-2.0", "unknown: parameter count"},
		{"no license", model("a/m", "text-ranking", 5, `"transformers"`), "parameters: 5\nlicense: unknown", "unknown: license"},
		{"license named unknown", model("a/m", "text-ranking", 5, `"license:unknown"`), "parameters: 5\nlicense: unknown", "unknown: license"},
		{"neither", `{"id":"a/m","pipeline_tag":"text-ranking"}`, "parameters: unknown\nlicense: unknown", "unknown: parameter count, license"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hub := &fakeHub{models: "[" + tc.model + "]"}
			cfg := hubConfig(t, rerankSource())
			cfg.ReleaseWatch.Routes[0].Sinks = append(cfg.ReleaseWatch.Routes[0].Sinks, config.ReleaseWatchSink{Ntfy: &config.NtfySink{Topic: "topic"}})
			svc, stdout := hubService(t, hub, cfg)
			mustPass(t, svc)
			if len(hub.issues) != 1 || !strings.Contains(hub.issues[0].Body, tc.facts) {
				t.Errorf("issues = %+v, want one holding %q", hub.issues, tc.facts)
			}
			if len(hub.pushes) != 1 || !strings.HasSuffix(hub.pushes[0], "\n\n"+tc.push) {
				t.Errorf("pushes = %q, want one ending in %q", hub.pushes, tc.push)
			}
			if !strings.Contains(stdout.String(), "1 matched (1 with an unknown") {
				t.Errorf("log does not count the unknown:\n%s", stdout)
			}
		})
	}
}

// A repository with only GGUF files has its count in another field, and the limit applies to it.
func TestFilteredSourceReadsTheGGUFCount(t *testing.T) {
	gguf := func(id, weights string) string {
		return fmt.Sprintf(`{"id":%q,"createdAt":"2026-12-01T00:00:00Z","pipeline_tag":"text-ranking","tags":["license:mit"],%s}`, id, weights)
	}
	hub := &fakeHub{models: "[" + strings.Join([]string{
		gguf("a/gguf-large", `"gguf":{"total":1001}`),
		gguf("a/gguf-fits", `"gguf":{"total":1000}`),
		gguf("a/both", `"safetensors":{"total":999},"gguf":{"total":1001}`),
	}, ",") + "]"}
	svc, stdout := hubService(t, hub, hubConfig(t, rerankSource()))
	mustPass(t, svc)
	if len(hub.issues) != 2 {
		t.Fatalf("filed %d issues, want 2: %s", len(hub.issues), stdout)
	}
	for i, want := range []string{"parameters: 999\n", "parameters: 1000 (one GGUF file)\n"} {
		if !strings.Contains(hub.issues[i].Body, want) {
			t.Errorf("issue %d = %q, want %q", i, hub.issues[i].Body, want)
		}
	}
	if want := "3 listed, 2 matched (0 with an unknown"; !strings.Contains(stdout.String(), want) {
		t.Errorf("log = %q, want %q", stdout, want)
	}
}

func TestFilteredSourceWithoutLimitsPassesEveryModel(t *testing.T) {
	hub := &fakeHub{models: "[" + model("a/big", "text-generation", 1<<40, `"license:other"`) + "]"}
	svc, _ := hubService(t, hub, hubConfig(t, config.HuggingFaceSource{Org: "a"}))
	mustPass(t, svc)
	if len(hub.issues) != 1 || hub.issues[0].Title != "Upstream release: a a/big" {
		t.Fatalf("issues = %+v, want one for a/big", hub.issues)
	}
}

func TestLicenseAllowed(t *testing.T) {
	cases := []struct {
		name          string
		allowed, have []string
		want          bool
	}{
		{"listed", []string{"mit"}, []string{"mit"}, true},
		{"other case", []string{"MIT"}, []string{"mit"}, true},
		{"one of several", []string{"mit"}, []string{"gpl-3.0", "mit"}, true},
		{"not listed", []string{"mit"}, []string{"gpl-3.0"}, false},
		{"only a prefix", []string{"apache"}, []string{"apache-2.0"}, false},
		{"no list", nil, []string{"gpl-3.0"}, true},
		{"unknown", []string{"mit"}, nil, true},
	}
	for _, tc := range cases {
		if got := licenseAllowed(tc.allowed, tc.have); got != tc.want {
			t.Errorf("%s: licenseAllowed(%v, %v) = %v, want %v", tc.name, tc.allowed, tc.have, got, tc.want)
		}
	}
}

func TestFilteredSourceQuery(t *testing.T) {
	expand := []string{"createdAt", "gguf", "pipeline_tag", "safetensors", "tags"}
	cases := []struct {
		src  config.HuggingFaceSource
		want url.Values
	}{
		{config.HuggingFaceSource{PipelineTag: "text-ranking", Order: "trending"},
			url.Values{"pipeline_tag": {"text-ranking"}, "sort": {"trendingScore"}, "direction": {"-1"}, "limit": {"100"}, "expand[]": expand}},
		{config.HuggingFaceSource{Org: "a", PipelineTag: "text-ranking", Order: "newest"},
			url.Values{"author": {"a"}, "pipeline_tag": {"text-ranking"}, "sort": {"createdAt"}, "direction": {"-1"}, "limit": {"100"}, "expand[]": expand}},
		{config.HuggingFaceSource{Org: "a"},
			url.Values{"author": {"a"}, "sort": {"createdAt"}, "direction": {"-1"}, "limit": {"100"}, "expand[]": expand}},
	}
	for _, tc := range cases {
		hub := &fakeHub{models: `[]`}
		svc, stdout := hubService(t, hub, hubConfig(t, tc.src))
		mustPass(t, svc)
		if len(hub.queries) != 1 || !reflect.DeepEqual(hub.queries[0], tc.want) {
			t.Errorf("queries = %v, want one %v", hub.queries, tc.want)
		}
		if !strings.Contains(stdout.String(), ": 0 listed, 0 matched") {
			t.Errorf("an empty list is not logged:\n%s", stdout)
		}
	}
}

// The per-source cap lets three of four through, so the order decides which wait.
func TestFilteredSourceDeliveryOrder(t *testing.T) {
	var models []string
	for _, id := range []string{"a/1", "a/2", "a/3", "a/4"} {
		models = append(models, model(id, "text-ranking", 1, apache))
	}
	cases := []struct {
		order string
		want  []string
	}{
		{config.HuggingFaceOrderTrending, []string{"a/1", "a/2", "a/3"}},
		{config.HuggingFaceOrderNewest, []string{"a/4", "a/3", "a/2"}},
	}
	for _, tc := range cases {
		hub := &fakeHub{models: "[" + strings.Join(models, ",") + "]"}
		src := rerankSource()
		src.Order = tc.order
		svc, _ := hubService(t, hub, hubConfig(t, src))
		mustPass(t, svc)
		var got []string
		for _, issue := range hub.issues {
			got = append(got, strings.TrimPrefix(issue.Title, "Upstream release: text-ranking "))
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: filed %v, want %v", tc.order, got, tc.want)
		}
	}
}

func TestFilteredSourceSaysWhenTheListWasFull(t *testing.T) {
	const notice = "; the list was full, models after it were not checked\n"
	for _, tc := range []struct {
		listed int
		want   bool
	}{{99, false}, {100, true}} {
		models := make([]string, 0, tc.listed)
		for i := 0; i < tc.listed; i++ {
			models = append(models, model(fmt.Sprintf("a/%d", i), "text-generation", 1, apache))
		}
		hub := &fakeHub{models: "[" + strings.Join(models, ",") + "]"}
		svc, stdout := hubService(t, hub, hubConfig(t, rerankSource()))
		mustPass(t, svc)
		if got := strings.Contains(stdout.String(), notice); got != tc.want {
			t.Errorf("%d listed: notice = %v, want %v:\n%s", tc.listed, got, tc.want, stdout)
		}
	}
}

func TestFilteredSourceFailures(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"not json":  {`<html>`, "parse huggingface models JSON for text-ranking"},
		"too large": {`["` + strings.Repeat("x", maxFilteredResponseBytes) + `"]`, "fetch huggingface models for text-ranking"},
	} {
		src := rerankSource()
		src.IntervalHours = 24
		hub := &fakeHub{models: tc.body}
		svc, stdout := hubService(t, hub, hubConfig(t, src))
		for pass := 1; pass <= 2; pass++ {
			if err := svc.RunPass(context.Background()); err == nil {
				t.Errorf("%s: pass %d = nil, want the failed source", name, pass)
			}
		}
		if !strings.Contains(stdout.String(), tc.want) {
			t.Errorf("%s: log does not name %q:\n%s", name, tc.want, stdout)
		}
		if len(hub.queries) != 2 {
			t.Errorf("%s: polled %d times in 2 passes, want 2: a failed poll does not start the interval", name, len(hub.queries))
		}
	}
}

func TestIntervalSkipsUntilDue(t *testing.T) {
	src := rerankSource()
	src.IntervalHours = 24
	hub := &fakeHub{models: `[]`}
	cfg := hubConfig(t, src)
	svc, stdout := hubService(t, hub, cfg)
	mustPass(t, svc)
	stdout.Reset()
	mustPass(t, svc)
	if len(hub.queries) != 1 {
		t.Fatalf("polled %d times in 2 passes, want 1", len(hub.queries))
	}
	want := "release-watch: pass done: sources 0 polled, 0 failed; releases 0 new, 0 filed, 0 deferred; 1 sources not due\n"
	if stdout.String() != want {
		t.Errorf("second pass = %q, want %q", stdout, want)
	}

	// The poll time outlives the process, and belongs to the filters it was made with.
	restarted, _ := hubService(t, hub, cfg)
	mustPass(t, restarted)
	if len(hub.queries) != 1 {
		t.Errorf("polled again after a restart")
	}
	cfg.ReleaseWatch.Routes[0].Sources[0].HuggingFace.MaxParameters++
	mustPass(t, restarted)
	if len(hub.queries) != 2 {
		t.Errorf("polled %d times after a filter changed, want 2", len(hub.queries))
	}
}

func TestIntervalWaitsForOpenDeliveries(t *testing.T) {
	src := rerankSource()
	src.IntervalHours = 24
	models := "[" + model("a/1", "text-ranking", 1, apache) + "," + model("a/2", "text-ranking", 1, apache) + "]"

	hub := &fakeHub{models: models}
	cfg := hubConfig(t, src)
	cfg.ReleaseWatch.PerSourceCap = 1
	svc, _ := hubService(t, hub, cfg)
	for i := 0; i < 3; i++ {
		mustPass(t, svc)
	}
	if len(hub.issues) != 2 || len(hub.queries) != 2 {
		t.Errorf("deferred: %d issues from %d polls, want 2 from 2", len(hub.issues), len(hub.queries))
	}

	hub = &fakeHub{models: models, failIssues: true}
	svc, _ = hubService(t, hub, hubConfig(t, src))
	if err := svc.RunPass(context.Background()); err == nil {
		t.Error("RunPass = nil, want the failed deliveries")
	}
	hub.failIssues = false
	mustPass(t, svc)
	if len(hub.issues) != 2 {
		t.Errorf("failed delivery: %d issues after the next pass, want 2", len(hub.issues))
	}
}

// Each way a pass can leave a match unfiled keeps the source due: the next pass polls it
// again and files the rest, and only then does the interval start.
func TestIntervalWaitsForTheActionLimits(t *testing.T) {
	src := rerankSource()
	src.IntervalHours = 24
	models := "[" + model("a/1", "text-ranking", 1, apache) + "," + model("a/2", "text-ranking", 1, apache) + "]"
	for _, tc := range []struct {
		name       string
		maxActions int
		remaining  string
	}{
		{"max_actions_per_run", 1, ""},
		{"rate-limit throttle", 12, "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := &fakeHub{models: models, remaining: tc.remaining}
			cfg := hubConfig(t, src)
			cfg.ReleaseWatch.MaxActionsPerRun = tc.maxActions
			svc, stdout := hubService(t, hub, cfg)
			mustPass(t, svc)
			if len(hub.issues) != 1 {
				t.Fatalf("first pass filed %d issues, want 1: %s", len(hub.issues), stdout)
			}
			mustPass(t, svc)
			mustPass(t, svc)
			if len(hub.issues) != 2 || len(hub.queries) != 2 {
				t.Errorf("%d issues from %d polls, want 2 from 2: %s", len(hub.issues), len(hub.queries), stdout)
			}
		})
	}
}

func TestIntervalBelongsToTheRoute(t *testing.T) {
	src := rerankSource()
	src.IntervalHours = 24
	hub := &fakeHub{models: `[]`}
	cfg := hubConfig(t, src)
	second := cfg.ReleaseWatch.Routes[0]
	second.Name = "second"
	cfg.ReleaseWatch.Routes = append(cfg.ReleaseWatch.Routes, second)
	svc, _ := hubService(t, hub, cfg)
	mustPass(t, svc)
	if len(hub.queries) != 2 {
		t.Errorf("polled %d times for 2 routes with the same filters, want 2", len(hub.queries))
	}
}

// The poll time is the start of the pass, so a schedule as long as the interval is not skipped.
func TestPollTimeIsTheStartOfThePass(t *testing.T) {
	src := rerankSource()
	src.IntervalHours = 24
	hub := &fakeHub{models: `[]`}
	cfg := hubConfig(t, src)
	svc, _ := hubService(t, hub, cfg)
	start := time.Now().Add(-24 * time.Hour)
	for i, at := range []time.Time{start, start.Add(24*time.Hour - 2*time.Second), start.Add(24 * time.Hour)} {
		tally := passTally{start: at}
		if err := svc.processRoute(context.Background(), cfg.ReleaseWatch.Routes[0], &tally, 1); err != nil {
			t.Fatal(err)
		}
		if want := []int{1, 0, 1}[i]; tally.polled != want {
			t.Errorf("pass %d at %s polled %d sources, want %d", i, at, tally.polled, want)
		}
	}
}

func TestSeedStartsTheInterval(t *testing.T) {
	src := rerankSource()
	src.IntervalHours = 24
	hub := &fakeHub{models: "[" + model("a/old", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, hubConfig(t, src))
	if err := svc.Seed(context.Background()); err != nil {
		t.Fatalf("Seed: %v", err)
	}
	mustPass(t, svc)
	if len(hub.queries) != 1 || len(hub.issues) != 0 {
		t.Errorf("after a seed: %d polls and %d issues, want 1 and 0", len(hub.queries), len(hub.issues))
	}
}

func TestFailedSeedDoesNotStartTheInterval(t *testing.T) {
	src := rerankSource()
	src.IntervalHours = 24
	hub := &fakeHub{models: `{`}
	svc, _ := hubService(t, hub, hubConfig(t, src))
	if err := svc.Seed(context.Background()); err == nil {
		t.Fatal("Seed = nil, want the failed source")
	}
	hub.models = `[]`
	mustPass(t, svc)
	if len(hub.queries) != 2 {
		t.Errorf("polled %d times, want the pass after a failed seed to poll again", len(hub.queries))
	}
}

func TestUnsavedPollTimeFailsThePass(t *testing.T) {
	src := rerankSource()
	src.IntervalHours = 24
	svc, _ := hubService(t, &fakeHub{models: `[]`}, hubConfig(t, src))
	// A file where the state directory should be fails the save on every platform.
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	svc.state.stateDir = file
	if err := svc.RunPass(context.Background()); err == nil || !strings.Contains(err.Error(), "poll-time:hf:text-ranking") {
		t.Errorf("RunPass = %v, want the unsaved poll time", err)
	}
}

func TestPollDueBoundaries(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	state := &State{polled: map[string]string{
		"exact":  now.Add(-time.Hour).Format(time.RFC3339),
		"early":  now.Add(-time.Hour + time.Second).Format(time.RFC3339),
		"future": now.Add(time.Second).Format(time.RFC3339),
		"broken": "yesterday",
	}}
	for key, want := range map[string]bool{"exact": true, "early": false, "future": true, "broken": true, "absent": true} {
		if got := state.PollDue(key, time.Hour, now); got != want {
			t.Errorf("PollDue(%s) = %v, want %v", key, got, want)
		}
	}
}

func TestPolledPruning(t *testing.T) {
	now := time.Now()
	longest := config.MaxHuggingFaceIntervalHours * time.Hour
	state := &State{stateDir: t.TempDir(), polled: map[string]string{
		"kept":   now.Add(-longest + time.Hour).UTC().Format(time.RFC3339),
		"old":    now.Add(-longest - time.Hour).UTC().Format(time.RFC3339),
		"broken": "yesterday",
	}}
	if err := state.Save(); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadState(state.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, kept := loaded.polled["kept"]; len(loaded.polled) != 1 || !kept {
		t.Errorf("polled = %v, want only kept", loaded.polled)
	}
}

// Without an interval the seen-set file has no field an older binary does not know.
func TestSeenFileUnchangedWithoutAnInterval(t *testing.T) {
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]"}
	cfg := hubConfig(t, rerankSource())
	svc, _ := hubService(t, hub, cfg)
	mustPass(t, svc)
	data, err := os.ReadFile(filepath.Join(cfg.ReleaseWatch.StateDir, SeenFileName)) // #nosec G304 -- a fixed name in the test's own directory.
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "polled") {
		t.Errorf("seen-set = %s, want no poll times", data)
	}
}

func TestFilteredSourceNames(t *testing.T) {
	cases := []struct {
		src          config.HuggingFaceSource
		name, prefix string
	}{
		{config.HuggingFaceSource{Org: "a"}, "a", "hf:a/"},
		{config.HuggingFaceSource{Org: "a", PipelineTag: "text-ranking"}, "a", "hf:a/"},
		{config.HuggingFaceSource{PipelineTag: "text-ranking"}, "text-ranking", "hf:"},
	}
	for _, tc := range cases {
		src := config.ReleaseWatchSource{HuggingFace: &tc.src}
		if got := SourceKind(src); got != "huggingface" {
			t.Errorf("SourceKind(%+v) = %q", tc.src, got)
		}
		if got := SourceName(src); got != tc.name {
			t.Errorf("SourceName(%+v) = %q, want %q", tc.src, got, tc.name)
		}
		if got := SeenPrefix(src); got != tc.prefix {
			t.Errorf("SeenPrefix(%+v) = %q, want %q", tc.src, got, tc.prefix)
		}
	}
}

// A source without filters sends the request and files the issue it always has.
func TestUnfilteredOrgSourceIsUnchanged(t *testing.T) {
	hub := &fakeHub{models: `[{"id":"a/m","createdAt":"2026-12-01T00:00:00Z","pipeline_tag":"text-ranking","tags":["license:mit"]}]`}
	cfg := oneRouteConfig(t, 100)
	cfg.ReleaseWatch.Routes[0].Sources = []config.ReleaseWatchSource{{HuggingFaceOrg: "a"}}
	svc, stdout := hubService(t, hub, cfg)
	mustPass(t, svc)
	want := url.Values{"author": {"a"}, "sort": {"createdAt"}, "direction": {"-1"}, "limit": {"20"}}
	if len(hub.queries) != 1 || !reflect.DeepEqual(hub.queries[0], want) {
		t.Errorf("queries = %v, want one %v", hub.queries, want)
	}
	body := "<!-- release-watch: hf:a/m -->\n\nhttps://huggingface.co/a/m"
	if len(hub.issues) != 1 || hub.issues[0].Title != "Upstream release: a a/m" || hub.issues[0].Body != body {
		t.Errorf("issues = %+v, want one with body %q", hub.issues, body)
	}
	log := "release-watch: filed owner/consumer#7 for hf:a/m\nrelease-watch: pass done: sources 1 polled, 0 failed; releases 1 new, 1 filed, 0 deferred\n"
	if stdout.String() != log {
		t.Errorf("log = %q, want %q", stdout, log)
	}
}
