package slot

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	golusorisschema "github.com/golusoris/golusoris/jsonschema"
)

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
		{"capability class edges", "capability", "z0.a9", true},
		{"capability class edges reversed", "capability", "9.z0", true},
		{"applicability carriage return", "applicability", []string{"a\rb"}, true},
		{"capability head past z", "capability", "{a", false},
		{"capability head before a", "capability", "`a", false},
		{"capability head before 0", "capability", "/a", false},
		{"capability head past 9", "capability", ":a", false},
		{"capability tail past z", "capability", "a.{", false},
		{"capability tail before a", "capability", "a.`", false},
		{"capability tail before 0", "capability", "a./", false},
		{"capability tail past 9", "capability", "a.:", false},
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
		{"1E401", false},
		{"0E-401", false},
	}
	for i := 0; i < len(cases); i++ {
		tc := cases[i]
		if _, err := rangeEndpoint(json.Number(tc.token)); (err == nil) != tc.valid {
			t.Errorf("rangeEndpoint(%q) = %v, want valid = %t", tc.token, err, tc.valid)
		}
	}
}

// TestReadResultKeepsFloat64Endpoints checks the decoded endpoints against float64 constants, as
// the architecture note states them: 1e-400 reads back as 0 and 9007199254740993 as
// 9007199254740992, while 0.1 keeps its float64 value at either end.
func TestReadResultKeepsFloat64Endpoints(t *testing.T) {
	const document = `{"unit": "epitrop:unit-1", "outcome": "failed", "summary": "The run failed.",
		"validity_domain": [
			{"quantity": "q", "unit": "u", "min": 1e-400, "max": 0.1},
			{"quantity": "q", "unit": "u", "min": 9007199254740993, "max": 9007199254740993},
			{"quantity": "q", "unit": "u", "min": 0.1, "max": 0.1}
		]}`
	result, err := ReadResult(writeWorkspace(t, document, nil), testUnit)
	if err != nil {
		t.Fatalf("ReadResult() error = %v, want nil", err)
	}
	got := [6]float64{
		float64(result.ValidityDomain[0].Min), float64(result.ValidityDomain[0].Max),
		float64(result.ValidityDomain[1].Min), float64(result.ValidityDomain[1].Max),
		float64(result.ValidityDomain[2].Min), float64(result.ValidityDomain[2].Max),
	}
	want := [6]float64{0, 0.1, 9007199254740992, 9007199254740992, 0.1, 0.1}
	if got != want {
		t.Fatalf("decoded endpoints = %v, want %v", got, want)
	}
}

// TestResultSchemaVerdictsAreTheConstants checks that the schema's verdict enum is exactly the
// three exported verdicts, in order.
func TestResultSchemaVerdictsAreTheConstants(t *testing.T) {
	var schema struct {
		Properties struct {
			Verifier struct {
				Properties struct {
					Verdict struct {
						Enum []string `json:"enum"`
					} `json:"verdict"`
				} `json:"properties"`
			} `json:"verifier"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(ResultSchema(), &schema); err != nil {
		t.Fatalf("Unmarshal(result schema) = %v, want nil", err)
	}
	got := schema.Properties.Verifier.Properties.Verdict.Enum
	want := []string{VerdictPass, VerdictFail, VerdictInconclusive}
	if !slices.Equal(got, want) {
		t.Fatalf("verdict enum = %q, want %q", got, want)
	}
}
