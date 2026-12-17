package api

import "fmt"

// The settings for the secret and prompt-injection scans added on
// 3 and 4 December 2026, registered here because
// detector_thresholds_validators.go is already over the size limit.
// Registration order does not matter: the registry is a map, and
// ListDetectorThresholdSpecs sorts its output.
func init() {
	// prompt_injection: an optional cap on the work of the project's own
	// custom rules per text. Off by default, so every custom rule scans
	// every text fully; a long counted repeat or many rules can take
	// seconds on text built to slow them (batch 12 attack review, eighth
	// pass, owner decision).
	registerThresholdSpec(&DetectorThresholdSpec{
		Detector:     "prompt_injection",
		ThresholdKey: "custom_rule_work_limit",
		ValueType:    "int",
		Description: "The most work, in millions of steps, the project's " +
			"custom injection rules may do on one prompt or tool answer. " +
			"A rule's work on a text is the size of its compiled form " +
			"times the length of each reading of the text it scans, so " +
			"the same text gives the same answer on any machine. A rule " +
			"that would pass the limit is not run, and if nothing else " +
			"matched, the text raises custom_rules_not_fully_checked so " +
			"the project's policy decides. Built-in rules always run in " +
			"full. Default 0: no limit, every custom rule scans fully. " +
			"Range 0 to 1,000,000.",
		Default: 0,
		Parse: func(valueJSON, _ string) (any, error) { // any: the registry's Parse signature, shared by every spec
			v, err := parseIntJSON(valueJSON)
			if err != nil {
				return nil, fmt.Errorf("custom_rule_work_limit: %w", err)
			}
			if err := boundInt(v, 0, 1_000_000, "custom_rule_work_limit"); err != nil {
				return nil, err
			}
			return v, nil
		},
	})
	// data_leakage: identifiers that look like a key. Off by default: a
	// run, report or signing-key id, or a report type, that a key rule
	// matches is refused at ingest, because rewriting an id breaks the
	// records that point to it (owner decision G7, 3 December 2026).
	registerThresholdSpec(&DetectorThresholdSpec{
		Detector:     "data_leakage",
		ThresholdKey: "allow_key_shaped_ids",
		ValueType:    "bool",
		Description: "When true, run, report and signing-key ids and report " +
			"types that a built-in key rule matches are accepted and stored " +
			"as sent. Default false: they are refused with a message, " +
			"because an id other records point to cannot be cleaned.",
		Default: false,
		Parse: func(valueJSON, _ string) (any, error) { // any: the registry's Parse signature, shared by every spec
			v, parseErr := parseBoolJSON(valueJSON)
			if parseErr != nil {
				return nil, fmt.Errorf("allow_key_shaped_ids: %w", parseErr)
			}
			return v, nil
		},
	})
	// data_leakage: card matching inside decimal numbers and UUID-shaped
	// ids. Off by default: a card-shaped run of digits that is part of a
	// decimal number or a UUID-shaped id is left alone (owner decision of
	// 4 December 2026). On: matched as before that date.
	registerThresholdSpec(&DetectorThresholdSpec{
		Detector:     "data_leakage",
		ThresholdKey: "cards_in_numbers_and_ids",
		ValueType:    "bool",
		Description: "When true, the server also removes a card-shaped run " +
			"of digits that is part of a decimal number or of a UUID-shaped " +
			"id, as it did before 4 December 2026. Default false: those are " +
			"left alone. The SDKs always use the default.",
		Default: false,
		Parse: func(valueJSON, _ string) (any, error) { // any: the registry's Parse signature, shared by every spec
			v, parseErr := parseBoolJSON(valueJSON)
			if parseErr != nil {
				return nil, fmt.Errorf("cards_in_numbers_and_ids: %w", parseErr)
			}
			return v, nil
		},
	})
	// data_leakage: wider key-name matching. Off by default: an OpenAI
	// match must hold a digit and a Hugging Face match glued to a letter
	// or digit is skipped (owner decision of 4 December 2026). On: matched
	// as before that date.
	registerThresholdSpec(&DetectorThresholdSpec{
		Detector:     "data_leakage",
		ThresholdKey: "wide_key_names",
		ValueType:    "bool",
		Description: "When true, the server also removes OpenAI-shaped " +
			"names with no digit and Hugging Face tokens glued to a letter " +
			"or digit, as it did before 4 December 2026. Default false. The " +
			"SDKs always use the default.",
		Default: false,
		Parse: func(valueJSON, _ string) (any, error) { // any: the registry's Parse signature, shared by every spec
			v, parseErr := parseBoolJSON(valueJSON)
			if parseErr != nil {
				return nil, fmt.Errorf("wide_key_names: %w", parseErr)
			}
			return v, nil
		},
	})
	// data_leakage: full webhook addresses in this project's audit entries.
	// Off by default: audit entries show a webhook address as scheme and
	// host only, since services such as Slack and Discord put an access
	// token in the address (owner decision G8, 3 December 2026).
	registerThresholdSpec(&DetectorThresholdSpec{
		Detector:     "data_leakage",
		ThresholdKey: "full_webhook_url_in_audit",
		ValueType:    "bool",
		Description: "When true, this project's audit entries record a " +
			"webhook's full address. Default false: scheme and host only. " +
			"The full address is always kept in the webhook's own setting.",
		Default: false,
		Parse: func(valueJSON, _ string) (any, error) { // any: the registry's Parse signature, shared by every spec
			v, parseErr := parseBoolJSON(valueJSON)
			if parseErr != nil {
				return nil, fmt.Errorf("full_webhook_url_in_audit: %w", parseErr)
			}
			return v, nil
		},
	})
}
