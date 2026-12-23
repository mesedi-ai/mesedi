package api

// GET /executions/{id}/export: the single-run file (attest.RunExport).
//
// One agent run's reports as stored, their chain records as received,
// the run's recorded chain verdict and the project's signing keys, so
// mesedi-verify can check the run against the hourly export without
// trusting Mesedi (owner decision, 17 November 2026). Same project
// scoping and not-found answer as GET /executions/{id}.

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/mesedi-ai/mesedi/backend/attest"
	"mesedi/backend/internal/store"
)

// The file is written piece by piece, runExportPage events at a time, so
// the server holds one page of the run's reports rather than all of them
// (owner decision of 21 December 2026, "Count, stream, one at a
// time"). The bytes are the same as encoding the whole
// attest.RunExport at once, with the reports in sequence order and
// reports that share a sequence in event id order, the same on both
// databases; TestTheStreamedRunExportMatchesTheWholeFile holds that.
// The file order does not change what it proves: the run's digest puts
// the reports in its own canonical order (attest/digest.go).
//
// One member is not in attest.RunExport. A run whose end-of-run checks
// are known not to have finished (run_checks.go) carries, as the last
// member of the file, after every member of attest.RunExport:
//
//	"checks": {"finished": false, "waiting": true, "stopped": false}
//
// with the meaning and the values the run's detail gives under the
// same name, from the same reading (runChecksViewFor): waiting when the
// checks are still to be run, stopped when they were started as often
// as they may be. Every other run's file has no such member and is
// byte for byte the encoding of attest.RunExport: a run still open, a
// run whose checks finished, and a run that ended before the server
// recorded this. The member is last so that every byte before it is
// what the file would hold without it, and a reader of attest.RunExport
// passes over it: it proves nothing and no check reads it.
//
// Memory charged before the first byte is sent: the run's n largest
// payloads, n a page, times runExportPageFactor, plus runExportPerEvent
// for each report (its id and chain record, held for the whole file).
// Measured on 21 December 2026: a run of 600 signed reports of 30 KB
// (pages of 0.98 MB) peaked at 10.1 MB, where reading it whole had taken
// 136 MB; a run of 20,000 signed reports of 7 bytes, 2,852 bytes each.
const (
	runExportPage       = 32
	runExportPageFactor = 12
	runExportPerEvent   = 4096
)

