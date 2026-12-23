package store

// Who made each tool pin and who confirmed it (migration 076), on SQLite
// and, when MESEDI_TEST_POSTGRES_DSN is set, on Postgres: the statements
// are written for each database, so each is driven here.

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// pinRow returns the one pin of the tool for kind, failing when there is
// none.
func pinRow(t *testing.T, st Store, project, tool, kind string) *ToolContractPin {
	t.Helper()
	rows, err := st.GetToolContractPinRows(context.Background(), project, tool)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range rows {
		if p.Kind == kind {
			return p
		}
	}
	t.Fatalf("no %s pin for %s among %d rows", kind, tool, len(rows))
	return nil
}

func TestToolPinsCarryTheirMakerAndConfirmation(t *testing.T) {
	const (
		hashA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		hashB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	key := PinMaker{Kind: PinMadeByAPIKey, ID: "key_agent"}
	person := PinMaker{Kind: PinMadeByPerson, ID: "ana@example.test"}
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			project := fmt.Sprintf("proj-pinmaker-%d", time.Now().UnixNano())
			if err := c.st.CreateProject(ctx, &Project{ProjectID: project, Name: project}); err != nil {
				t.Fatal(err)
			}
			st := c.st

			// A pin made with a key records the key's id and no confirmation.
			if err := st.UpsertToolContractPinBy(ctx, project, "lookup", "description", hashA, key); err != nil {
				t.Fatal(err)
			}
			p := pinRow(t, st, project, "lookup", "description")
			if p.MadeByKind != PinMadeByAPIKey || p.MadeByID != "key_agent" || p.ConfirmedAt != "" || p.ConfirmedBy != "" ||
				p.PinnedHash != hashA || p.ProjectID != project || p.ToolName != "lookup" || p.CreatedAt == "" {
				t.Fatalf("a pin made with a key = %+v", p)
			}

			// Confirming a different hash than the one pinned confirms nothing.
			if err := st.ConfirmToolContractPin(ctx, project, "lookup", "description", hashB, "ana@example.test"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("confirming a hash the pin does not hold: %v, want ErrNotFound", err)
			}
			if p = pinRow(t, st, project, "lookup", "description"); p.ConfirmedAt != "" {
				t.Fatalf("a confirmation of another hash was recorded: %+v", p)
			}
			// Nor does confirming in another project, or a pin that is not there.
			if err := st.ConfirmToolContractPin(ctx, project+"-other", "lookup", "description", hashA, "eve@example.test"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("confirming from another project: %v, want ErrNotFound", err)
			}
			if err := st.ConfirmToolContractPin(ctx, project, "lookup", "definition", hashA, "ana@example.test"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("confirming a pin that does not exist: %v, want ErrNotFound", err)
			}

			// A person confirms it; a second confirmation keeps the first.
			if err := st.ConfirmToolContractPin(ctx, project, "lookup", "description", hashA, "ana@example.test"); err != nil {
				t.Fatal(err)
			}
			p = pinRow(t, st, project, "lookup", "description")
			if p.ConfirmedBy != "ana@example.test" || p.ConfirmedAt == "" || p.MadeByKind != PinMadeByAPIKey || p.MadeByID != "key_agent" {
				t.Fatalf("a confirmed pin = %+v", p)
			}
			if _, err := time.Parse(time.RFC3339, p.ConfirmedAt); err != nil {
				t.Errorf("confirmed_at %q is not a time: %v", p.ConfirmedAt, err)
			}
			firstAt := p.ConfirmedAt
			if err := st.ConfirmToolContractPin(ctx, project, "lookup", "description", hashA, "ben@example.test"); err != nil {
				t.Fatal(err)
			}
			if p = pinRow(t, st, project, "lookup", "description"); p.ConfirmedBy != "ana@example.test" || p.ConfirmedAt != firstAt {
				t.Errorf("a second confirmation replaced the first: %+v", p)
			}

			// The same hash sent again with a key changes neither maker nor
			// confirmation.
			if err := st.UpsertToolContractPinBy(ctx, project, "lookup", "description", hashA, PinMaker{Kind: PinMadeByAPIKey, ID: "key_other"}); err != nil {
				t.Fatal(err)
			}
			if p = pinRow(t, st, project, "lookup", "description"); p.MadeByID != "key_agent" || p.ConfirmedBy != "ana@example.test" {
				t.Errorf("the same hash sent again changed the pin's maker or confirmation: %+v", p)
			}

			// A different hash records the new maker and clears the confirmation.
			if err := st.UpsertToolContractPinBy(ctx, project, "lookup", "description", hashB, PinMaker{Kind: PinMadeByAPIKey, ID: "key_other"}); err != nil {
				t.Fatal(err)
			}
			p = pinRow(t, st, project, "lookup", "description")
			if p.PinnedHash != hashB || p.MadeByID != "key_other" || p.ConfirmedAt != "" || p.ConfirmedBy != "" {
				t.Fatalf("a replaced pin kept the old hash's maker or confirmation: %+v", p)
			}

			// A signed-in person sending the same hash over a pin a key made
			// is that person confirming it; the maker stays the key.
			if err := st.UpsertToolContractPinBy(ctx, project, "lookup", "description", hashB, person); err != nil {
				t.Fatal(err)
			}
			p = pinRow(t, st, project, "lookup", "description")
			if p.MadeByKind != PinMadeByAPIKey || p.MadeByID != "key_other" || p.ConfirmedBy != "ana@example.test" || p.ConfirmedAt == "" {
				t.Fatalf("a person sending the same hash over a key's pin = %+v", p)
			}

			// A person's own pin records the person and needs no confirmation;
			// sending it again does not add one.
			if err := st.UpsertToolContractPinBy(ctx, project, "lookup", "definition", hashA, person); err != nil {
				t.Fatal(err)
			}
			if err := st.UpsertToolContractPinBy(ctx, project, "lookup", "definition", hashA, person); err != nil {
				t.Fatal(err)
			}
			p = pinRow(t, st, project, "lookup", "definition")
			if p.MadeByKind != PinMadeByPerson || p.MadeByID != "ana@example.test" || p.ConfirmedAt != "" || p.ConfirmedBy != "" {
				t.Fatalf("a person's own pin = %+v", p)
			}
			// A key replacing a person's pin makes it the key's.
			if err := st.UpsertToolContractPinBy(ctx, project, "lookup", "definition", hashB, key); err != nil {
				t.Fatal(err)
			}
			if p = pinRow(t, st, project, "lookup", "definition"); p.MadeByKind != PinMadeByAPIKey || p.MadeByID != "key_agent" || p.ConfirmedAt != "" {
				t.Fatalf("a key replacing a person's pin = %+v", p)
			}

			// A pin saved with no maker, as every pin was before the maker
			// was recorded, has none; and replacing a made pin that way
			// clears the maker.
			if err := st.UpsertToolContractPin(ctx, project, "older", "description", hashA); err != nil {
				t.Fatal(err)
			}
			if p = pinRow(t, st, project, "older", "description"); p.MadeByKind != "" || p.MadeByID != "" || p.ConfirmedAt != "" {
				t.Fatalf("a pin saved with no maker = %+v", p)
			}
			if err := st.UpsertToolContractPin(ctx, project, "lookup", "definition", hashA); err != nil {
				t.Fatal(err)
			}
			if p = pinRow(t, st, project, "lookup", "definition"); p.MadeByKind != "" || p.MadeByID != "" {
				t.Fatalf("a pin replaced with no maker kept the old one: %+v", p)
			}

			// The rows of one tool only, and the list carries the same fields.
			rows, err := st.GetToolContractPinRows(ctx, project, "lookup")
			if err != nil || len(rows) != 2 || rows[0].Kind != "definition" || rows[1].Kind != "description" {
				t.Fatalf("rows of one tool = %d, %v; want its two pins, definition first", len(rows), err)
			}
			if rows, err := st.GetToolContractPinRows(ctx, project, "never_pinned"); err != nil || len(rows) != 0 {
				t.Errorf("rows of a tool with no pin = %d, %v", len(rows), err)
			}
			listed, err := st.ListToolContractPins(ctx, project)
			if err != nil || len(listed) != 3 {
				t.Fatalf("list = %d pins, %v; want 3", len(listed), err)
			}
			for _, l := range listed {
				if l.ToolName == "lookup" && l.Kind == "description" &&
					(l.MadeByID != "key_other" || l.ConfirmedBy != "ana@example.test" || l.ConfirmedAt == "") {
					t.Errorf("the list does not carry the maker and the confirmation: %+v", l)
				}
			}
			// The list is measured with the maker and the confirmer in it,
			// since both are text the list returns.
			var text int64
			for _, l := range listed {
				text += int64(len(l.ProjectID) + len(l.ToolName) + len(l.Kind) + len(l.PinnedHash) +
					len(l.MadeByKind) + len(l.MadeByID) + len(l.ConfirmedBy))
			}
			if size, err := st.ToolContractPinsSize(ctx, project); err != nil || size.Rows != 3 || size.TextBytes != text {
				t.Errorf("the list measures %+v, %v; want 3 rows and %d bytes of text", size, err, text)
			}
			// The kind -> hash read the detector uses is unchanged.
			pins, err := st.GetToolContractPins(ctx, project, "lookup")
			if err != nil || len(pins) != 2 || pins["description"] != hashB || pins["definition"] != hashA {
				t.Errorf("GetToolContractPins = %v, %v", pins, err)
			}
		})
	}
}

