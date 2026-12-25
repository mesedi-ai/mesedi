package store

import (
	"reflect"
	"testing"
)

// StoreMethodCount is the number of methods the Store interface requires.
//
// It is asserted rather than merely observed because of a failure mode
// the compiler cannot see. Store is composed of six embedded
// sub-interfaces, and if a method is DROPPED from one of them ,
// during a split, a merge, or a careless edit, nothing breaks. Every
// implementation still has the method, the interface simply stops
// requiring it, the package compiles, and the whole suite passes. A
// requirement disappears in silence.
//
// The opposite mistake is free: a method declared in two embedded
// interfaces is a duplicate-method compile error. So only the dropped
// case needs a guard, and this is it.
//
// WHEN THIS TEST FAILS, DO NOT JUST UPDATE THE NUMBER. Work out which
// method appeared or vanished and whether that was intended. Adding a
// store method should bump this deliberately, in the same commit, as an
// acknowledgement that the persistence contract changed. A number
// updated reflexively to make a test green defeats the entire point of
// having it.
//
// 259 was the count on 2026-09-04, verified against the flat Store
// interface immediately before it was split into sub-interfaces.
// 261 since 2026-09-09: the cost-velocity baseline form added
// EarliestExecutionStart (ExecutionStore) and
// GroupCostVelocityBaseline (DetectionStore), both deliberate.
// 262 since 2026-09-10: definition drift added
// ListToolInputSchemaHashes (DetectionStore), deliberate.
// 267 since 2026-09-15: the egress wave added
// GetEnvironmentDeclarationMode, ListEgressDestinations,
// ListCoordinatingEgressDestinations, GroupEnvironmentMisapprehension
// and GroupCovertCoordination (all DetectionStore), all deliberate.
// 271 since 2026-09-30: approval-time tool contract pins added
// GetToolContractPins, ListToolContractPins, UpsertToolContractPin
// and DeleteToolContractPin (migration 062), all deliberate.
// 290 since 2026-11-17: first-seen tool contracts added
// GetToolFirstSeen, RecordToolFirstSeen, EarliestToolContract,
// LatestToolContractInExecution (migration 066) and GroupNewTool, all
// deliberate. 291 the same day: GroupEffectAliasing for the
// effect_aliasing class, deliberate. 300 the same day: report chaining
// and signing added nine methods (migration 067), deliberate. 301 the
// same day: ListReportChainStatuses for the hourly export, deliberate.
// 302 the same day: ListLLMCallCostsInRange for the daily spend report
// the self-run spend check reads, deliberate. 303 since 2026-11-30:
// ExecutionDigestAlgorithm, so a run's digest is rebuilt with the method
// its hour was anchored with, deliberate. 306 since 2026-12-18: resent
// uploads and the run owner check added SaveEventsSent, SentFingerprints
// and OwnedExecutionIDs (migration 068), all deliberate. 307 the same
// day: EventIDsUsedElsewhere, so an id another project uses refuses one
// event, not an upload, deliberate. 309 the same day: CreateExecutionSent
// and GetRunStart, so a resent run start follows the same rules as a
// resent event (migration 069), deliberate. 310 the same day:
// UnstorableEvents, so an upload refuses every event Postgres cannot keep
// in one pass, deliberate. 312 the same day: RepairEvents and
// RepairRunText, so content Postgres cannot keep is repaired and checked
// rather than refused (owner decision, repair and keep), deliberate.
// 311 since 2026-12-20: EventIDsUsedElsewhere removed, because run and
// event ids are now unique within a project (migration 073) and no id
// is refused for being used by another project, deliberate.
// 313 since 2026-12-21: CreateSessionHandoffCode and
// UseSessionHandoffCode, so the API sets the session cookie for its own
// address alone after a one-time code (migration 074), deliberate.
// 317 the same day: RunReadStore (RunEventSize, LargestEventPayloadBytes,
// ListEventIDsForExecution, ListEventsForExecutionPage), so a read of a
// whole run is charged to the memory budget before it is made and a
// run's export is written piece by piece, deliberate.
// 324 the same day: RunListReadStore (ListExecutionsSize,
// ListExecutionsByFailureGroupSize, ListExecutionsByAPIKeySize,
// ExecutionTopologySize, CostByTenantSize, DeliveriesForWebhookSize,
// ListActiveExecutionIDs), so a read of many run records is charged to
// the memory budget at its measured size before it is made, and the
// budget halt finds runs without loading their text, deliberate.
// 333 the same day: TextListReadStore (APIKeysForProjectSize,
// ProjectWebhooksSize, EnabledProjectWebhooksSize,
// OrganizationInvitesSize, ToolContractPinsSize, AuditEventsByProjectSize,
// FailureGroupsSize, ExecutionDigestsSize, SealedExecutionIDsSize), so
// the other lists of client text with no length limit are charged to
// the memory budget at their measured size before they are read,
// deliberate.
// 334 the same day: RequestLogSize in TextListReadStore, so the request
// log in a compromised key's report is charged the same way, deliberate.
// 340 since 2026-12-22: SaveRunEnd, GetRunChecks, MarkRunChecksFinished,
// ClaimRunChecks, ListRunsAwaitingChecks and CountRunsAwaitingChecks
// (migration 075), so a run's end records whether its checks finished
// and a background pass finishes the ones that were interrupted,
// deliberate.
// 343 the same day: UpsertToolContractPinBy, GetToolContractPinRows and
// ConfirmToolContractPin, so a pin carries who made it and whether a
// signed-in person confirmed it (migration 076), deliberate.
// 344 the same day: ReleaseRunChecks, so the server process running a
// run's checks gives up its lease when they end without finishing
// (migration 077), deliberate.
// 345 since 2026-12-23: CreateEndedExecutionSent, so a run record saved
// already ended is saved together with the checks it is owed (migration
// 079), deliberate.
// 348 since 2026-12-23: KeepRunStop, GetRunStop and
// MarkRunStopDelivered, so a stop is kept on the run until the run
// ends and reaches a listener on any server process (migration 080),
// deliberate.
// 351 since 2026-12-23: GetSessionHandoffCode,
// HoldSessionHandoffCodeForConfirmation and UseSessionHandoffConfirmation
// (migration 081), so the last step of a sign-in can read a code
// before using it and put a browser that did not begin the sign-in on
// a page that asks first, deliberate.
// 354 the same day: ToolFirstSeenOfRun, ToolContractPinsOfRun and
// EachToolCallOfRunTools, so a run end reads each kind of its tools'
// history once however many tools it called, deliberate.
const StoreMethodCount = 354

