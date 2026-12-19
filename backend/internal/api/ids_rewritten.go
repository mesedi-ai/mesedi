package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"

	"mesedi/backend/internal/store"
)

// Ids are refused, never rewritten, when decoding would change them:
// bytes that are not UTF-8, and an unpaired surrogate escape, both
// decode to U+FFFD, so two different ids sent that way would become one
// id. This holds on every server, whatever its database. Text that is
// not an id is kept as decoded.

// reasonIDRewritten refuses an event whose id or type decoding changes.
const reasonIDRewritten = "its event_id, execution_id or event_type holds bytes that are not UTF-8 or an unpaired surrogate, which cannot be kept as sent"

// runIDRewritten answers a run start whose ids decoding changes.
const runIDRewritten = "this run's execution_id, parent_execution_id or tenant_id holds bytes that are not UTF-8 or an unpaired surrogate, which cannot be kept as sent"

var errIDRewritten = errors.New(runIDRewritten)

// idRewrittenMark stands in for the fingerprint of an event whose id
// decoding changed; it is never a real fingerprint (those are hex).
const idRewrittenMark = "id rewritten by decoding"

// idsRewritten reports a JSON object, as sent, in which the value the
// decoder keeps for one of the named fields holds text decoding
// changes. A field is matched the way the decoder matches it, whatever
// its letters' case ("Execution_Id" fills execution_id), and a repeated
// field is judged by the value the decoder keeps: a later string
// replaces an earlier one, and a null leaves a text field as it was but
// clears an optional one. So a value the decoder throws away is never
// refused, and one it keeps is never missed.
func idsRewritten(raw []byte, fields ...idField) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if open, err := dec.Token(); err != nil || open != json.Delim('{') {
		return false
	}
	kept := make([]bool, len(fields)) // bounded: one per named field
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return false
		}
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			return false
		}
		name, _ := key.(string)
		for i, f := range fields {
			if !strings.EqualFold(name, f.name) {
				continue
			}
			switch {
			case string(v) == "null":
				if f.optional {
					kept[i] = false
				}
			case len(v) > 0 && v[0] == '"':
				kept[i] = store.RewrittenByDecoding(v)
			}
			// Any other kind of value fails decoding, so the upload
			// is refused before this answer is used.
		}
	}
	for _, k := range kept {
		if k {
			return true
		}
	}
	return false
}

// idField names an id field the check reads; optional is true for a
// field the decoder clears on null (a pointer), false for plain text.
type idField struct {
	name     string
	optional bool
}

var (
	eventIDFields = []idField{{"event_id", false}, {"execution_id", false}, {"event_type", false}}
	runIDFields   = []idField{{"execution_id", false}, {"parent_execution_id", true}, {"tenant_id", true}}
)
