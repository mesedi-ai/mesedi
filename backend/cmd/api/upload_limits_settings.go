package main

import (
	"log/slog"
	"os"
	"strings"

	"mesedi/backend/internal/api"
)

// applyUploadMemoryLimits reads the operator settings that keep one
// project's uploads from taking the server's memory
// (internal/api/upload_memory_limits.go, memory_budget.go and
// run_size_limit.go). Unset: the defaults (an 8 MB ceiling, 4 requests
// waiting beyond a project's lanes, a 256 MB budget, half of it per
// project while another asks, work still holding memory cut off after 5 seconds when
// a run is checked alone, no run size limit, no smaller limit for bodies
// that are not event uploads); an unreadable value keeps the default and
// says so. The one exception is the limit for bodies that are not event
// uploads: with a value that cannot be read the server has not started
// (settings_read_or_stop.go), so here such a value sets nothing.
func applyUploadMemoryLimits(logger *slog.Logger) {
	if raw := strings.TrimSpace(os.Getenv(api.BodyCeilingEnv())); raw != "" {
		if mb, err := api.ParseOperatorMB(raw); err != nil {
			logger.Warn("size ceiling setting is not valid; the default stays",
				"env", api.BodyCeilingEnv(), "value", raw, "error", err.Error())
		} else {
			api.SetBodyCeilingMB(mb)
			logger.Info("size ceiling set", "mb", mb)
		}
	}
	if raw := strings.TrimSpace(os.Getenv(api.UploadQueueEnv())); raw != "" {
		if n, err := api.ParseUploadQueue(raw); err != nil {
			logger.Warn("upload queue setting is not valid; the default stays",
				"env", api.UploadQueueEnv(), "value", raw, "error", err.Error())
		} else {
			api.SetUploadQueue(n)
			logger.Info("upload queue set", "beyond_lanes", n)
		}
	}
	if raw := strings.TrimSpace(os.Getenv(api.UploadMemoryEnv())); raw != "" {
		if mb, err := api.ParseOperatorMB(raw); err != nil {
			logger.Warn("upload memory budget setting is not valid; the default stays",
				"env", api.UploadMemoryEnv(), "value", raw, "error", err.Error())
		} else {
			api.SetUploadMemoryMB(mb)
			logger.Info("upload memory budget set", "mb", mb)
		}
	}
	if raw := strings.TrimSpace(os.Getenv(api.UploadMemoryShareEnv())); raw != "" {
		if pct, err := api.ParseUploadMemoryShare(raw); err != nil {
			logger.Warn("memory share setting is not valid; the default stays",
				"env", api.UploadMemoryShareEnv(), "value", raw, "error", err.Error())
		} else {
			api.SetUploadMemoryShare(pct)
			logger.Info("memory share set", "percent", pct)
		}
	}
	switch raw := strings.TrimSpace(os.Getenv(api.UploadMemoryWaitForAllEnv())); raw {
	case "":
	case "1":
		api.SetUploadMemoryWaitForAll(true)
		logger.Info("a run checked alone waits for all work in progress; none is cut off")
	default:
		logger.Warn("wait-for-all setting is not valid; work still holding memory 5 seconds in is cut off as by default",
			"env", api.UploadMemoryWaitForAllEnv(), "value", raw, "want", "1 or unset")
	}
	if raw := strings.TrimSpace(os.Getenv(api.MaxRunEnv())); raw != "" {
		if mb, err := api.ParseOperatorMB(raw); err != nil {
			logger.Warn("run size limit setting is not valid; none is set",
				"env", api.MaxRunEnv(), "value", raw, "error", err.Error())
		} else {
			api.SetMaxRunMB(mb)
			logger.Info("run size limit set", "mb", mb)
		}
	}
	if raw := strings.TrimSpace(os.Getenv(api.MaxRecordBodyEnv())); raw != "" {
		if mb, err := api.ParseOperatorMB(raw); err == nil {
			api.SetMaxRecordBodyMB(mb)
			logger.Info("size limit for bodies that are not event uploads set", "mb", mb)
		}
	}
}
