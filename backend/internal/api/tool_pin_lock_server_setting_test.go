package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"mesedi/backend/internal/store"
)

// On a server whose operator requires the confirmation of tool pins
// made with a key, a signed-in admin's request to switch the project's
// own setting off is refused with 400 and a message naming the server's
// setting. It is not answered 200 with the value still true. The
// request is refused whole: nothing else in it is saved and nothing is
// audited. Switching the setting on, and the other two settings of the
// same route, work as on any server, and an API key asking to switch it
// off is answered 403 as before.
func TestUnderTheOperatorsRequirementSwitchingTheProjectsSettingOffIsRefused(t *testing.T) {
	SetServerKeyPinsNeedConfirmation(true)
	t.Cleanup(func() { SetServerKeyPinsNeedConfirmation(false) })
	const refusal = "key_pins_need_confirmation: this server requires the confirmation of tool pins made with an API key " +
		"on every project (MESEDI_KEY_PINS_NEED_CONFIRMATION), so a project cannot switch it off; nothing in this " +
		"request was changed. Leave key_pins_need_confirmation out, or send true"
	onEachDatabase(t, func(t *testing.T, c *chainHarness, project string) {
		p := newPinLockHarness(t, c, project)
		ctx := context.Background()
		policyOf := func(rec interface{ Bytes() []byte }) map[string]bool {
			var policy map[string]bool
			if err := json.Unmarshal(rec.Bytes(), &policy); err != nil {
				t.Fatalf("policy %s: %v", rec.Bytes(), err)
			}
			return policy
		}
		read := func() map[string]bool {
			return policyOf(p.send(person, p.h.HandleGetAPIKeyPolicy, http.MethodGet, "/me/api-key-policy", "", nil).Body)
		}
		stored := func(key string) string {
			row, err := p.h.Store.GetProjectDetectorThreshold(ctx, project, apiKeysSettingGroup, key)
			if errors.Is(err, store.ErrNotFound) || (err == nil && row == nil) {
				return ""
			}
			if err != nil {
				t.Fatal(err)
			}
			return row.ValueJSON
		}

		for _, body := range []string{
			`{"key_pins_need_confirmation":false}`,
			`{"key_pins_need_confirmation":false,"may_weaken_monitoring":true,"revoking_sending_keys_needs_sign_in":true}`,
		} {
			rec := p.policy(person, body)
			var out struct {
				Error string `json:"error"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			if rec.Code != http.StatusBadRequest || out.Error != refusal {
				t.Fatalf("PUT /me/api-key-policy %s from a signed-in admin: answered %d %s\nwant 400 %s",
					body, rec.Code, rec.Body.String(), refusal)
			}
		}
		for _, key := range []string{apiKeysPinLockKey, apiKeysMayWeakenKey, apiKeysRevokeLockKey} {
			if v := stored(key); v != "" {
				t.Errorf("a refused request saved api_keys.%s = %s", key, v)
			}
		}
		if got := read(); !got["key_pins_need_confirmation"] || !got["key_pins_need_confirmation_server"] {
			t.Errorf("after the refusal the policy reads %v; want the requirement on", got)
		}

		// An API key is answered as on any server.
		if rec := p.policy(adminAgent, `{"key_pins_need_confirmation":false}`); rec.Code != http.StatusForbidden {
			t.Errorf("an admin key switching the setting off: %d %s; want 403", rec.Code, rec.Body.String())
		}

		// Switching it on works, from a person and from an admin key,
		// and so does every other setting of the route.
		rec := p.policy(person, `{"key_pins_need_confirmation":true}`)
		if got := policyOf(rec.Body); rec.Code != http.StatusOK || !got["key_pins_need_confirmation"] || stored(apiKeysPinLockKey) != "true" {
			t.Errorf("a signed-in admin switching the setting on: %d %s, stored %q", rec.Code, rec.Body.String(), stored(apiKeysPinLockKey))
		}
		if rec := p.policy(adminAgent, `{"key_pins_need_confirmation":true}`); rec.Code != http.StatusOK {
			t.Errorf("an admin key switching the setting on: %d %s", rec.Code, rec.Body.String())
		}
		rec = p.policy(person, `{"may_weaken_monitoring":true,"revoking_sending_keys_needs_sign_in":true,"key_pins_need_confirmation":true}`)
		if got := policyOf(rec.Body); rec.Code != http.StatusOK || !got["may_weaken_monitoring"] || !got["revoking_sending_keys_needs_sign_in"] {
			t.Errorf("the other settings with the requirement left on: %d %s", rec.Code, rec.Body.String())
		}
		rec = p.policy(person, `{"may_weaken_monitoring":false}`)
		if got := policyOf(rec.Body); rec.Code != http.StatusOK || got["may_weaken_monitoring"] || !got["key_pins_need_confirmation"] {
			t.Errorf("another setting alone: %d %s", rec.Code, rec.Body.String())
		}

		p.h.DrainDispatches()
		audit, err := p.h.Store.ListAuditEventsByProject(ctx, project, 100)
		if err != nil {
			t.Fatal(err)
		}
		changes := 0
		for _, e := range audit {
			if e.Action == AuditAPIKeyPolicySet && e.TargetID == apiKeysPinLockNote {
				changes++
			}
		}
		if changes != 3 {
			t.Errorf("%d audited changes of the requirement, want 3: the three requests that switched it on, none for the refused ones", changes)
		}
	})
}
