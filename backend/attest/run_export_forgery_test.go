package attest

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
)

// The outside review's round 4 forged run files (round-4-repro.zip,
// runforge.go), rebuilt here so each forgery is refused on every build.
// The hour anchors with the v2 method, which covers signatures, unless a
// case says otherwise.

// v2Root is the digest an hour from 30 November 2026 anchors for the
// file's anchored reports, built from the file as the server built it.
func v2Root(t *testing.T, r RunExport) string {
	t.Helper()
	var anchored []*events.Event
	chain := map[string]ChainRecord{}
	for _, l := range r.ReportChain {
		chain[l.EventID] = ChainRecord{Prev: l.Prev, Hash: l.Hash, KeyID: l.KeyID, Signature: l.Signature}
	}
	for _, re := range r.Events {
		if re.AfterAnchoring {
			continue
		}
		raw, _ := base64.StdEncoding.DecodeString(re.PayloadB64)
		anchored = append(anchored, &events.Event{EventID: re.EventID, ExecutionID: r.ExecutionID, EventType: events.EventType(re.EventType),
			Sequence: re.Sequence, Timestamp: re.Timestamp, Payload: raw})
	}
	d, err := ComputeV2(r.ExecutionID, anchored, chain)
	if err != nil {
		t.Fatal(err)
	}
	return d.Root
}

func stripSignatures(r *RunExport) {
	for i := range r.ReportChain {
		r.ReportChain[i].Signature, r.ReportChain[i].KeyID = "", ""
	}
	if r.ReportChainEnd != nil {
		r.ReportChainEnd.Signature, r.ReportChainEnd.KeyID = "", ""
	}
}

func setPayload(r *RunExport, i int, payload string) {
	r.Events[i].PayloadB64 = base64.StdEncoding.EncodeToString([]byte(payload))
}

func TestRound4ForgeriesAreRefused(t *testing.T) {
	type result struct {
		failure, gap string
		status       string
		cleanVerdict bool
	}
	cases := []struct {
		name string
		// change edits the file after the hour anchored the original;
		// keys picks what the reader checks with; root "" means the
		// run is not in the hourly file the reader holds.
		change   func(r *RunExport, root *string, keys *RunKeys)
		lastLate bool
		want     result
	}{
		{"R0 control: an intact signed run", func(*RunExport, *string, *RunKeys) {}, true,
			result{status: "signed", cleanVerdict: true}},
		{"R1 every signature stripped, reader key given", func(r *RunExport, _ *string, _ *RunKeys) {
			stripSignatures(r)
			r.ReportChainStatus = "chained"
		}, true, result{failure: "the reader supplied a signing key, but no report in this run is signed"}},
		{"R1 stripped, no reader key, anchored hour", func(r *RunExport, _ *string, k *RunKeys) {
			stripSignatures(r)
			r.ReportChainStatus = "chained"
			r.SigningKeys = nil
			*k = RunKeys{}
		}, true, result{failure: "do not rebuild the digest"}},
		{"R1b stripped, the file still says signed", func(r *RunExport, _ *string, _ *RunKeys) {
			stripSignatures(r)
		}, true, result{failure: "Mesedi recorded this run as signed, but the run file carries no signatures"}},
		{"R2 a report after anchoring rewritten with a redaction mark", func(r *RunExport, _ *string, _ *RunKeys) {
			setPayload(r, 3, `{"status":"completed","note":"[REDACTED:x] amount was 999999"}`)
		}, true, result{gap: "not vouched for by the chain"}},
		{"R2b an anchored report rewritten with a mark, run not in the hourly file", func(r *RunExport, root *string, _ *RunKeys) {
			setPayload(r, 1, `{"tool":"search","args":{"q":"[REDACTED:x]"}}`)
			*root = ""
		}, true, result{gap: "not vouched for by the chain"}},
		{"R4 every signature names an unknown key", func(r *RunExport, _ *string, _ *RunKeys) {
			for i := range r.ReportChain {
				r.ReportChain[i].KeyID = "unknown-key"
			}
			r.ReportChainEnd.KeyID = "unknown-key"
		}, true, result{gap: "no public key was available for signing key unknown-key", status: "chained"}},
		{"R6 a Mesedi note inserted after anchoring", func(r *RunExport, _ *string, _ *RunKeys) {
			r.Events = append(r.Events, RunExportEvent{EventID: "evt-9", EventType: string(events.EventTypeInjectionScanResult),
				Sequence: 9, Timestamp: r.Events[0].Timestamp, AfterAnchoring: true,
				PayloadB64: base64.StdEncoding.EncodeToString([]byte(`{"rule":"none","verdict":"clean"}`))})
		}, true, result{status: "signed"}},
		{"R7 a key the file says was revoked before the run", func(r *RunExport, _ *string, k *RunKeys) {
			r.SigningKeys[0].RevokedAt = "2026-11-01T00:00:00Z"
			fk, err := KeysFromRunExport(*r)
			if err != nil {
				t.Fatal(err)
			}
			*k = fk
		}, true, result{failure: "signed with a key the file says was revoked"}},
		{"R8 an anchored report altered, no mark, run in the hourly file", func(r *RunExport, _ *string, _ *RunKeys) {
			setPayload(r, 2, `{"tool":"pay","amount":1}`)
		}, true, result{failure: "do not rebuild the digest"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, _, priv := runFixture(t, 4, true)
			if c.lastLate {
				r.Events[3].AfterAnchoring = true
			}
			root := v2Root(t, r)
			keys := readerKeys(priv)
			c.change(&r, &root, &keys)
			v := VerifyRunExport(r, root, keys)
			if c.want.cleanVerdict && len(v.Failures)+len(v.Gaps) != 0 {
				t.Fatalf("an intact run: failures %v, gaps %v", v.Failures, v.Gaps)
			}
			if c.want.failure != "" && !has(v.Failures, c.want.failure) {
				t.Errorf("failures %v lack %q", v.Failures, c.want.failure)
			}
			if c.want.gap != "" && !has(v.Gaps, c.want.gap) {
				t.Errorf("gaps %v lack %q", v.Gaps, c.want.gap)
			}
			if c.want.status != "" && v.ChainStatus != c.want.status {
				t.Errorf("status %q, want %q", v.ChainStatus, c.want.status)
			}
			if !c.want.cleanVerdict && c.want.failure == "" && c.want.gap == "" && c.want.status == "" {
				t.Fatal("case asserts nothing")
			}
		})
	}
}

