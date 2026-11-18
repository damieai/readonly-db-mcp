package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/your-org/readonly-db-mcp/internal/config"
	"github.com/your-org/readonly-db-mcp/internal/core"
	"github.com/your-org/readonly-db-mcp/internal/registry"
)

// Run against the provisioned examples/reconciliation fixture, through public MCP tools.
func TestReconciliationMCP(t *testing.T) {
	configPath := os.Getenv("READONLY_DB_MCP_RECONCILIATION_CONFIG")
	if configPath == "" {
		t.Skip("set READONLY_DB_MCP_RECONCILIATION_CONFIG to the fixture configuration")
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	targets, err := registry.Open(ctx, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer targets.Close()
	server := New(targets, slog.Default(), "test")
	a, b := mcp.NewInMemoryTransports()
	ss, err := server.mcp.Connect(ctx, a, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "reconciliation-test", Version: "1"}, nil)
	cs, err := client.Connect(ctx, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	queries := []BatchQueryInput{}
	for _, name := range []string{"differences.sql", "entries.sql"} {
		sql, err := os.ReadFile(filepath.Join("..", "..", "examples", "reconciliation", name))
		if err != nil {
			t.Fatal(err)
		}
		queries = append(queries, BatchQueryInput{SQL: string(sql), MaxRows: 10})
	}
	for alias, target := range cfg.Targets {
		t.Run(alias, func(t *testing.T) {
			call := func(name string, args, output any) {
				t.Helper()
				result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
				if err != nil {
					t.Fatal(err)
				}
				if result.IsError {
					t.Fatalf("%s: %v", name, result.Content)
				}
				raw, err := json.Marshal(result.StructuredContent)
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, output); err != nil {
					t.Fatal(err)
				}
			}
			var tables ListTablesOutput
			call("schema_list_tables", ListTablesInput{Target: alias}, &tables)
			names := make(map[string]bool)
			for _, table := range tables.Tables {
				if table.Schema == "billing" {
					names[table.Name] = true
				}
			}
			if !names["orders"] || !names["payments"] || !names["refunds"] || names["private_adjustments"] {
				t.Fatalf("unexpected visible billing tables: %v", names)
			}

			payments := core.ForeignKey{Name: "payments_order", ChildSchema: "billing", ChildTable: "payments", ParentSchema: "billing", ParentTable: "orders", Columns: []core.ForeignKeyColumn{{Child: "tenant_id", Parent: "tenant_id"}, {Child: "order_id", Parent: "id"}}}
			refunds := core.ForeignKey{Name: "refunds_payment", ChildSchema: "billing", ChildTable: "refunds", ParentSchema: "billing", ParentTable: "payments", Columns: []core.ForeignKeyColumn{{Child: "tenant_id", Parent: "tenant_id"}, {Child: "payment_id", Parent: "id"}}}
			for table, expected := range map[string][]core.ForeignKey{
				"orders": {payments}, "payments": {payments, refunds}, "refunds": {refunds}, "provider_notes": {},
			} {
				var desc core.TableDescription
				call("schema_describe_table", DescribeTableInput{Target: alias, Schema: "billing", Table: table}, &desc)
				if desc.ForeignKeys == nil || len(*desc.ForeignKeys) != len(expected) {
					t.Fatalf("%s: unexpected visible foreign keys: %+v", table, desc.ForeignKeys)
				}
				for _, key := range expected {
					if !slices.ContainsFunc(*desc.ForeignKeys, func(k core.ForeignKey) bool { return reflect.DeepEqual(k, key) }) {
						t.Fatalf("%s: missing or mispaired foreign key %s: %+v", table, key.Name, *desc.ForeignKeys)
					}
				}
			}
			bound := slices.Clone(queries)
			tenantParam, orderParam := "?", "?"
			if target.Engine == config.EnginePostgreSQL {
				tenantParam, orderParam = "$1", "$2"
			}
			bound[1].SQL = strings.NewReplacer(":tenant_id", tenantParam, ":order_id", orderParam).Replace(bound[1].SQL)
			bound[1].Parameters = []any{1, 11}
			var batch core.BatchResult
			call("query_batch", BatchInput{Target: alias, Queries: bound}, &batch)
			if batch.Truncated || batch.CompletedQueries != 2 || len(batch.Results) != 2 {
				t.Fatalf("incomplete reconciliation: %+v", batch)
			}
			check := func(result *core.QueryResult, columns []string, expected [][]string) {
				t.Helper()
				if result.Truncated || result.TruncatedCells != 0 || len(result.Rows) != len(expected) {
					t.Fatalf("incomplete rows: %+v", result)
				}
				for i, row := range result.Rows {
					for j, col := range columns {
						if fmt.Sprint(row[col]) != expected[i][j] {
							t.Fatalf("row %d, %s: got %v, want %s", i, col, row[col], expected[i][j])
						}
					}
				}
			}
			check(batch.Results[0], []string{"tenant_id", "order_id", "due_cents", "paid_cents", "refunded_cents", "difference_cents", "total_difference_cents"}, [][]string{
				{"1", "11", "4500", "5000", "1000", "-500", "-2000"},
				{"2", "10", "7000", "7500", "0", "500", "-2000"},
				{"2", "12", "2000", "0", "0", "-2000", "-2000"},
			})
			check(batch.Results[1], []string{"entry_kind", "entry_id", "signed_cents"}, [][]string{
				{"payment", "23", "5000"}, {"refund", "33", "-1000"},
			})
		})
	}
}
