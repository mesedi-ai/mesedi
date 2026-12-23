//go:build !race

package api

// Measured against the race detector's own memory this would say
// nothing, so it runs only without it.

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// What each read of many run records is charged covers the memory it
// really uses: the heap's peak rise while the route is handled stays
// under its charge, for runs whose text is long and made of the
// costliest character to answer in JSON, and for many runs of short
// text. A read that starts using more than it is charged fails here.
func TestEachListReadsChargeCoversTheMemoryItUses(t *testing.T) {
	withUploadMemory(t, 0) // measure the work alone; the charge is computed below
	f := newListFixture(t, 512<<10)
	ctx := context.Background()
	st := f.st
	check := func(name string, used heapMeasure, size store.ListSize, extra int64, factor int64) {
		t.Helper()
		peak := used.peak
		charge := listReadCost(size, factor) + extra
		// What the read allocated in all is printed and not judged: it
		// is what the peak would be if no collection ran during the read.
		t.Logf("%s: %d rows, %.1f MB of text; peak %.1f MB (%.1f times the text, %.0f bytes a row), charged %.1f MB; allocated %.1f MB in all",
			name, size.Rows, float64(size.TextBytes)/1e6, float64(peak)/1e6, float64(peak)/float64(max(size.TextBytes, 1)),
			float64(peak)/float64(max(size.Rows, 1)), float64(charge)/1e6, float64(used.allocated)/1e6)
		if peak > charge {
			t.Errorf("%s used %d bytes at its peak, more than the %d it is charged", name, peak, charge)
		}
	}
	measure := func(rt listRoute) heapMeasure {
		var code int
		used := measureHeap(func() {
			rec := f.serve(rt)
			code = rec.Code
		})
		if code != http.StatusOK {
			t.Fatalf("%s: %d", rt.name, code)
		}
		return used
	}
	routes := map[string]listRoute{}
	for _, rt := range f.routes() {
		routes[rt.name] = rt
	}
	size := func(sz store.ListSize, err error) store.ListSize {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return sz
	}

	check("run list", measure(routes["run list"]),
		size(st.ListExecutionsSize(ctx, f.project, "", 200, 0)), 0, listReadFactor)
	check("failure group runs", measure(routes["failure group runs"]),
		size(st.ListExecutionsByFailureGroupSize(ctx, f.group, 50, 0)), 0, listReadFactor)
	check("topology", measure(routes["topology"]),
		size(st.ExecutionTopologySize(ctx, f.project, f.seed, 32)), 0, listReadFactor)
	check("cost by tenant", measure(routes["cost by tenant"]),
		size(st.CostByTenantSize(ctx, f.project, time.Time{}, time.Time{}, 200)), 0, listReadFactor)
	check("webhook deliveries", measure(routes["webhook deliveries"]),
		size(st.DeliveriesForWebhookSize(ctx, f.webhook, 200)), 0, listReadFactor)
	check("admin project detail", measure(routes["admin project detail"]),
		size(st.ListExecutionsSize(ctx, f.project, "", 20, 0)), 0, listReadFactor)
	check("AI explanation", measure(routes["AI explanation"]),
		size(st.ListExecutionsByFailureGroupSize(ctx, f.group, 3, 0)), 0, listReadFactor)

	// The export: its run list and delivery logs, and each run's
	// events at their own charge.
	exportList := size(st.ListExecutionsSize(ctx, f.project, "", 1_000_000, 0))
	deliveries := size(st.DeliveriesForWebhookSize(ctx, f.webhook, 100_000))
	var eventCharge int64
	runs, err := st.ListExecutions(ctx, f.project, "", 1_000_000, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range runs {
		n, err := runReadCost(ctx, st, e.ExecutionID, f.project, false, runDetailReadFactor)
		if err != nil {
			t.Fatal(err)
		}
		eventCharge += n
	}
	check("admin project export", measure(routes["admin project export"]),
		store.ListSize{Rows: exportList.Rows + deliveries.Rows, TextBytes: exportList.TextBytes + deliveries.TextBytes},
		eventCharge, listReadFactor)

	keyRuns := size(st.ListExecutionsByAPIKeySize(ctx, f.keyID, time.Time{}, time.Time{}, 1000))
	keyRequests := size(st.RequestLogSize(ctx, store.RequestLogFilter{APIKeyID: f.keyID, Limit: 5000}))
	check("compromised key report", measure(listRoute{name: "compromised key report", handler: f.h.HandleAdminMarkKeyCompromised,
		method: http.MethodPost, path: "/admin/api-keys/" + f.keyID + "/mark-compromised", id: f.keyID, admin: true, body: []byte(`{}`)}),
		keyRuns, listCostAt(keyRequests, textListFactor, listReadPerRow), listReadFactor)

	// Many runs of short text: what each row costs beyond its text.
	m := newListFixture(t, 1)
	for i := 0; i < 5000; i++ {
		id := fmt.Sprintf("run_row_%05d", i)
		if err := m.st.CreateExecution(ctx, &events.Execution{ExecutionID: id, ProjectID: m.project,
			Status: events.StatusCompleted, StartedAt: time.Now().UTC(), ParentExecutionID: &m.seed,
			SDKLanguage: "python", SDKVersion: "1.0.0", CrashSignature: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	mroutes := map[string]listRoute{}
	for _, rt := range m.routes() {
		mroutes[rt.name] = rt
	}
	measureM := func(rt listRoute) heapMeasure {
		var code int
		used := measureHeap(func() { code = m.serve(rt).Code })
		if code != http.StatusOK {
			t.Fatalf("%s: %d", rt.name, code)
		}
		return used
	}
	check("run list, 200 short runs", measureM(mroutes["run list"]),
		size(m.st.ListExecutionsSize(ctx, m.project, "", 200, 0)), 0, listReadFactor)
	check("topology, 5,000 children", measureM(mroutes["topology"]),
		size(m.st.ExecutionTopologySize(ctx, m.project, m.seed, 32)), 0, listReadFactor)
	mExport := size(m.st.ListExecutionsSize(ctx, m.project, "", 1_000_000, 0))
	mDeliveries := size(m.st.DeliveriesForWebhookSize(ctx, m.webhook, 100_000))
	check("admin export, 5,000 short runs", measureM(mroutes["admin project export"]),
		store.ListSize{Rows: mExport.Rows + mDeliveries.Rows, TextBytes: mExport.TextBytes + mDeliveries.TextBytes}, 0, listReadFactor)

	// A compromised key's report of 5,000 short requests, the most it
	// reads: what each request costs beyond its text.
	for i := 0; i < 5000; i++ {
		if err := m.st.CreateRequestLog(ctx, &store.RequestLog{ProjectID: m.project, APIKeyID: m.keyID, IPAddress: "203.0.113.9",
			Method: "POST", Path: "/events", StatusCode: 200, ReceivedAt: time.Now().UTC().Add(-time.Duration(i) * time.Millisecond)}); err != nil {
			t.Fatal(err)
		}
	}
	mRequests := size(m.st.RequestLogSize(ctx, store.RequestLogFilter{APIKeyID: m.keyID, Limit: 5000}))
	if mRequests.Rows != 5000 {
		t.Fatalf("fixture: %d requests measured, want 5000", mRequests.Rows)
	}
	mKeyRuns := size(m.st.ListExecutionsByAPIKeySize(ctx, m.keyID, time.Time{}, time.Time{}, 1000))
	check("compromised key report, 5,000 short requests", measureM(listRoute{name: "compromised key report", handler: m.h.HandleAdminMarkKeyCompromised,
		method: http.MethodPost, path: "/admin/api-keys/" + m.keyID + "/mark-compromised", id: m.keyID, admin: true, body: []byte(`{}`)}),
		mKeyRuns, listCostAt(mRequests, textListFactor, listReadPerRow), listReadFactor)
}
