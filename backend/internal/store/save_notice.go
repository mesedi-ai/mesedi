package store

// A caller can ask to be told before the store saves anything for it.
//
// BeforeSaving returns a context that carries a function. Every
// statement that changes the database, run on that context or on one
// made from it, calls the function first. When the function returns an
// error the statement is not sent, and the store call returns that
// error.
//
// The API uses it for its memory budget. A request that is stopped to
// free memory is answered 429 with nothing of it saved, so a request
// may be stopped only before its first save, and a request that was
// stopped must not save afterwards (internal/api/memory_budget.go).
//
// Both stores reach the database through savingDB alone, so the rule
// holds for every store method without each one having to remember it:
//
//   - ExecContext and BeginTx count as saving.
//   - QueryContext and QueryRowContext count as saving unless the
//     statement only reads (readsOnly). A few saves are written as
//     UPDATE ... RETURNING and go through them.
//
// The handle underneath (savingDB.DB) is for work that keeps nothing
// and for tests: opening the database and its migrations, which run
// before any request, and the transaction of the index probe, which is
// always rolled back.

import (
	"context"
	"database/sql"
	"regexp"
	"strings"
)

type beforeSavingKey struct{}

// BeforeSaving returns a context on which every save calls notice
// first. A notice already on ctx is kept and called after this one, and
// the first error ends the calls.
func BeforeSaving(ctx context.Context, notice func() error) context.Context {
	if earlier, ok := ctx.Value(beforeSavingKey{}).(func() error); ok {
		inner := notice
		notice = func() error {
			if err := inner(); err != nil {
				return err
			}
			return earlier()
		}
	}
	return context.WithValue(ctx, beforeSavingKey{}, notice)
}

// noticeSaving calls the notice on ctx, when there is one.
func noticeSaving(ctx context.Context) error {
	if notice, ok := ctx.Value(beforeSavingKey{}).(func() error); ok {
		return notice()
	}
	return nil
}

// savingDB is the database handle of both stores. Its methods are
// those of *sql.DB; the ones that can change the database give the
// notice first.
type savingDB struct{ *sql.DB }

func (d savingDB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) { // any: the statement's arguments, as *sql.DB takes them
	if err := noticeSaving(ctx); err != nil {
		return nil, err
	}
	return d.DB.ExecContext(ctx, query, args...)
}

func (d savingDB) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if err := noticeSaving(ctx); err != nil {
		return nil, err
	}
	return d.DB.BeginTx(ctx, opts)
}

func (d savingDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) { // any: the statement's arguments, as *sql.DB takes them
	if !readsOnly(query) {
		if err := noticeSaving(ctx); err != nil {
			return nil, err
		}
	}
	return d.DB.QueryContext(ctx, query, args...)
}

// QueryRowContext cannot return an error of its own: *sql.Row carries
// one, and only database/sql can make a Row. So a refused save is run
// on a context that has already ended, which database/sql answers with
// that context's error before it sends anything.
func (d savingDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row { // any: the statement's arguments, as *sql.DB takes them
	if !readsOnly(query) {
		if err := noticeSaving(ctx); err != nil {
			ended, cancel := context.WithCancelCause(ctx)
			cancel(err)
			return d.DB.QueryRowContext(ended, query, args...)
		}
	}
	return d.DB.QueryRowContext(ctx, query, args...)
}

// changesData finds, in a statement that begins with WITH, a part that
// changes the database.
var changesData = regexp.MustCompile(`(?i)\b(INSERT|UPDATE|DELETE|MERGE)\b|\bREPLACE\s+INTO\b`)

// readsOnly reports whether a statement only reads. It errs towards
// "saves": a statement counts as reading only when its first word is
// one that cannot change a table, or it begins with WITH and no part of
// it changes one. Anything else, a word this does not know included,
// counts as a save.
func readsOnly(query string) bool {
	q := strings.TrimLeft(query, " \t\r\n(")
	word := q
	if i := strings.IndexAny(q, " \t\r\n("); i >= 0 {
		word = q[:i]
	}
	switch strings.ToUpper(word) {
	case "SELECT", "VALUES":
		return true
	case "WITH":
		return !changesData.MatchString(q)
	}
	return false
}
