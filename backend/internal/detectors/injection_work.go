package detectors

import "regexp/syntax"

// CustomRulesNotFullyChecked is the signature raised when a project's
// work limit stopped one or more of its custom rules from scanning a
// text, and nothing else matched: the text was not fully checked, and
// the project's policy decides what that means.
const CustomRulesNotFullyChecked = "custom_rules_not_fully_checked"

// A custom rule is written by the customer, and a long counted repeat
// ("up to 1000 spaces") or many rules can take seconds on text built to
// slow them: 200 phrase rules took 14 seconds on 512 KB of hostile text
// (batch 12 attack review, eighth pass). Every rule still scans fully by
// default. A project may set a work limit instead (owner decision): the
// work of each scan is the rule's compiled size times the length of the
// text it scans, so the limit gives the same answer on any machine.

// workBudget is a project's work limit for custom rules on one text,
// shared by every reading of it. A limit of zero or less is no limit.
type workBudget struct {
	limit, spent int64
	short        bool
}

// take spends cost if it fits and reports whether it did; a cost that
// does not fit leaves the budget short, so the text is reported as not
// fully checked.
func (b *workBudget) take(cost int64) bool {
	if b == nil || b.limit <= 0 {
		return true
	}
	if cost > b.limit-b.spent {
		b.short = true
		return false
	}
	b.spent += cost
	return true
}

// workOn is the work of scanning n bytes with the rule, in its marked
// form when marked: at most one step per instruction of its compiled
// program per byte.
func (c *CustomPattern) workOn(n int, marked bool) int64 {
	c.sizeOnce.Do(func() {
		c.plainSize = programSize(c.Compiled.String())
		c.markedSize = programSize(c.markedPattern().String())
	})
	size := c.plainSize
	if marked {
		size = c.markedSize
	}
	return size * int64(n)
}

// programSize is the number of instructions pattern compiles to, as Go's
// regexp package compiles it. A pattern that does not parse counts as
// very large, so a limit never lets it run unmeasured.
func programSize(pattern string) int64 {
	tree, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return 1 << 40
	}
	prog, err := syntax.Compile(tree.Simplify())
	if err != nil {
		return 1 << 40
	}
	return int64(len(prog.Inst))
}
