//go:build !race

package api

// Measured against the race detector's own memory this would say
// nothing, so it runs only without it.

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest/events"
	"mesedi/backend/internal/store"
)

// What each list of client text is charged covers the memory it really
// uses: the heap's peak rise while the route is handled stays under its
// charge, for items whose text is long and made of the costliest
// character to answer in JSON, and for many items of short text. A read
// that starts using more than it is charged fails here.
func TestEachTextListsChargeCoversTheMemoryItUses(t *testing.T) {
	withUploadMemory(t, 0) // measure the work alone; the charge is computed below
	ctx := context.Background()
	size := func(sz store.ListSize, err error) store.ListSize {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return sz
	}
	sum := func(sizes ...store.ListSize) store.ListSize {
		var total store.ListSize
		for _, s := range sizes {
			total.Rows += s.Rows
			total.TextBytes += s.TextBytes
		}
		return total
	}
	checkAt := func(name string, peak int64, sz store.ListSize, extra, factor, perRow int64) {
		t.Helper()
		charge := listCostAt(sz, factor, perRow) + extra
		t.Logf("%s: %d rows, %.2f MB of text; peak %.1f MB (%.1f times the text, %.0f bytes a row), charged %.1f MB",
			name, sz.Rows, float64(sz.TextBytes)/1e6, float64(peak)/1e6, float64(peak)/float64(max(sz.TextBytes, 1)),
			float64(peak)/float64(max(sz.Rows, 1)), float64(charge)/1e6)
		if peak > charge {
			t.Errorf("%s used %d bytes at its peak, more than the %d it is charged", name, peak, charge)
		}
	}
	check := func(name string, peak int64, sz store.ListSize, extra int64) {
		t.Helper()
		checkAt(name, peak, sz, extra, textListFactor, listReadPerRow)
	}

	measureAll := func(label string, f *textFixture) {
		st := f.st
		org := "org_" + f.project
		routes := map[string]listRoute{}
		for _, rt := range f.routes() {
			routes[rt.name] = rt
		}
		measure := func(name string) int64 {
			var code int
			peak := heapPeak(func() { code = f.serve(routes[name]).Code })
			if code != http.StatusOK {
				t.Fatalf("%s: %d", name, code)
			}
			return peak
		}
		groups := func(limit int) store.ListSize {
			return size(st.FailureGroupsSize(ctx, f.project, store.ListFailureGroupsOpts{Limit: limit, IncludeResolved: true}))
		}
		settings := sum(size(st.ProjectWebhooksSize(ctx, f.project)), size(st.APIKeysForProjectSize(ctx, f.project)))
		check(label+"api keys", measure("api keys"), size(st.APIKeysForProjectSize(ctx, f.project)), 0)
		check(label+"webhooks", measure("webhooks"), size(st.ProjectWebhooksSize(ctx, f.project)), 0)
		check(label+"organization", measure("organization"), size(st.OrganizationInvitesSize(ctx, org, true)), 0)
		check(label+"invites", measure("invites"), size(st.OrganizationInvitesSize(ctx, org, true)), 0)
		check(label+"tool pins", measure("tool pins"), size(st.ToolContractPinsSize(ctx, f.project)), 0)
		check(label+"audit log", measure("audit log"), size(st.AuditEventsByProjectSize(ctx, f.project, 100)), 0)
		check(label+"failure groups", measure("failure groups"), groups(200), 0)
		check(label+"stats", measure("stats"), groups(1000), 0)
		check(label+"savings", measure("savings"), groups(1000), 0)
		check(label+"admin project detail", measure("admin project detail"),
			sum(size(st.ListExecutionsSize(ctx, f.project, "", 20, 0)), groups(20), settings), 0)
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
		check(label+"admin project export", measure("admin project export"),
			sum(size(st.ListExecutionsSize(ctx, f.project, "", 1_000_000, 0)), groups(1_000_000), settings), eventCharge)

		// The webhook notification, logged as the server logs.
		f.h.Logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
		hooks := size(st.EnabledProjectWebhooksSize(ctx, f.project))
		peak := heapPeak(func() {
			f.h.runFailureGroupDispatch(f.project, store.FailureClassToolFailures, f.signature, "https://app.example.com", false)
		})
		checkAt(label+"webhook notification", peak,
			store.ListSize{Rows: hooks.Rows + 1, TextBytes: hooks.TextBytes + int64(len(f.signature))}, 0, textListFactor, dispatchPerWebhook)
	}
	measureAll("", newTextFixture(t, 512<<10, 3))
	measureAll("1,000 short items: ", newTextFixture(t, 1, 1000))

	// A chain export, of stored digests and of sealed runs, for run ids
	// that are long, and for many runs.
	for _, tc := range []struct {
		name      string
		preDigest bool
		runs      int
		idBytes   int
	}{
		{"chain export of stored digests", false, 3, 512 << 10},
		{"chain export of sealed runs", true, 3, 512 << 10},
		{"chain export of 2,000 stored digests", false, 2000, 1},
		{"chain export of 2,000 sealed runs", true, 2000, 1},
	} {
		f := newChainFixture(t, tc.preDigest)
		end := f.t0.Add(time.Minute)
		var ids []string
		for i := 0; i < tc.runs; i++ {
			id := strings.Repeat("<", tc.idBytes) + fmt.Sprint(i)
			ids = append(ids, id)
			if err := f.st.CreateExecution(ctx, &events.Execution{ExecutionID: id, ProjectID: "proj", Status: "completed",
				StartedAt: f.t0, EndedAt: &end}); err != nil {
				t.Fatal(err)
			}
			if err := f.st.SaveEvents(ctx, "proj", []events.Event{f.ev(id, fmt.Sprintf("e%d", i), 1)}); err != nil {
				t.Fatal(err)
			}
		}
		f.now = f.t0.Add(30 * time.Minute)
		if err := f.sch.tick(ctx); err != nil {
			t.Fatal(err)
		}
		f.now = f.t0.Add(2*time.Hour + 5*time.Minute)
		if err := f.sch.tick(ctx); err != nil {
			t.Fatal(err)
		}
		head, err := f.st.LatestCheckpoint(ctx)
		if err != nil || head == nil {
			t.Fatalf("no checkpoint: %v", err)
		}
		cps, err := f.st.ListCheckpointRange(ctx, 1, head.Seq)
		if err != nil {
			t.Fatal(err)
		}
		leaves, err := f.st.ListCheckpointLeavesRange(ctx, 1, head.Seq)
		if err != nil {
			t.Fatal(err)
		}
		idSize := size(f.h.exportIDsSizer("proj", cps, leaves)(ctx))
		// The sealed runs are read one at a time, each charged while it is.
		var oneRun int64
		if tc.preDigest {
			for _, id := range ids {
				n, err := runReadCost(ctx, f.st, id, "proj", true, runDigestReadFactor)
				if err != nil {
					t.Fatal(err)
				}
				oneRun = max(oneRun, n)
			}
		}
		export := listRoute{name: tc.name, handler: f.h.HandleChainExport, method: http.MethodGet,
			path: fmt.Sprintf("/me/chain/export?from=1&to=%d", head.Seq)}
		fx := &listFixture{chainHarness: &chainHarness{h: f.h}, ctx: withProjectID(ctx, "proj")}
		var code int
		peak := heapPeak(func() { code = fx.serve(export).Code })
		if code != http.StatusOK {
			t.Fatalf("%s: %d", tc.name, code)
		}
		checkAt(tc.name, peak, idSize, oneRun, exportIDFactor, exportIDPerRow)
	}
}
