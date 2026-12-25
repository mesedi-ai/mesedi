package api

// The tool checks at a run's end read each kind of history once for the
// whole run. testdata/tool_checks_recorded.json holds, for every
// scenario of tool_checks_scenarios_test.go, what checks that read the
// database again for every tool name, and judged only the project's
// most recent call of a tool, produce: the failure groups, the runs each
// is linked to, the group that classifies each run, the webhooks
// delivered and the ranked shape changes.
//
// The checks must produce the same, on SQLite and on Postgres, for every
// scenario but the ones toolChecksChanged names. Each of those says why
// its result is another one, and testdata/tool_checks_changed.json holds
// that result.

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"mesedi/backend/internal/store"
)

const (
	toolChecksRecording = "testdata/tool_checks_recorded.json"
	toolChecksChanges   = "testdata/tool_checks_changed.json"
)

// Why the checks judge more than the project's most recent call.
const (
	ownCallsPin     = "a pin is compared with every version the run's own calls carried, whatever time a call is stamped with and whatever another run did after"
	ownCallsHistory = "a history check judges every version the run's own calls carried, of returns the last, not only the project's most recent call"
	oneReadOfCalls  = "the descriptions, the schemas and the returns come in one read, so when it fails no check compares calls for that run end; the run stays not checked and is checked again"
)

// toolChecksChanged names every scenario whose result differs from the
// recording, and why.
var toolChecksChanged = map[string]string{
	// The run "x" used a version the pin does not allow, and a clean
	// run called the tool a moment later.
	"pinned description, another run calls the tool after the changed call": ownCallsPin,
	"pinned schema, another run calls the tool after the changed call":      ownCallsPin,
	// The changed call carries a time older than the calls before it.
	"pinned description, the changed call carries a time a day old":                                    ownCallsPin,
	"requirement on, a key pins the first-seen description, the changed call carries a time a day old": ownCallsPin,
	// The run's last call is as pinned; an earlier one was not.
	"pinned description, a changed call then a call as pinned in one run": ownCallsPin,
	// Two changed versions in one run raise two alerts, one each.
	"pinned description, two changed versions in one run": ownCallsPin,
	// Each pinned half the run changed raises its alert: the description
	// and the declared schema, in one call or in two.
	"both halves pinned, both differ":                              ownCallsPin,
	"both halves pinned, one run changes each in a different call": ownCallsPin,

	// The run "x" used a version away from the history, and a clean run
	// called the tool a moment later.
	"description away from its history, another run calls the tool after": ownCallsHistory,
	"schema away from its history, another run calls the tool after":      ownCallsHistory,
	"return away from its history, another run calls the tool after":      ownCallsHistory,
	// The run "recent" used two versions away from the history, and
	// each is reported.
	"description history reads the last hundred calls only": ownCallsHistory,

	"descriptions cannot be read, the return changed": oneReadOfCalls,
}

// playToolCheckScenario plays one scenario on a project of its own and
// returns what it left behind.
func playToolCheckScenario(t *testing.T, base store.Store, sc toolCheckScenario) toolChecksOutcome {
	t.Helper()
	g := newToolChecksRig(t, base)
	sc.play(g)
	return g.outcome()
}

func readToolChecksOutcomes(t *testing.T, file string) map[string]toolChecksOutcome {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	outcomes := map[string]toolChecksOutcome{} // max: one entry per scenario
	if err := json.Unmarshal(raw, &outcomes); err != nil {
		t.Fatal(err)
	}
	return outcomes
}

func TestToolChecksGiveTheRecordedFindings(t *testing.T) {
	recorded := readToolChecksOutcomes(t, toolChecksRecording)
	changed := readToolChecksOutcomes(t, toolChecksChanges)

	// The list of changed scenarios and the file of their results name
	// the same scenarios, every one of them a scenario that is played,
	// and each result differs from what is recorded.
	played := map[string]bool{} // max: one entry per scenario
	for _, sc := range toolCheckScenarios {
		played[sc.name] = true
	}
	for name := range changed {
		if toolChecksChanged[name] == "" {
			t.Errorf("%s holds a result for %q, which the list of changed scenarios does not name", toolChecksChanges, name)
		}
	}
	for name := range toolChecksChanged {
		now, ok := changed[name]
		if !ok || !played[name] {
			t.Errorf("%q is listed as changed; in %s: %v, played: %v", name, toolChecksChanges, ok, played[name])
			continue
		}
		if reflect.DeepEqual(now, recorded[name]) {
			t.Errorf("%q is listed as changed, but its result is the recorded one", name)
		}
	}

	for _, database := range toolChecksDatabases() {
		t.Run(database, func(t *testing.T) {
			base := openToolChecksStore(t, database)
			for _, sc := range toolCheckScenarios {
				t.Run(sc.name, func(t *testing.T) {
					// The order in which a run's tool names are read
					// is the database's own, so where two tools of a
					// run each have a finding the two databases
					// may report different ones; such a scenario is
					// recorded for each.
					want, ok := recorded[sc.name+" @"+database]
					if !ok {
						want, ok = recorded[sc.name]
					}
					if !ok {
						t.Fatalf("no recording for this scenario")
					}
					from := "recorded"
					if why := toolChecksChanged[sc.name]; why != "" {
						want, from = changed[sc.name], "expected, because "+why
					}
					got := playToolCheckScenario(t, base, sc)
					if !reflect.DeepEqual(got, want) {
						g, _ := json.MarshalIndent(got, "", "  ")
						w, _ := json.MarshalIndent(want, "", "  ")
						t.Errorf("the checks did not produce what is %s.\ngot:\n%s\nwant:\n%s", from, g, w)
					}
				})
			}
		})
	}
}
