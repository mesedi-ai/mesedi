package dlp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The SDKs redact with spec/dlp_redaction_test_vectors.json before they sign a
// report (from 30 November 2026). These tests hold the backend to the same
// file, so a rule changed in one place and not the other fails the build
// instead of making every redacted report's fingerprint disagree.

type specRule struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Pattern  string `json:"pattern"`
	Severity string `json:"severity"`
}

// specVector stores its sample text and result in short pieces, joined
// here, so no file holds a whole key-shaped string.
type specVector struct {
	Name          string   `json:"name"`
	TextParts     []string `json:"text_parts"`
	RedactedParts []string `json:"redacted_parts"`
	RuleIDs       []string `json:"rule_ids"`
}

type redactionSpec struct {
	Rules   []specRule          `json:"rules"`
	Fields  map[string][]string `json:"fields"`
	Vectors []specVector        `json:"vectors"`
}

// LoadRedactionSpec reads the shared file; the ingest tests use it too.
func loadRedactionSpec(t *testing.T) redactionSpec {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "spec", "dlp_redaction_test_vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var s redactionSpec
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestBuiltinRulesMatchTheSharedSpec(t *testing.T) {
	spec := loadRedactionSpec(t)
	var got []specRule
	for _, r := range BuiltinRules() {
		got = append(got, specRule{r.ID, r.Label, r.Pattern, string(r.Severity)})
	}
	if !reflect.DeepEqual(got, spec.Rules) {
		t.Fatalf("the built-in rules differ from spec/dlp_redaction_test_vectors.json; change both together\ngot  %+v\nspec %+v", got, spec.Rules)
	}
}

func TestTheScannerReproducesEverySharedVector(t *testing.T) {
	spec := loadRedactionSpec(t)
	s, err := NewScanner(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range spec.Vectors {
		// Many runs: the exact-tie case once came out either way.
		for i := 0; i < 50; i++ {
			text, want := strings.Join(v.TextParts, ""), strings.Join(v.RedactedParts, "")
			redacted, hits := s.ScanAndRedact(text)
			ids := []string{}
			for _, h := range hits {
				ids = append(ids, h.RuleID)
			}
			if redacted != want || !reflect.DeepEqual(ids, v.RuleIDs) {
				t.Fatalf("%s: got %q %v, spec %q %v", v.Name, redacted, ids, want, v.RuleIDs)
			}
		}
	}
}
