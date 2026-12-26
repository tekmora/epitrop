package releasewatch

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tekmora/epitrop/internal/config"
)

// fakeHub answers the model list, the issue endpoints and ntfy, and records what it was asked.
type fakeHub struct {
	models string
	// modelsStatus is the status of the model list; 0 is 200.
	modelsStatus int
	failIssues   bool
	failPushes   bool
	// listed is the answer to the issue search; empty is no issue.
	listed string
	// onPush runs after a push was taken, when set.
	onPush func()
	// onList runs after the model list was answered, when set.
	onList func()
	// remaining is the rate limit left that the answer to a filed issue names; empty names none.
	remaining string
	// ntfy is the server of topicServer, topics what it answers.
	ntfy   *httptest.Server
	topics http.HandlerFunc
	// server is where the hub answers; it stays the same for every service of a test.
	server  *httptest.Server
	queries []url.Values
	issues  []GitHubIssuePayload
	pushes  []string
}

func (h *fakeHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/api/models":
		h.queries = append(h.queries, r.URL.Query())
		w.WriteHeader(cmp.Or(h.modelsStatus, http.StatusOK))
		testWrite(w, h.models)
		if h.onList != nil {
			h.onList()
		}
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/issues"):
		testWrite(w, cmp.Or(h.listed, "[]"))
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/issues"):
		h.createIssue(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/topic":
		h.push(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (h *fakeHub) push(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(r.Body)
	if err != nil || h.failPushes {
		http.Error(w, "push refused", http.StatusBadGateway)
		return
	}
	h.pushes = append(h.pushes, string(data))
	if h.onPush != nil {
		h.onPush()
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
	if hub.server == nil {
		hub.server = httptest.NewServer(hub)
		t.Cleanup(hub.server.Close)
	}
	base := hub.server.URL
	var stdout bytes.Buffer
	svc, err := NewService(cfg, ClientOptions{
		GitHubBase: base, HuggingFaceBase: base, NtfyBase: base, Stdout: &stdout,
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
		{"license named Unknown", model("a/m", "text-ranking", 5, `"license:Unknown"`), "parameters: 5\nlicense: unknown", "unknown: license"},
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
	for name, tc := range map[string]struct {
		status     int
		body, want string
	}{
		"not json":  {200, `<html>`, "parse huggingface models JSON for text-ranking"},
		"null":      {200, "null", "huggingface models for text-ranking: the answer is not a list"},
		"no id":     {200, "[" + model("a/m", "text-ranking", 1, apache) + "," + model("", "text-ranking", 1, apache) + "]", "huggingface models for text-ranking: entry 2 has no id"},
		"too large": {200, `["` + strings.Repeat("x", maxFilteredResponseBytes) + `"]`, "fetch huggingface models for text-ranking"},
		"status":    {503, "[" + model("a/m", "text-ranking", 1, apache) + "]", "huggingface models for text-ranking returned HTTP 503"},
	} {
		src := rerankSource()
		src.IntervalHours = 24
		hub := &fakeHub{models: tc.body, modelsStatus: tc.status}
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
		if len(hub.issues) != 0 {
			t.Errorf("%s: %d issues, want none from a failed poll", name, len(hub.issues))
		}
	}
}

// The largest answer seen was 1.9 MB; one of four times that size is still read.
func TestFilteredSourceReadsALargeAnswer(t *testing.T) {
	hub := &fakeHub{models: "[" + strings.Repeat(" ", 7_600_000) + model("a/m", "text-ranking", 1, apache) + "]"}
	svc, _ := hubService(t, hub, hubConfig(t, rerankSource()))
	mustPass(t, svc)
	if len(hub.issues) != 1 {
		t.Errorf("%d issues, want 1", len(hub.issues))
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
	route := &cfg.ReleaseWatch.Routes[0]
	route.Sources = []config.ReleaseWatchSource{{HuggingFaceOrg: "a"}}
	route.Sinks = append(route.Sinks, config.ReleaseWatchSink{Ntfy: &config.NtfySink{Topic: "topic"}})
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
	push := "Upstream release: a a/m\n\nhttps://huggingface.co/a/m"
	if len(hub.pushes) != 1 || hub.pushes[0] != push {
		t.Errorf("pushes = %q, want one %q", hub.pushes, push)
	}
	log := "release-watch: filed owner/consumer#7 for hf:a/m\nrelease-watch: pass done: sources 1 polled, 0 failed; releases 1 new, 1 filed, 0 deferred\n"
	if stdout.String() != log {
		t.Errorf("log = %q, want %q", stdout, log)
	}
}

// Each destination tracks its own deliveries, so a model two routes with different
// destinations match goes to each of them once.
func TestOverlappingRoutesDeliverAModelToEachDestination(t *testing.T) {
	hub := &fakeHub{models: "[" + model("a/m", "text-ranking", 1, apache) + "]"}
	cfg := hubConfig(t, rerankSource())
	second := cfg.ReleaseWatch.Routes[0]
	second.Name = "second"
	second.Sinks = []config.ReleaseWatchSink{{Ntfy: &config.NtfySink{Topic: "topic"}}}
	cfg.ReleaseWatch.Routes = append(cfg.ReleaseWatch.Routes, second)
	svc, _ := hubService(t, hub, cfg)
	mustPass(t, svc)
	mustPass(t, svc)
	if len(hub.queries) != 4 || len(hub.issues) != 1 || len(hub.pushes) != 1 {
		t.Errorf("%d queries, %d issues, %d pushes, want 4, 1 and 1", len(hub.queries), len(hub.issues), len(hub.pushes))
	}
}