// R6 in detail: the inserted note is named as Mesedi's word alone and is
// not said to be checked against the chain.
func TestALateMesediNoteIsNotSaidToBeChecked(t *testing.T) {
	r, _, priv := runFixture(t, 2, true)
	root := v2Root(t, r)
	r.Events = append(r.Events, RunExportEvent{EventID: "n1", EventType: string(events.EventTypeDLPScanResult), Sequence: 9,
		Timestamp: r.Events[0].Timestamp, AfterAnchoring: true, PayloadB64: base64.StdEncoding.EncodeToString([]byte(`{}`))})
	v := VerifyRunExport(r, root, readerKeys(priv))
	if !has(v.Unverified, "1 note Mesedi wrote arrived after this run was anchored; no chain or anchor covers it") {
		t.Errorf("unverified %v", v.Unverified)
	}
	if has(v.Unverified, "record arrived after this run was anchored; checked against the chain") {
		t.Errorf("the note is said to be checked against the chain: %v", v.Unverified)
	}
}

// An hour anchored before 30 November 2026 (method v1) still verifies,
// and the report says the anchor does not cover signatures.
func TestAnHourAnchoredBeforeSignaturesWereCoveredStillVerifies(t *testing.T) {
	r, v1root, priv := runFixture(t, 3, true)
	v := VerifyRunExport(r, v1root, readerKeys(priv))
	if len(v.Failures)+len(v.Gaps) != 0 || v.ChainStatus != "signed" {
		t.Fatalf("failures %v, gaps %v, status %s", v.Failures, v.Gaps, v.ChainStatus)
	}
	if !has(v.Unverified, "anchored before the anchor covered signatures") {
		t.Errorf("unverified %v", v.Unverified)
	}
	v = VerifyRunExport(r, v2Root(t, r), readerKeys(priv))
	if len(v.Failures)+len(v.Gaps) != 0 || has(v.Unverified, "anchored before the anchor covered signatures") {
		t.Errorf("v2 hour: failures %v, gaps %v, unverified %v", v.Failures, v.Gaps, v.Unverified)
	}
	if !has(checkDetails(v), "with their chain records and signatures") {
		t.Errorf("checks %v", v.Checks)
	}
}

