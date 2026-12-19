package slot

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	golusorisschema "github.com/golusoris/golusoris/jsonschema"
)

const testUnit = "epitrop:unit-1"

// resultFixture is one result a run may leave, in the fixture format of the architecture
// document: a violation is a result the runner must refuse, a compliant case one it must
// take. Files are the workspace files the run wrote beside it, by path.
type resultFixture struct {
	ID        string            `json:"id"`
	Rule      string            `json:"rule"`
	Direction string            `json:"direction"`
	Document  string            `json:"document"`
	Files     map[string]string `json:"files"`
	Expect    struct {
		Result string `json:"result"`
		// Says is a part of the refusal the runner has to give, "" for an accepted result.
		Says string `json:"says"`
	} `json:"expect"`
}

func loadResultFixtures(t *testing.T) []resultFixture {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("testdata", "result", "*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("Glob(testdata/result) = %d files, %v; want the fixtures", len(paths), err)
	}
	sort.Strings(paths)
	fixtures := make([]resultFixture, 0, len(paths))
	for i := 0; i < len(paths); i++ {
		body, err := os.ReadFile(paths[i])
		if err != nil {
			t.Fatalf("ReadFile(%s) = %v, want nil", paths[i], err)
		}
		var fixture resultFixture
		if err = json.Unmarshal(body, &fixture); err != nil {
			t.Fatalf("%s: %v", paths[i], err)
		}
		if fixture.ID+".json" != filepath.Base(paths[i]) || fixture.Rule != "slot-result" {
			t.Fatalf("%s: id %q, rule %q; want the file's name and slot-result", paths[i], fixture.ID, fixture.Rule)
		}
		fixtures = append(fixtures, fixture)
	}
	return fixtures
}

