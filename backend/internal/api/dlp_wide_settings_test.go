package api

import (
	"bytes"
	"context"
	"testing"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// settingsDLPStore answers the settings read with the rows given.
type settingsDLPStore struct {
	stubDLPStore
	rows []*store.DetectorThreshold
}

func (s *settingsDLPStore) ListProjectDetectorThresholds(
	_ context.Context, _, _ string,
) ([]*store.DetectorThreshold, error) {
	return s.rows, nil
}

func wideRow(key string) *store.DetectorThreshold {
	return &store.DetectorThreshold{Detector: "data_leakage", ThresholdKey: key, ValueJSON: "true"}
}

// By default a card-shaped run inside a decimal number or a UUID-shaped
// id, and an OpenAI-shaped name with no digit, are left alone. Each
// per-project setting brings back the matching of before 4 December 2026
// for that project, and only what it names (owner decisions of that day).
func TestTheWiderMatchingSettingsBringBackTodaysMatching(t *testing.T) {
	const decimal, id, name = "0.2550690257394217", "49783429-7629-4749-bc78-56feaabcba2a", "sk-learn_pipeline_with_standard_scaler_ok"
	glued := "xhf_" + "abcdefghijklmnopqrstuvwxyzABCDEFGH"
	payload := []byte(`{"tool_name":"t","status":"ok","score":"` + decimal + `","id":"` + id + `","note":"` + name + `","blob":"` + glued + `"}`)
	cases := map[string]struct {
		rows    []*store.DetectorThreshold
		removed []string
		kept    []string
	}{
		"default":    {nil, nil, []string{decimal, id, name, glued}},
		"cards":      {[]*store.DetectorThreshold{wideRow("cards_in_numbers_and_ids")}, []string{decimal, id}, []string{name, glued}},
		"names":      {[]*store.DetectorThreshold{wideRow("wide_key_names")}, []string{name, glued}, []string{decimal, id}},
		"both":       {[]*store.DetectorThreshold{wideRow("cards_in_numbers_and_ids"), wideRow("wide_key_names")}, []string{decimal, id, name, glued}, nil},
		"set_false":  {[]*store.DetectorThreshold{{Detector: "data_leakage", ThresholdKey: "cards_in_numbers_and_ids", ValueJSON: "false"}}, nil, []string{decimal, id}},
		"other_only": {[]*store.DetectorThreshold{wideRow("allow_key_shaped_ids")}, nil, []string{decimal, id, name, glued}},
	}
	for label, tc := range cases {
		h := &Handlers{Logger: quietLogger(), Store: &settingsDLPStore{rows: tc.rows}, DLPScanner: mustScanner(t)}
		sent := events.Event{EventID: "evt_w", ExecutionID: "exec_w", EventType: events.EventTypeToolCall, Sequence: 1, Payload: payload}
		out, _ := h.applyDLPToBatch(context.Background(), "proj_test", []events.Event{sent})
		for _, r := range tc.removed {
			if bytes.Contains(out[0].Payload, []byte(r)) {
				t.Errorf("%s: %s was kept: %s", label, r, out[0].Payload)
			}
		}
		for _, k := range tc.kept {
			if !bytes.Contains(out[0].Payload, []byte(k)) {
				t.Errorf("%s: %s was removed: %s", label, k, out[0].Payload)
			}
		}
	}
}

// The same choice applies to a run's own record and to ids: with card
// matching on, a UUID-shaped run id that holds a card-shaped run is
// key-shaped again, as before 4 December 2026.
func TestTheWiderMatchingSettingsApplyToRecordsAndIDs(t *testing.T) {
	const id = "49783429-7629-4749-bc78-56feaabcba2a"
	off := &Handlers{Logger: quietLogger(), Store: &settingsDLPStore{}, DLPScanner: mustScanner(t)}
	on := &Handlers{Logger: quietLogger(), Store: &settingsDLPStore{rows: []*store.DetectorThreshold{wideRow("cards_in_numbers_and_ids")}}, DLPScanner: mustScanner(t)}
	if off.keyShapedID(context.Background(), "proj_test", id) {
		t.Error("a UUID-shaped id was refused by default")
	}
	if !on.keyShapedID(context.Background(), "proj_test", id) {
		t.Error("with card matching on, the id was not read as key-shaped")
	}
	if got, hits := off.cleanRecordText(context.Background(), "proj_test", "p=0.2550690257394217"); len(hits) != 0 || got != "p=0.2550690257394217" {
		t.Errorf("a decimal in a run record was changed by default: %q", got)
	}
	if _, hits := on.cleanRecordText(context.Background(), "proj_test", "p=0.2550690257394217"); len(hits) == 0 {
		t.Error("with card matching on, a decimal in a run record was not matched")
	}
}
