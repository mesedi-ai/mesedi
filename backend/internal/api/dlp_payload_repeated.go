package api

import (
	"bytes"
	"encoding/json"
	"io"
	"sort"
	"strconv"
	"strings"
)

// A report whose JSON repeats a field name within one object is accepted
// and every copy is cleaned (decision of 4 December 2026, after the batch
// 12 attack review). Decoding into a map keeps only the last copy, so the
// map path would have stored the earlier copies unscanned. Such a report
// is read here with every copy kept, in the order sent, and written back
// in that order. Neither SDK can send one: both send dicts or objects.

// orderedPair is one name and value of a JSON object as sent.
type orderedPair struct {
	name  string
	value any // any: a decoded JSON value, objects as orderedObject
}

// orderedObject is a JSON object with every copy of a repeated name kept.
type orderedObject []orderedPair

// hasRepeatedNames reports whether any object in raw, at any depth,
// repeats a name. Invalid JSON reports false; the map path refuses it.
func hasRepeatedNames(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	repeated := false
	if _, err := decodeOrdered(dec, &repeated); err != nil {
		return false
	}
	return repeated
}

// decodeOrdered reads one JSON value, keeping every copy of a repeated
// name, and sets *repeated when an object repeats one.
func decodeOrdered(dec *json.Decoder, repeated *bool) (any, error) { // any: a decoded JSON value
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			var obj orderedObject
			seen := make(map[string]bool) // this call only; one entry per name, so the object being read is its size cap
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				name, isName := kt.(string)
				if !isName {
					return nil, io.ErrUnexpectedEOF
				}
				if seen[name] {
					*repeated = true
				}
				seen[name] = true
				v, err := decodeOrdered(dec, repeated)
				if err != nil {
					return nil, err
				}
				obj = append(obj, orderedPair{name: name, value: v})
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return obj, nil
		case '[':
			list := []any{} // any: a decoded JSON array
			for dec.More() {
				v, err := decodeOrdered(dec, repeated)
				if err != nil {
					return nil, err
				}
				list = append(list, v)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return list, nil
		}
		return nil, io.ErrUnexpectedEOF
	}
	return tok, nil
}

// cleanRepeatedPayload cleans a payload that repeats a name: every copy
// of every value, with the same rules, marks and field-text pass as the
// map path. It returns the cleaned payload, whether anything changed and
// false when the payload cannot be read.
func (c *payloadCleaner) cleanRepeatedPayload(raw json.RawMessage) (json.RawMessage, bool, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var repeated bool
	v, err := decodeOrdered(dec, &repeated)
	if err != nil {
		return raw, false, false
	}
	var changed bool
	if obj, isObj := v.(orderedObject); isObj {
		names, kc := c.cleanKeyList(uniqueNames(obj), true)
		changed = kc
		out := make(orderedObject, len(obj))
		for i, p := range obj {
			c.field = names[p.name]
			nv, vc := c.cleanOrderedField(p.value)
			changed = changed || vc
			out[i] = orderedPair{name: names[p.name], value: nv}
		}
		v = out
	} else {
		c.field = "payload"
		v, changed = c.cleanOrderedField(v)
	}
	if !changed {
		return raw, false, true
	}
	var b bytes.Buffer
	if err := writeOrdered(&b, v); err != nil {
		return raw, false, true
	}
	return b.Bytes(), true, true
}

// cleanOrderedField is cleanField for a value read with every copy kept.
func (c *payloadCleaner) cleanOrderedField(v any) (any, bool) { // any: a decoded JSON value
	v, changed := c.cleanOrdered(v)
	switch v.(type) {
	case orderedObject, []any: // []any: a decoded JSON array
		if s, more := c.text(scanJSONText(v), false); more {
			return s, true
		}
	}
	return v, changed
}

// cleanOrdered is clean for a value read with every copy kept.
func (c *payloadCleaner) cleanOrdered(v any) (any, bool) { // any: a decoded JSON value
	switch t := v.(type) {
	case orderedObject:
		names, changed := c.cleanKeyList(uniqueNames(t), false)
		out := make(orderedObject, len(t))
		for i, p := range t {
			nv, vc := c.cleanOrdered(p.value)
			changed = changed || vc
			out[i] = orderedPair{name: names[p.name], value: nv}
		}
		return out, changed
	case []any: // any: a decoded JSON array
		out := make([]any, len(t)) // any: the cleaned array, same shape
		changed := false
		for i, e := range t {
			ne, ch := c.cleanOrdered(e)
			changed = changed || ch
			out[i] = ne
		}
		return out, changed
	}
	return c.clean(v)
}

// uniqueNames lists an object's names once each, sorted, so a repeated
// name is scanned and counted once and cleans to one name.
func uniqueNames(obj orderedObject) []string {
	seen := make(map[string]bool, len(obj)) // this call only; len(obj) is its size cap
	names := make([]string, 0, len(obj))
	for _, p := range obj {
		if !seen[p.name] {
			seen[p.name] = true
			names = append(names, p.name)
		}
	}
	sort.Strings(names)
	return names
}

// writeOrdered writes a value read with every copy kept, in the order
// sent. Strings are written as json.Marshal writes them, as the map path
// does.
func writeOrdered(b *bytes.Buffer, v any) error { // any: a decoded JSON value
	switch t := v.(type) {
	case orderedObject:
		b.WriteByte('{')
		for i, p := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeOrdered(b, p.name); err != nil {
				return err
			}
			b.WriteByte(':')
			if err := writeOrdered(b, p.value); err != nil {
				return err
			}
		}
		b.WriteByte('}')
		return nil
	case []any: // any: a decoded JSON array
		b.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeOrdered(b, e); err != nil {
				return err
			}
		}
		b.WriteByte(']')
		return nil
	case json.Number:
		b.WriteString(t.String())
		return nil
	}
	out, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b.Write(out)
	return nil
}

// writeScanOrdered writes an orderedObject's scan text, names in the
// order sent, every copy included.
func writeScanOrdered(b *strings.Builder, obj orderedObject) {
	b.WriteByte('{')
	for i, p := range obj {
		if i > 0 {
			b.WriteByte(',')
		}
		writeScanJSONString(b, p.name)
		b.WriteByte(':')
		writeScanJSON(b, p.value)
	}
	b.WriteByte('}')
}

// numberedName is the name a cleaned key gets when it collides: "#2",
// "#3" and so on.
func numberedName(base string, n int) string {
	return base + "#" + strconv.Itoa(n)
}