// writeWorkspace builds a run's workspace: the result document and the files beside it.
func writeWorkspace(t *testing.T, document string, files map[string]string) string {
	t.Helper()
	ws := t.TempDir()
	write := func(rel string, body string) {
		path := filepath.Join(ws, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("MkdirAll(%s) = %v, want nil", rel, err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("WriteFile(%s) = %v, want nil", rel, err)
		}
	}
	write(ResultFile, document)
	for rel, body := range files {
		write(rel, body)
	}
	return ws
}

// checkResultFixture replays one fixture and returns what is wrong with the outcome, "" when
// nothing is. It fails a violation that was accepted and a compliant result that was refused.
func checkResultFixture(t *testing.T, fixture resultFixture) string {
	t.Helper()
	_, err := ReadResult(writeWorkspace(t, fixture.Document, fixture.Files), testUnit)
	switch {
	case fixture.Direction == "violation" && err == nil:
		return "a violation was accepted"
	case fixture.Direction == "compliant" && err != nil:
		return "a compliant result was refused: " + err.Error()
	case (fixture.Expect.Result == "accepted") != (err == nil):
		return "expect.result does not match the direction"
	case err != nil && !errors.Is(err, ErrResult):
		return "refused with another error than ErrResult: " + err.Error()
	case err != nil && !strings.Contains(err.Error(), fixture.Expect.Says):
		return "the refusal does not say " + fixture.Expect.Says + ": " + err.Error()
	}
	return ""
}

func TestResultFixtures(t *testing.T) {
	fixtures := loadResultFixtures(t)
	directions := map[string]int{}
	for i := 0; i < len(fixtures); i++ {
		fixture := fixtures[i]
		directions[fixture.Direction]++
		t.Run(fixture.ID, func(t *testing.T) {
			if wrong := checkResultFixture(t, fixture); wrong != "" {
				t.Fatalf("%s (%s): %s", fixture.ID, fixture.Direction, wrong)
			}
		})
	}
	if directions["violation"] == 0 || directions["compliant"] == 0 || len(directions) != 2 {
		t.Fatalf("fixture directions = %v, want violations and compliant results and nothing else", directions)
	}
}

// The checker itself is checked: a fixture that claims the wrong outcome, or the wrong
// refusal, is reported.
func TestResultCheckerRefusesAFixtureThatClaimsTheWrongOutcome(t *testing.T) {
	sound := `{"unit":"epitrop:unit-1","outcome":"failed","summary":"The build does not start."}`
	other := `{"unit":"epitrop:unit-2","outcome":"failed","summary":"x"}`
	planted := func(direction string, document string, result string, says string) resultFixture {
		fixture := resultFixture{ID: "planted", Rule: "slot-result", Direction: direction, Document: document}
		fixture.Expect.Result, fixture.Expect.Says = result, says
		return fixture
	}
	cases := []struct {
		name    string
		fixture resultFixture
	}{
		{"a result for another unit planted as compliant", planted("compliant", other, "accepted", "")},
		{"a sound result planted as a violation", planted("violation", sound, "refused", "")},
		{"a refusal that says something else", planted("violation", other, "refused", "needs the head commit")},
		{"a result that contradicts the direction", planted("violation", other, "accepted", "")},
	}
	for i := 0; i < len(cases); i++ {
		if wrong := checkResultFixture(t, cases[i].fixture); wrong == "" {
			t.Errorf("%s passed the checker, want it reported", cases[i].name)
		}
	}
	if wrong := checkResultFixture(t, planted("compliant", sound, "accepted", "")); wrong != "" {
		t.Errorf("a sound fixture was reported: %s", wrong)
	}
}

func requireRefused(t *testing.T, ws string, unit string, says string) {
	t.Helper()
	_, err := ReadResult(ws, unit)
	if !errors.Is(err, ErrResult) || !strings.Contains(err.Error(), says) {
		t.Fatalf("ReadResult() = %v, want a refused result that says %q", err, says)
	}
}

// What a result file is matters as much as what it holds: a missing file, a symlink, a
// directory and a file above the size bound are refused; one exactly at the bound is read.
func TestReadResultRefusesWhatIsNoRegularFile(t *testing.T) {
	sound := `{"unit":"epitrop:unit-1","outcome":"failed","summary":"x"}`
	requireRefused(t, t.TempDir(), testUnit, "result.json")
	ws := writeWorkspace(t, sound, nil)
	requireRefused(t, ws, "unit-1", `invalid unit id "unit-1"`)
	link := t.TempDir()
	if err := os.MkdirAll(filepath.Join(link, filepath.FromSlash(OutDir)), 0o750); err != nil {
		t.Fatalf("MkdirAll() = %v, want nil", err)
	}
	if err := os.Symlink(filepath.Join(ws, filepath.FromSlash(ResultFile)), filepath.Join(link, filepath.FromSlash(ResultFile))); err != nil {
		t.Fatalf("Symlink() = %v, want nil", err)
	}
	requireRefused(t, link, testUnit, "is not a regular file")
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(ResultFile)), 0o750); err != nil {
		t.Fatalf("MkdirAll() = %v, want nil", err)
	}
	requireRefused(t, dir, testUnit, "is not a regular file")
	padded := func(size int) string {
		head := `{"unit":"epitrop:unit-1","outcome":"failed","summary":"x"}`
		return head + strings.Repeat(" ", size-len(head))
	}
	if _, err := ReadResult(writeWorkspace(t, padded(MaxResultBytes), nil), testUnit); err != nil {
		t.Fatalf("ReadResult(document at the size bound) = %v, want nil", err)
	}
	requireRefused(t, writeWorkspace(t, padded(MaxResultBytes+1), nil), testUnit, "is larger than 65536 bytes")
}

