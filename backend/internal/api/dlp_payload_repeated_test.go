package api

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// A report that repeats a field name is kept, every copy is cleaned, and
// every copy is stored in the order sent. Before 4 December 2026 only the
// last copy was read, so a key in an earlier copy was stored as sent
// (batch 12 attack review).
func TestEveryCopyOfARepeatedNameIsCleaned(t *testing.T) {
	aws := "AKIA" + "ABCDEFGHIJKLMNOP"
	gh := "gh" + "p_" + strings.Repeat("f", 36)
	cases := map[string]struct {
		raw     string
		gone    []string
		kept    []string
		fields  []string
		copies  int
		copyKey string
	}{
		"top_first_copy":  {`{"a":"` + aws + `","a":"fine"}`, []string{aws}, []string{`"fine"`}, []string{"a"}, 2, `"a":`},
		"top_last_copy":   {`{"a":"fine","a":"` + aws + `"}`, []string{aws}, []string{`"fine"`}, []string{"a"}, 2, `"a":`},
		"nested":          {`{"x":{"t":"` + gh + `","t":"ok"},"n":1}`, []string{gh}, []string{`"ok"`, `"n":1`}, []string{"x"}, 2, `"t":`},
		"in_list":         {`{"x":[{"t":"` + gh + `","t":"ok"}]}`, []string{gh}, []string{`"ok"`}, []string{"x"}, 2, `"t":`},
		"secret_as_name":  {`{"` + gh + `":1,"` + gh + `":2,"z":3}`, []string{gh}, []string{`:1`, `:2`, `"z":3`}, []string{"[REDACTED:github_personal_token]"}, 2, `"[REDACTED:github_personal_token]":`},
		"number_kept":     {`{"a":"` + aws + `","a":12345678901234567890}`, []string{aws}, []string{`12345678901234567890`}, []string{"a"}, 2, `"a":`},
		"three_copies":    {`{"a":"x","a":"` + aws + `","a":"y"}`, []string{aws}, []string{`"x"`, `"y"`}, []string{"a"}, 3, `"a":`},
		"spanning_values": {`{"a":{"k":"AKIA","k":"x"},"b":1}`, nil, []string{`"AKIA"`}, nil, 0, ``},
	}
	for name, tc := range cases {
		c := payloadCleaner{h: &Handlers{DLPScanner: mustScanner(t)}}
		out, changed, ok := c.cleanPayload([]byte(tc.raw))
		if !ok {
			t.Fatalf("%s: not read", name)
		}
		if tc.gone == nil {
			if changed || string(out) != tc.raw {
				t.Errorf("%s: a report with nothing to remove changed: %s", name, out)
			}
			continue
		}
		if !changed {
			t.Errorf("%s: nothing changed: %s", name, out)
		}
		for _, g := range tc.gone {
			if bytes.Contains(out, []byte(g)) {
				t.Errorf("%s: a copy kept the key: %s", name, out)
			}
		}
		for _, k := range tc.kept {
			if !bytes.Contains(out, []byte(k)) {
				t.Errorf("%s: %s was lost: %s", name, k, out)
			}
		}
		if n := bytes.Count(out, []byte(tc.copyKey)); n != tc.copies {
			t.Errorf("%s: %d copies of %s stored; want %d: %s", name, n, tc.copyKey, tc.copies, out)
		}
		if !reflect.DeepEqual(c.fieldList(), tc.fields) {
			t.Errorf("%s: alert fields %v; want %v", name, c.fieldList(), tc.fields)
		}
		if !json.Valid(out) {
			t.Errorf("%s: stored text is not JSON: %s", name, out)
		}
	}
}

// Through ingest: the stored report holds no copy of the key and the
// alert is raised.
func TestARepeatedNameKeyIsNotStoredAtIngest(t *testing.T) {
	aws := "AKIA" + "ABCDEFGHIJKLMNOP"
	payload := []byte(`{"tool_name":"fetch","status":"ok","result_summary":"` + aws + `","result_summary":"fine"}`)
	h := &Handlers{Logger: quietLogger(), Store: &stubDLPStore{}, DLPScanner: mustScanner(t)}
	sent := events.Event{EventID: "evt_rep", ExecutionID: "exec_rep", EventType: events.EventTypeToolCall, Sequence: 1, Payload: payload}
	out, _ := h.applyDLPToBatch(context.Background(), "proj_test", []events.Event{sent})
	if len(out) != 2 {
		t.Fatalf("want the report and its alert; got %v", eventTypes(out))
	}
	if bytes.Contains(out[0].Payload, []byte(aws)) {
		t.Fatalf("the key was stored: %s", out[0].Payload)
	}
	if n := bytes.Count(out[0].Payload, []byte(`"result_summary":`)); n != 2 {
		t.Errorf("%d copies stored; want 2: %s", n, out[0].Payload)
	}
}

// Ordinary reports, with no repeated name, take the usual path and are
// stored exactly as before.
func TestReportsWithoutRepeatedNamesAreUnchanged(t *testing.T) {
	for _, raw := range []string{`{"a":1,"b":{"a":2}}`, `[{"a":1},{"a":2}]`, `{"a":[1,1]}`, `"x"`, `{}`} {
		if hasRepeatedNames([]byte(raw)) {
			t.Errorf("%s read as repeating a name", raw)
		}
	}
	for _, raw := range []string{`{"a":1,"a":2}`, `{"x":{"b":1,"b":1}}`, `[{"a":1,"a":1}]`} {
		if !hasRepeatedNames([]byte(raw)) {
			t.Errorf("%s not read as repeating a name", raw)
		}
	}
}
