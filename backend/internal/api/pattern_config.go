package api

// Per-project custom-pattern API for the three security detectors
// that share the pattern-config primitive
// (prompt_injection, data_leakage, sandbox_escape). Closes
// prompt_injection.G1 + data_leakage.G1 + sandbox_escape.G2.
//
// Endpoint surface:
//
//	GET    /me/pattern-config/{detector}           list (all patterns)
//	POST   /me/pattern-config/{detector}           create one pattern
//	PATCH  /me/pattern-config/{detector}/{pattern_id}  update one pattern
//	DELETE /me/pattern-config/{detector}/{pattern_id}  delete one pattern
//
// {detector} must be one of: prompt_injection, data_leakage,
// sandbox_escape. Unknown detector returns 404.
//
// Customer-supplied patterns are RE2-validated at POST/PATCH time
// before storage. A malformed regex stored unchecked would crash
// every event in the detector hot path; the validation step is the
// only defense.
//
// Server-side enforcement:
//   - PROJECT_PATTERN_MAX = 200 per (project, detector). Generous
//     for prototyping; tight enough to prevent runaway-write DoS.
//   - Severity ∈ {"low", "medium", "high"}.
//   - Description capped at 500 chars.
//   - Pattern source capped at 1000 chars (RE2 patterns longer than
//     this are almost certainly bugs).

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"regexp/syntax"
	"strings"
	"time"
	"unicode"

	"mesedi/backend/internal/store"
)

// Detectors that share the pattern-config primitive. Allow-list is
// at the API edge so a future fourth pattern-based detector drops
// in with no store-layer change.
var patternConfigDetectors = map[string]bool{
	"prompt_injection": true,
	"data_leakage":     true,
	"sandbox_escape":   true,
}

// PROJECT_PATTERN_MAX caps the number of custom patterns per
// (project, detector). Prevents runaway-write DoS and keeps the
// detector hot-path SELECT bounded.
const projectPatternMax = 200

// projectPatternSeverities is the allow-list for the severity field.
var projectPatternSeverities = map[string]bool{
	"low":    true,
	"medium": true,
	"high":   true,
}

const (
	projectPatternMaxLen     = 1000
	projectPatternMaxDescLen = 500
)

// HandleListPatternConfig returns every pattern (enabled + disabled)
// for the calling project's selected detector. The detector hot
// path uses enabledOnly=true; this surface uses enabledOnly=false
// so the dashboard editor can show disabled rules too.
//
//	GET /me/pattern-config/{detector}
//	→ 200 {"project_id": "...", "detector": "...", "patterns": [...]}
//	→ 404 if detector is not in the allow-list
func (h *Handlers) HandleListPatternConfig(w http.ResponseWriter, r *http.Request) {
	authProjectID, ok := ProjectIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "no project context")
		return
	}
	detector := r.PathValue("detector")
	if !patternConfigDetectors[detector] {
		writeError(w, http.StatusNotFound,
			"detector must be one of: prompt_injection, data_leakage, sandbox_escape")
		return
	}
	patterns, err := h.Store.ListProjectPatterns(
		r.Context(), authProjectID, detector, false,
	)
	if err != nil {
		h.Logger.Error("list project_patterns failed",
			"project_id", authProjectID, "detector", detector,
			"error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not list patterns")
		return
	}
	if patterns == nil {
		patterns = []*store.ProjectPattern{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project_id": authProjectID,
		"detector":   detector,
		"patterns":   patterns,
	})
}

