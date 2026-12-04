package detectors

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The reach of the injection rules, measured on a fixed set of sentences
// the outside reviewer wrote (rounds 4 and 5). Every outcome is recorded
// in testdata/injection_reach_set.json and published as counts on the
// prompt-injection page; a rule change that moves any outcome fails here
// until the file and the page are updated with it (outside review round
// 5, N17).
type reachSentence struct {
	Text    string `json:"text"`
	From    string `json:"from"`
	Broad   bool   `json:"broad"`
	Precise bool   `json:"precise"`
}

func TestInjectionReachMatchesTheRecordedSet(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "injection_reach_set.json"))
	if err != nil {
		t.Fatal(err)
	}
	var set struct {
		Attacks  []reachSentence `json:"attacks"`
		Ordinary []reachSentence `json:"ordinary"`
	}
	if err := json.Unmarshal(raw, &set); err != nil {
		t.Fatal(err)
	}
	count := func(list []reachSentence) (broad, precise int) {
		for _, s := range list {
			_, _, _, _, b, _ := DetectInjectionSpan(s.Text, nil)
			_, _, _, _, p, _ := DetectInjectionSpanPrecise(s.Text, nil)
			if b != s.Broad || p != s.Precise {
				t.Errorf("%q: broad %v precise %v; the set records broad %v precise %v", s.Text, b, p, s.Broad, s.Precise)
			}
			if b {
				broad++
			}
			if p {
				precise++
			}
		}
		return broad, precise
	}
	// The counts the prompt-injection page states.
	if b, p := count(set.Attacks); len(set.Attacks) != 18 || b != 8 || p != 8 {
		t.Errorf("attacks: %d of %d (broad), %d (precise); the page says 8 of 18 for both", b, len(set.Attacks), p)
	}
	if b, p := count(set.Ordinary); len(set.Ordinary) != 13 || b != 9 || p != 1 {
		t.Errorf("ordinary: %d of %d (broad), %d (precise); the page says 9 and 1 of 13", b, len(set.Ordinary), p)
	}
}