func TestStoreInterfaceIsComplete(t *testing.T) {
	got := reflect.TypeOf((*Store)(nil)).Elem().NumMethod()
	if got != StoreMethodCount {
		t.Fatalf(
			"Store requires %d methods, expected %d.\n\n"+
				"If you ADDED a store method, bump StoreMethodCount in this file in "+
				"the same commit.\n"+
				"If you did not add one, a method has been dropped from an embedded "+
				"sub-interface. That does not break the build, the implementations "+
				"still have it and the interface just stopped requiring it, so this "+
				"test is the only thing that will tell you.",
			got, StoreMethodCount)
	}
}

// The sub-interfaces must actually be reachable through Store. A file
// that declared one but forgot to embed it would compile, pass the count
// check only by coincidence, and leave its methods unrequired.
func TestStoreEmbedsEverySubInterface(t *testing.T) {
	store := reflect.TypeOf((*Store)(nil)).Elem()

	subs := []struct {
		name string
		typ  reflect.Type
	}{
		{"IdentityStore", reflect.TypeOf((*IdentityStore)(nil)).Elem()},
		{"ProjectStore", reflect.TypeOf((*ProjectStore)(nil)).Elem()},
		{"ExecutionStore", reflect.TypeOf((*ExecutionStore)(nil)).Elem()},
		{"DetectionStore", reflect.TypeOf((*DetectionStore)(nil)).Elem()},
		{"BillingLifecycleStore", reflect.TypeOf((*BillingLifecycleStore)(nil)).Elem()},
		{"CheckpointStore", reflect.TypeOf((*CheckpointStore)(nil)).Elem()},
		{"ExecutionDigestStore", reflect.TypeOf((*ExecutionDigestStore)(nil)).Elem()},
		{"CheckpointTimestampStore", reflect.TypeOf((*CheckpointTimestampStore)(nil)).Elem()},
		{"RunReadStore", reflect.TypeOf((*RunReadStore)(nil)).Elem()},
		{"RunListReadStore", reflect.TypeOf((*RunListReadStore)(nil)).Elem()},
		{"TextListReadStore", reflect.TypeOf((*TextListReadStore)(nil)).Elem()},
	}

	var total int
	for _, s := range subs {
		if !store.Implements(s.typ) {
			t.Errorf("Store does not satisfy %s; it is declared but not embedded, "+
				"so none of its methods are required", s.name)
		}
		if s.typ.NumMethod() == 0 {
			t.Errorf("%s declares no methods, which means its contents were lost", s.name)
		}
		total += s.typ.NumMethod()
	}

	// Every sub-interface method, plus Store's own lifecycle methods
	// (Close, Ping, SchemaStatus), must add up to the whole. A gap here
	// means methods live in a sub-interface that Store does not reach,
	// or in Store directly when they belong in a sub-interface.
	const lifecycleMethods = 3
	if want := total + lifecycleMethods; want != StoreMethodCount {
		t.Errorf("the sub-interfaces contribute %d methods and Store declares %d "+
			"lifecycle methods, totalling %d, but Store requires %d. Some methods "+
			"are unaccounted for",
			total, lifecycleMethods, want, StoreMethodCount)
	}
}
