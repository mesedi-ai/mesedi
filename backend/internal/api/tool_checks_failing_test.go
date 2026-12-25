package api

// A store whose reads for the tool checks a test can make fail, one
// kind of read at a time.

import (
	"context"
	"errors"
	"sync"

	"mesedi/backend/internal/store"
)

// The reads and writes of the tool checks a scenario can fail.
const (
	failNames       = "the run's tool names"
	failFirstSeen   = "the first-seen rows"
	failEarliest    = "the oldest calls of a tool"
	failRecord      = "saving a first-seen row"
	failPins        = "the pins"
	failPinMakers   = "who made each pin"
	failRequirement = "the confirmation requirement"
	failDescription = "the descriptions of calls"
	failSchema      = "the declared schemas of calls"
	failReturns     = "the returns of calls"
	failLatest      = "the run's own last call"
	failGrouping    = "saving a finding"
	failNotice      = "saving a new tool notice"
	failSizeCap     = "the return size cap"
)

var errToolChecksRead = errors.New("the test's store failed this call")

type failingToolReads struct {
	store.Store
	mu      sync.Mutex
	failing map[string]bool // max: one entry per kind of read above
}

func (s *failingToolReads) fails(kind string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failing[kind] {
		return errToolChecksRead
	}
	return nil
}

// fail makes every later read of that kind fail.
func (g *toolChecksRig) fail(kind string) {
	g.reads.mu.Lock()
	defer g.reads.mu.Unlock()
	g.reads.failing[kind] = true
}

func (s *failingToolReads) ListToolNamesInExecution(ctx context.Context, executionID, projectID string) ([]string, error) {
	if err := s.fails(failNames); err != nil {
		return nil, err
	}
	return s.Store.ListToolNamesInExecution(ctx, executionID, projectID)
}

func (s *failingToolReads) ToolFirstSeenOfRun(ctx context.Context, executionID, projectID string) (map[string]map[string]string, error) {
	if err := s.fails(failFirstSeen); err != nil {
		return nil, err
	}
	return s.Store.ToolFirstSeenOfRun(ctx, executionID, projectID)
}

// The pins and who made each come in one read, so either kind fails it.
func (s *failingToolReads) ToolContractPinsOfRun(ctx context.Context, executionID, projectID string) ([]*store.ToolContractPin, error) {
	for _, kind := range []string{failPins, failPinMakers} {
		if err := s.fails(kind); err != nil {
			return nil, err
		}
	}
	return s.Store.ToolContractPinsOfRun(ctx, executionID, projectID)
}

// The calls the checks compare come in one read: the oldest calls of a
// tool, the descriptions, the declared schemas, the returns and the
// run's own calls. Any of those kinds fails it.
func (s *failingToolReads) EachToolCallOfRunTools(ctx context.Context, executionID, projectID string, recent int, each store.ToolCheckCallFunc) error {
	for _, kind := range []string{failEarliest, failDescription, failSchema, failReturns, failLatest} {
		if err := s.fails(kind); err != nil {
			return err
		}
	}
	return s.Store.EachToolCallOfRunTools(ctx, executionID, projectID, recent, each)
}

func (s *failingToolReads) RecordToolFirstSeen(ctx context.Context, projectID, toolName, kind, hash, executionID string) (bool, error) {
	if err := s.fails(failRecord); err != nil {
		return false, err
	}
	return s.Store.RecordToolFirstSeen(ctx, projectID, toolName, kind, hash, executionID)
}

func (s *failingToolReads) GetProjectDetectorThreshold(ctx context.Context, projectID, detector, key string) (*store.DetectorThreshold, error) {
	if detector == apiKeysSettingGroup && key == apiKeysPinLockKey {
		if err := s.fails(failRequirement); err != nil {
			return nil, err
		}
	}
	return s.Store.GetProjectDetectorThreshold(ctx, projectID, detector, key)
}

func (s *failingToolReads) GroupToolSchemaDrift(ctx context.Context, executionID, projectID, signature string) (bool, error) {
	if err := s.fails(failGrouping); err != nil {
		return false, err
	}
	return s.Store.GroupToolSchemaDrift(ctx, executionID, projectID, signature)
}

func (s *failingToolReads) GroupNewTool(ctx context.Context, executionID, projectID, signature string) (bool, error) {
	if err := s.fails(failNotice); err != nil {
		return false, err
	}
	return s.Store.GroupNewTool(ctx, executionID, projectID, signature)
}

func (s *failingToolReads) GetProjectToolReturnValueMaxBytes(ctx context.Context, projectID string) (int, error) {
	if err := s.fails(failSizeCap); err != nil {
		return 0, err
	}
	return s.Store.GetProjectToolReturnValueMaxBytes(ctx, projectID)
}
