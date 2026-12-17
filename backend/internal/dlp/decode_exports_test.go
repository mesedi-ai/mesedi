package dlp

import "testing"

// Ignorable is shared with the injection scan, so each range is checked
// at both ends and just outside.
func TestIgnorableCoversEachRangeAndNothingNextToIt(t *testing.T) {
	ranges := [][2]rune{
		{0x00AD, 0x00AD}, {0x034F, 0x034F}, {0x061C, 0x061C}, {0x115F, 0x1160},
		{0x17B4, 0x17B5}, {0x180B, 0x180F}, {0x200B, 0x200F}, {0x202A, 0x202E},
		{0x2060, 0x206F}, {0x3164, 0x3164}, {0xFE00, 0xFE0F}, {0xFEFF, 0xFEFF},
		{0xFFA0, 0xFFA0}, {0xFFF0, 0xFFF8}, {0x1BCA0, 0x1BCA3}, {0x1D173, 0x1D17A},
		{0xE0000, 0xE0FFF},
	}
	for _, r := range ranges {
		if !Ignorable(r[0]) || !Ignorable(r[1]) {
			t.Errorf("U+%04X to U+%04X should be ignorable", r[0], r[1])
		}
		if Ignorable(r[0]-1) || Ignorable(r[1]+1) {
			t.Errorf("a character next to U+%04X to U+%04X is not ignorable", r[0], r[1])
		}
	}
	for _, r := range "aZ0 _-\u00e9\u3000" {
		if Ignorable(r) {
			t.Errorf("%q is visible text", r)
		}
	}
}

// DecodeAt reads only the kinds it is asked for, and never an HTML code.
func TestDecodeAtReadsOnlyTheKindAsked(t *testing.T) {
	cases := []struct {
		s    string
		kind DecodeKind
		r    rune
		n    int
		ok   bool
	}{
		{`\x41`, DecodeBackslash, 'A', 4, true},
		{`\u0041`, DecodeBackslash, 'A', 6, true},
		{"%41", DecodePercent, 'A', 3, true},
		{"%E2%80%8B", DecodePercent, 0x200B, 9, true},
		{`\x41`, DecodePercent, 0, 0, false},
		{"%41", DecodeBackslash, 0, 0, false},
		{"&#65;", DecodeBackslash | DecodePercent, 0, 0, false},
		{"", DecodeBackslash | DecodePercent, 0, 0, false},
	}
	for _, c := range cases {
		r, n, ok := DecodeAt(c.s, c.kind)
		if r != c.r || n != c.n || ok != c.ok {
			t.Errorf("DecodeAt(%q, %d) = %q, %d, %v; want %q, %d, %v", c.s, c.kind, r, n, ok, c.r, c.n, c.ok)
		}
	}
}

// WideRules changes only the checks its two settings name.
func TestWideRulesWidenOnlyWhatIsAsked(t *testing.T) {
	base := BuiltinRules()
	for _, cards := range []bool{false, true} {
		for _, names := range []bool{false, true} {
			got := WideRules(cards, names)
			if len(got) != len(base) {
				t.Fatalf("%v %v: %d rules, want %d", cards, names, len(got), len(base))
			}
			for i, r := range got {
				want := base[i]
				if cards {
					want.SkipInNumber = false
				}
				if names && want.ID == "openai_api_key" {
					want.Need = ""
				}
				if names && want.ID == "huggingface_token" {
					want.Guard = false
				}
				if r != want {
					t.Errorf("cards=%v names=%v: rule %s is %+v, want %+v", cards, names, r.ID, r, want)
				}
			}
		}
	}
	// The built-in list itself is never changed.
	for i, r := range BuiltinRules() {
		if r != base[i] {
			t.Errorf("BuiltinRules changed after WideRules: %s", r.ID)
		}
	}
	// The settings must matter: each one changes at least one rule.
	if same(WideRules(true, false), base) || same(WideRules(false, true), base) {
		t.Error("a wide setting changed no rule")
	}
}

func same(a, b []Rule) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
