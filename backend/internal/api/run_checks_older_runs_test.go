package api

// A signed run whose checks finished on a server that did not yet keep
// what the run's end sent (before migration 079), and that is then sent
// a delayed report. The end it declared is in the result of its report
// chain's earlier check, and the checks read it from there.

import (
	"context"
	"crypto/ed25519"
	"errors"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest"
	"mesedi/backend/internal/store"
)

// checkedBefore079 ends a signed run with its second report missing and
// returns that report, with the run left as migration 079 finds it.
func checkedBefore079(t *testing.T) (*runEndEnv, *chainHarness, func()) {
	t.Helper()
	e := newRunEndEnv(t, "sqlite")
	e.h.runChecks.quiet = time.Nanosecond
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := e.base.(*store.SQLiteStore)
	if !ok {
		t.Fatalf("the store is a %T", e.base)
	}
	c := &chainHarness{t: t, st: st, h: e.h, project: e.project, exec: e.run,
		prev: attest.ReportChainGenesis(e.run), clock: time.Now().UTC().Add(-30 * time.Second), priv: priv}
	c.registerKey()
	first, second, third := c.next(`{"tool_name":"a"}`, true), c.next(`{"tool_name":"b"}`, true), c.next(`{"tool_name":"c"}`, true)
	c.ingest(first, third)
	c.complete()
	if _, err := e.raw.Exec(`UPDATE executions SET checks_last_input = NULL WHERE execution_id = ?`, e.run); err != nil {
		t.Fatal(err)
	}
	return e, c, func() { c.ingest(second); time.Sleep(5 * time.Millisecond) }
}

func TestADelayedReportOfAnOlderRunKeepsTheEndTheRunDeclared(t *testing.T) {
	e, _, late := checkedBefore079(t)
	ctx := context.Background()
	before, err := e.base.GetReportChainStatus(ctx, e.run, e.project)
	if err != nil || before.EndHash == "" || before.EndSignature == "" || before.Status != "broken" {
		t.Fatalf("before the report: %+v %v, want a broken chain with its signed end", before, err)
	}
	late()
	if out := e.checkOne(); out != runChecksDone {
		t.Fatalf("the checks after the report ended with %d", out)
	}
	after, err := e.base.GetReportChainStatus(ctx, e.run, e.project)
	if err != nil || after.Status != "signed" {
		t.Fatalf("after the report: %+v %v, want signed", after, err)
	}
	if after.EndHash != before.EndHash || after.EndKeyID != before.EndKeyID || after.EndSignature != before.EndSignature {
		t.Fatalf("the declared end changed: %+v, was %+v", after, before)
	}
}

// chainResultUnreadable is a store whose read of a report chain's
// result fails.
type chainResultUnreadable struct{ store.Store }

func (chainResultUnreadable) GetReportChainStatus(context.Context, string, string) (store.ReportChainStatusRow, error) {
	return store.ReportChainStatusRow{}, errors.New("the database went away")
}

func TestAnOlderRunWhoseDeclaredEndCannotBeReadIsLeftToALaterPass(t *testing.T) {
	e, _, late := checkedBefore079(t)
	ctx := context.Background()
	before, err := e.base.GetReportChainStatus(ctx, e.run, e.project)
	if err != nil {
		t.Fatal(err)
	}
	late()
	whole := e.h.Store
	e.h.Store = chainResultUnreadable{Store: whole}
	if out := e.checkOne(); out != runChecksFailed {
		t.Fatalf("the checks ended with %d though the end could not be read", out)
	}
	e.h.Store = whole
	if after, err := e.base.GetReportChainStatus(ctx, e.run, e.project); err != nil || after != before {
		t.Fatalf("the chain's result changed: %+v %v, was %+v", after, err, before)
	}
}