// The two methods never give the same digest for the same reports, so
// accepting either cannot let a file built one way pass as the other.
func TestTheTwoAnchorMethodsNeverAgree(t *testing.T) {
	r, v1root, _ := runFixture(t, 3, true)
	if strings.EqualFold(v1root, v2Root(t, r)) {
		t.Fatal("v1 and v2 digests agree")
	}
	stripped := r
	stripped.ReportChain = append([]RunExportLink(nil), r.ReportChain...)
	stripSignatures(&stripped)
	if strings.EqualFold(v2Root(t, stripped), v2Root(t, r)) {
		t.Fatal("stripping signatures leaves the v2 digest unchanged")
	}
}

// A run Mesedi refused names Mesedi's reason and is never VERIFIED.
func TestARefusedRunSaysWhy(t *testing.T) {
	r, _, _ := runFixture(t, 2, true)
	r.Events, r.ReportChain, r.ReportChainEnd = nil, nil, nil
	r.ReportChainStatus, r.ReportChainDetail = "refused", "signing key revoked"
	v := VerifyRunExport(r, "", RunKeys{})
	if !has(v.Failures, "Mesedi refused this run's reports: signing key revoked") {
		t.Fatalf("failures %v", v.Failures)
	}
}

// A run signed but Mesedi recorded only chained is a contradiction.
func TestSignedAgainstChainedIsAContradiction(t *testing.T) {
	r, root, priv := runFixture(t, 2, true)
	r.ReportChainStatus = "chained"
	v := VerifyRunExport(r, root, readerKeys(priv))
	if !has(v.Failures, `Mesedi recorded this run's chain as "chained"`) {
		t.Fatalf("failures %v", v.Failures)
	}
}

// A revocation time the file states must be readable, or the keys are
// refused rather than trusted.
func TestAnUnreadableRevocationTimeIsRefused(t *testing.T) {
	r, _, _ := runFixture(t, 1, true)
	r.SigningKeys[0].RevokedAt = "yesterday"
	if _, err := KeysFromRunExport(r); err == nil || !strings.Contains(err.Error(), "unreadable revocation time") {
		t.Fatalf("err %v", err)
	}
	r.SigningKeys[0].RevokedAt = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	k, err := KeysFromRunExport(r)
	if err != nil || k.RevokedAt["k1"].Year() != 2027 {
		t.Fatalf("keys %+v err %v", k, err)
	}
}

// The v2 leaf is the v1 leaf plus the labelled chain fields, so the two
// can never be confused for one another.
func TestTheV2LeafExtendsTheV1Leaf(t *testing.T) {
	e := &events.Event{EventID: "e1", ExecutionID: "x", EventType: "tool_call", Sequence: 1,
		Timestamp: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), Payload: []byte(`{}`)}
	v1 := CanonicalLeaf(e)
	sig := hex.EncodeToString([]byte("sig"))
	v2 := CanonicalLeafV2(e, ChainRecord{Prev: "p", Hash: "h", KeyID: "k1", Signature: sig})
	want := string(v1) + "chain_prev:1:p\nchain_hash:1:h\nkey_id:2:k1\n" + fmt.Sprintf("signature:%d:%s\n", len(sig), sig)
	if string(v2) != want {
		t.Fatalf("v2 leaf\n%q\nwant\n%q", v2, want)
	}
	if CanonicalLeafV2(nil, ChainRecord{}) != nil {
		t.Error("a nil event has a leaf")
	}
	d, err := ComputeForChainV2("x", nil, nil)
	if err != nil || d.Algorithm != AlgorithmNoEventsV1 {
		t.Errorf("an empty run: %+v %v", d, err)
	}
	d, err = ComputeForChainV2("x", []*events.Event{e}, nil)
	if err != nil || d.Algorithm != AlgorithmV2 {
		t.Errorf("one report: %+v %v", d, err)
	}
}

func checkDetails(v RunVerification) []string {
	out := make([]string, 0, len(v.Checks))
	for _, c := range v.Checks {
		out = append(out, c.Name+": "+c.Detail)
	}
	return out
}