func (h *Handlers) HandleRunExport(w http.ResponseWriter, r *http.Request) {
	projectID, ok := ProjectIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "no project context")
		return
	}
	executionID := r.PathValue("id")
	exec, err := h.Store.GetExecution(r.Context(), executionID, projectID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && exec.ProjectID != projectID) {
		writeError(w, http.StatusNotFound, "execution not found")
		return
	}
	if err != nil {
		h.Logger.Error("run export: get execution failed", "execution_id", executionID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not read the run")
		return
	}

	// Whether the run's checks are known not to have finished, read
	// before anything is sent: a file that left the member out because
	// the reading failed would say the checks finished.
	var checksMember []byte
	if exec.Status.IsTerminal() {
		view, cerr := h.runChecksViewFor(r.Context(), executionID, projectID)
		if cerr != nil {
			h.Logger.Error("run export: get run checks state failed", "execution_id", executionID, "error", cerr.Error())
			writeError(w, http.StatusInternalServerError, "could not read the run's checks")
			return
		}
		if view.unfinished() {
			if checksMember, cerr = json.Marshal(view); cerr != nil {
				writeError(w, http.StatusInternalServerError, "response encode failed: "+cerr.Error())
				return
			}
		}
	}

	if budgetOn() {
		size, serr := h.Store.RunEventSize(r.Context(), executionID, projectID, false)
		page, perr := h.Store.LargestEventPayloadBytes(r.Context(), executionID, projectID, runExportPage)
		if serr != nil || perr != nil {
			h.Logger.Error("run export: run size read failed", "execution_id", executionID)
			writeError(w, http.StatusInternalServerError, "could not read the run's reports")
			return
		}
		if !holdRequestMemory(w, r, page*runExportPageFactor+size.Events*runExportPerEvent) {
			h.Logger.Warn("run export answered busy: the server's memory budget is in use",
				"execution_id", executionID)
			return
		}
	}

	// The reports as of now: their ids, then the ids the anchored
	// digest covers. A report saved after this is not in the file, as
	// it was not when the whole run was read at once.
	ids, err := h.Store.ListEventIDsForExecution(r.Context(), executionID, projectID, false)
	if err != nil {
		h.Logger.Error("run export: list events failed", "execution_id", executionID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not read the run's reports")
		return
	}
	covered, err := h.Store.ListEventIDsForExecution(r.Context(), executionID, projectID, true)
	if err != nil {
		h.Logger.Error("run export: list anchored events failed", "execution_id", executionID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not read the run's reports")
		return
	}
	// Request-scoped sets: max one entry per report of this one run.
	stored := make(map[string]bool, len(ids))
	for _, id := range ids {
		stored[id] = true
	}
	anchored := make(map[string]bool, len(covered))
	for _, id := range covered {
		anchored[id] = true
	}
	rows, err := h.Store.ListReportChainRows(r.Context(), executionID, projectID)
	if err != nil {
		h.Logger.Error("run export: list chain failed", "execution_id", executionID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not read the run's chain")
		return
	}
	keys, err := h.Store.ListReportSigningKeys(r.Context(), projectID)
	if err != nil {
		h.Logger.Error("run export: list keys failed", "project_id", projectID, "error", err.Error())
		writeError(w, http.StatusInternalServerError, "could not read the signing keys")
		return
	}

	head := attest.RunExport{
		Format:      attest.RunExportFormatV1,
		ProjectID:   projectID,
		ExecutionID: executionID,
		GeneratedAt: time.Now().UTC(),
		ReportChain: make([]attest.RunExportLink, 0, len(rows)),
	}
	for _, row := range rows {
		// A row whose batch was then refused is not part of the record;
		// the completion check ignores it, and so does the file.
		if !stored[row.EventID] {
			continue
		}
		head.ReportChain = append(head.ReportChain, attest.RunExportLink{
			EventID: row.EventID, Prev: row.PrevHash, Hash: row.Hash,
			PayloadSHA256: row.PayloadSHA256, KeyID: row.KeyID, Signature: row.Signature,
		})
	}
	if row, err := h.Store.GetReportChainStatus(r.Context(), executionID, projectID); err == nil {
		head.ReportChainStatus, head.ReportChainDetail = row.Status, row.Detail
		if row.EndHash != "" {
			head.ReportChainEnd = &attest.RunExportEnd{Hash: row.EndHash, KeyID: row.EndKeyID, Signature: row.EndSignature}
		}
	}
	for _, k := range keys {
		head.SigningKeys = append(head.SigningKeys, attest.RunExportKey{
			KeyID: k.KeyID, PublicKey: k.PublicKey, RevokedAt: k.RevokedAt,
		})
	}
	// The file's fields before and after the reports, encoded exactly as
	// encoding the whole RunExport would (field order and omitempty).
	opening, err := json.Marshal(struct {
		Format      string    `json:"format"`
		ProjectID   string    `json:"project_id"`
		ExecutionID string    `json:"execution_id"`
		GeneratedAt time.Time `json:"generated_at"`
	}{head.Format, head.ProjectID, head.ExecutionID, head.GeneratedAt})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "response encode failed: "+err.Error())
		return
	}
	closing, err := json.Marshal(struct {
		ReportChain       []attest.RunExportLink `json:"report_chain"`
		ReportChainStatus string                 `json:"report_chain_status,omitempty"`
		ReportChainDetail string                 `json:"report_chain_detail,omitempty"`
		ReportChainEnd    *attest.RunExportEnd   `json:"report_chain_end,omitempty"`
		SigningKeys       []attest.RunExportKey  `json:"signing_keys,omitempty"`
	}{head.ReportChain, head.ReportChainStatus, head.ReportChainDetail, head.ReportChainEnd, head.SigningKeys})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "response encode failed: "+err.Error())
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	bw := bufio.NewWriterSize(w, 64<<10)
	_, _ = bw.Write(opening[:len(opening)-1])
	_, _ = bw.WriteString(`,"events":[`)
	first := true
	var after store.EventPageCursor
	for {
		page, err := h.Store.ListEventsForExecutionPage(r.Context(), executionID, projectID, after, runExportPage)
		if err != nil {
			// The status is already sent: end the response unfinished,
			// so the reader sees a broken file rather than a short one.
			h.Logger.Error("run export: read a page of reports failed", "execution_id", executionID, "error", err.Error())
			panic(http.ErrAbortHandler)
		}
		for _, e := range page {
			after = store.CursorAfter(e)
			if !stored[e.EventID] {
				continue
			}
			b, err := json.Marshal(attest.RunExportEvent{
				EventID:        e.EventID,
				EventType:      string(e.EventType),
				Sequence:       e.Sequence,
				Timestamp:      e.Timestamp,
				DurationMs:     e.DurationMs,
				PayloadB64:     base64.StdEncoding.EncodeToString(e.Payload),
				AfterAnchoring: !anchored[e.EventID],
			})
			if err != nil {
				h.Logger.Error("run export: encode a report failed", "execution_id", executionID, "error", err.Error())
				panic(http.ErrAbortHandler)
			}
			if !first {
				_ = bw.WriteByte(',')
			}
			first = false
			_, _ = bw.Write(b)
		}
		if len(page) < runExportPage {
			break
		}
	}
	_ = bw.WriteByte(']')
	_ = bw.WriteByte(',')
	// The closing fields without their last brace, then the one member
	// attest.RunExport does not have, when the run carries it.
	_, _ = bw.Write(closing[1 : len(closing)-1])
	if checksMember != nil {
		_, _ = bw.WriteString(`,"checks":`)
		_, _ = bw.Write(checksMember)
	}
	_ = bw.WriteByte('}')
	_ = bw.WriteByte('\n')
	_ = bw.Flush()
}
