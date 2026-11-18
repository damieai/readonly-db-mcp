// Package queryplan extracts optimizer estimates from non-executing EXPLAIN results.
package queryplan

import (
	"encoding/json"
	"math"
	"strconv"

	"github.com/your-org/readonly-db-mcp/internal/core"
)

// Attach preserves the native plan and uses only the remaining JSON budget.
// The return value is the exact increase in the serialized response size.
func Attach(r *core.QueryResult, remaining int) int {
	if r.Truncated || r.TruncatedCells != 0 || len(r.Rows) != 1 || len(r.Columns) != 1 || remaining <= 0 {
		return 0
	}
	raw, ok := r.Rows[0][r.Columns[0].Name].(string)
	if !ok || len(raw) > 256<<10 {
		return 0
	}
	var root any
	if json.Unmarshal([]byte(raw), &root) != nil {
		return 0
	}
	s := &core.PlanSummary{JoinOperators: map[string]int{}}
	switch r.Engine {
	case "postgresql":
		plans, _ := root.([]any)
		if len(plans) != 1 {
			return 0
		}
		plan := object(object(plans[0])["Plan"])
		s.Format = "postgresql"
		s.EstimatedCost = estimate(plan["Total Cost"])
		if !pgNode(plan, s, 0) {
			return 0
		}
	case "mysql":
		plan := object(root)
		if block := object(plan["query_block"]); block != nil {
			s.Format = "mysql_v1"
			s.EstimatedCost = estimate(object(block["cost_info"])["query_cost"])
			if !mysqlBlock(block, s, 0) {
				return 0
			}
		} else {
			s.Format = "mysql_v2"
			s.EstimatedCost = estimate(plan["estimated_total_cost"])
			if !mysqlNode(plan, s, 0) {
				return 0
			}
		}
	default:
		return 0
	}
	b, err := json.Marshal(s)
	added := len(b) + len(`,"plan_summary":`)
	if err != nil || added > remaining {
		return 0
	}
	r.PlanSummary = s
	return added
}

func object(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func estimate(v any) *float64 {
	n, ok := v.(float64)
	if !ok {
		text, ok := v.(string)
		if !ok {
			return nil
		}
		var err error
		n, err = strconv.ParseFloat(text, 64)
		if err != nil {
			return nil
		}
	}
	if n < 0 || math.IsInf(n, 0) || math.IsNaN(n) {
		return nil
	}
	return &n
}

func maximum(dst **float64, v any) {
	if n := estimate(v); n != nil && (*dst == nil || *n > **dst) {
		*dst = n
	}
}

func pgNode(n map[string]any, s *core.PlanSummary, depth int) bool {
	kind, _ := n["Node Type"].(string)
	if kind == "" || depth > 128 {
		return false
	}
	switch kind {
	case "Seq Scan":
		s.FullScanNodes++
	case "Nested Loop", "Merge Join", "Hash Join":
		s.JoinOperators[kind]++
	}
	maximum(&s.MaxEstimatedOutputRows, n["Plan Rows"])
	children, _ := n["Plans"].([]any)
	for _, child := range children {
		if !pgNode(object(child), s, depth+1) {
			return false
		}
	}
	return true
}

func mysqlNode(n map[string]any, s *core.PlanSummary, depth int) bool {
	if _, ok := n["operation"].(string); !ok || depth > 128 {
		return false
	}
	switch n["access_type"] {
	case "table":
		s.FullScanNodes++
	case "join":
		method, _ := n["join_algorithm"].(string)
		if method == "" {
			method = "join"
		}
		s.JoinOperators[method]++
	}
	maximum(&s.MaxEstimatedOutputRows, n["estimated_rows"])
	children, _ := n["inputs"].([]any)
	for _, child := range children {
		if !mysqlNode(object(child), s, depth+1) {
			return false
		}
	}
	return true
}

// Legacy plans nest query blocks under grouping, ordering, materialization,
// union and subquery wrappers. Attribute the metrics only to native table nodes.
func mysqlBlock(v any, s *core.PlanSummary, depth int) bool {
	if depth > 128 {
		return false
	}
	switch n := v.(type) {
	case map[string]any:
		if t := object(n["table"]); t != nil {
			if t["access_type"] == "ALL" {
				s.FullScanNodes++
			}
			maximum(&s.MaxEstimatedRowsExaminedPerScan, t["rows_examined_per_scan"])
			maximum(&s.MaxEstimatedOutputRows, t["rows_produced_per_join"])
		}
		if inputs, ok := n["nested_loop"].([]any); ok && len(inputs) > 1 {
			s.JoinOperators["nested_loop"] += len(inputs) - 1
		}
		for _, child := range n {
			if !mysqlBlock(child, s, depth+1) {
				return false
			}
		}
	case []any:
		for _, child := range n {
			if !mysqlBlock(child, s, depth+1) {
				return false
			}
		}
	}
	return true
}
