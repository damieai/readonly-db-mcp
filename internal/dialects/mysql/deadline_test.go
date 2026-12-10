package mysql

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/your-org/readonly-db-mcp/internal/core"
)

// nearDefaultBudget matches a limit taken from testTarget's one-second
// default timeout, and nothing a 99 ms request could have left behind.
const nearDefaultBudget = `(1000|9[0-9][0-9])`

// hintedCatalogSQL returns a pattern for a fixed catalog statement that
// carries the per-statement deadline hint directly after its SELECT keyword.
func hintedCatalogSQL(statement string) string {
	rest, ok := strings.CutPrefix(statement, "SELECT ")
	if !ok {
		panic("catalog statement must start with SELECT")
	}
	return `^SELECT /\*\+ MAX_EXECUTION_TIME\(` + nearDefaultBudget + `\) \*/ ` + regexp.QuoteMeta(rest) + `$`
}

// A pooled session keeps the previous request's max_execution_time and nothing
// resets it on release, so every statement must state its own limit. sqlmock
// checks the exact statement order, which also proves no reset is sent.
func TestEveryStatementStatesItsOwnDeadline(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1) // every request below reuses the same session
	target := testTarget(db)

	// A 99 ms caller budget is shorter than the configured one-second default.
	mock.ExpectBegin()
	mock.ExpectExec("^SET SESSION max_execution_time = [1-9][0-9]?$").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("^SELECT 1").WillReturnRows(sqlmock.NewRows([]string{"one"}).AddRow(1))
	mock.ExpectRollback()
	short, cancel := context.WithTimeout(context.Background(), 99*time.Millisecond)
	defer cancel()
	if _, err := target.Query(short, core.QueryRequest{SQL: "SELECT 1"}); err != nil {
		t.Fatal(err)
	}

	// The next request on that session must not inherit the 99 ms limit.
	mock.ExpectBegin()
	mock.ExpectExec("^SET SESSION max_execution_time = " + nearDefaultBudget + "$").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("^SELECT 2").WillReturnRows(sqlmock.NewRows([]string{"two"}).AddRow(2))
	mock.ExpectRollback()
	if _, err := target.Query(context.Background(), core.QueryRequest{SQL: "SELECT 2"}); err != nil {
		t.Fatal(err)
	}

	// Catalog reads carry their limit inside the statement: no extra round trip.
	mock.ExpectQuery(hintedCatalogSQL("SELECT TABLE_SCHEMA, TABLE_NAME, TABLE_TYPE FROM information_schema.TABLES "+
		"WHERE TABLE_SCHEMA IN (?) AND TABLE_NAME LIKE ? ESCAPE '\\\\' ORDER BY TABLE_SCHEMA, TABLE_NAME LIMIT 2000")).
		WithArgs("inventory", "it%").
		WillReturnRows(sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "TABLE_TYPE"}).AddRow("inventory", "items", "BASE TABLE"))
	if _, err := target.ListTables(context.Background(), "it%", false); err != nil {
		t.Fatal(err)
	}

	hint := `/\*\+ MAX_EXECUTION_TIME\(` + nearDefaultBudget + `\) \*/`
	mock.ExpectQuery("^SELECT "+hint+" COLUMN_NAME, .* FROM information_schema.COLUMNS ").WithArgs("inventory", "items").WillReturnRows(
		sqlmock.NewRows([]string{"COLUMN_NAME", "DATA_TYPE", "COLUMN_TYPE", "IS_NULLABLE", "COLUMN_DEFAULT", "COLUMN_KEY", "EXTRA", "COLUMN_COMMENT"}).
			AddRow("id", "bigint", "bigint", "NO", nil, "PRI", "", ""))
	mock.ExpectQuery("^SELECT "+hint+" INDEX_NAME, .* FROM information_schema.STATISTICS ").WithArgs("inventory", "items").WillReturnRows(
		sqlmock.NewRows([]string{"INDEX_NAME", "NON_UNIQUE", "COLUMN_NAME"}).AddRow("PRIMARY", 0, "id"))
	// The hint belongs to the statement's top-level SELECT, after the WITH clause.
	mock.ExpectQuery(`^WITH readable AS \(.*\) SELECT `+hint+` k\.TABLE_SCHEMA, .* FROM information_schema.KEY_COLUMN_USAGE k `).
		WithArgs("inventory", "items", "inventory", "items").WillReturnRows(
		sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "CONSTRAINT_NAME", "TABLE_SCHEMA", "TABLE_NAME", "ORDINAL_POSITION", "COLUMN_NAME", "REFERENCED_COLUMN_NAME"}))
	description, err := target.DescribeTable(context.Background(), "inventory", "items", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(description.Columns) != 1 || len(description.Indexes) != 1 {
		t.Fatalf("unexpected description: %#v", description)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if open := db.Stats().OpenConnections; open != 1 {
		t.Fatalf("expected the single session to return to the pool, open=%d", open)
	}
}

// Without a deadline the server limit would be zero, which MySQL reads as
// unlimited; both forms must refuse instead.
func TestStatementDeadlineFailsClosedWithoutBudget(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	for name, ctx := range map[string]context.Context{"expired": expired, "no deadline": context.Background()} {
		if err := setStatementDeadline(ctx, db); err == nil {
			t.Fatalf("%s: session deadline was sent without a budget", name)
		}
		if hint, err := catalogDeadlineHint(ctx); err == nil {
			t.Fatalf("%s: produced hint %q without a budget", name, hint)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	bounded, stop := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer stop()
	hint, err := catalogDeadlineHint(bounded)
	if err != nil || !regexp.MustCompile(`^/\*\+ MAX_EXECUTION_TIME\(1[0-9]{3}\) \*/$`).MatchString(hint) {
		t.Fatalf("hint=%q err=%v", hint, err)
	}
}