// Migration 076 on a database made from nothing, SQLite and Postgres:
// the four columns are there, and a pin saved the way every pin was
// before them reads back with no maker and no confirmation.
func TestAFreshDatabaseHasThePinMakerColumns(t *testing.T) {
	for _, d := range upgradeDialects(t) {
		t.Run(d.name, func(t *testing.T) {
			db, closeStore, err := d.open(d.empty(t, "pinmaker"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = closeStore() })
			if _, err := db.Exec(d.q(`INSERT INTO tool_contract_pins
				(project_id, tool_name, kind, pinned_hash, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`),
				"proj_old", "lookup", "description", "hash", "2026-12-01T00:00:00Z", "2026-12-01T00:00:00Z"); err != nil {
				t.Fatal(err)
			}
			var madeByKind, madeByID, confirmedAt, confirmedBy string
			if err := db.QueryRow(d.q(`SELECT made_by_kind, made_by_id, confirmed_at, confirmed_by
				FROM tool_contract_pins WHERE project_id = ?`), "proj_old").Scan(&madeByKind, &madeByID, &confirmedAt, &confirmedBy); err != nil {
				t.Fatalf("the pin maker columns: %v", err)
			}
			if madeByKind != "" || madeByID != "" || confirmedAt != "" || confirmedBy != "" {
				t.Errorf("a pin saved without them reads %q, %q, %q, %q; want all empty",
					madeByKind, madeByID, confirmedAt, confirmedBy)
			}
		})
	}
}
