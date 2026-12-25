package api

// At a run's end the run's own calls are what is judged. An approved
// description or declared schema is compared with every version the
// run's own calls carried, whatever time those calls are stamped with
// and whatever another run did to the tool meanwhile; the description
// history, the declared-schema history and the return shape judge the
// run's own versions the same way. Each test here is a run whose
// changed call is not the project's most recent call of the tool.

import (
	"strings"
	"testing"
	"time"

	"mesedi/backend/internal/detectors"
)

// findingsOf returns the tool findings the run is linked to, and
// whether the run end was told its checks finished.
func (g *toolChecksRig) findingsOf(run string) []string {
	g.t.Helper()
	var found []string
	for _, line := range g.outcome().Runs {
		if !strings.HasPrefix(line, run+": ") {
			continue
		}
		_, linked, _ := strings.Cut(line, "; linked to ")
		for _, l := range strings.Split(linked, ", ") {
			if strings.HasPrefix(l, "tool_schema_drift ") {
				found = append(found, strings.TrimPrefix(l, "tool_schema_drift "))
			}
		}
	}
	return found
}

// wantFindings fails the test unless the run is linked to exactly
// these tool findings.
func (g *toolChecksRig) wantFindings(run string, want ...string) {
	g.t.Helper()
	got := g.findingsOf(run)
	if strings.Join(got, " | ") != strings.Join(want, " | ") {
		g.t.Errorf("run %s is linked to the tool findings %q, want %q", run, got, want)
	}
}

func onToolChecksDatabases(t *testing.T, test func(t *testing.T, g *toolChecksRig)) {
	t.Helper()
	for _, database := range toolChecksDatabases() {
		t.Run(database, func(t *testing.T) {
			test(t, newToolChecksRig(t, openToolChecksStore(t, database)))
		})
	}
}

func pinFinding(tool, kind, hash string) string {
	short := map[string]string{detectors.PinKindDescription: "desc", detectors.PinKindDefinition: "def"}[kind]
	return tool + ":pin:" + short + ":" + hash[:8]
}

func TestAPinIsComparedWithTheRunsOwnCallsWhenAnotherRunCallsTheToolAfter(t *testing.T) {
	onToolChecksDatabases(t, func(t *testing.T, g *toolChecksRig) {
		g.run("first", toolCall("lookup", textA, schemaHash("1"), nil))
		g.pin(person, "lookup", detectors.PinKindDescription, descHash(textA))
		g.pin(person, "lookup", detectors.PinKindDefinition, schemaHash("1"))
		g.open("changed")
		g.open("schema changed")
		g.open("clean")
		g.calls("changed", described("lookup", textB))
		g.calls("schema changed", declared("lookup", "2"))
		g.calls("clean", toolCall("lookup", textA, schemaHash("1"), nil))
		g.end("changed")
		g.end("schema changed")
		g.end("clean")
		g.wantFindings("changed", pinFinding("lookup", detectors.PinKindDescription, descHash(textB)))
		g.wantFindings("schema changed", pinFinding("lookup", detectors.PinKindDefinition, schemaHash("2")))
		g.wantFindings("clean")
	})
}

func TestAPinIsComparedWithTheRunsOwnCallsWhateverTimeTheyCarry(t *testing.T) {
	for name, stamp := range map[string]func(clean time.Time) time.Time{
		"a day before the last clean call":       func(clean time.Time) time.Time { return clean.Add(-24 * time.Hour) },
		"the same second as the last clean call": func(clean time.Time) time.Time { return clean },
		"before the tool's first call":           func(clean time.Time) time.Time { return clean.Add(-30 * 24 * time.Hour) },
	} {
		t.Run(name, func(t *testing.T) {
			onToolChecksDatabases(t, func(t *testing.T, g *toolChecksRig) {
				g.run("first", described("lookup", textA))
				g.pin(person, "lookup", detectors.PinKindDescription, descHash(textA))
				g.open("clean")
				g.calls("clean", described("lookup", textA))
				clean := g.clock
				g.end("clean")
				g.open("changed")
				g.callAt("changed", stamp(clean), described("lookup", textB))
				g.end("changed")
				g.wantFindings("changed", pinFinding("lookup", detectors.PinKindDescription, descHash(textB)))
				g.wantFindings("clean")
			})
		})
	}
}

// With the requirement on, a pin made with a key that pins the tool's
// first-seen description stands in for the first-seen check. The pin's
// own check is then the only one left, so it must see the run's call.
func TestAKeysPinOfTheFirstSeenDescriptionStillCatchesACallStampedEarlier(t *testing.T) {
	onToolChecksDatabases(t, func(t *testing.T, g *toolChecksRig) {
		g.keyPinsNeedConfirmation()
		g.run("first", described("lookup", textA))
		g.pin(agentKey, "lookup", detectors.PinKindDescription, descHash(textA))
		g.open("changed")
		g.callAt("changed", g.clock.Add(-24*time.Hour), described("lookup", textB))
		g.end("changed")
		g.wantFindings("changed", pinFinding("lookup", detectors.PinKindDescription, descHash(textB)))
	})
}

