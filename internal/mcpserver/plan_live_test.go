package mcpserver

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/your-org/readonly-db-mcp/internal/config"
	"github.com/your-org/readonly-db-mcp/internal/core"
)

// The observer uses the fixture reader's own identity on a separate connection.
// The synthetic aggregate returns one row only after all input has been read.
func TestLocalSQLPlanAndCancellation(t *testing.T) {
	path := os.Getenv("READONLY_DB_MCP_PLAN_CONFIG")
	if path == "" {
		t.Skip("set READONLY_DB_MCP_PLAN_CONFIG to a disposable reconciliation fixture")
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	for _, c := range cfg.Targets {
		if c.Environment != "test" || c.Host != "127.0.0.1" || c.TLS.Mode != config.TLSDisabled ||
			c.Connection.MaxOpen != 1 || (c.Engine != config.EngineMySQL && c.Engine != config.EnginePostgreSQL) {
			t.Fatal("use a disposable loopback MySQL/PostgreSQL test target with one pool connection and disabled TLS")
		}
	}
	call := qualificationMCPClient(t, ctx, cfg)
	for alias, tc := range cfg.Targets {
		t.Run(alias, func(t *testing.T) {
			password, err := tc.Password()
			if err != nil {
				t.Fatal(err)
			}
			addr := net.JoinHostPort(tc.Host, strconv.Itoa(tc.Port))
			u := url.URL{Scheme: "postgres", User: url.UserPassword(tc.Username, password), Host: addr, Path: tc.Database, RawQuery: "sslmode=disable"}
			dbDriver, dsn := "pgx", u.String()
			activity := "SELECT count(*) FROM pg_catalog.pg_stat_activity WHERE pid <> pg_backend_pid() AND usename=current_user AND state='active' AND position($1 in query)>0"
			if tc.Engine == config.EngineMySQL {
				c := driver.NewConfig()
				c.User, c.Passwd, c.Net, c.Addr, c.DBName = tc.Username, password, "tcp", addr, tc.Database
				dbDriver, dsn = "mysql", c.FormatDSN()
				activity = "SELECT count(*) FROM information_schema.PROCESSLIST WHERE ID <> CONNECTION_ID() AND LOCATE(?, INFO)>0"
			}
			observer, err := sql.Open(dbDriver, dsn)
			if err != nil {
				t.Fatal("open observer")
			}
			defer observer.Close()
			var result core.QueryResult
			query := "SELECT o.id FROM billing.orders o JOIN billing.payments p ON o.due_cents = p.amount_cents LIMIT 10"
			if err := call(ctx, "query_explain", QueryInput{Target: alias, SQL: query}, &result); err != nil {
				t.Fatal(err)
			}
			if result.RowCount != 1 || result.PlanSummary == nil || result.PlanSummary.FullScanNodes == 0 || len(result.PlanSummary.JoinOperators) == 0 {
				t.Fatalf("expected scan and join estimates alongside the native plan: %+v", result)
			}
			t.Logf("format=%s scan_nodes=%d join_operators=%v", result.PlanSummary.Format, result.PlanSummary.FullScanNodes, result.PlanSummary.JoinOperators)
			// Four fixture orders, fourteen factors. No sleeping function, native
			// management privilege or modification of a business table is needed.
			var factors []string
			for i := 0; i < 14; i++ {
				factors = append(factors, fmt.Sprintf("billing.orders factor%d", i))
			}
			var count core.QueryResult
			if err := call(ctx, "query_select", QueryInput{Target: alias, SQL: "SELECT COUNT(*) AS n FROM billing.orders"}, &count); err != nil || count.RowCount != 1 || fmt.Sprint(count.Rows[0]["n"]) != "4" {
				t.Fatal("expected the four-order disposable fixture")
			}
			for _, scenario := range []string{"client_cancel", "deadline"} {
				t.Run(scenario, func(t *testing.T) {
					marker := fmt.Sprintf("plan_probe_%x", time.Now().UnixNano())
					probe := QueryInput{Target: alias, SQL: "SELECT SUM(factor0.due_cents) AS " + marker + " FROM " + strings.Join(factors, " CROSS JOIN "), TimeoutMS: 1000}
					if scenario == "deadline" {
						probe.TimeoutMS = 400
					}
					wait := func(want int, limit time.Duration) {
						t.Helper()
						end := time.Now().Add(limit)
						for {
							var active int
							if err := observer.QueryRowContext(ctx, activity, marker).Scan(&active); err != nil {
								t.Fatal(err)
							}
							if active == want {
								return
							}
							if time.Now().After(end) {
								t.Fatalf("expected %d server queries, observed %d", want, active)
							}
							time.Sleep(10 * time.Millisecond)
						}
					}
					qctx, stop := context.WithCancel(ctx)
					defer stop()
					done := make(chan error, 1)
					start := time.Now()
					go func() { var out core.QueryResult; done <- call(qctx, "query_select", probe, &out) }()
					wait(1, time.Second)
					if scenario == "client_cancel" {
						start = time.Now()
						stop()
					}
					select {
					case err := <-done:
						if err == nil {
							t.Fatal("query completed before cancellation")
						}
					case <-time.After(2 * time.Second):
						t.Fatal("client did not finish")
					}
					clientElapsed := time.Since(start)
					wait(0, 2*time.Second)
					stopped := time.Since(start)
					var recovered core.QueryResult
					if err := call(ctx, "query_select", QueryInput{Target: alias, SQL: "SELECT 1 AS recovered", TimeoutMS: 1000}, &recovered); err != nil || recovered.RowCount != 1 {
						t.Fatalf("one-connection pool failed to recover: %v", err)
					}
					t.Logf("client=%s server_inactive=%s successful_followup=%s", clientElapsed, stopped, time.Since(start))
				})
			}
		})
	}
}
