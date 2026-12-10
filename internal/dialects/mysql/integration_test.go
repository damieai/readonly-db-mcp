package mysql

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/your-org/readonly-db-mcp/internal/core"
)

// TestMySQLReadOnlyIntegration runs only when a disposable MySQL 8 SELECT-only
// account is supplied. The DSN is never included in failures or logs.
func TestMySQLReadOnlyIntegration(t *testing.T) {
	dsn := os.Getenv("READONLY_DB_MCP_TEST_DSN")
	if dsn == "" {
		t.Skip("READONLY_DB_MCP_TEST_DSN is not configured")
	}
	cfg, err := driver.ParseDSN(dsn)
	if err != nil {
		t.Fatal("invalid integration DSN")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal("open integration database")
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	identity, grants, err := inspectIdentity(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if identity.Database != cfg.DBName {
		t.Fatal("connected database identity mismatch")
	}
	if err := ValidateGrants(grants, []string{cfg.DBName}); err != nil {
		t.Fatalf("integration account is not SELECT-only: %v", err)
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal("begin read-only transaction")
	}
	defer tx.Rollback()
	var one int
	if err := tx.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
		t.Fatal("read-only SELECT failed")
	}
	if _, err := tx.ExecContext(ctx, "CREATE TEMPORARY TABLE readonly_db_mcp_must_fail (id INT)"); err == nil {
		t.Fatal("write unexpectedly succeeded")
	}
}

func TestMySQLCancellationIntegration(t *testing.T) {
	dsn := os.Getenv("READONLY_DB_MCP_TEST_DSN")
	if dsn == "" {
		t.Skip("READONLY_DB_MCP_TEST_DSN is not configured")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal("open integration database")
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := db.QueryContext(ctx, "SELECT SLEEP(5)"); err == nil {
		t.Fatal("sleep query was not canceled")
	}
	if time.Since(started) > time.Second {
		t.Fatal("driver cancellation was not prompt")
	}
}

// TestMySQLVectorIntegration exercises the real MySQL 8 result codec and
// read-only transaction without requiring a writeable fixture table.
func TestMySQLVectorIntegration(t *testing.T) {
	dsn := os.Getenv("READONLY_DB_MCP_TEST_DSN")
	if dsn == "" {
		t.Skip("READONLY_DB_MCP_TEST_DSN is not configured")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal("open integration database")
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfg, err := driver.ParseDSN(dsn)
	if err != nil {
		t.Fatal("invalid integration DSN")
	}
	identity, grants, err := inspectIdentity(ctx, db)
	if err != nil || identity.Database != cfg.DBName {
		t.Fatal("cannot verify integration account")
	}
	if err := ValidateGrants(grants, []string{cfg.DBName}); err != nil {
		t.Fatalf("integration account is not SELECT-only: %v", err)
	}
	target := testTarget(db)
	target.limits.MaxParameterValueBytes = 64 << 10
	result, err := target.VectorSearch(ctx, core.MySQLVectorRequest{
		SQL:             "SELECT 'near' AS id, '[1,0]' AS embedding UNION ALL SELECT 'far' AS id, '[0,1]' AS embedding",
		EmbeddingColumn: "embedding", Vector: []float64{1, 0}, Metric: "cosine",
		TopK: 1, MaxCandidates: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.CandidateCount != 2 || len(result.Hits) != 1 || result.Hits[0].Row["id"] != "near" {
		t.Fatalf("unexpected live MySQL vector ranking: %+v", result)
	}
}

// TestMySQLStatementDeadlineIntegration verifies on a real server that no
// request runs under a limit left behind by another one: caller SQL sets the
// session limit itself, and catalog statements carry a hint that the server
// accepts and that takes precedence over the session value.
func TestMySQLStatementDeadlineIntegration(t *testing.T) {
	dsn := os.Getenv("READONLY_DB_MCP_TEST_DSN")
	if dsn == "" {
		t.Skip("READONLY_DB_MCP_TEST_DSN is not configured")
	}
	cfg, err := driver.ParseDSN(dsn)
	if err != nil {
		t.Fatal("invalid integration DSN")
	}
	// Client-side interpolation sends each statement as text, so the server
	// reports a rejected hint in that statement's own diagnostics. The SQL is
	// the same as in production, where arguments travel as prepared values.
	cfg.InterpolateParams = true
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal("open integration database")
	}
	defer db.Close()
	db.SetMaxOpenConns(1) // every statement below shares one server session
	target := testTarget(db)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	onSession := func(use func(*sql.Conn)) {
		t.Helper()
		conn, release, err := target.timedSession(ctx)
		if err != nil {
			t.Fatal("lease integration session")
		}
		defer release()
		use(conn)
	}
	sessionLimit := func() (limit int64) {
		t.Helper()
		onSession(func(conn *sql.Conn) {
			if err := conn.QueryRowContext(ctx, "SELECT @@session.max_execution_time").Scan(&limit); err != nil {
				t.Fatal("read session statement limit")
			}
		})
		return limit
	}
	hintWarnings := func() (warnings []string) {
		t.Helper()
		onSession(func(conn *sql.Conn) {
			rows, err := conn.QueryContext(ctx, "SHOW WARNINGS")
			if err != nil {
				t.Fatal("read statement diagnostics")
			}
			defer rows.Close()
			for rows.Next() {
				var level, message string
				var code int
				if err := rows.Scan(&level, &code, &message); err != nil {
					t.Fatal("scan statement diagnostics")
				}
				// Other diagnostics, such as deprecation notices, are not about the hint.
				if lowered := strings.ToLower(message); strings.Contains(lowered, "hint") || strings.Contains(lowered, "max_execution_time") {
					warnings = append(warnings, message)
				}
			}
		})
		return warnings
	}
	shortRequest := func() {
		t.Helper()
		short, stop := context.WithTimeout(ctx, 300*time.Millisecond)
		defer stop()
		if _, err := target.Query(short, core.QueryRequest{SQL: "SELECT 1 AS one"}); err != nil {
			t.Fatalf("short request: %v", err)
		}
		// The session keeps the short limit; nothing resets it on release.
		if limit := sessionLimit(); limit < 1 || limit > 300 {
			t.Fatalf("session limit after a 300 ms request is %d ms", limit)
		}
	}
	setOwnLimit := func(path string) {
		t.Helper()
		// testTarget's default timeout is one second.
		if limit := sessionLimit(); limit <= 300 || limit > 1000 {
			t.Fatalf("%s ran under a %d ms session limit; it did not set its own", path, limit)
		}
	}

	// Caller SQL: each request replaces whatever the session carried.
	shortRequest()
	result, err := target.Query(ctx, core.QueryRequest{SQL: "SELECT ? AS echoed", Parameters: []any{"value"}})
	if err != nil || len(result.Rows) != 1 || result.Rows[0]["echoed"] != "value" {
		t.Fatalf("parameterized read: result=%+v err=%v", result, err)
	}
	setOwnLimit("query_select")
	shortRequest()
	target.limits.MaxBatchQueries = 2
	batch, err := target.BatchQuery(ctx, core.BatchRequest{Queries: []core.QueryRequest{{SQL: "SELECT 1 AS one"}, {SQL: "SELECT 2 AS two"}}})
	if err != nil || batch.CompletedQueries != 2 {
		t.Fatalf("batch read: result=%+v err=%v", batch, err)
	}
	setOwnLimit("query_batch")

	// Catalog hint: it wins over a shorter stale session limit...
	onSession(func(conn *sql.Conn) {
		if _, err := conn.ExecContext(ctx, "SET SESSION max_execution_time = 1"); err != nil {
			t.Fatal("set stale session limit")
		}
	})
	generous, stopGenerous := context.WithTimeout(ctx, 5*time.Second)
	defer stopGenerous()
	hint, err := catalogDeadlineHint(generous)
	if err != nil {
		t.Fatal(err)
	}
	// MySQL reports an interrupted lone SLEEP as the value 1, not as an error.
	var interrupted sql.NullInt64
	if err := db.QueryRowContext(ctx, "SELECT "+hint+" SLEEP(0.4)").Scan(&interrupted); err != nil || interrupted.Int64 != 0 {
		t.Fatalf("a 1 ms stale session limit overrode the statement hint: interrupted=%v err=%v", interrupted, err)
	}
	if err := db.QueryRowContext(ctx, "SELECT SLEEP(0.4)").Scan(&interrupted); err == nil && interrupted.Int64 != 1 {
		t.Fatal("control failed: the stale 1 ms session limit was not in effect")
	}
	// ...and over a longer one, enforced by the server rather than by client
	// cancellation: the statement runs under a context that outlives it.
	onSession(func(conn *sql.Conn) {
		if _, err := conn.ExecContext(ctx, "SET SESSION max_execution_time = 20000"); err != nil {
			t.Fatal("set long session limit")
		}
	})
	brief, stopBrief := context.WithTimeout(ctx, 200*time.Millisecond)
	hint, err = catalogDeadlineHint(brief)
	stopBrief()
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	err = db.QueryRowContext(ctx, "SELECT "+hint+" SLEEP(5)").Scan(&interrupted)
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("server did not enforce the statement hint: ran %s", elapsed)
	}
	if err == nil && interrupted.Int64 != 1 {
		t.Fatal("statement completed instead of being interrupted")
	}

	// The server accepts the hint in every catalog statement. A hint outside
	// the top-level SELECT is ignored with a warning, as the control shows.
	rows, err := db.QueryContext(ctx, "WITH c AS (SELECT "+hint+" 1 AS x) SELECT x FROM c")
	if err != nil {
		t.Fatal("control statement failed")
	}
	rows.Close()
	if warnings := hintWarnings(); len(warnings) == 0 {
		t.Fatal("control failed: the server did not report a misplaced hint")
	}
	for name, read := range map[string]func() error{
		"list tables":            func() error { _, err := target.ListTables(ctx, "", false); return err },
		"list tables by pattern": func() error { _, err := target.ListTables(ctx, "no\\_such\\_table%", false); return err },
		"describe columns":       func() error { _, err := target.describeColumns(ctx, cfg.DBName, "no_such_table"); return err },
		"describe indexes":       func() error { _, err := target.describeIndexes(ctx, cfg.DBName, "no_such_table"); return err },
		"describe foreign keys": func() error {
			_, err := target.describeForeignKeys(ctx, cfg.DBName, "no_such_table")
			return err
		},
	} {
		if err := read(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if warnings := hintWarnings(); len(warnings) != 0 {
			t.Fatalf("%s: server reported %q", name, warnings)
		}
	}
}
