package config

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func loadSource(t *testing.T, source string) (ReleaseWatchSource, error) {
	t.Helper()
	body := fmt.Sprintf(`{"release_watch": {"state_dir": %s, "routes": [{"name": "r", "sources": [%s], "sinks": [{"ntfy": {"topic": "t"}}]}]}}`,
		jsonQuote(t.TempDir()), source)
	cfg, err := Load(testContext(t), writeConfig(t, body))
	if err != nil {
		return ReleaseWatchSource{}, err
	}
	return cfg.ReleaseWatch.Routes[0].Sources[0], nil
}

func TestHuggingFaceSourceAccepted(t *testing.T) {
	cases := []struct {
		name, source string
		want         HuggingFaceSource
	}{
		{
			"every field",
			`{"huggingface": {"org": "Some.Org", "pipeline_tag": "text-ranking", "order": "trending", "max_parameters": 4000000000, "licenses": ["apache-2.0", "MIT"], "interval_hours": 168}}`,
			HuggingFaceSource{Org: "Some.Org", PipelineTag: "text-ranking", Order: "trending", MaxParameters: 4000000000, Licenses: []string{"apache-2.0", "MIT"}, IntervalHours: 168},
		},
		{"only a kind, order defaults", `{"huggingface": {"pipeline_tag": "text-ranking"}}`, HuggingFaceSource{PipelineTag: "text-ranking", Order: "newest"}},
		{"only an organization", `{"huggingface": {"org": "o", "order": "newest"}}`, HuggingFaceSource{Org: "o", Order: "newest"}},
		{"most parameters", `{"huggingface": {"org": "o", "max_parameters": 9007199254740991}}`, HuggingFaceSource{Org: "o", Order: "newest", MaxParameters: 9007199254740991}},
		{"longest interval", `{"huggingface": {"org": "o", "interval_hours": 8760}}`, HuggingFaceSource{Org: "o", Order: "newest", IntervalHours: 8760}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := loadSource(t, tc.source)
			if err != nil {
				t.Fatalf("Load() = %v, want nil", err)
			}
			if got.HuggingFace == nil || !reflect.DeepEqual(*got.HuggingFace, tc.want) {
				t.Fatalf("source = %+v, want %+v", got.HuggingFace, tc.want)
			}
		})
	}
}

func TestHuggingFaceSourceRefused(t *testing.T) {
	cases := []struct{ name, source, wantErr string }{
		{"neither org nor kind", `{"huggingface": {"order": "trending"}}`, "'anyOf' failed"},
		{"with github", `{"github": "o/r", "huggingface": {"org": "o"}}`, "exactly one of"},
		{"with huggingface_org", `{"huggingface_org": "o", "huggingface": {"org": "o"}}`, "exactly one of"},
		{"with both", `{"github": "o/r", "huggingface_org": "o", "huggingface": {"org": "o"}}`, "exactly one of"},
		{"dot org", `{"huggingface": {"org": "."}}`, "'not' failed"},
		{"two dot org", `{"huggingface": {"org": ".."}}`, "'not' failed"},
		{"unknown license listed", `{"huggingface": {"org": "o", "licenses": ["Unknown"]}}`, "'not' failed"},
		{"unknown field", `{"huggingface": {"org": "o", "max_params": 1}}`, "max_params"},
		{"order", `{"huggingface": {"org": "o", "order": "downloads"}}`, "order"},
		{"parameters above the exact range", `{"huggingface": {"org": "o", "max_parameters": 9007199254740992}}`, "max_parameters"},
		{"parameters far above", `{"huggingface": {"org": "o", "max_parameters": 1e30}}`, "max_parameters"},
		{"interval above a year", `{"huggingface": {"org": "o", "interval_hours": 8761}}`, "interval_hours"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := loadSource(t, tc.source); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Load() = %v, want an error naming %q", err, tc.wantErr)
			}
		})
	}
}

