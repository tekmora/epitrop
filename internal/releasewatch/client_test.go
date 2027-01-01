package releasewatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	otelapi "go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/tekmora/epitrop/internal/config"
	"github.com/tekmora/epitrop/internal/telemetry/telemetrytest"
)

func TestHTTPClientTimeout(t *testing.T) {
	for _, tc := range []struct {
		name   string
		caller *http.Client
		want   time.Duration
	}{
		{"default", nil, 30 * time.Second},
		{"caller", &http.Client{Timeout: 7 * time.Second}, 7 * time.Second},
		{"caller without timeout", &http.Client{}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := setupHTTPClient(ClientOptions{HTTPClient: tc.caller}, &url.URL{}, nil)
			if got == tc.caller {
				t.Fatal("returned the caller's client without copying it")
			}
			if got.Timeout != tc.want {
				t.Fatalf("Timeout = %v, want %v", got.Timeout, tc.want)
			}
		})
	}
}

type countingTransport struct{ requests atomic.Int32 }

func (c *countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.requests.Add(1)
	return http.DefaultTransport.RoundTrip(req)
}

func TestHTTPClientKeepsCallerTransport(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	var transport countingTransport

	status, err := watchGET(t, server.URL, "/", &http.Client{Transport: &transport})
	if err != nil || status != http.StatusNoContent {
		t.Fatalf("status = %d, err = %v, want 204 and nil", status, err)
	}
	if got := transport.requests.Load(); got != 1 {
		t.Fatalf("caller transport saw %d requests, want 1", got)
	}
	post := ntfyPoster(t, ClientOptions{NtfyBase: server.URL, HTTPClient: &http.Client{Transport: &transport}})
	if err = post(); err != nil {
		t.Fatalf("ntfy post: %v", err)
	}
	if got := transport.requests.Load(); got != 2 {
		t.Fatalf("caller transport saw %d requests after the ntfy post, want 2", got)
	}
}

// ntfyPoster returns a function that sends one message to the topic private-topic.
func ntfyPoster(t *testing.T, opts ClientOptions) func() error {
	t.Helper()
	opts.Stdout = io.Discard
	c, err := NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	state, err := LoadState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, postErr := deliverNtfy(ctx, c, state, "route", &config.NtfySink{Topic: "private-topic"}, ReleaseItem{ID: "id"})
		return postErr
	}
}

