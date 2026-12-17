package dlp

import (
	"encoding/json"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// The SDKs redact with spec/dlp_redaction_test_vectors.json before they sign a
// report (from 30 November 2026). These tests hold the backend to the same
// file, and the case files it lists, so a rule changed in one place and not the other fails the build
// instead of making every redacted report's fingerprint disagree.

type specRule struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Pattern  string `json:"pattern"`
	Severity string `json:"severity"`
	Guard    bool   `json:"guard"`
	KeepIf   string `json:"keep_if"`
	// SkipInNumber and Need: see Rule.
	SkipInNumber bool   `json:"skip_in_number"`
	Need         string `json:"need"`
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
	Rules []specRule `json:"rules"`
	// VectorFiles lists the files holding the text cases, grouped by kind
	// of secret; VectorCount is their total.
	VectorFiles   []string     `json:"vector_files"`
	VectorCount   int          `json:"vector_count"`
	Vectors       []specVector `json:"-"`
	OrdinaryTexts []string     `json:"ordinary_texts"`
}

var specDir = filepath.Join("..", "..", "..", "spec")

// loadRedactionSpec reads the shared file and every case file it lists.
func loadRedactionSpec(t *testing.T) redactionSpec {
	t.Helper()
	var s redactionSpec
	readSpecJSON(t, "dlp_redaction_test_vectors.json", &s)
	for _, name := range s.VectorFiles {
		var f struct {
			Vectors []specVector `json:"vectors"`
		}
		readSpecJSON(t, name, &f)
		s.Vectors = append(s.Vectors, f.Vectors...)
	}
	return s
}