// Every limit accepts its last value and refuses the one after it, in the schema and in Go.
func TestHuggingFaceSourceLimits(t *testing.T) {
	id := func(n int) []string { return []string{strings.Repeat("a", n)} }
	ids := func(n int) []string { return slices.Repeat([]string{"mit"}, n) }
	cases := []struct {
		field         string
		last, tooMuch HuggingFaceSource
	}{
		{"pipeline_tag", HuggingFaceSource{PipelineTag: id(128)[0]}, HuggingFaceSource{PipelineTag: id(129)[0]}},
		{"licenses", HuggingFaceSource{Licenses: id(128)}, HuggingFaceSource{Licenses: id(129)}},
		{"licenses", HuggingFaceSource{Licenses: []string{"unknown-1"}}, HuggingFaceSource{Licenses: []string{"UNKNOWN"}}},
		{"licenses", HuggingFaceSource{Licenses: []string{"openrail++"}}, HuggingFaceSource{Licenses: []string{"+openrail"}}},
		{"licenses", HuggingFaceSource{Licenses: ids(32)}, HuggingFaceSource{Licenses: ids(33)}},
		{"max_parameters", HuggingFaceSource{MaxParameters: 9007199254740991}, HuggingFaceSource{MaxParameters: 9007199254740992}},
		{"max_parameters", HuggingFaceSource{MaxParameters: 0}, HuggingFaceSource{MaxParameters: -1}},
		{"interval_hours", HuggingFaceSource{IntervalHours: 8760}, HuggingFaceSource{IntervalHours: 8761}},
		{"interval_hours", HuggingFaceSource{IntervalHours: 0}, HuggingFaceSource{IntervalHours: -1}},
	}
	for _, tc := range cases {
		for check, err := range limitErrors(t, tc.last) {
			if err != nil {
				t.Errorf("%s of the last %s = %v, want nil", check, tc.field, err)
			}
		}
		for check, err := range limitErrors(t, tc.tooMuch) {
			if !strings.Contains(fmt.Sprint(err), tc.field) {
				t.Errorf("%s past the last %s = %v, want an error naming it", check, tc.field, err)
			}
		}
	}
}

// limitErrors gives what Load, with its schema, and the Go check alone say about src.
func limitErrors(t *testing.T, src HuggingFaceSource) map[string]error {
	t.Helper()
	src.Org, src.Order = "o", HuggingFaceOrderNewest
	data, err := json.Marshal(src)
	if err != nil {
		t.Fatal(err)
	}
	_, loadErr := loadSource(t, fmt.Sprintf(`{"huggingface": %s}`, data))
	return map[string]error{"Load": loadErr, "Go check": validateHuggingFaceSource(&src)}
}

// The schema refuses these first; the Go check holds for a config built in code.
func TestValidateHuggingFaceSource(t *testing.T) {
	valid := func() HuggingFaceSource {
		return HuggingFaceSource{Org: "o", PipelineTag: "text-ranking", Order: "newest", MaxParameters: 1, Licenses: []string{"mit"}, IntervalHours: 1}
	}
	base := valid()
	if err := validateHuggingFaceSource(&base); err != nil {
		t.Fatalf("a valid source = %v, want nil", err)
	}
	cases := []struct {
		name    string
		change  func(*HuggingFaceSource)
		wantErr string
	}{
		{"neither org nor kind", func(s *HuggingFaceSource) { s.Org, s.PipelineTag = "", "" }, "must specify org, pipeline_tag or both"},
		{"org", func(s *HuggingFaceSource) { s.Org = "a/b" }, "invalid org"},
		{"dot org", func(s *HuggingFaceSource) { s.Org = ".." }, "invalid org"},
		{"unknown license listed", func(s *HuggingFaceSource) { s.Licenses = []string{"Unknown"} }, "always reported"},
		{"kind", func(s *HuggingFaceSource) { s.PipelineTag = "Text Ranking" }, "invalid pipeline_tag"},
		{"long kind", func(s *HuggingFaceSource) { s.PipelineTag = strings.Repeat("a", 129) }, "invalid pipeline_tag"},
		{"order", func(s *HuggingFaceSource) { s.Order = "" }, "order must be"},
		{"parameters", func(s *HuggingFaceSource) { s.MaxParameters = -1 }, "max_parameters"},
		{"too many parameters", func(s *HuggingFaceSource) { s.MaxParameters = MaxHuggingFaceParameters + 1 }, "max_parameters"},
		{"negative interval", func(s *HuggingFaceSource) { s.IntervalHours = -1 }, "interval_hours"},
		{"long interval", func(s *HuggingFaceSource) { s.IntervalHours = MaxHuggingFaceIntervalHours + 1 }, "interval_hours"},
		{"license", func(s *HuggingFaceSource) { s.Licenses = []string{"mit", ""} }, "licenses/1"},
		{"too many licenses", func(s *HuggingFaceSource) { s.Licenses = make([]string, MaxHuggingFaceLicenses+1) }, "licenses: exceeds 32"},
	}
	for _, tc := range cases {
		src := valid()
		tc.change(&src)
		if err := validateHuggingFaceSource(&src); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s = %v, want an error naming %q", tc.name, err, tc.wantErr)
		}
	}
}
