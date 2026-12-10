package mysql

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/your-org/readonly-db-mcp/internal/audit"
	"github.com/your-org/readonly-db-mcp/internal/core"
)

type auditLog struct {
	mu     sync.Mutex
	events []audit.Event
}

func (a *auditLog) Record(_ context.Context, event audit.Event) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, event)
}

func (a *auditLog) lastAllowed(t *testing.T, operation string) audit.Event {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := len(a.events) - 1; i >= 0; i-- {
		if a.events[i].Operation == operation && a.events[i].Decision == "allowed" {
			return a.events[i]
		}
	}
	t.Fatalf("no allowed %s audit event", operation)
	return audit.Event{}
}

func encodedLen(t *testing.T, value any) int {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return len(encoded)
}

// The size derived from per-row measurements must equal a real encoding, or
// the response-byte limit would be enforced against the wrong number.
func TestEncodedQuerySizeIsExact(t *testing.T) {
	rows := []map[string]any{
		{"id": int64(1), "note": `one <&> "quoted" \ back`, "score": 1.5, "flag": true, "none": nil},
		{"id": "9007199254740993", "note": "多字节 ✓   line", "score": -0.0, "flag": false, "none": nil},
		{"id": int64(3), "note": strings.Repeat("x", 300), "score": 1e21, "flag": true, "none": nil},
	}
	columns := []core.Column{{Name: "id", DatabaseType: "BIGINT"}, {Name: "note", DatabaseType: "TEXT", Nullable: true}}
	for _, test := range []struct {
		name   string
		result *core.QueryResult
	}{
		{"nil rows", &core.QueryResult{Target: "t"}},
		{"empty rows", &core.QueryResult{Target: "t", Columns: columns, Rows: []map[string]any{}}},
		{"one row", &core.QueryResult{Target: "t", Columns: columns, Rows: rows[:1], RowCount: 1}},
		{"many rows", &core.QueryResult{QueryID: "q", Target: "t", Engine: "mysql", Columns: columns, Rows: rows, RowCount: 3, Truncated: true, TruncatedCells: 2, DurationMS: 1234}},
		{"cache fields", &core.QueryResult{Target: "t", Columns: columns, Rows: rows[:2], RowCount: 2, CacheStatus: "miss", CacheAgeMS: 17}},
	} {
		t.Run(test.name, func(t *testing.T) {
			rowBytes := 0
			for _, row := range test.result.Rows {
				rowBytes += encodedLen(t, row)
			}
			size, err := encodedQuerySize(test.result, rowBytes)
			if err != nil {
				t.Fatal(err)
			}
			if want := encodedLen(t, test.result); size != want {
				t.Fatalf("derived size %d, encoded size %d", size, want)
			}
		})
	}
}

func budgetRows(prefix string, count int) *sqlmock.Rows {
	rows := sqlmock.NewRows([]string{"id", "note"})
	for i := 0; i < count; i++ {
		rows.AddRow(int64(i), fmt.Sprintf("%s <&> %s", prefix, strings.Repeat("é", i*3)))
	}
	return rows
}

