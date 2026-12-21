package main

import (
	"log/slog"
	"os"
	"strings"

	"mesedi/backend/internal/api"
)

// applyUploadMemoryLimits reads the operator settings that keep one
// project's uploads from taking the server's memory
// (internal/api/upload_memory_limits.go). Unset: the defaults (an 8 MB
// ceiling, 4 uploads waiting beyond a project's lanes, a 256 MB
// budget); an unreadable value keeps the default and says so.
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
}