// An evidence file reached through a symlink that leaves the evidence directory is refused,
// also when what it points at holds exactly what the result claims. So is a file above the
// size bound.
func TestReadResultRefusesEvidenceOutsideOrTooLarge(t *testing.T) {
	log := "gofmt ok\nvet ok\ntests ok\n"
	const digest = "5ed945c32508"
	fixtures := loadResultFixtures(t)
	var done resultFixture
	for i := 0; i < len(fixtures); i++ {
		if fixtures[i].ID == "result-done-with-evidence" {
			done = fixtures[i]
		}
	}
	if !strings.Contains(done.Document, digest) {
		t.Fatalf("fixture result-done-with-evidence = %q, want the document with digest %s", done.Document, digest)
	}
	outside := filepath.Join(t.TempDir(), "gate.log")
	if err := os.WriteFile(outside, []byte(log), 0o600); err != nil {
		t.Fatalf("WriteFile(outside) = %v, want nil", err)
	}
	ws := writeWorkspace(t, done.Document, nil)
	evidence := filepath.Join(ws, filepath.FromSlash(EvidenceDir))
	if err := os.MkdirAll(evidence, 0o750); err != nil {
		t.Fatalf("MkdirAll() = %v, want nil", err)
	}
	if err := os.Symlink(outside, filepath.Join(evidence, "gate.log")); err != nil {
		t.Fatalf("Symlink() = %v, want nil", err)
	}
	requireRefused(t, ws, testUnit, "leaves the evidence directory through a symlink")
	inside := writeWorkspace(t, done.Document, map[string]string{EvidenceDir + "/real.log": log})
	if err := os.Symlink("real.log", filepath.Join(inside, filepath.FromSlash(EvidenceDir), "gate.log")); err != nil {
		t.Fatalf("Symlink() = %v, want nil", err)
	}
	requireRefused(t, inside, testUnit, "is not a regular file")
	large := writeWorkspace(t, done.Document, map[string]string{EvidenceDir + "/gate.log": strings.Repeat("x", MaxEvidenceBytes+1)})
	requireRefused(t, large, testUnit, "is larger than 8388608 bytes")
}

// A file that was swapped between the look and the open is refused: what is read has to be
// the file that was checked.
func TestReadOpenedRefusesAFileThatIsNotTheOneLookedAt(t *testing.T) {
	looked, opened := createLookedAndOpenedFiles(t, t.TempDir())
	before, err := os.Lstat(looked)
	if err != nil {
		t.Fatalf("Lstat() = %v, want nil", err)
	}
	f, err := os.Open(opened) // #nosec G304 -- opened is created by createLookedAndOpenedFiles in t.TempDir
	if err != nil {
		t.Fatalf("Open() = %v, want nil", err)
	}
	t.Cleanup(func() {
		if closeErr := f.Close(); closeErr != nil {
			t.Errorf("Close() = %v, want nil", closeErr)
		}
	})
	if _, err = readOpened(f, before, MaxResultBytes); err == nil || !strings.Contains(err.Error(), "changed while it was opened") {
		t.Fatalf("readOpened(another file) = %v, want it refused", err)
	}
	same, err := os.Lstat(opened)
	if err != nil {
		t.Fatalf("Lstat() = %v, want nil", err)
	}
	if body, err := readOpened(f, same, MaxResultBytes); err != nil || string(body) != "x\n" {
		t.Fatalf("readOpened(the same file) = %q, %v; want its bytes", body, err)
	}
}

func createLookedAndOpenedFiles(t *testing.T, dir string) (looked, opened string) {
	t.Helper()
	looked, opened = filepath.Join(dir, "looked"), filepath.Join(dir, "opened")
	for _, path := range []string{looked, opened} {
		if err := os.WriteFile(path, []byte("x\n"), 0o600); err != nil {
			t.Fatalf("WriteFile() = %v, want nil", err)
		}
	}
	return looked, opened
}

func TestResultSchemaIsACopy(t *testing.T) {
	first := ResultSchema()
	first[0] = 'X'
	if second := ResultSchema(); len(second) == 0 || second[0] == 'X' {
		t.Fatal("ResultSchema() handed out its own bytes, want a copy each time")
	}
}

