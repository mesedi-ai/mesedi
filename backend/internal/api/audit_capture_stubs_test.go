package api

// Stubs for auditCaptureStubStore (audit_capture_test.go), kept here
// because that file is already over the size limit.

import (
	"context"

	"mesedi/backend/internal/store"
)

// The embedded store.Store is nil, so the session methods on the
// Store interface fall through to a nil interface and panic at
// runtime. These stubs return zero-values so the existing handler
// paths (HandleRevokeAPIKey, HandleRemoveMember, HandleSignin) can
// call them without segfaulting in the tests.

func (s *auditCaptureStubStore) CreateSession(_ context.Context, _ *store.Session) error {
	return nil
}

func (s *auditCaptureStubStore) DeleteSessionsByUserID(_ context.Context, _ string) (int, error) {
	return 0, nil
}

// ListProjectDetectorThresholds returns no settings, so every setting
// reads its default.
func (s *auditCaptureStubStore) ListProjectDetectorThresholds(_ context.Context, _, _ string) ([]*store.DetectorThreshold, error) {
	return nil, nil
}
