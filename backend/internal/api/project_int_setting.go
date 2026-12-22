package api

import (
	"context"
	"log/slog"

	"mesedi/backend/internal/store"
)

// projectIntSetting reads one whole-number setting of the requests
// group for a project. No project, no store, a read error or a stored
// value that no longer parses all give def; the last two are logged.
func projectIntSetting(ctx context.Context, st store.Store, logger *slog.Logger, projectID, key string, def int) int {
	if projectID == "" || st == nil {
		return def
	}
	spec, ok := LookupDetectorThresholdSpec(requestBodyLimitGroup, key)
	if !ok {
		return def
	}
	rows, err := st.ListProjectDetectorThresholds(ctx, projectID, requestBodyLimitGroup)
	if err != nil {
		if logger != nil {
			logger.Warn("project setting read failed; using the default",
				"project_id", projectID, "setting", requestBodyLimitGroup+"."+key, "error", err.Error())
		}
		return def
	}
	for _, row := range rows {
		if row.ThresholdKey != key {
			continue
		}
		v, perr := spec.Parse(row.ValueJSON, "")
		if perr != nil {
			if logger != nil {
				logger.Warn("stored project setting is not valid; using the default",
					"project_id", projectID, "setting", requestBodyLimitGroup+"."+key, "error", perr.Error())
			}
			return def
		}
		if n, isInt := v.(int); isInt {
			return n
		}
	}
	return def
}
