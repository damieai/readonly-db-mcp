package mysql

import (
	"context"
	"database/sql"
	"strconv"
	"time"
)

type statementRunner interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

type identityReader interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// A pooled session keeps the max_execution_time of its previous request, and
// nothing resets it on release: that reset cost every query a round trip.
// Instead, every statement states its own limit before or as it runs:
//
//   - caller SQL runs in a leased session after setStatementDeadline;
//   - the fixed catalog SELECTs embed catalogDeadlineHint, which takes
//     precedence over the session value without a round trip.
//
// A path that did neither would run under a stale limit of at most the
// largest request timeout, and often fail closed on a shorter one.
func (t *Target) timedSession(ctx context.Context) (*sql.Conn, func(), error) {
	conn, err := t.db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	return conn, func() { _ = conn.Close() }, nil
}

// remainingMilliseconds returns the request budget as a server-side limit.
func remainingMilliseconds(ctx context.Context) (int64, error) {
	deadline, _ := ctx.Deadline() // all public query paths establish a request deadline
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return 0, context.DeadlineExceeded
	}
	// MySQL interprets zero as unlimited.
	return max(int64(1), remaining.Milliseconds()), nil
}

func setStatementDeadline(ctx context.Context, session statementRunner) error {
	ms, err := remainingMilliseconds(ctx)
	if err != nil {
		return err
	}
	_, err = session.ExecContext(ctx, "SET SESSION max_execution_time = "+strconv.FormatInt(ms, 10))
	return err
}

// catalogDeadlineHint returns an optimizer hint that bounds one statement by
// the remaining request budget. It is only ever placed in SQL this package
// owns, directly after the top-level SELECT keyword; MySQL ignores the hint
// anywhere else. The value is an integer computed here, never caller input.
func catalogDeadlineHint(ctx context.Context) (string, error) {
	ms, err := remainingMilliseconds(ctx)
	if err != nil {
		return "", err
	}
	return "/*+ MAX_EXECUTION_TIME(" + strconv.FormatInt(ms, 10) + ") */", nil
}
