package queryplan

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/your-org/readonly-db-mcp/internal/core"
)

func TestPlanSummary(t *testing.T) {
	for _, tc := range []struct {
		engine, raw, format, join string
		rows                      float64
	}{
		{"mysql", `{"query_block":{"cost_info":{"query_cost":"7.5"},"ordering_operation":{"nested_loop":[{"table":{"access_type":"ALL","rows_examined_per_scan":1200,"rows_produced_per_join":120}},{"table":{"access_type":"ref","rows_produced_per_join":30}}]}}}`, "mysql_v1", "nested_loop", 120},
		{"mysql", `{"operation":"Nested loop","access_type":"join","join_algorithm":"nested_loop","estimated_total_cost":7.5,"estimated_rows":3,"inputs":[{"operation":"Table scan","access_type":"table","estimated_rows":1200.25}]}`, "mysql_v2", "nested_loop", 1200.25},
		{"postgresql", `[{"Plan":{"Node Type":"Limit","Plan Rows":10,"Total Cost":7.5,"Plans":[{"Node Type":"Hash Join","Plan Rows":14,"Plans":[{"Node Type":"Seq Scan","Plan Rows":1200},{"Node Type":"Index Scan","Plan Rows":2}]}]}}]`, "postgresql", "Hash Join", 1200},
	} {
		t.Run(tc.format, func(t *testing.T) {
			r := core.QueryResult{Engine: tc.engine, Columns: []core.Column{{Name: "plan"}}, Rows: []map[string]any{{"plan": tc.raw}}, RowCount: 1}
			before, _ := json.Marshal(r)
			size := Attach(&r, 4096)
			after, _ := json.Marshal(r)
			s := r.PlanSummary
			if size != len(after)-len(before) || s == nil || s.Format != tc.format || s.FullScanNodes != 1 || s.JoinOperators[tc.join] != 1 || s.EstimatedCost == nil || *s.EstimatedCost != 7.5 || s.MaxEstimatedOutputRows == nil || *s.MaxEstimatedOutputRows != tc.rows {
				t.Fatalf("summary %+v, size %d", s, size)
			}
			if tc.format == "mysql_v1" && (s.MaxEstimatedRowsExaminedPerScan == nil || *s.MaxEstimatedRowsExaminedPerScan != 1200) {
				t.Fatal(s)
			}
			r.PlanSummary = nil
			if Attach(&r, size-1) != 0 || r.PlanSummary != nil || r.Rows[0]["plan"] != tc.raw {
				t.Fatal("summary displaced the native plan")
			}
			r.TruncatedCells = 1
			if Attach(&r, 4096) != 0 {
				t.Fatal("summarized a truncated plan")
			}
		})
	}
}

func TestUnavailablePlan(t *testing.T) {
	for _, raw := range []string{"{}", "[", strings.Repeat(" ", 256<<10) + "{}", `{"query_block":` + strings.Repeat("[", 140) + `0` + strings.Repeat("]", 140) + `}`, `{"query_block":{"subquery":` + strings.Repeat("[", 140) + `0` + strings.Repeat("]", 140) + `}}`} {
		r := core.QueryResult{Engine: "mysql", Columns: []core.Column{{Name: "plan"}}, Rows: []map[string]any{{"plan": raw}}}
		if Attach(&r, 4096) != 0 || r.PlanSummary != nil {
			t.Fatal("unexpected summary")
		}
	}
}
