package attest

import (
	"encoding/base64"
	"testing"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

const unsignedAdvice = "pass --report-key with the key you expect"

// The outside review's round 5 (N14): an unsigned run in an hour whose
// anchor does not cover signatures, read without a key, looks exactly
// like a signed run with its signatures removed. The checker says so and
// says what settles it.
func TestAnUnsignedRunWithoutAKeySaysWhatSettlesIt(t *testing.T) {
	r, root, _ := runFixture(t, 3, false)
	v := VerifyRunExport(r, root, RunKeys{})
	if !has(v.Unverified, unsignedAdvice) {
		t.Errorf("first-method hour: unverified %v lacks %q", v.Unverified, unsignedAdvice)
	}
	if len(v.Failures) != 0 {
		t.Errorf("an honest unsigned run failed: %v", v.Failures)
	}
	v = VerifyRunExport(r, "", RunKeys{})
	if !has(v.Unverified, unsignedAdvice) {
		t.Errorf("run not in the hourly file: unverified %v lacks %q", v.Unverified, unsignedAdvice)
	}
}

// Under the second anchor method the anchor covers signatures, so a
// stripped file already fails it; the advice is not needed there.
func TestTheAdviceIsNotGivenWhereTheAnchorCoversSignatures(t *testing.T) {
	r, _, _ := runFixture(t, 3, false)
	var anchored []*events.Event
	records := map[string]ChainRecord{}
	for i, re := range r.Events {
		raw, _ := base64.StdEncoding.DecodeString(re.PayloadB64)
		anchored = append(anchored, &events.Event{EventID: re.EventID, ExecutionID: r.ExecutionID, EventType: events.EventType(re.EventType),
			Sequence: re.Sequence, Timestamp: re.Timestamp, DurationMs: re.DurationMs, Payload: raw})
		l := r.ReportChain[i]
		records[l.EventID] = ChainRecord{Prev: l.Prev, Hash: l.Hash, KeyID: l.KeyID, Signature: l.Signature}
	}
	d, err := ComputeV2(r.ExecutionID, anchored, records)
	if err != nil {
		t.Fatal(err)
	}
	v := VerifyRunExport(r, d.Root, RunKeys{})
	if has(v.Unverified, unsignedAdvice) {
		t.Errorf("second-method hour: the advice was given: %v", v.Unverified)
	}
}

// The outside review's round 5 (N15): when the hour's anchor exists and
// does not match, the gap says that, not that no anchor covers it.
func TestAChangedReportUnderAFailedAnchorNamesTheAnchor(t *testing.T) {
	r, root, priv := runFixture(t, 3, true)
	r.Events[1].PayloadB64 = base64.StdEncoding.EncodeToString([]byte(`{"tool_name":"approve_refund"}`))
	v := VerifyRunExport(r, root, readerKeys(priv))
	if !has(v.Gaps, "the anchor for this hour does not match this file") {
		t.Errorf("gaps %v do not name the failed anchor", v.Gaps)
	}
	if has(v.Gaps, "no anchor covers") {
		t.Errorf("gaps %v still say no anchor covers it", v.Gaps)
	}
	v = VerifyRunExport(r, "", readerKeys(priv))
	if !has(v.Gaps, "no anchor covers") {
		t.Errorf("with no anchor, gaps %v do not say so", v.Gaps)
	}
}
