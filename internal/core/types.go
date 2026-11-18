package core

import (
	"context"
	"time"
)

type TargetInfo struct {
	Name               string            `json:"name"`
	Engine             string            `json:"engine"`
	Environment        string            `json:"environment"`
	Consistency        string            `json:"consistency"`
	Database           string            `json:"database"`
	Schemas            []string          `json:"allowed_schemas"`
	Healthy            bool              `json:"healthy"`
	ReadOnlyUser       bool              `json:"read_only_user"`
	ServerReadOnly     bool              `json:"server_read_only"`
	ParameterStyle     string            `json:"parameter_style"`
	ServerVersion      string            `json:"server_version,omitempty"`
	DeploymentMode     string            `json:"deployment_mode,omitempty"`
	KeyPatterns        []string          `json:"key_patterns,omitempty"`
	PolicyRevision     string            `json:"policy_revision,omitempty"`
	AllowedIndices     []string          `json:"allowed_indices,omitempty"`
	AllowedCollections []string          `json:"allowed_collections,omitempty"`
	Capabilities       map[string]string `json:"capabilities,omitempty"`
	ProofCheckedAt     string            `json:"proof_checked_at,omitempty"`
}

type QueryRequest struct {
	PostgreSQLOptions *PostgreSQLQueryOptions
	SQL               string
	Parameters        []any
	Timeout           time.Duration
	MaxRows           int
	Purpose           string
}

type PostgreSQLQueryOptions struct {
	HNSWEfSearch          *int     `json:"hnsw_ef_search,omitempty"`
	HNSWIterativeScan     *string  `json:"hnsw_iterative_scan,omitempty"`
	HNSWMaxScanTuples     *int     `json:"hnsw_max_scan_tuples,omitempty"`
	HNSWScanMemMultiplier *float64 `json:"hnsw_scan_mem_multiplier,omitempty"`
	IVFFlatProbes         *int     `json:"ivfflat_probes,omitempty"`
	IVFFlatMaxProbes      *int     `json:"ivfflat_max_probes,omitempty"`
	IVFFlatIterativeScan  *string  `json:"ivfflat_iterative_scan,omitempty"`
}

type PlanSummary struct {
	Format                          string         `json:"format"`
	FullScanNodes                   int            `json:"full_scan_nodes"`
	JoinOperators                   map[string]int `json:"join_operators"`
	EstimatedCost                   *float64       `json:"estimated_cost,omitempty"`
	MaxEstimatedOutputRows          *float64       `json:"max_estimated_output_rows,omitempty"`
	MaxEstimatedRowsExaminedPerScan *float64       `json:"max_estimated_rows_examined_per_scan,omitempty"`
}

type QueryResult struct {
	PlanSummary    *PlanSummary     `json:"plan_summary,omitempty"`
	QueryID        string           `json:"query_id"`
	Target         string           `json:"target"`
	Engine         string           `json:"engine"`
	Environment    string           `json:"environment"`
	Consistency    string           `json:"consistency"`
	Database       string           `json:"database"`
	Columns        []Column         `json:"columns"`
	Rows           []map[string]any `json:"rows"`
	RowCount       int              `json:"row_count"`
	Truncated      bool             `json:"truncated"`
	TruncatedCells int              `json:"truncated_cells"`
	DurationMS     int64            `json:"duration_ms"`
	CacheStatus    string           `json:"cache_status,omitempty"`
	CacheAgeMS     int64            `json:"cache_age_ms,omitempty"`
}

type Column struct {
	Name         string `json:"name"`
	DatabaseType string `json:"database_type,omitempty"`
	Nullable     bool   `json:"nullable,omitempty"`
}

type TableSummary struct {
	Schema string `json:"schema"`
	Name   string `json:"name"`
	Type   string `json:"type"`
}

type ColumnDescription struct {
	Name       string  `json:"name"`
	DataType   string  `json:"data_type"`
	ColumnType string  `json:"column_type"`
	Nullable   bool    `json:"nullable"`
	Default    *string `json:"default,omitempty"`
	Key        string  `json:"key,omitempty"`
	Extra      string  `json:"extra,omitempty"`
	Comment    string  `json:"comment,omitempty"`
}

type IndexDescription struct {
	Name        string   `json:"name"`
	Unique      bool     `json:"unique"`
	Columns     []string `json:"columns"`
	Primary     bool     `json:"primary,omitempty"`
	Method      string   `json:"method,omitempty"`
	Includes    []string `json:"includes,omitempty"`
	Expressions []string `json:"expressions,omitempty"`
	Predicate   string   `json:"predicate,omitempty"`
}

type TableDescription struct {
	Target      string              `json:"target"`
	Schema      string              `json:"schema"`
	Table       string              `json:"table"`
	Columns     []ColumnDescription `json:"columns"`
	Indexes     []IndexDescription  `json:"indexes"`
	ForeignKeys *[]ForeignKey       `json:"foreign_keys,omitempty"`
}

type Validation struct {
	Fingerprint string
	Tables      []string
	Cacheable   bool
}

type Target interface {
	Info() TargetInfo
	Close() error
}

type SQLTarget interface {
	Target
	ValidateQuery(sql string) (*Validation, error)
	Query(context.Context, QueryRequest) (*QueryResult, error)
	Explain(context.Context, QueryRequest) (*QueryResult, error)
	ListTables(context.Context, string, bool) ([]TableSummary, error)
	DescribeTable(context.Context, string, string, bool) (*TableDescription, error)
}