// HandleCreatePatternConfig inserts a new pattern row for the
// calling project's selected detector.
//
//	POST /me/pattern-config/{detector}
//	Body: {"pattern": "...", "severity": "...", "description": "...", "enabled": true}
//	→ 201 with the new pattern (including server-assigned pattern_id)
//	→ 400 on RE2-invalid pattern, missing pattern, bad severity, etc.
//	→ 404 unknown detector
//	→ 429 PROJECT_PATTERN_MAX reached
func (h *Handlers) HandleCreatePatternConfig(w http.ResponseWriter, r *http.Request) {
	if !h.requireRole(w, r, "write") {
		return
	}
	if !h.requireMayWeaken(w, r, "Adding a custom pattern") {
		return
	}
	authProjectID, ok := ProjectIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "no project context")
		return
	}
	detector := r.PathValue("detector")
	if !patternConfigDetectors[detector] {
		writeError(w, http.StatusNotFound,
			"detector must be one of: prompt_injection, data_leakage, sandbox_escape")
		return
	}
	var body struct {
		Pattern     string `json:"pattern"`
		Severity    string `json:"severity"`
		Description string `json:"description"`
		Enabled     *bool  `json:"enabled"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	// The description is cleaned before it is checked, so the text
	// stored is the text checked (batch 12 attack review).
	body.Description = h.cleanTypedText(r, authProjectID, "pattern_description", body.Description)
	if validationErr := validatePatternFields(
		body.Pattern, body.Severity, body.Description,
	); validationErr != "" {
		writeError(w, http.StatusBadRequest, validationErr)
		return
	}
	// A pattern that is itself a key is refused: it would store the key,
	// and it could never match, because the built-in rules remove the key
	// before custom patterns run (owner decision G2).
	if h.patternHoldsKey(body.Pattern) {
		writeError(w, http.StatusBadRequest, "This pattern contains what looks like a key. Write the shape, not the value.")
		return
	}
	// Enforce PROJECT_PATTERN_MAX before insert.
	count, err := h.Store.CountProjectPatterns(r.Context(), authProjectID, detector)
	if err != nil {
		h.Logger.Error("count project_patterns failed",
			"project_id", authProjectID, "detector", detector,
			"error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not check pattern count")
		return
	}
	if count >= projectPatternMax {
		writeError(w, http.StatusTooManyRequests,
			"max patterns per detector reached (200); delete an existing pattern first")
		return
	}
	enabled := true
	if body.Enabled != nil {
		enabled = *body.Enabled
	}
	p := &store.ProjectPattern{
		PatternID:   newPatternID(),
		ProjectID:   authProjectID,
		Detector:    detector,
		Pattern:     body.Pattern,
		Severity:    body.Severity,
		Description: body.Description,
		Enabled:     enabled,
		CreatedBy:   userIDFromContextOrEmpty(r),
		CreatedAt:   time.Now().UTC().Format(time.RFC3339),
		MatchCount:  0,
	}
	if err := h.Store.CreateProjectPattern(r.Context(), p); err != nil {
		h.Logger.Error("create project_pattern failed",
			"project_id", authProjectID, "detector", detector,
			"error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not create pattern")
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

// HandleUpdatePatternConfig overwrites the mutable fields of an
// existing pattern.
//
//	PATCH /me/pattern-config/{detector}/{pattern_id}
//	Body: same as POST (all fields optional in semantics; we
//	      require pattern/severity to remain present for consistency).
//	→ 200 with updated pattern
//	→ 400 on RE2-invalid / missing fields
//	→ 404 pattern not found (or belongs to another project)
func (h *Handlers) HandleUpdatePatternConfig(w http.ResponseWriter, r *http.Request) {
	if !h.requireRole(w, r, "write") {
		return
	}
	if !h.requireMayWeaken(w, r, "Changing a custom pattern") {
		return
	}
	authProjectID, ok := ProjectIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "no project context")
		return
	}
	detector := r.PathValue("detector")
	patternID := r.PathValue("pattern_id")
	if !patternConfigDetectors[detector] {
		writeError(w, http.StatusNotFound,
			"detector must be one of: prompt_injection, data_leakage, sandbox_escape")
		return
	}
	if patternID == "" {
		writeError(w, http.StatusBadRequest, "pattern_id is required")
		return
	}
	var body struct {
		Pattern     string `json:"pattern"`
		Severity    string `json:"severity"`
		Description string `json:"description"`
		Enabled     *bool  `json:"enabled"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	// The description is cleaned before it is checked, so the text
	// stored is the text checked (batch 12 attack review).
	body.Description = h.cleanTypedText(r, authProjectID, "pattern_description", body.Description)
	if validationErr := validatePatternFields(
		body.Pattern, body.Severity, body.Description,
	); validationErr != "" {
		writeError(w, http.StatusBadRequest, validationErr)
		return
	}
	// A pattern that is itself a key is refused: it would store the key,
	// and it could never match, because the built-in rules remove the key
	// before custom patterns run (owner decision G2).
	if h.patternHoldsKey(body.Pattern) {
		writeError(w, http.StatusBadRequest, "This pattern contains what looks like a key. Write the shape, not the value.")
		return
	}
	enabled := true
	if body.Enabled != nil {
		enabled = *body.Enabled
	}
	p := &store.ProjectPattern{
		PatternID:   patternID,
		ProjectID:   authProjectID,
		Detector:    detector,
		Pattern:     body.Pattern,
		Severity:    body.Severity,
		Description: body.Description,
		Enabled:     enabled,
	}
	if err := h.Store.UpdateProjectPattern(r.Context(), p); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "pattern not found")
			return
		}
		h.Logger.Error("update project_pattern failed",
			"project_id", authProjectID, "detector", detector,
			"pattern_id", patternID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not update pattern")
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// HandleDeletePatternConfig removes a pattern row.
//
//	DELETE /me/pattern-config/{detector}/{pattern_id}
//	→ 204 on success
//	→ 404 pattern not found (or belongs to another project)
func (h *Handlers) HandleDeletePatternConfig(w http.ResponseWriter, r *http.Request) {
	if !h.requireRole(w, r, "write") {
		return
	}
	if !h.requireMayWeaken(w, r, "Deleting a custom pattern") {
		return
	}
	authProjectID, ok := ProjectIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "no project context")
		return
	}
	detector := r.PathValue("detector")
	patternID := r.PathValue("pattern_id")
	if !patternConfigDetectors[detector] {
		writeError(w, http.StatusNotFound,
			"detector must be one of: prompt_injection, data_leakage, sandbox_escape")
		return
	}
	if patternID == "" {
		writeError(w, http.StatusBadRequest, "pattern_id is required")
		return
	}
	if err := h.Store.DeleteProjectPattern(
		r.Context(), authProjectID, patternID,
	); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "pattern not found")
			return
		}
		h.Logger.Error("delete project_pattern failed",
			"project_id", authProjectID, "detector", detector,
			"pattern_id", patternID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not delete pattern")
		return
	}
	h.recordAuditEvent(r, AuditPatternDelete, "pattern", patternID,
		map[string]any{"detector": detector})
	w.WriteHeader(http.StatusNoContent)
}