func TestReadResultDecodesTheClaimFields(t *testing.T) {
	const document = `{
		"unit": "epitrop:unit-1",
		"outcome": "done",
		"head": "0123456789abcdef0123456789abcdef01234567",
		"summary": "Checked steady-state heat transfer through a wall.",
		"capability": "thermal.steady-state",
		"method": {"name": "finite-volume", "version": "1.0", "reference": "docs/methods/finite-volume.md"},
		"verifier": {"name": "go test ./thermal/...", "verdict": "pass"},
		"applicability": ["The wall is homogeneous.", "The boundary temperatures are constant."],
		"validity_domain": [
			{"quantity": "outdoor_temperature", "unit": "degC", "min": -20, "max": 40},
			{"quantity": "wall_thickness", "unit": "m", "min": 0.1, "max": 0.5}
		]
	}`
	ws := writeWorkspace(t, document, nil)
	result, err := ReadResult(ws, testUnit)
	if err != nil {
		t.Fatalf("ReadResult() error = %v, want nil", err)
	}
	checkDecodedClaimHeads(t, result)
	checkDecodedClaimLists(t, result)
}

func checkDecodedClaimHeads(t *testing.T, result Result) {
	t.Helper()
	t.Run("Capability", func(t *testing.T) {
		if want := "thermal.steady-state"; result.Capability != want {
			t.Fatalf("Capability = %q, want %q", result.Capability, want)
		}
	})
	t.Run("Method", func(t *testing.T) {
		want := Method{Name: "finite-volume", Version: "1.0", Reference: "docs/methods/finite-volume.md"}
		if result.Method == nil || *result.Method != want {
			t.Fatalf("Method = %+v, want %+v", result.Method, want)
		}
	})
	t.Run("Verifier", func(t *testing.T) {
		want := Verifier{Name: "go test ./thermal/...", Verdict: VerdictPass}
		if result.Verifier == nil || *result.Verifier != want {
			t.Fatalf("Verifier = %+v, want %+v", result.Verifier, want)
		}
	})
}

func checkDecodedClaimLists(t *testing.T, result Result) {
	t.Helper()
	t.Run("Applicability", func(t *testing.T) {
		want := [...]string{"The wall is homogeneous.", "The boundary temperatures are constant."}
		if len(result.Applicability) != len(want) || [2]string(result.Applicability) != want {
			t.Fatalf("Applicability = %q, want %q", result.Applicability, want)
		}
	})
	t.Run("ValidityDomain", func(t *testing.T) {
		want := [...]ValidityRange{
			{Quantity: "outdoor_temperature", Unit: "degC", Min: -20, Max: 40},
			{Quantity: "wall_thickness", Unit: "m", Min: 0.1, Max: 0.5},
		}
		if len(result.ValidityDomain) != len(want) || [2]ValidityRange(result.ValidityDomain) != want {
			t.Fatalf("ValidityDomain = %+v, want %+v", result.ValidityDomain, want)
		}
	})
}

