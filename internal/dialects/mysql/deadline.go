package mysql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strconv"
	"time"
)

// Pin the session so the native timer bounds an executing SELECT even if the
// driver's socket closes on cancellation. Restore the configured default before
// pool reuse; discard the physical connection if its state cannot be restored.
func (t *Target) timedSession(ctx context.Context) (*sql.Conn, func(), error) {
	conn, err := t.db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	release := func() {
		resetCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := conn.ExecContext(resetCtx, "SET SESSION max_execution_time = "+strconv.FormatInt(t.limits.MaxTimeout.Milliseconds(), 10)); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		_ = conn.Close()
	}
	return conn, release, nil
}

func setStatementDeadline(ctx context.Context, tx *sql.Tx) error {
	deadline, _ := ctx.Deadline() // all public query paths establish a request deadline
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return context.DeadlineExceeded
	}
	// MySQL interprets zero as unlimited.
	ms := max(int64(1), remaining.Milliseconds())
	_, err := tx.ExecContext(ctx, "SET SESSION max_execution_time = "+strconv.FormatInt(ms, 10))
	return err
}
