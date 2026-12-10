package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/your-org/readonly-db-mcp/internal/core"
)

// outputSchemaProvider lets an output type advertise a schema that differs
// from the one inferred from its Go fields.
type outputSchemaProvider interface {
	outputSchema() (*jsonschema.Schema, error)
}

// addTool registers a typed tool. The SDK still derives the input schema and
// validates and binds arguments, but the result is encoded exactly once. The
// SDK's own typed output path encodes the value, decodes it into generic maps
// to validate it against the inferred schema, and encodes it again; for a
// result near the byte limit that is several full passes and copies. Outputs
// here are produced from the same Go types the advertised schema is inferred
// from, so they conform by construction.
func addTool[In, Out any](s *Server, t *mcp.Tool, handler mcp.ToolHandlerFor[In, Out]) {
	var zero Out
	var schema *jsonschema.Schema
	var err error
	if provider, ok := any(zero).(outputSchemaProvider); ok {
		schema, err = provider.outputSchema()
	} else {
		schema, err = jsonschema.For[Out](nil)
	}
	if err != nil {
		panic(fmt.Sprintf("tool %q output schema: %v", t.Name, err))
	}
	t.OutputSchema = schema
	mcp.AddTool(s.mcp, t, func(ctx context.Context, req *mcp.CallToolRequest, input In) (*mcp.CallToolResult, any, error) {
		_, output, err := handler(ctx, req, input)
		if err != nil {
			return nil, nil, err
		}
		raw, err := json.Marshal(output)
		if err != nil {
			return nil, nil, errors.New("invalid_response: cannot encode tool result")
		}
		// Returning a nil typed output makes the SDK pass this result through
		// unchanged. The text block repeats the JSON for clients that do not
		// read structured content, as the MCP specification recommends.
		return &mcp.CallToolResult{StructuredContent: json.RawMessage(raw), Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}}, nil, nil
	})
}

const (
	rowFormatObjects = "objects"
	rowFormatArrays  = "arrays"
)

func parseRowFormat(value string) (arrays bool, err error) {
	switch value {
	case "", rowFormatObjects:
		return false, nil
	case rowFormatArrays:
		return true, nil
	}
	return false, fmt.Errorf("row_format must be %q or %q", rowFormatObjects, rowFormatArrays)
}

// QueryOutput is a SQL query result. Rows are objects keyed by column name
// unless the caller requested positional arrays, which omit the repeated
// column names and are never larger than the object form the target bounded.
type QueryOutput struct {
	core.QueryResult
	arrays bool
}

func (o QueryOutput) MarshalJSON() ([]byte, error) {
	if !o.arrays {
		return json.Marshal(&o.QueryResult)
	}
	positional, err := positionalResult(&o.QueryResult)
	if err != nil {
		return nil, err
	}
	return json.Marshal(positional)
}

func (QueryOutput) outputSchema() (*jsonschema.Schema, error) {
	schema, err := jsonschema.For[core.QueryResult](nil)
	if err != nil {
		return nil, err
	}
	return schema, allowPositionalRows(schema)
}

// BatchOutput applies one row format to every result of a SQL batch.
type BatchOutput struct {
	core.BatchResult
	arrays bool
}

func (o BatchOutput) MarshalJSON() ([]byte, error) {
	if !o.arrays {
		return json.Marshal(&o.BatchResult)
	}
	results := make([]*positionalQueryResult, len(o.Results))
	for i, result := range o.Results {
		if result == nil {
			continue
		}
		positional, err := positionalResult(result)
		if err != nil {
			return nil, err
		}
		results[i] = positional
	}
	return json.Marshal(struct {
		*core.BatchResult
		Results []*positionalQueryResult `json:"results"`
	}{&o.BatchResult, results})
}

func (BatchOutput) outputSchema() (*jsonschema.Schema, error) {
	schema, err := jsonschema.For[core.BatchResult](nil)
	if err != nil {
		return nil, err
	}
	results := schema.Properties["results"]
	if results == nil || results.Items == nil {
		return nil, errors.New("batch result schema has no results items")
	}
	return schema, allowPositionalRows(results.Items)
}

// positionalQueryResult shadows the embedded Rows field: encoding/json prefers
// the shallower of two fields with the same name.
type positionalQueryResult struct {
	*core.QueryResult
	Rows [][]any `json:"rows"`
}

func positionalResult(result *core.QueryResult) (*positionalQueryResult, error) {
	rows := make([][]any, len(result.Rows))
	for i, row := range result.Rows {
		if len(row) != len(result.Columns) {
			return nil, errors.New("result rows do not match the reported columns")
		}
		values := make([]any, len(result.Columns))
		for j, column := range result.Columns {
			value, ok := row[column.Name]
			if !ok {
				return nil, errors.New("result rows do not match the reported columns")
			}
			values[j] = value
		}
		rows[i] = values
	}
	return &positionalQueryResult{QueryResult: result, Rows: rows}, nil
}

func allowPositionalRows(queryResult *jsonschema.Schema) error {
	rows := queryResult.Properties["rows"]
	if rows == nil {
		return errors.New("query result schema has no rows property")
	}
	rows.Items = &jsonschema.Schema{Types: []string{"object", "array"}}
	rows.Description = "Objects keyed by column name, or arrays in columns order when row_format is arrays"
	return nil
}
