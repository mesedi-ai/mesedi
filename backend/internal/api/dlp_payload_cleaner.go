package api

import (
	"bytes"
	"encoding/json"
	"sort"

	"mesedi/backend/internal/detectors"
	"mesedi/backend/internal/dlp"
)

// Nothing here outlives one call: each map holds at most one entry per
// value of a single payload, bounded by the SDK's payload size cap (32 KiB
// by default) and by ingest's request limit.

// payloadCleaner removes secrets from every value of one report's
// payload, with the built-in rules and the project's own patterns, and
// collects what it found for the data_leakage alert. The SDKs do the same
// with the built-in rules before signing (sdk-python mesedi/_redact.py,
// sdk-typescript src/redact.ts), so for a report from Python SDK 0.12.0
// or TypeScript SDK 0.14.0 this pass finds only the marks they left,
// which still raise the alert, and changes nothing.
type payloadCleaner struct {
	h       *Handlers
	custom  []*detectors.CustomPattern
	hits    []dlp.Hit
	matched []string
	fields  map[string]bool
	field   string // the top-level field being cleaned, for the alert
	quiet   bool   // set while a top-level key is scanned; see key
}

// cleanPayload returns the payload with every secret removed, whether
// anything changed, and false when the payload is not JSON. Numbers are
// decoded as their exact text (json.Number), so a payload re-encoded
// after a secret is removed keeps every other number as it was sent.
func (c *payloadCleaner) cleanPayload(raw json.RawMessage) (json.RawMessage, bool, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any // any: a decoded JSON payload of whatever shape the report held
	if err := dec.Decode(&v); err != nil {
		return raw, false, false
	}
	var changed bool
	if obj, isObj := v.(map[string]any); isObj {
		out := make(map[string]any, len(obj))
		for _, k := range sortedKeys(obj) {
			// The field is named in the alert by its cleaned name: a
			// key that was itself a secret is listed as its mark, never
			// as sent (outside review round 6, N20).
			nk, kc := c.key(k)
			c.field = nk
			nv, vc := c.cleanField(obj[k])
			changed = changed || kc || vc
			out[nk] = nv
		}
		v = out
	} else {
		c.field = "payload"
		v, changed = c.cleanField(v)
	}
	if !changed {
		return raw, false, true
	}
	b, err := json.Marshal(v)
	if err != nil {
		return raw, false, true
	}
	return b, true, true
}

// cleanField cleans one top-level field: every value in it, then, for an
// object or a list, its JSON text, which catches a secret that spans
// several values and a project pattern written against JSON text. A field
// with a secret left in its text becomes its redacted text, as every
// structured field did before 1 December 2026.
func (c *payloadCleaner) cleanField(v any) (any, bool) { // any: a decoded JSON value
	v, changed := c.clean(v)
	switch v.(type) {
	case map[string]any, []any:
		b, err := json.Marshal(v)
		if err != nil {
			return v, changed
		}
		if s, more := c.text(string(b), false); more {
			return s, true
		}
	}
	return v, changed
}

// clean removes secrets from a value at any depth: strings, object keys
// and numbers (a card number sent as a number is still a card number; it
// becomes its redacted text). Booleans and null are left alone.
func (c *payloadCleaner) clean(v any) (any, bool) { // any: a decoded JSON value
	switch t := v.(type) {
	case string:
		return c.text(t, true)
	case json.Number:
		if s, ch := c.text(t.String(), true); ch {
			return s, true
		}
		return t, false
	case map[string]any:
		out := make(map[string]any, len(t))
		changed := false
		for _, k := range sortedKeys(t) {
			nk, kc := c.text(k, true)
			nv, vc := c.clean(t[k])
			changed = changed || kc || vc
			out[nk] = nv
		}
		return out, changed
	case []any: // any: a decoded JSON array
		out := make([]any, len(t)) // any: the cleaned array, same shape
		changed := false
		for i, e := range t {
			ne, ch := c.clean(e)
			changed = changed || ch
			out[i] = ne
		}
		return out, changed
	}
	return v, false
}

// text scans one piece of text with the built-in rules and then the
// project's patterns, on the already redacted text so a pattern does not
// fire on a [REDACTED:rule] mark. countMarks counts the built-in marks an
// SDK left, as hits: they raise the same alert though nothing is left to
// remove. The JSON-text pass of a whole field does not count them, or
// each would be counted twice.
func (c *payloadCleaner) text(s string, countMarks bool) (string, bool) {
	if s == "" {
		return s, false
	}
	found := false
	if countMarks {
		if marks := sdkRedactionHits(s); len(marks) > 0 {
			c.hits = append(c.hits, marks...)
			c.note()
		}
	}
	if redacted, hits := c.h.DLPScanner.ScanAndRedactDecoded(s); len(hits) > 0 {
		c.hits = append(c.hits, hits...)
		s, found = redacted, true
	}
	if len(c.custom) > 0 {
		if redacted, hits, ids := scanAndRedactCustomDLP(s, c.custom); len(hits) > 0 {
			c.hits = append(c.hits, hits...)
			c.matched = append(c.matched, ids...)
			s, found = redacted, true
		}
	}
	if found {
		c.note()
	}
	return s, found
}

// key scans one top-level key and, when it held a secret (or an SDK's
// mark), records the field under its cleaned name. The key is scanned
// with note() switched off, so the name as sent is never recorded.
func (c *payloadCleaner) key(k string) (string, bool) {
	before := len(c.hits)
	c.quiet = true
	nk, changed := c.text(k, true)
	c.quiet = false
	if len(c.hits) > before {
		c.field = nk
		c.note()
	}
	return nk, changed
}

// note records the current top-level field as one the alert names.
func (c *payloadCleaner) note() {
	if c.quiet {
		return
	}
	if c.fields == nil {
		c.fields = map[string]bool{}
	}
	c.fields[c.field] = true
}

// fieldList is the sorted list of top-level fields a secret was found in.
func (c *payloadCleaner) fieldList() []string {
	out := make([]string, 0, len(c.fields))
	for f := range c.fields {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

// sortedKeys walks an object in a fixed order, so the same payload always
// produces the same hits in the same order.
func sortedKeys(m map[string]any) []string { // any: a decoded JSON object
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