// Sweep the limit across every interesting boundary: the response must never
// exceed it, and the audited size must be the size of what is returned.
func TestQueryStaysWithinBudgetAndAuditsExactBytes(t *testing.T) {
	for _, cache := range []string{"disabled", "miss", "bypass"} {
		t.Run(cache, func(t *testing.T) {
			succeeded, truncated := 0, 0
			for budget := 150; budget <= 900; budget += 3 {
				db, mock, err := sqlmock.New()
				if err != nil {
					t.Fatal(err)
				}
				log := &auditLog{}
				target := testTarget(db)
				target.auditor = log
				target.limits.MaxResultBytes = budget
				query := "SELECT id, note FROM items"
				if cache != "disabled" {
					target.config.ResultCache.Enabled = true
					target.resultCache = newResultCache(true, time.Minute, 10, 1<<20, 1<<20)
				}
				if cache == "bypass" {
					query = "SELECT id, RAND() AS note FROM items"
				}
				mock.MatchExpectationsInOrder(false)
				mock.ExpectBegin()
				mock.ExpectExec("SET SESSION max_execution_time").WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectQuery("SELECT id").WillReturnRows(budgetRows("row", 8))
				mock.ExpectRollback()

				result, err := target.Query(context.Background(), core.QueryRequest{SQL: query})
				if err != nil {
					if !strings.Contains(err.Error(), "result-byte limit") {
						t.Fatalf("budget %d: unexpected error %v", budget, err)
					}
					db.Close()
					continue
				}
				succeeded++
				size := encodedLen(t, result)
				if size > budget {
					t.Fatalf("budget %d: response is %d bytes", budget, size)
				}
				if audited := log.lastAllowed(t, "query_select").ResponseBytes; audited != size {
					t.Fatalf("budget %d: audited %d bytes, response is %d", budget, audited, size)
				}
				if result.RowCount != len(result.Rows) {
					t.Fatalf("budget %d: row_count %d for %d rows", budget, result.RowCount, len(result.Rows))
				}
				if result.Truncated {
					truncated++
				} else if len(result.Rows) != 8 {
					t.Fatalf("budget %d: %d rows without a truncation flag", budget, len(result.Rows))
				}
				if cache != "disabled" && result.CacheStatus != cache {
					t.Fatalf("budget %d: cache status %q", budget, result.CacheStatus)
				}
				if cache == "miss" && !result.Truncated {
					hit, err := target.Query(context.Background(), core.QueryRequest{SQL: query})
					if err != nil {
						t.Fatalf("budget %d: cached read: %v", budget, err)
					}
					hitSize := encodedLen(t, hit)
					if hit.CacheStatus != "hit" || hitSize > budget {
						t.Fatalf("budget %d: cached read status %q size %d", budget, hit.CacheStatus, hitSize)
					}
					if audited := log.lastAllowed(t, "query_select").ResponseBytes; audited != hitSize {
						t.Fatalf("budget %d: cached read audited %d bytes, response is %d", budget, audited, hitSize)
					}
				}
				db.Close()
			}
			if succeeded == 0 || truncated == 0 || truncated == succeeded {
				t.Fatalf("sweep did not cover both outcomes: succeeded=%d truncated=%d", succeeded, truncated)
			}
		})
	}
}

func TestBatchStaysWithinBudgetAndAuditsExactBytes(t *testing.T) {
	complete, truncated := 0, 0
	for budget := 250; budget <= 2400; budget += 5 {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		log := &auditLog{}
		target := testTarget(db)
		target.auditor = log
		target.limits.MaxBatchQueries = 4
		target.limits.MaxResultBytes = budget
		mock.MatchExpectationsInOrder(false)
		mock.ExpectBegin()
		for _, table := range []string{"first_table", "second_table", "third_table"} {
			mock.ExpectExec("SET SESSION max_execution_time").WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectQuery("FROM " + table).WillReturnRows(budgetRows(table, 6))
		}
		mock.ExpectRollback()

		result, err := target.BatchQuery(context.Background(), core.BatchRequest{Queries: []core.QueryRequest{
			{SQL: "SELECT id, note FROM first_table"},
			{SQL: "SELECT id, note FROM second_table"},
			{SQL: "SELECT id, note FROM third_table"},
		}})
		if err != nil {
			if !strings.Contains(err.Error(), "result-byte limit") {
				t.Fatalf("budget %d: unexpected error %v", budget, err)
			}
			db.Close()
			continue
		}
		size := encodedLen(t, result)
		if size > budget {
			t.Fatalf("budget %d: response is %d bytes", budget, size)
		}
		if audited := log.lastAllowed(t, "query_batch").ResponseBytes; audited != size {
			t.Fatalf("budget %d: audited %d bytes, response is %d", budget, audited, size)
		}
		if result.CompletedQueries != len(result.Results) {
			t.Fatalf("budget %d: completed_queries %d for %d results", budget, result.CompletedQueries, len(result.Results))
		}
		rows, flagged := 0, result.Truncated
		for _, item := range result.Results {
			if item.RowCount != len(item.Rows) {
				t.Fatalf("budget %d: row_count %d for %d rows", budget, item.RowCount, len(item.Rows))
			}
			rows += len(item.Rows)
			flagged = flagged || item.Truncated
		}
		if result.Truncated && result.TruncationReason != "result_byte_limit" {
			t.Fatalf("budget %d: truncation reason %q", budget, result.TruncationReason)
		}
		// A query cut short inside its own byte allowance is flagged on that
		// query; rows must never go missing without either flag.
		if flagged {
			truncated++
		} else {
			complete++
			if rows != 18 {
				t.Fatalf("budget %d: %d rows without a truncation flag", budget, rows)
			}
		}
		db.Close()
	}
	if complete == 0 || truncated == 0 {
		t.Fatalf("sweep did not cover both outcomes: complete=%d truncated=%d", complete, truncated)
	}
}