// validatePatternFields runs the shared input validation. Returns
// an empty string when input is valid, or a user-facing error
// message describing the first issue found.
func validatePatternFields(pattern, severity, description string) string {
	if strings.TrimSpace(pattern) == "" {
		return "pattern is required"
	}
	if len(pattern) > projectPatternMaxLen {
		return "pattern is too long (max 1000 chars)"
	}
	if _, err := regexp.Compile(pattern); err != nil {
		return "pattern is not a valid RE2 regex: " + err.Error()
	}
	if !projectPatternSeverities[severity] {
		return "severity must be one of: low, medium, high"
	}
	if len(description) > projectPatternMaxDescLen {
		return "description is too long (max 500 chars)"
	}
	return ""
}

// newPatternID generates a server-side pattern identifier.
func newPatternID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "ppat-" + hex.EncodeToString(b[:])
}

// userIDFromContextOrEmpty returns the caller's user_id if the
// request context carries one (session-based auth), or empty
// string for API-key callers. The CreatedBy column is best-effort
// audit metadata, not a security boundary.
func userIDFromContextOrEmpty(r *http.Request) string {
	if uid, ok := UserIDFromContext(r.Context()); ok {
		return uid
	}
	return ""
}

// patternHoldsKey reports whether a custom pattern contains a key: in its
// text as written, or in the literal text it spells, so a key written
// with a one-letter class, a group or an escape ("gh[p]_...",
// "(?:ghp)_...", "\\x67hp_...") is found too (batch 12 attack review).
// Every part of the pattern that is not a literal (a class, a wildcard)
// breaks the spelled text, so a shape such as "ghp_[A-Za-z0-9]{36}" holds
// no key and is accepted.
func (h *Handlers) patternHoldsKey(pattern string) bool {
	if h.DLPScanner == nil {
		return false
	}
	if _, hits := h.DLPScanner.ScanAndRedactDecoded(pattern); len(hits) > 0 {
		return true
	}
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return false
	}
	for _, text := range spellLiterals(re.Simplify()) {
		if _, hits := h.DLPScanner.ScanAndRedactDecoded(text); len(hits) > 0 {
			return true
		}
	}
	return false
}

// spellLimit caps how many spellings one pattern is read as.
const spellLimit = 256

// spellLiterals returns the literal texts a parsed pattern spells, one for
// each choice of alternation branches (at most spellLimit), with a NUL
// wherever the pattern allows more than one character.
func spellLiterals(re *syntax.Regexp) []string {
	switch re.Op {
	case syntax.OpLiteral:
		lit := string(re.Rune)
		if re.Flags&syntax.FoldCase != 0 {
			// Case-insensitive: the key may be written in any case.
			return []string{lit, strings.ToLower(lit), strings.ToUpper(lit)}
		}
		return []string{lit}
	case syntax.OpCharClass:
		// A class of one character, or one letter in either case, is
		// that character.
		if len(re.Rune) == 2 && re.Rune[0] == re.Rune[1] {
			return []string{string(re.Rune[0])}
		}
		if len(re.Rune) == 4 && re.Rune[0] == re.Rune[1] && re.Rune[2] == re.Rune[3] &&
			unicode.SimpleFold(re.Rune[0]) == re.Rune[2] {
			return []string{string(re.Rune[2])}
		}
		return []string{"\x00"}
	case syntax.OpConcat:
		out := []string{""}
		for _, sub := range re.Sub {
			parts := spellLiterals(sub)
			var next []string
			for _, head := range out {
				for _, tail := range parts {
					if len(next) < spellLimit {
						next = append(next, head+tail)
					}
				}
			}
			out = next
		}
		return out
	case syntax.OpCapture:
		return spellLiterals(re.Sub[0])
	case syntax.OpAlternate:
		var out []string
		for _, sub := range re.Sub {
			for _, t := range spellLiterals(sub) {
				if len(out) < spellLimit {
					out = append(out, t)
				}
			}
		}
		return out
	case syntax.OpStar, syntax.OpPlus, syntax.OpQuest, syntax.OpRepeat:
		// A repeated part is read once, set apart, since it may appear
		// any number of times.
		var out []string
		for _, t := range spellLiterals(re.Sub[0]) {
			out = append(out, "\x00"+t+"\x00")
		}
		return out
	case syntax.OpEmptyMatch, syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText,
		syntax.OpEndText, syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		return []string{""}
	}
	return []string{"\x00"}
}