func TestResultSchemaRequiresOnlyTheFirstFields(t *testing.T) {
	var schema struct {
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(ResultSchema(), &schema); err != nil {
		t.Fatalf("Unmarshal(ResultSchema()) = %v, want nil", err)
	}
	want := [...]string{"unit", "outcome", "summary"}
	if len(schema.Required) != len(want) || [3]string(schema.Required) != want {
		t.Fatalf("required = %q, want %q", schema.Required, want)
	}
	fields := [...]string{"capability", "method", "verifier", "applicability", "validity_domain"}
	for i := 0; i < len(fields); i++ {
		if _, ok := schema.Properties[fields[i]]; !ok {
			t.Errorf("properties missing %q", fields[i])
		}
	}
}

func compileResultSchema(t *testing.T) *golusorisschema.Schema {
	t.Helper()
	schema, err := golusorisschema.Compile("result.schema.json", ResultSchema())
	if err != nil {
		t.Fatalf("Compile(result.schema.json) = %v, want nil", err)
	}
	return schema
}

func claimDocument(t *testing.T, field string, value any) []byte {
	t.Helper()
	document, err := json.Marshal(map[string]any{
		"unit": testUnit, "outcome": "failed", "summary": "The run failed.", field: value,
	})
	if err != nil {
		t.Fatalf("Marshal(%s claim) = %v, want nil", field, err)
	}
	return document
}

func TestResultSchemaRefusesExtraClaimFields(t *testing.T) {
	schema := compileResultSchema(t)
	cases := []struct {
		name  string
		field string
		value any
		extra string
	}{
		{"method/valid", "method", map[string]any{"name": "m", "version": "1"}, ""},
		{"method/author", "method", map[string]any{"name": "m", "version": "1", "author": "x"}, "author"},
		{"verifier/valid", "verifier", map[string]any{"name": "v", "verdict": "pass"}, ""},
		{"verifier/score", "verifier", map[string]any{"name": "v", "verdict": "pass", "score": 1}, "score"},
		{"validity_domain/valid", "validity_domain", []map[string]any{{"quantity": "q", "unit": "u", "min": 0, "max": 1}}, ""},
		{"validity_domain/step", "validity_domain", []map[string]any{{"quantity": "q", "unit": "u", "min": 0, "max": 1, "step": 0.5}}, "step"},
	}
	for i := 0; i < len(cases); i++ {
		tc := cases[i]
		t.Run(tc.name, func(t *testing.T) {
			err := schema.Validate(claimDocument(t, tc.field, tc.value))
			if tc.extra == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.extra) {
				t.Fatalf("Validate() = %v, want refusal naming %q", err, tc.extra)
			}
		})
	}
}

func checkClaimBound(t *testing.T, schema *golusorisschema.Schema, limit int, build func(int) (string, any)) {
	t.Helper()
	cases := []struct {
		name  string
		size  int
		valid bool
	}{
		{"at_limit", limit, true},
		{"over_limit", limit + 1, false},
		{"empty", 0, false},
		{"one", 1, true},
	}
	for i := 0; i < len(cases); i++ {
		tc := cases[i]
		t.Run(tc.name, func(t *testing.T) {
			field, value := build(tc.size)
			err := schema.Validate(claimDocument(t, field, value))
			if (err == nil) != tc.valid {
				t.Fatalf("Validate(%s, size %d) = %v, want valid = %t", field, tc.size, err, tc.valid)
			}
		})
	}
}

func TestResultSchemaBoundsTheClaimFields(t *testing.T) {
	schema := compileResultSchema(t)
	cases := []struct {
		name  string
		limit int
		build func(s string) (field string, value any)
	}{
		{"capability", 128, func(s string) (string, any) {
			return "capability", s
		}},
		{"method.name", 128, func(s string) (string, any) {
			return "method", map[string]string{"name": s, "version": "1"}
		}},
		{"method.version", 64, func(s string) (string, any) {
			return "method", map[string]string{"name": "m", "version": s}
		}},
		{"method.reference", 512, func(s string) (string, any) {
			return "method", map[string]string{"name": "m", "version": "1", "reference": s}
		}},
		{"verifier.name", 256, func(s string) (string, any) {
			return "verifier", map[string]string{"name": s, "verdict": "pass"}
		}},
		{"applicability.item", 512, func(s string) (string, any) {
			return "applicability", []string{s}
		}},
		{"validity_domain.quantity", 128, func(s string) (string, any) {
			return "validity_domain", []ValidityRange{{Quantity: s, Unit: "u", Min: 0, Max: 1}}
		}},
		{"validity_domain.unit", 32, func(s string) (string, any) {
			return "validity_domain", []ValidityRange{{Quantity: "q", Unit: s, Min: 0, Max: 1}}
		}},
	}
	for i := 0; i < len(cases); i++ {
		tc := cases[i]
		t.Run(tc.name, func(t *testing.T) {
			checkClaimBound(t, schema, tc.limit, func(n int) (string, any) {
				return tc.build(strings.Repeat("a", n))
			})
		})
	}
	t.Run("validity_domain.count", func(t *testing.T) {
		checkClaimBound(t, schema, 32, func(n int) (string, any) {
			items := make([]ValidityRange, n)
			for i := 0; i < len(items); i++ {
				items[i] = ValidityRange{Quantity: "q", Unit: "u", Min: 0, Max: 1}
			}
			return "validity_domain", items
		})
	})
	t.Run("applicability.count", func(t *testing.T) {
		checkClaimBound(t, schema, 32, func(n int) (string, any) {
			return "applicability", slices.Repeat([]string{"a"}, n)
		})
	})
	t.Run("applicability.newline", func(t *testing.T) {
		if err := schema.Validate(claimDocument(t, "applicability", []string{"a\nb"})); err == nil {
			t.Fatal("Validate() accepted an applicability item containing a newline")
		}
	})
}

