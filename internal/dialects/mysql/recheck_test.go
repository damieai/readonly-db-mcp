package mysql

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/your-org/readonly-db-mcp/internal/admission"
	"github.com/your-org/readonly-db-mcp/internal/core"
)

func recheckTarget(t *testing.T) (*Target, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	mock.MatchExpectationsInOrder(false)
	target := testTarget(db)
	target.admission = admission.New(admission.Config{Global: 4, PerTarget: 4, MaxQueued: 10, QueueTimeout: time.Second, BatchMax: 1, MaintenanceMax: 1})
	target.limits.DefaultTimeout = 10 * time.Second
	target.limits.MaxTimeout = 10 * time.Second
	target.config.MySQL.PrivilegeRecheck = time.Hour
	target.verifiedAt.Store(time.Now().UnixNano())
	return target, mock
}

func expectRecheck(mock sqlmock.Sqlmock, grants ...string) {
	mock.ExpectExec("^SET SESSION max_execution_time = ").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("^SELECT CURRENT_USER").WillReturnRows(
		sqlmock.NewRows([]string{"user", "database", "version", "read_only", "super_read_only"}).AddRow("reader@%", "inventory", "8.0.46", 0, 0))
	rows := sqlmock.NewRows([]string{"grant"})
	for _, grant := range grants {
		rows.AddRow(grant)
	}
	mock.ExpectQuery("^SHOW GRANTS").WillReturnRows(rows)
}

func expectRead(mock sqlmock.Sqlmock, statement string, delay time.Duration) {
	mock.ExpectBegin()
	mock.ExpectExec("^SET SESSION max_execution_time = ").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(statement).WillDelayFor(delay).WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(1))
	mock.ExpectRollback()
}

// A privilege recheck used to take a target-wide writer lock. It then waited
// for the longest running read, stalled every new request behind itself, and
// expired its own deadline, which marked the target unhealthy for a whole
// recheck interval.
func TestPrivilegeRecheckDoesNotWaitForRunningQueries(t *testing.T) {
	target, mock := recheckTarget(t)
	// The check's deadline is far shorter than the read it runs beside.
	target.config.Connection.ConnectTimeout = 250 * time.Millisecond
	const slowRead = 1500 * time.Millisecond
	expectRead(mock, "^SELECT 1 AS slow", slowRead)
	expectRecheck(mock, "GRANT USAGE ON *.* TO `reader`@`%`", "GRANT SELECT ON `inventory`.* TO `reader`@`%`")
	expectRead(mock, "^SELECT 1 AS fast", 0)

	started := time.Now()
	slowDone := make(chan error, 1)
	go func() {
		_, err := target.Query(context.Background(), core.QueryRequest{SQL: "SELECT 1 AS slow"})
		slowDone <- err
	}()
	for target.db.Stats().InUse == 0 {
		if time.Since(started) > 5*time.Second {
			t.Fatal("slow read never started")
		}
		time.Sleep(time.Millisecond)
	}

	before := target.verifiedAt.Load()
	target.recheckPrivileges(context.Background())
	if !target.healthy.Load() || target.verifiedAt.Load() == before {
		t.Fatal("recheck beside a running read did not complete as healthy")
	}

	fast, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if _, err := target.Query(fast, core.QueryRequest{SQL: "SELECT 1 AS fast"}); err != nil {
		t.Fatalf("new request beside a running read and a recheck: %v", err)
	}
	select {
	case err := <-slowDone:
		t.Fatalf("slow read ended before the recheck and the new request (err=%v); the test proved nothing", err)
	default:
	}
	if elapsed := time.Since(started); elapsed >= slowRead {
		t.Fatalf("recheck and new request took %s, as long as the running read", elapsed)
	}
	if err := <-slowDone; err != nil {
		t.Fatalf("slow read: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Dropping the lock must not weaken the check: a failed one still closes the
// target to new requests at once, and a later clean one reopens it.
func TestPrivilegeRecheckFailsClosed(t *testing.T) {
	const unhealthy = "MySQL target privilege attestation is unhealthy or stale"
	for name, arrange := range map[string]func(sqlmock.Sqlmock){
		"widened grants": func(mock sqlmock.Sqlmock) {
			expectRecheck(mock, "GRANT SELECT, UPDATE ON `inventory`.* TO `reader`@`%`")
		},
		"unreadable grants": func(mock sqlmock.Sqlmock) {
			mock.ExpectExec("^SET SESSION max_execution_time = ").WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectQuery("^SELECT CURRENT_USER").WillReturnError(errors.New("connection lost"))
		},
		"deadline not set": func(mock sqlmock.Sqlmock) {
			mock.ExpectExec("^SET SESSION max_execution_time = ").WillReturnError(errors.New("connection lost"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			target, mock := recheckTarget(t)
			target.config.Connection.ConnectTimeout = time.Second
			arrange(mock)
			target.recheckPrivileges(context.Background())
			if target.healthy.Load() {
				t.Fatal("target stayed healthy after a failed recheck")
			}
			if _, err := target.Query(context.Background(), core.QueryRequest{SQL: "SELECT 1"}); err == nil || err.Error() != unhealthy {
				t.Fatalf("request after a failed recheck: %v", err)
			}
			if _, err := target.ListTables(context.Background(), "", false); err == nil || err.Error() != unhealthy {
				t.Fatalf("metadata request after a failed recheck: %v", err)
			}

			expectRecheck(mock, "GRANT SELECT ON `inventory`.* TO `reader`@`%`")
			expectRead(mock, "^SELECT 1", 0)
			target.recheckPrivileges(context.Background())
			if _, err := target.Query(context.Background(), core.QueryRequest{SQL: "SELECT 1"}); err != nil {
				t.Fatalf("request after a clean recheck: %v", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
