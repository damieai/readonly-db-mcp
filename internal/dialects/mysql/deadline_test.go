package mysql

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/your-org/readonly-db-mcp/internal/core"
)

func TestNativeSelectDeadlineAndFailedRestore(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	target := testTarget(db)
	mock.ExpectBegin()
	// A 99 ms caller budget is shorter than the configured one-second default.
	mock.ExpectExec("^SET SESSION max_execution_time = [1-9][0-9]?$").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("^SELECT 1").WillReturnRows(sqlmock.NewRows([]string{"one"}).AddRow(1))
	mock.ExpectRollback()
	mock.ExpectExec("^SET SESSION max_execution_time = 2000$").WillReturnError(errors.New("session reset failed"))
	ctx, cancel := context.WithTimeout(context.Background(), 99*time.Millisecond)
	defer cancel()
	if _, err := target.Query(ctx, core.QueryRequest{SQL: "SELECT 1"}); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if db.Stats().OpenConnections != 0 {
		t.Fatal("session with an unconfirmed reset returned to the pool")
	}
}