func readSpecJSON(t *testing.T, name string, dst any) { // any: each caller passes its own shape
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(specDir, filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// A case file that goes missing, is added without being listed, or loses
// or gains a case fails here, so the three implementations cannot be
// tested against different sets of cases without anyone noticing.
func TestEverySharedCaseFileIsListedAndCounted(t *testing.T) {
	spec := loadRedactionSpec(t)
	if len(spec.Vectors) != spec.VectorCount {
		t.Errorf("the case files hold %d cases; the spec states %d", len(spec.Vectors), spec.VectorCount)
	}
	onDisk, err := filepath.Glob(filepath.Join(specDir, "dlp_redaction_vectors", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, name := range spec.VectorFiles {
		listed = append(listed, filepath.Join(specDir, filepath.FromSlash(name)))
	}
	sort.Strings(onDisk)
	sort.Strings(listed)
	if !reflect.DeepEqual(onDisk, listed) {
		t.Errorf("case files on disk %v; listed %v", onDisk, listed)
	}
	seen := map[string]bool{}
	for _, v := range spec.Vectors {
		if seen[v.Name] {
			t.Errorf("two cases are named %q", v.Name)
		}
		seen[v.Name] = true
	}
}

func TestBuiltinRulesMatchTheSharedSpec(t *testing.T) {
	spec := loadRedactionSpec(t)
	var got []specRule
	for _, r := range BuiltinRules() {
		got = append(got, specRule{r.ID, r.Label, r.Pattern, string(r.Severity), r.Guard, r.KeepIf, r.SkipInNumber, r.Need})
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
			redacted, hits := s.ScanAndRedactDecoded(text)
			ids := []string{}
			for _, h := range hits {
				ids = append(ids, h.RuleID)
			}
			if redacted != want || !reflect.DeepEqual(ids, v.RuleIDs) {
				t.Errorf("%s: got %q %v, spec %q %v", v.Name, redacted, ids, want, v.RuleIDs)
				break
			}
		}
	}
}

// The shared false-alarm set: ordinary text no rule may match (outside
// review round 7, N29). The SDKs run the same list.
func TestOrdinaryTextIsNeverTouched(t *testing.T) {
	spec := loadRedactionSpec(t)
	if len(spec.OrdinaryTexts) < 15 {
		t.Fatalf("the spec holds %d ordinary texts; want at least 15", len(spec.OrdinaryTexts))
	}
	s, err := NewScanner(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range spec.OrdinaryTexts {
		if redacted, hits := s.ScanAndRedactDecoded(text); len(hits) > 0 || redacted != text {
			t.Errorf("%q became %q (%d hits)", text, redacted, len(hits))
		}
	}
}

// redactTwiceParts build texts where removing one secret changes what sits
// beside another: a match skipped because it touched a letter or digit is
// found once its neighbour, often hidden behind an invisible character or a
// code, has become a mark (batch 12 third attack pass). Both SDKs use the
// same pieces.
var redactTwiceParts = []string{"123-45-" + "6789", "4111" + "111111111111", "AKIA\u200b" + "ABCDEFGHIJKLMNOP",
	"AKIA&#173;" + "ABCDEFGHIJKLMNOP", "AKIA" + "ABCDEFGHIJKLMNOP", "ghp\u200b_" + "abcdefghijklmnopqrstuvwxyz0123456789",
	"ghp_" + "abcdefghijklmnopqrstuvwxyz0123456789", "sk-proj-" + "abcdefghijk%6Cmnopqrstuvwx1",
	"hf_" + "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdef1", "\u200b", "&#173;", "&shy", "&#65;", "%41", "\\063", "\\u0041",
	"x", " ", "9", ".", "-", "_"}

// Redacting a redacted text changes nothing: every vector, every ordinary
// text and 20,000 generated texts. The SDKs run the same check.
func TestRedactingTwiceChangesNothing(t *testing.T) {
	spec := loadRedactionSpec(t)
	s, err := NewScanner(nil)
	if err != nil {
		t.Fatal(err)
	}
	texts := append([]string{}, spec.OrdinaryTexts...)
	for _, v := range spec.Vectors {
		texts = append(texts, strings.Join(v.TextParts, ""))
	}
	r := rand.New(rand.NewSource(7))
	for n := 0; n < 20000; n++ {
		var b strings.Builder
		for k := r.Intn(12); k >= 0; k-- {
			b.WriteString(redactTwiceParts[r.Intn(len(redactTwiceParts))])
		}
		texts = append(texts, b.String())
	}
	for _, text := range texts {
		once, _ := s.ScanAndRedactDecoded(text)
		if twice, hits := s.ScanAndRedactDecoded(once); twice != once || len(hits) > 0 {
			t.Fatalf("%q: once %q, twice %q", text, once, twice)
		}
	}
}

// A key glued to copies of itself is removed in full, for every built-in
// rule: the same rule searches again from sameRuleOverlap characters
// before the end of each match, which reaches back past the start of the
// next key. The sample for each rule is a shared vector's whole match.
// Social security and card numbers are left out on purpose: glued to a
// copy they read as one longer number, which is left alone.
func TestEveryKeyStartFitsTheOverlapSearch(t *testing.T) {
	spec := loadRedactionSpec(t)
	s, err := NewScanner(nil)
	if err != nil {
		t.Fatal(err)
	}
	marks := regexp.MustCompile(`\[REDACTED:[a-z_]+\]`)
	sample := map[string]string{}
	for _, v := range spec.Vectors {
		text := strings.Join(v.TextParts, "")
		for _, h := range s.Scan(text) {
			key := text[h.Start:h.End]
			if hs := s.Scan(key); sample[h.RuleID] == "" && len(hs) == 1 && hs[0].Start == 0 && hs[0].End == len(key) {
				sample[h.RuleID] = key
			}
		}
	}
	for _, r := range spec.Rules {
		key, ok := sample[r.ID]
		if !ok {
			t.Fatalf("%s: no shared vector holds a key of this rule on its own", r.ID)
		}
		if r.ID == "ssn_us" || r.ID == "credit_card_pan" {
			continue
		}
		for n := 2; n <= 4; n++ {
			out, _ := s.ScanAndRedactDecoded(strings.Repeat(key, n))
			if rest := marks.ReplaceAllString(out, ""); rest != "" {
				t.Errorf("%s glued %d times: %q is left", r.ID, n, rest)
			}
		}
	}
}