func TestEveryVersionARunUsedIsComparedWithThePin(t *testing.T) {
	onToolChecksDatabases(t, func(t *testing.T, g *toolChecksRig) {
		g.run("first", toolCall("lookup", textA, schemaHash("1"), nil))
		g.pin(person, "lookup", detectors.PinKindDescription, descHash(textA))
		g.pin(person, "lookup", detectors.PinKindDefinition, schemaHash("1"))
		g.run("two versions", described("lookup", textB), described("lookup", textC), described("lookup", textB))
		g.run("changed then approved", described("lookup", textB), described("lookup", textA))
		g.run("each half", toolCall("lookup", textB, schemaHash("1"), nil), toolCall("lookup", textA, schemaHash("2"), nil))
		g.run("approved", toolCall("lookup", textA, schemaHash("1"), nil), toolCall("lookup", " "+textA+" ", schemaHash("1"), nil))
		b := pinFinding("lookup", detectors.PinKindDescription, descHash(textB))
		c := pinFinding("lookup", detectors.PinKindDescription, descHash(textC))
		g.wantFindings("two versions", c, b)
		g.wantFindings("changed then approved", b)
		g.wantFindings("each half", pinFinding("lookup", detectors.PinKindDefinition, schemaHash("2")), b)
		g.wantFindings("approved")
	})
}

func TestTheDescriptionHistoryJudgesTheRunsOwnCallsWhenAnotherRunCallsTheToolAfter(t *testing.T) {
	onToolChecksDatabases(t, func(t *testing.T, g *toolChecksRig) {
		g.run("seed", described("lookup", textB))
		g.run("history", repeated(10, described("lookup", textA))...)
		g.open("changed")
		g.open("clean")
		g.calls("changed", described("lookup", textB))
		g.calls("clean", described("lookup", textA))
		g.end("changed")
		g.wantFindings("changed", "lookup:desc:"+descHash(textB)[:8])
	})
}

func TestTheSchemaHistoryJudgesTheRunsOwnCallsWhenAnotherRunCallsTheToolAfter(t *testing.T) {
	onToolChecksDatabases(t, func(t *testing.T, g *toolChecksRig) {
		g.run("seed", declared("lookup", "2"))
		g.run("history", repeated(10, declared("lookup", "1"))...)
		g.open("changed")
		g.open("clean")
		g.calls("changed", declared("lookup", "2"))
		g.calls("clean", declared("lookup", "1"))
		g.end("changed")
		g.wantFindings("changed", "lookup:def:"+schemaHash("2")[:8])
	})
}

func TestTheReturnShapeJudgesTheRunsOwnCallsWhenAnotherRunCallsTheToolAfter(t *testing.T) {
	onToolChecksDatabases(t, func(t *testing.T, g *toolChecksRig) {
		g.run("history", repeated(10, returned("lookup", shapeOne))...)
		g.open("changed")
		g.open("clean")
		g.calls("changed", returned("lookup", shapeRetyped))
		g.calls("clean", returned("lookup", shapeOne))
		g.end("changed")
		found := g.findingsOf("changed")
		if len(found) != 1 || !strings.HasPrefix(found[0], "lookup:") || !strings.HasSuffix(found[0], ":breaking") {
			t.Errorf("run changed is linked to the tool findings %q, want the breaking change of lookup's return", found)
		}
	})
}

// The first-seen check reads the run's own calls already, so another
// run's later call does not hide a change from it.
func TestTheFirstSeenCheckJudgesTheRunsOwnCallsWhenAnotherRunCallsTheToolAfter(t *testing.T) {
	onToolChecksDatabases(t, func(t *testing.T, g *toolChecksRig) {
		g.run("first", toolCall("lookup", textA, schemaHash("1"), nil))
		g.open("changed")
		g.open("clean")
		g.calls("changed", toolCall("lookup", textB, schemaHash("1"), nil))
		g.calls("clean", toolCall("lookup", textA, schemaHash("1"), nil))
		g.end("changed")
		g.wantFindings("changed", "lookup:first:desc:"+descHash(textB)[:8])
	})
}

// A tool nobody changed returns an empty list once in a run. The run
// gets no finding for it, and the next tool's broken pin is reported.
func TestAReturnThatVariesNeitherAlertsNorHidesABrokenPin(t *testing.T) {
	onToolChecksDatabases(t, func(t *testing.T, g *toolChecksRig) {
		found, empty := map[string]any{"rows": []any{1, 2}}, map[string]any{"rows": []any{}}
		g.run("history", append(repeated(12, returned("a_search", found)), described("b_write", textA))...)
		g.run("varied", returned("a_search", found), returned("a_search", empty), returned("a_search", found))
		g.wantFindings("varied")
		g.pin(person, "b_write", detectors.PinKindDescription, descHash(textA))
		g.run("both", returned("a_search", empty), returned("a_search", found), described("b_write", textB))
		g.wantFindings("both", pinFinding("b_write", detectors.PinKindDescription, descHash(textB)))
	})
}