func watchGET(t *testing.T, base, path string, caller *http.Client) (int, error) {
	t.Helper()
	c, err := NewClient(ClientOptions{
		GitHubBase: base,
		HTTPClient: caller,
		LookupEnv:  func(string) (string, bool) { return "test-token", true },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	status, _, _, err := c.DoRequest(ctx, req, 5*time.Second, 1024)
	return status, err
}

func TestHTTPClientRedirectCap(t *testing.T) {
	for _, tc := range []struct {
		name      string
		redirects int32
		blocked   bool
	}{
		{"nine", 9, false},
		{"ten", 10, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkRedirectCap(t, tc.redirects, tc.blocked)
		})
	}
}

func checkRedirectCap(t *testing.T, redirects int32, blocked bool) {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) <= redirects {
			http.Redirect(w, r, "/next", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	status, err := watchGET(t, server.URL, "/", nil)
	if got := requests.Load(); got != 10 {
		t.Errorf("requests = %d, want 10", got)
	}
	if !blocked {
		if err != nil || status != http.StatusNoContent {
			t.Fatalf("status = %d, err = %v, want 204 and nil", status, err)
		}
		return
	}
	var cause *url.Error
	if !errors.As(err, &cause) || cause.Err.Error() != "stopped after 10 redirects" {
		t.Fatalf("redirect error = %v, want stopped after 10 redirects", err)
	}
}

func TestHTTPClientRedirectAuthorization(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("Authorization reached another port")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer other.Close()
	base := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("missing Authorization at base %s", r.URL.Path)
		}
		switch r.URL.Path {
		case "/same":
			http.Redirect(w, r, "/end", http.StatusFound)
		case "/port":
			http.Redirect(w, r, other.URL, http.StatusFound)
		case "/end":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer base.Close()
	caller := &http.Client{CheckRedirect: func(req *http.Request, _ []*http.Request) error {
		if req.Header.Get("Authorization") != "" {
			t.Error("caller policy saw Authorization before removal")
		}
		return http.ErrUseLastResponse
	}}
	for _, tc := range []struct {
		name, path string
		caller     *http.Client
		want       int
	}{
		{"same base", "/same", nil, http.StatusNoContent},
		{"other port", "/port", nil, http.StatusNoContent},
		{"caller stops redirect", "/port", caller, http.StatusFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, err := watchGET(t, base.URL, tc.path, tc.caller)
			if err != nil || status != tc.want {
				t.Fatalf("status = %d, err = %v, want %d and nil", status, err, tc.want)
			}
		})
	}
}

func TestHTTPClientRedactsSpanURL(t *testing.T) {
	recorder := telemetrytest.Install(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("token") != "test-value" {
			t.Error("redaction changed the outgoing query")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	status, err := watchGET(t, server.URL, "/?token=test-value", nil)
	if err != nil || status != http.StatusNoContent {
		t.Fatalf("status = %d, err = %v, want 204 and nil", status, err)
	}
	spans := recorder.Spans()
	if len(spans) != 1 {
		t.Fatalf("got %d spans, want 1", len(spans))
	}
	want := server.URL + "/?token=REDACTED"
	if got, ok := recorder.SpanAttr(spans[0], "url.full"); !ok || got != want {
		t.Fatalf("url.full = %q, want %q", got, want)
	}
}

// propagateTraceContext lets a traced request carry a trace header, as an enabled export does.
// The cleanup sets an empty propagator: the default one keeps forwarding to the first one set.
func propagateTraceContext(t *testing.T) {
	t.Helper()
	otelapi.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otelapi.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator()) })
}

// ntfyServer refuses its second post.
func ntfyServer(t *testing.T, posts *atomic.Int32) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/private-topic" || r.Header.Get("Traceparent") != "" {
			t.Errorf("ntfy got path %q, traceparent %q", r.URL.Path, r.Header.Get("Traceparent"))
		}
		if posts.Add(1) == 2 {
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// requireMetricsWithout fails when no HTTP client metric was recorded or one of them holds secret.
func requireMetricsWithout(t *testing.T, recorder *telemetrytest.Recorder, secret string) {
	t.Helper()
	metrics, err := json.Marshal(recorder.ResourceMetrics(t))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(metrics, []byte("http.client.request.duration")) {
		t.Fatalf("no HTTP client metric in %s", metrics)
	}
	if bytes.Contains(metrics, []byte(secret)) {
		t.Fatalf("%q reached the metrics %s", secret, metrics)
	}
}

// TestNtfyTopicStaysOutOfTelemetry covers a delivered message, a refused one and one that never
// reached the server.
func TestNtfyTopicStaysOutOfTelemetry(t *testing.T) {
	recorder := telemetrytest.Install(t)
	propagateTraceContext(t)
	var posts atomic.Int32
	server := ntfyServer(t, &posts)
	post := ntfyPoster(t, ClientOptions{NtfyBase: server.URL})
	if err := post(); err != nil {
		t.Fatalf("first post: %v", err)
	}
	refused := post()
	server.Close()
	if unreached := post(); refused == nil || unreached == nil {
		t.Fatalf("refused post = %v, post to a closed server = %v, want an error from both", refused, unreached)
	}
	if got := posts.Load(); got != 2 {
		t.Fatalf("server got %d posts, want 2", got)
	}
	if spans := recorder.Spans(); len(spans) != 0 {
		t.Fatalf("ntfy posts left %d spans, want none", len(spans))
	}
	requireMetricsWithout(t, recorder, "private-topic")
}
