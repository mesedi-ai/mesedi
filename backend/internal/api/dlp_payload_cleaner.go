package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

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
	scanner *dlp.Scanner // the project's scanner; nil means the server's own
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
	if hasRepeatedNames(raw) {
		return c.cleanRepeatedPayload(raw)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any // any: a decoded JSON payload of whatever shape the report held
	if err := dec.Decode(&v); err != nil {
		return raw, false, false
	}
	var changed bool
	if obj, isObj := v.(map[string]any); isObj {
		out := make(map[string]any, len(obj))
		// The field is named in the alert by its cleaned name: a key
		// that was itself a secret is listed as its mark, never as sent
		// (outside review round 6, N20).
		names, kc := c.cleanKeys(obj, true)
		changed = kc
		for _, k := range sortedKeys(obj) {
			c.field = names[k]
			nv, vc := c.cleanField(obj[k])
			changed = changed || vc
			out[names[k]] = nv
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
		if s, more := c.text(scanJSONText(v), false); more {
			return s, true
		}
	}
	return v, changed
}

// scanJSONText is the JSON text a structured field is scanned as: keys
// sorted, no spaces, and strings escaped exactly as Python's json.dumps
// (ensure_ascii off) and JavaScript's JSON.stringify escape them, so the
// backend and both SDKs scan the same text. json.Marshal escapes &, <, >
// and U+2028 as \u codes, which the SDKs do not, and the three
// disagreed on a field such as "service&lowbar;account" (batch 12
// attack review).
func scanJSONText(v any) string { // any: a decoded JSON value
	var b strings.Builder
	writeScanJSON(&b, v)
	return b.String()
}

func writeScanJSON(b *strings.Builder, v any) { // any: a decoded JSON value
	switch t := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if t {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case json.Number:
		b.WriteString(t.String())
	case string:
		writeScanJSONString(b, t)
	case []any: // any: a decoded JSON array
		b.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			writeScanJSON(b, e)
		}
		b.WriteByte(']')
	case orderedObject:
		writeScanOrdered(b, t)
	case map[string]any:
		b.WriteByte('{')
		for i, k := range sortedKeys(t) {
			if i > 0 {
				b.WriteByte(',')
			}
			writeScanJSONString(b, k)
			b.WriteByte(':')
			writeScanJSON(b, t[k])
		}
		b.WriteByte('}')
	default:
		if raw, err := json.Marshal(t); err == nil {
			b.Write(raw)
		}
	}
}

func writeScanJSONString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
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
		names, changed := c.cleanKeys(t, false)
		for _, k := range sortedKeys(t) {
			nv, vc := c.clean(t[k])
			changed = changed || vc
			out[names[k]] = nv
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
	sc := c.scanner
	if sc == nil {
		sc = c.h.DLPScanner
	}
	if redacted, hits := sc.ScanAndRedactDecoded(s); len(hits) > 0 {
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

// cleanKeys returns the cleaned name for each key of obj and whether any
// changed. A key that held a secret becomes its mark; when two keys clean
// to the same name, the later ones in sorted order of their names as sent
// get "#2", "#3" and so on, so no value is dropped (outside review round
// 7, N33). Keys that hold no secret keep their names. The SDKs assign
// names the same way (sdk-python mesedi/_redact.py _clean_keys,
// sdk-typescript src/redact.ts cleanKeys).
//
// For the payload's top-level keys (top), each key is scanned with
// note() switched off, so the name as sent is never recorded, and a key
// that held a secret (or an SDK's mark) is recorded under its final name.
func (c *payloadCleaner) cleanKeys(obj map[string]any, top bool) (map[string]string, bool) { // any: a decoded JSON object
	return c.cleanKeyList(sortedKeys(obj), top)
}

// cleanKeyList is cleanKeys for a sorted list of distinct names.
func (c *payloadCleaner) cleanKeyList(keys []string, top bool) (map[string]string, bool) {
	type cleanedKey struct {
		name    string
		changed bool
		hit     bool
	}
	scanned := make(map[string]cleanedKey, len(keys)) // this call only; len(keys) is its size cap
	for _, k := range keys {
		before := len(c.hits)
		c.quiet = top
		nk, kc := c.text(k, true)
		c.quiet = false
		scanned[k] = cleanedKey{name: nk, changed: kc, hit: len(c.hits) > before}
	}
	names := make(map[string]string, len(keys))
	used := make(map[string]bool, len(keys))
	for _, k := range keys {
		if !scanned[k].changed {
			names[k] = k
			used[k] = true
		}
	}
	anyChanged := false
	for _, k := range keys {
		ck := scanned[k]
		if !ck.changed {
			continue
		}
		anyChanged = true
		name := ck.name
		for n := 2; used[name]; n++ {
			name = numberedName(ck.name, n)
		}
		names[k] = name
		used[name] = true
	}
	if top {
		for _, k := range keys {
			if scanned[k].hit {
				c.field = names[k]
				c.note()
			}
		}
	}
	return names, anyChanged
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
