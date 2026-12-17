package detectors

import "testing"

// The project setting is in millions of steps; the scan counts steps.
func TestCustomRuleWorkStepsIsTheSettingInMillions(t *testing.T) {
	for limit, want := range map[int]int64{0: 0, 1: 1_000_000, 250: 250_000_000} {
		got := PromptInjectionThresholds{CustomRuleWorkLimit: limit}.CustomRuleWorkSteps()
		if got != want {
			t.Errorf("limit %d: got %d steps, want %d", limit, got, want)
		}
	}
}
