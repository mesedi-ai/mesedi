package store

import "log/slog"

// OpenOptions says what the store needs to know about the server when
// it opens the database. The zero value is a server that takes
// payments, which is how the store has always behaved.
type OpenOptions struct {
	// NoPayments is true on a server that takes no payments: one
	// without all three Stripe settings, the same rule the API uses to
	// turn plan limits off. Such a server has no plans, so the
	// migrations that only cut free-plan retention to the old plan caps
	// are recorded as applied without running. Running them would set a
	// project kept indefinitely to a few days, and the retention
	// scheduler would then delete every older run.
	NoPayments bool
}

// planRetentionCuts are the migrations whose only work is lowering the
// retention of free-plan projects to that plan's cap. Each one holds
// the same two statements in both dialects: an UPDATE of
// projects.retention_days for tier 'hobby', and its own
// schema_migrations row.
var planRetentionCuts = map[int]bool{
	20: true, // free-plan retention to 15 days
	54: true, // free-plan retention to 7 days
}

// skipsPlanRetentionCut reports whether this server records the given
// migration as applied without running it, and logs that it did.
func skipsPlanRetentionCut(opts OpenOptions, version int, file string, logger *slog.Logger) bool {
	if !opts.NoPayments || !planRetentionCuts[version] {
		return false
	}
	logger.Info("migration recorded without running: this server takes no payments, so free-plan retention is not cut",
		"migration_version", version, "file", file)
	return true
}
