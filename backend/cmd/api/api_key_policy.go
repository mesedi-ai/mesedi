package main

// The operator's default for whether API keys may make changes that
// weaken monitoring, in its own file so the startup file stays under
// the size limit.

import (
	"log/slog"
	"os"
	"strings"

	"mesedi/backend/internal/api"
)

// applyAPIKeysMayWeakenDefault reads MESEDI_API_KEYS_MAY_WEAKEN. Set to
// 1, API keys may make changes that weaken monitoring on every project
// that has not decided for itself (internal/api/weakening_changes.go);
// self-hosters and people who sign in by pasting a key need that.
// Unset or 0: they may not. Any other value is reported and ignored,
// leaving the safe default.
func applyAPIKeysMayWeakenDefault(logger *slog.Logger) {
	raw := strings.TrimSpace(os.Getenv(api.APIKeysMayWeakenEnv()))
	if raw == "" {
		return
	}
	allowed, err := api.ParseAPIKeysMayWeaken(raw)
	if err != nil {
		logger.Warn("API key weakening setting is not valid; API keys may not weaken monitoring",
			"env", api.APIKeysMayWeakenEnv(), "value", raw, "error", err.Error())
		return
	}
	api.SetServerAPIKeysMayWeaken(allowed)
	logger.Info("API key weakening default set", "env", api.APIKeysMayWeakenEnv(), "allowed", allowed)
}

// applyKeyPinsNeedConfirmation reads MESEDI_KEY_PINS_NEED_CONFIRMATION.
// Set to 1, on every project a tool pin made with an API key silences
// the first-seen check and the history checks only once a signed-in
// person has confirmed it (internal/api/tool_pin_lock.go). Unset or 0:
// each project decides, and by default a pin silences them at once, as
// before. With any other value the server has not started
// (settings_read_or_stop.go), so here such a value sets nothing.
func applyKeyPinsNeedConfirmation(logger *slog.Logger) {
	raw := strings.TrimSpace(os.Getenv(api.KeyPinsNeedConfirmationEnv()))
	if raw == "" {
		return
	}
	required, err := api.ParseKeyPinsNeedConfirmation(raw)
	if err != nil {
		return
	}
	api.SetServerKeyPinsNeedConfirmation(required)
	logger.Info("tool pin confirmation setting set", "env", api.KeyPinsNeedConfirmationEnv(), "required", required)
}

// applyRefuseUncomparedEnds reads MESEDI_REFUSE_UNCOMPARED_RESENT_ENDS.
// Set to 1, a start sent again for a run saved before fingerprints whose
// end differs from the saved run is refused with 409 and paged, as
// before; unset or 0 it is answered (internal/api/run_resends.go). Any
// other value is reported and ignored.
func applyRefuseUncomparedEnds(logger *slog.Logger) {
	raw := strings.TrimSpace(os.Getenv(api.RefuseUncomparedEndsEnv()))
	if raw == "" {
		return
	}
	refuse, err := api.ParseRefuseUncomparedEnds(raw)
	if err != nil {
		logger.Warn("resent run end setting is not valid; such resends are answered",
			"env", api.RefuseUncomparedEndsEnv(), "value", raw, "error", err.Error())
		return
	}
	api.SetRefuseUncomparedEnds(refuse)
	logger.Info("resent run end setting set", "env", api.RefuseUncomparedEndsEnv(), "refuse", refuse)
}
