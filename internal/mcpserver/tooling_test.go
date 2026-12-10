package mcpserver

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	_ "github.com/mattn/go-sqlite3"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/your-org/readonly-db-mcp/internal/config"
	"github.com/your-org/readonly-db-mcp/internal/core"
	"github.com/your-org/readonly-db-mcp/internal/registry"
)

func connectTestClient(t *testing.T, server *Server) (*mcp.ClientSession, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	a, b := mcp.NewInMemoryTransports()
	ss, err := server.mcp.Connect(ctx, a, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs, ctx
}

func sqliteTestServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	writer, err := sql.Open("sqlite3", filepath.Join(dir, "items.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec(`CREATE TABLE items(id INTEGER PRIMARY KEY, name TEXT, serial INTEGER);
		INSERT INTO items(id, name, serial) VALUES (1, 'one <&> "quoted"', 9007199254740993), (2, NULL, 7)`); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	path := filepath.Join(dir, "config.yaml")
	yaml := "server:\n  transport: stdio\n  strict_startup: true\ntargets:\n  local:\n    engine: sqlite\n    environment: local\n    sqlite:\n      root: .\n      file: items.db\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	targets, err := registry.Open(context.Background(), cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { targets.Close() })
	return New(targets, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), "test")
}

// structured returns the structured content and requires the text block to
// repeat exactly the same bytes, so a result is encoded once and never diverges.
func structured(t *testing.T, result *mcp.CallToolResult) []byte {
	t.Helper()
	if result.IsError {
		t.Fatalf("tool error: %v", result.Content)
	}
	raw, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Content) != 1 {
		t.Fatalf("expected one content block, got %d", len(result.Content))
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("content block is %T", result.Content[0])
	}
	var fromText, fromStructured any
	if err := json.Unmarshal([]byte(text.Text), &fromText); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &fromStructured); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fromText, fromStructured) {
		t.Fatal("text content and structured content differ")
	}
	return raw
}

func validateAgainstOutputSchema(t *testing.T, cs *mcp.ClientSession, ctx context.Context, name string, raw []byte) {
	t.Helper()
	listed, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range listed.Tools {
		if item.Name != name {
			continue
		}
		encoded, err := json.Marshal(item.OutputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var schema jsonschema.Schema
		if err := json.Unmarshal(encoded, &schema); err != nil {
			t.Fatal(err)
		}
		resolved, err := schema.Resolve(nil)
		if err != nil {
			t.Fatal(err)
		}
		var value map[string]any
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatal(err)
		}
		if err := resolved.Validate(&value); err != nil {
			t.Fatalf("%s output violates its advertised schema: %v", name, err)
		}
		return
	}
	t.Fatalf("tool %s is not listed", name)
}

func TestQuerySelectRowFormats(t *testing.T) {
	cs, ctx := connectTestClient(t, sqliteTestServer(t))
	const query = "SELECT id, name, id, serial FROM items ORDER BY id"

	call := func(args map[string]any) []byte {
		t.Helper()
		result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "query_select", Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		raw := structured(t, result)
		validateAgainstOutputSchema(t, cs, ctx, "query_select", raw)
		return raw
	}

	objectsRaw := call(map[string]any{"target": "local", "sql": query})
	var objects core.QueryResult
	if err := json.Unmarshal(objectsRaw, &objects); err != nil {
		t.Fatal(err)
	}
	explicit := call(map[string]any{"target": "local", "sql": query, "row_format": "objects"})
	var explicitObjects core.QueryResult
	if err := json.Unmarshal(explicit, &explicitObjects); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(objects.Rows, explicitObjects.Rows) {
		t.Fatal("explicit objects format differs from the default")
	}
	if objects.RowCount != 2 || len(objects.Columns) != 4 || objects.Columns[2].Name != "id_2" {
		t.Fatalf("unexpected object result: %s", objectsRaw)
	}
	// Integers beyond the JSON-safe range stay exact strings, and HTML-sensitive
	// characters survive the single encoding.
	if objects.Rows[0]["serial"] != "9007199254740993" || objects.Rows[0]["name"] != `one <&> "quoted"` || objects.Rows[1]["name"] != nil {
		t.Fatalf("unexpected object rows: %s", objectsRaw)
	}

	arraysRaw := call(map[string]any{"target": "local", "sql": query, "row_format": "arrays"})
	var arrays struct {
		Columns  []core.Column `json:"columns"`
		Rows     [][]any       `json:"rows"`
		RowCount int           `json:"row_count"`
	}
	if err := json.Unmarshal(arraysRaw, &arrays); err != nil {
		t.Fatalf("arrays result is not positional: %v: %s", err, arraysRaw)
	}
	if strings.Count(string(arraysRaw), `"rows":`) != 1 {
		t.Fatalf("expected exactly one rows field: %s", arraysRaw)
	}
	if arrays.RowCount != 2 || len(arrays.Rows) != 2 || !reflect.DeepEqual(arrays.Columns, objects.Columns) {
		t.Fatalf("unexpected arrays result: %s", arraysRaw)
	}
	for i, row := range arrays.Rows {
		if len(row) != len(objects.Columns) {
			t.Fatalf("row %d has %d values", i, len(row))
		}
		for j, column := range objects.Columns {
			if !reflect.DeepEqual(row[j], objects.Rows[i][column.Name]) {
				t.Fatalf("row %d column %s: arrays %v, objects %v", i, column.Name, row[j], objects.Rows[i][column.Name])
			}
		}
	}
	if len(arraysRaw) >= len(objectsRaw) {
		t.Fatalf("arrays form (%d bytes) must be smaller than objects form (%d bytes)", len(arraysRaw), len(objectsRaw))
	}

	result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "query_select", Arguments: map[string]any{"target": "local", "sql": query, "row_format": "columns"}})
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError {
		t.Fatal("expected an unknown row_format to be rejected")
	}
}

func TestQueryBatchRowFormats(t *testing.T) {
	cs, ctx := connectTestClient(t, sqliteTestServer(t))
	queries := []map[string]any{{"sql": "SELECT id, name FROM items ORDER BY id"}, {"sql": "SELECT count(*) AS total FROM items"}}
	for _, format := range []string{"objects", "arrays"} {
		result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "query_batch", Arguments: map[string]any{"target": "local", "queries": queries, "row_format": format}})
		if err != nil {
			t.Fatal(err)
		}
		raw := structured(t, result)
		validateAgainstOutputSchema(t, cs, ctx, "query_batch", raw)
		var batch struct {
			CompletedQueries int `json:"completed_queries"`
			Results          []struct {
				Rows []json.RawMessage `json:"rows"`
			} `json:"results"`
		}
		if err := json.Unmarshal(raw, &batch); err != nil {
			t.Fatal(err)
		}
		if batch.CompletedQueries != 2 || len(batch.Results) != 2 || len(batch.Results[0].Rows) != 2 || len(batch.Results[1].Rows) != 1 {
			t.Fatalf("%s: unexpected batch: %s", format, raw)
		}
		var first, total any
		if err := json.Unmarshal(batch.Results[0].Rows[0], &first); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(batch.Results[1].Rows[0], &total); err != nil {
			t.Fatal(err)
		}
		var wantFirst, wantTotal any = map[string]any{"id": float64(1), "name": `one <&> "quoted"`}, map[string]any{"total": float64(2)}
		if format == "arrays" {
			wantFirst, wantTotal = []any{float64(1), `one <&> "quoted"`}, []any{float64(2)}
		}
		if !reflect.DeepEqual(first, wantFirst) || !reflect.DeepEqual(total, wantTotal) {
			t.Fatalf("%s: unexpected rows %v and %v; want %v and %v", format, first, total, wantFirst, wantTotal)
		}
	}
}

func TestTypedToolsKeepAdvertisedSchemas(t *testing.T) {
	cs, ctx := connectTestClient(t, sqliteTestServer(t))
	listed, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, item := range listed.Tools {
		seen[item.Name] = true
		if item.InputSchema == nil || item.OutputSchema == nil {
			t.Fatalf("tool %s must advertise input and output schemas", item.Name)
		}
	}
	for _, name := range []string{"list_targets", "inspect_target", "schema_list_tables", "schema_describe_table", "query_select", "query_batch", "query_explain", "mysql_vector_search", "redis_command", "redis_batch", "neo4j_read"} {
		if !seen[name] {
			t.Fatalf("tool %s is missing", name)
		}
	}
	for name, args := range map[string]map[string]any{
		"list_targets":          {},
		"inspect_target":        {"target": "local"},
		"schema_list_tables":    {"target": "local"},
		"schema_describe_table": {"target": "local", "table": "items"},
	} {
		result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		validateAgainstOutputSchema(t, cs, ctx, name, structured(t, result))
	}
	// Argument validation still comes from the inferred input schema.
	result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "query_select", Arguments: map[string]any{"target": "local", "sql": "SELECT 1", "unknown_field": true}})
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError {
		t.Fatal("expected unknown arguments to be rejected")
	}
}