// TestResultSchemaRequiresEachRangeMember checks the schema itself: the exact range-order check
// in ReadResult also refuses a range without max, and would hide a schema that stopped
// requiring it.
func TestResultSchemaRequiresEachRangeMember(t *testing.T) {
	schema := compileResultSchema(t)
	members := []string{"quantity", "unit", "min", "max"}
	for i := 0; i < len(members); i++ {
		item := map[string]any{"quantity": "q", "unit": "u", "min": 0, "max": 1}
		delete(item, members[i])
		if err := schema.Validate(claimDocument(t, "validity_domain", []any{item})); err == nil {
			t.Fatalf("Validate() accepted a validity range without %s", members[i])
		}
	}
}

// TestResultSchemaPinsTheClaimShapes checks the capability pattern, every verdict and the name
// each method and verifier needs, on the schema itself.
func TestResultSchemaPinsTheClaimShapes(t *testing.T) {
	schema := compileResultSchema(t)
	cases := []struct {
		name  string
		field string
		value any
		valid bool
	}{
		{"capability dotted", "capability", "a.b-c_d9", true},
		{"capability leading separator", "capability", "-a", false},
		{"capability trailing separator", "capability", "a-", false},
		{"capability double separator", "capability", "a..b", false},
		{"capability upper case", "capability", "Thermal", false},
		{"verdict pass", "verifier", map[string]string{"name": "v", "verdict": "pass"}, true},
		{"verdict fail", "verifier", map[string]string{"name": "v", "verdict": "fail"}, true},
		{"verdict inconclusive", "verifier", map[string]string{"name": "v", "verdict": "inconclusive"}, true},
		{"verifier without name", "verifier", map[string]string{"verdict": "pass"}, false},
		{"method without name", "method", map[string]string{"version": "1"}, false},
	}
	for i := 0; i < len(cases); i++ {
		tc := cases[i]
		t.Run(tc.name, func(t *testing.T) {
			err := schema.Validate(claimDocument(t, tc.field, tc.value))
			if (err == nil) != tc.valid {
				t.Fatalf("Validate(%s = %v) = %v, want valid = %t", tc.field, tc.value, err, tc.valid)
			}
		})
	}
}

// TestRangeEndpointBounds checks the endpoint bounds directly: through ReadResult a positive
// exponent above MaxRangeExponent is already refused by the float64 decode.
func TestRangeEndpointBounds(t *testing.T) {
	cases := []struct {
		token string
		valid bool
	}{
		{"1e400", true},
		{"1E+400", true},
		{"1e-400", true},
		{"1e401", false},
		{"1e+401", false},
		{"1e-401", false},
		{"0." + strings.Repeat("0", 61) + "1", true},
		{"0." + strings.Repeat("0", 62) + "1", false},
		{"1e", false},
	}
	for i := 0; i < len(cases); i++ {
		tc := cases[i]
		if _, err := rangeEndpoint(json.Number(tc.token)); (err == nil) != tc.valid {
			t.Errorf("rangeEndpoint(%q) = %v, want valid = %t", tc.token, err, tc.valid)
		}
	}
}
