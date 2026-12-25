package store

// What the tool checks at a run's end read (internal/api/tool_checks.go).
//
// A read made for one tool name walks the project's tool calls, so
// reading again for every name a run used costs names times calls. Each
// kind of history is therefore read once for the whole run, whatever the
// number of names: the first-seen rows of the run's tools
// (ToolFirstSeenOfRun), their pins (ToolContractPinsOfRun), and the
// calls the checks compare (EachToolCallOfRunTools). All three find the
// run's tools themselves, so no list of names is sent to the database.

import (
	"context"
	"database/sql"
)

// ToolCheckCall is one stored tool call as the tool checks read it.
type ToolCheckCall struct {
	// ToolName is the tool, an MCP call as "server/method".
	ToolName string
	// ExecutionID is the run the call belongs to, Own whether that is
	// the run being checked.
	ExecutionID string
	Own         bool
	// Failed is true for a call saved as failed.
	Failed bool
	// Sequence is the call's place in its run.
	Sequence int64
	// Description, SchemaHash and ReturnValue are what the call
	// carried, empty where it carried none.
	Description string
	SchemaHash  string
	ReturnValue []byte
}

// ToolCheckCallFunc receives one call. The call is only valid until the
// function returns. An error stops the read and is returned by it.
type ToolCheckCallFunc func(call *ToolCheckCall) error

// toolCheckCallScanner is the part of *sql.Rows a read of calls needs.
type toolCheckCallScanner interface {
	Next() bool
	Scan(dest ...any) error // any: the columns' destinations
	Err() error
}

// eachToolCheckCall hands each row of a calls read to each, one at a
// time, so the read never holds more than one call.
func eachToolCheckCall(ctx context.Context, rows toolCheckCallScanner, each ToolCheckCallFunc) error {
	var call ToolCheckCall
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var tool, description, schemaHash, returned sql.NullString
		if err := rows.Scan(&tool, &call.ExecutionID, &call.Own, &call.Failed, &call.Sequence,
			&description, &schemaHash, &returned); err != nil {
			return err
		}
		call.ToolName = tool.String
		call.Description = description.String
		call.SchemaHash = schemaHash.String
		call.ReturnValue = []byte(returned.String)
		if err := each(&call); err != nil {
			return err
		}
	}
	return rows.Err()
}
