package postgresql

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/your-org/readonly-db-mcp/internal/admission"
	"github.com/your-org/readonly-db-mcp/internal/audit"
	"github.com/your-org/readonly-db-mcp/internal/config"
	"github.com/your-org/readonly-db-mcp/internal/core"
	"github.com/your-org/readonly-db-mcp/internal/dialects/postgresql/vectorproof"
	"github.com/your-org/readonly-db-mcp/internal/metrics"
	"github.com/your-org/readonly-db-mcp/internal/queryplan"
)

type Target struct {
	vectorTypes     [2]uint32
	cfg             *config.TargetConfig
	limits          config.Limits
	db              *sql.DB
	policy          atomic.Pointer[Policy]
	admission       *admission.Controller
	auditor         audit.Auditor
	metrics         metrics.Recorder
	info            core.TargetInfo
	allowed, denied map[string]struct{}
	cache           *metadataCache
	policyRevision  string
	healthy         atomic.Bool
	lastAttested    atomic.Int64
	maintenanceStop context.CancelFunc
	maintenanceWG   sync.WaitGroup
}

func Open(ctx context.Context, cfg *config.TargetConfig, limits config.Limits, controller *admission.Controller, auditor audit.Auditor, recorder metrics.Recorder) (*Target, error) {
	password, err := cfg.Password()
	if err != nil {
		return nil, fmt.Errorf("target %q credentials: %w", cfg.Name, err)
	}
	db, err := openDB(cfg, password)
	password = ""
	if err != nil {
		return nil, fmt.Errorf("target %q connection setup: %w", cfg.Name, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			db.Close()
		}
	}()
	pingCtx, cancel := context.WithTimeout(ctx, cfg.Connection.ConnectTimeout)
	defer cancel()
	if db.PingContext(pingCtx) != nil {
		return nil, fmt.Errorf("target %q is unreachable", cfg.Name)
	}
	identity, err := verifyIdentityAndPrivileges(pingCtx, db, cfg)
	if err != nil {
		return nil, fmt.Errorf("target %q startup verification failed: %w", cfg.Name, err)
	}
	t := &Target{cfg: cfg, limits: limits, db: db, admission: controller, auditor: auditor, metrics: recorder, allowed: lowerSet(cfg.AllowedSchemas), denied: lowerSet(cfg.DeniedTables), cache: newMetadataCache(cfg.MetadataCache.IsEnabled(), cfg.MetadataCache.MaxEntries, cfg.MetadataCache.MaxBytes), policyRevision: postgresPolicyRevision(cfg), info: core.TargetInfo{Name: cfg.Name, Engine: cfg.Engine, Environment: cfg.Environment, Consistency: cfg.Consistency, Database: cfg.Database, Schemas: append([]string(nil), cfg.AllowedSchemas...), Healthy: true, ReadOnlyUser: true, ServerReadOnly: identity.readOnly, ParameterStyle: "$1", ServerVersion: identity.version}}
	t.policy.Store(targetPolicy(cfg, limits.MaxSQLBytes, identity.safeFunctions))
	if v := cfg.PostgreSQL.PGVector; v != nil {
		t.vectorTypes = identity.vector.DenseTypeOIDs()
		t.info.Capabilities = map[string]string{"dense_vectors": "pg16-vector0.8.2", "library_identity": "operator_asserted", "deployment_id": v.DeploymentID}
		t.info.PolicyRevision = t.policyRevision
	}
	t.healthy.Store(true)
	t.lastAttested.Store(time.Now().UnixNano())
	t.startPrivilegeRecheck()
	cleanup = false
	return t, nil
}

func openDB(c *config.TargetConfig, password string) (*sql.DB, error) {
	pc, err := pgx.ParseConfig("postgres://placeholder@localhost/placeholder?sslmode=disable")
	if err != nil {
		return nil, errors.New("initialize PostgreSQL configuration")
	}
	pc.Host = c.Host
	pc.Port = uint16(c.Port)
	pc.Database = c.Database
	pc.User = c.Username
	pc.Password = password
	pc.ConnectTimeout = c.Connection.ConnectTimeout
	pc.RuntimeParams = map[string]string{"application_name": c.PostgreSQL.ApplicationName, "search_path": "pg_catalog", "default_transaction_read_only": "on", "row_security": "on", "client_min_messages": "warning"}
	pc.Fallbacks = nil
	tlsCfg, err := postgresTLS(c)
	if err != nil {
		return nil, err
	}
	pc.TLSConfig = tlsCfg
	var options []stdlib.OptionOpenDB
	if v := c.PostgreSQL.PGVector; v != nil {
		pc.DefaultQueryExecMode = pgx.QueryExecModeDescribeExec
		options = append(options, stdlib.OptionAfterConnect(func(ctx context.Context, conn *pgx.Conn) error { return registerVectorText(ctx, conn, v.Schema) }))
	}
	db := stdlib.OpenDB(*pc, options...)
	db.SetMaxOpenConns(c.Connection.MaxOpen)
	db.SetMaxIdleConns(c.Connection.MaxIdle)
	db.SetConnMaxLifetime(c.Connection.MaxLifetime)
	db.SetConnMaxIdleTime(c.Connection.MaxIdleTime)
	return db, nil
}
func postgresTLS(c *config.TargetConfig) (*tls.Config, error) {
	if c.TLS.Mode == config.TLSDisabled {
		return nil, nil
	}
	tc := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: c.TLS.ServerName}
	if c.TLS.Mode == config.TLSRequired {
		tc.InsecureSkipVerify = true
	} else {
		pem, err := os.ReadFile(c.TLS.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read TLS CA file: %w", err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("TLS CA file contains no certificates")
		}
		tc.RootCAs = roots
	}
	if c.TLS.CertFile != "" {
		cert, err := tls.LoadX509KeyPair(c.TLS.CertFile, c.TLS.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load TLS client certificate: %w", err)
		}
		tc.Certificates = []tls.Certificate{cert}
	}
	return tc, nil
}

type identity struct {
	vector        *vectorproof.Snapshot
	version       string
	readOnly      bool
	safeFunctions map[string]struct{}
}

func verifyIdentityAndPrivileges(ctx context.Context, db *sql.DB, c *config.TargetConfig) (identity, error) {
	if c.PostgreSQL.PGVector != nil {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return identity{}, err
		}
		defer tx.Rollback()
		return verifyIdentityOn(ctx, tx, c)
	}
	return verifyIdentityOn(ctx, db, c)
}

type postgresInspector interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func verifyIdentityOn(ctx context.Context, db postgresInspector, c *config.TargetConfig) (identity, error) {
	var current, session, database, version string
	var versionNum int
	var recovery, readOnly bool
	err := db.QueryRowContext(ctx, `SELECT current_user, session_user, current_database(), current_setting('server_version'), current_setting('server_version_num')::int, pg_is_in_recovery(), current_setting('transaction_read_only')::bool`).Scan(&current, &session, &database, &version, &versionNum, &recovery, &readOnly)
	if err != nil {
		return identity{}, errors.New("inspect PostgreSQL identity")
	}
	if current != c.Username || session != c.Username || database != c.Database {
		return identity{}, errors.New("connected PostgreSQL identity does not match configuration")
	}
	major := versionNum / 10000
	if major < 15 || major > 17 {
		return identity{}, fmt.Errorf("PostgreSQL major version %d is not supported", major)
	}
	if c.PostgreSQL.RequireHotStandby && !recovery {
		return identity{}, errors.New("target is not a hot standby")
	}
	var super, createdb, createrole, repl, bypass bool
	var oid int64
	if db.QueryRowContext(ctx, `SELECT oid, rolsuper, rolcreatedb, rolcreaterole, rolreplication, rolbypassrls FROM pg_catalog.pg_roles WHERE rolname=current_user`).Scan(&oid, &super, &createdb, &createrole, &repl, &bypass) != nil {
		return identity{}, errors.New("inspect PostgreSQL role attributes")
	}
	if super || createdb || createrole || repl || bypass {
		return identity{}, errors.New("PostgreSQL role has forbidden attributes")
	}
	var count int
	checks := []struct{ q, msg string }{
		{`SELECT count(*) FROM pg_catalog.pg_auth_members WHERE member=$1`, `PostgreSQL role memberships are not allowed`},
		{`SELECT count(*) FROM pg_catalog.pg_database WHERE datdba=$1`, `PostgreSQL role must not own databases`},
		{`SELECT count(*) FROM pg_catalog.pg_namespace WHERE nspowner=$1`, `PostgreSQL role must not own schemas`},
		{`SELECT count(*) FROM pg_catalog.pg_class WHERE relowner=$1`, `PostgreSQL role must not own relations`},
		{`SELECT count(*) FROM pg_catalog.pg_proc WHERE proowner=$1`, `PostgreSQL role must not own functions`},
		{`SELECT count(*) FROM pg_catalog.pg_type WHERE typowner=$1`, `PostgreSQL role must not own types`},
	}
	for _, x := range checks {
		if db.QueryRowContext(ctx, x.q, oid).Scan(&count) != nil {
			return identity{}, errors.New("inspect PostgreSQL ownership")
		}
		if count > 0 {
			return identity{}, errors.New(x.msg)
		}
	}
	var connect, create, temp bool
	if db.QueryRowContext(ctx, `SELECT has_database_privilege(current_user,current_database(),'CONNECT'),has_database_privilege(current_user,current_database(),'CREATE'),has_database_privilege(current_user,current_database(),'TEMP')`).Scan(&connect, &create, &temp) != nil {
		return identity{}, errors.New("inspect PostgreSQL database privileges")
	}
	if !connect || create || temp {
		return identity{}, errors.New("PostgreSQL database privileges are not strictly read-only")
	}
	if db.QueryRowContext(ctx, `SELECT count(*) FROM pg_catalog.pg_database WHERE datallowconn AND datname<>current_database() AND has_database_privilege(current_user,oid,'CONNECT')`).Scan(&count) != nil {
		return identity{}, errors.New("inspect cross-database PostgreSQL privileges")
	}
	if count > 0 {
		return identity{}, errors.New("PostgreSQL role can connect outside the configured database")
	}
	allowed := lowerSet(c.AllowedSchemas)
	schemaUsage := lowerSet(c.AllowedSchemas)
	if v := c.PostgreSQL.PGVector; v != nil {
		schemaUsage[v.Schema] = struct{}{}
		schemaUsage[v.HelperSchema] = struct{}{}
	}
	rows, err := db.QueryContext(ctx, `SELECT nspname,has_schema_privilege(current_user,oid,'USAGE'),has_schema_privilege(current_user,oid,'CREATE') FROM pg_catalog.pg_namespace WHERE nspname NOT LIKE 'pg_%' AND nspname<>'information_schema'`)
	if err != nil {
		return identity{}, errors.New("inspect PostgreSQL schema privileges")
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		var usage, create bool
		if rows.Scan(&n, &usage, &create) != nil {
			return identity{}, errors.New("read PostgreSQL schema privileges")
		}
		_, ok := schemaUsage[strings.ToLower(n)]
		if create || (!ok && usage) || (ok && !usage) {
			return identity{}, errors.New("PostgreSQL schema privileges exceed configured scope")
		}
	}
	if rows.Err() != nil {
		return identity{}, errors.New("incomplete PostgreSQL schema privileges")
	}
	rows.Close()
	rows, err = db.QueryContext(ctx, `
		SELECT n.nspname,
		       c.relname,
		       c.relkind,
		       has_table_privilege(current_user,c.oid,'SELECT'),
		       has_table_privilege(current_user,c.oid,'INSERT'),
		       has_table_privilege(current_user,c.oid,'UPDATE'),
		       has_table_privilege(current_user,c.oid,'DELETE'),
		       has_table_privilege(current_user,c.oid,'TRUNCATE'),
		       has_table_privilege(current_user,c.oid,'REFERENCES'),
		       has_table_privilege(current_user,c.oid,'TRIGGER'),
		       EXISTS (
		           SELECT 1 FROM pg_catalog.pg_attribute a
		           WHERE a.attrelid=c.oid AND a.attnum>0 AND NOT a.attisdropped
		             AND has_column_privilege(current_user,c.oid,a.attnum,'SELECT')
		       ),
		       EXISTS (
		           SELECT 1 FROM pg_catalog.pg_attribute a
		           WHERE a.attrelid=c.oid AND a.attnum>0 AND NOT a.attisdropped
		             AND (has_column_privilege(current_user,c.oid,a.attnum,'INSERT')
		                  OR has_column_privilege(current_user,c.oid,a.attnum,'UPDATE')
		                  OR has_column_privilege(current_user,c.oid,a.attnum,'REFERENCES'))
		       ),
		       CASE WHEN c.relkind='S'
		            THEN has_sequence_privilege(current_user,c.oid,'USAGE')
		                 OR has_sequence_privilege(current_user,c.oid,'UPDATE')
		            ELSE false END
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
		WHERE n.nspname NOT LIKE 'pg_%'
		  AND n.nspname<>'information_schema'
		  AND c.relkind IN ('r','p','v','m','f','S')`)
	if err != nil {
		return identity{}, errors.New("inspect PostgreSQL relation privileges")
	}
	defer rows.Close()
	for rows.Next() {
		var schema, name, kind string
		var sel, ins, upd, del, trunc, refs, trig, columnSelect, columnWrite, sequenceWrite bool
		if rows.Scan(&schema, &name, &kind, &sel, &ins, &upd, &del, &trunc, &refs, &trig, &columnSelect, &columnWrite, &sequenceWrite) != nil {
			return identity{}, errors.New("read PostgreSQL relation privileges")
		}
		_, ok := allowed[strings.ToLower(schema)]
		if ins || upd || del || trunc || refs || trig || columnWrite || sequenceWrite || (!ok && (sel || columnSelect)) {
			return identity{}, errors.New("PostgreSQL relation privileges are not strictly SELECT-only")
		}
	}
	if rows.Err() != nil {
		return identity{}, errors.New("incomplete PostgreSQL relation privileges")
	}
	rows.Close()
	var vector *vectorproof.Snapshot
	if c.PostgreSQL.PGVector != nil {
		tx, ok := db.(*sql.Tx)
		if !ok {
			return identity{}, errors.New("vector attestation requires one transaction")
		}
		vector, err = attestVector(ctx, tx, c)
		if err != nil {
			return identity{}, err
		}
	} else {
		if db.QueryRowContext(ctx, `SELECT count(*) FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid=p.pronamespace WHERE n.nspname NOT IN ('pg_catalog','information_schema') AND has_function_privilege(current_user,p.oid,'EXECUTE')`).Scan(&count) != nil {
			return identity{}, errors.New("inspect PostgreSQL function privileges")
		}
		if count > 0 {
			return identity{}, errors.New("PostgreSQL role can execute untrusted functions")
		}
	}
	safeFunctions := map[string]struct{}{}
	rows, err = db.QueryContext(ctx, `SELECT p.proname,bool_and(NOT p.prosecdef AND (p.provolatile<>'v' OR p.proname=ANY($1::text[]))) FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid=p.pronamespace WHERE n.nspname='pg_catalog' AND p.prokind IN ('f','a','w') GROUP BY p.proname`, []string{"random", "setseed", "clock_timestamp", "timeofday", "gen_random_uuid"})
	if err != nil {
		return identity{}, errors.New("build PostgreSQL function capability catalog")
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var safe bool
		if rows.Scan(&name, &safe) != nil {
			return identity{}, errors.New("read PostgreSQL function capability catalog")
		}
		if safe {
			if _, danger := dangerousFunctions[strings.ToLower(name)]; !danger {
				safeFunctions[strings.ToLower(name)] = struct{}{}
			}
		}
	}
	if rows.Err() != nil {
		return identity{}, errors.New("read PostgreSQL function capability catalog")
	}
	return identity{version: version, readOnly: readOnly, safeFunctions: safeFunctions, vector: vector}, nil
}
func (t *Target) Info() core.TargetInfo {
	x := t.info
	x.Healthy = t.requireHealthy() == nil
	x.Schemas = append([]string(nil), x.Schemas...)
	if t.info.Capabilities != nil {
		x.Capabilities = map[string]string{}
		for k, v := range t.info.Capabilities {
			x.Capabilities[k] = v
		}
	}
	return x
}
func (t *Target) ValidateQuery(q string) (*core.Validation, error) {
	return t.policy.Load().Validate(q, -1)
}
func (t *Target) Query(ctx context.Context, r core.QueryRequest) (*core.QueryResult, error) {
	v, err := t.policy.Load().Validate(r.SQL, len(r.Parameters))
	if err != nil {
		t.audit(ctx, audit.Event{Target: t.cfg.Name, Operation: "query_select", Decision: "rejected", Reason: err.Error()})
		return nil, err
	}
	return t.execute(ctx, "query_select", r.SQL, r, v)
}
func (t *Target) Explain(ctx context.Context, r core.QueryRequest) (*core.QueryResult, error) {
	v, err := t.policy.Load().Validate(r.SQL, len(r.Parameters))
	if err != nil {
		return nil, err
	}
	return t.execute(ctx, "query_explain", "EXPLAIN (FORMAT JSON, ANALYZE FALSE, VERBOSE FALSE, COSTS TRUE) "+r.SQL, r, v)
}
func (t *Target) execute(ctx context.Context, op, q string, r core.QueryRequest, v *core.Validation) (*core.QueryResult, error) {
	if err := validateVectorOptions(r.PostgreSQLOptions, t.cfg.PostgreSQL.PGVector != nil); err != nil {
		return nil, err
	}
	if err := t.requireHealthy(); err != nil {
		return nil, err
	}
	started := time.Now()
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = t.limits.DefaultTimeout
	}
	if timeout > t.limits.MaxTimeout {
		return nil, fmt.Errorf("requested timeout exceeds configured maximum")
	}
	maxRows := r.MaxRows
	if maxRows <= 0 {
		maxRows = t.limits.MaxRows
	}
	if maxRows > t.limits.MaxRows {
		return nil, fmt.Errorf("requested row limit exceeds configured maximum")
	}
	if len(r.Parameters) > t.limits.MaxParameters {
		return nil, fmt.Errorf("query has too many parameters")
	}
	if err := validateParameters(r.Parameters, t.limits.MaxParameterBytes, t.limits.MaxParameterValueBytes); err != nil {
		return nil, err
	}
	qctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	permit, err := t.admission.Acquire(qctx, t.cfg.Name, admission.Interactive)
	if err != nil {
		return nil, fmt.Errorf("query concurrency limit: %w", err)
	}
	defer permit.Release()
	if err := t.requireHealthy(); err != nil {
		return nil, err
	}
	opts := &sql.TxOptions{ReadOnly: true}
	if t.cfg.PostgreSQL.PGVector != nil {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := t.db.BeginTx(qctx, opts)
	if err != nil {
		return nil, sanitize(err)
	}
	defer tx.Rollback()
	serverTimeout := timeout - t.cfg.PostgreSQL.StatementTimeoutMargin
	if serverTimeout <= 0 {
		serverTimeout = timeout
	}
	if _, err = tx.ExecContext(qctx, `SELECT pg_catalog.set_config('statement_timeout',$1,true)`, strconv.FormatInt(serverTimeout.Milliseconds(), 10)); err != nil {
		return nil, sanitize(err)
	}
	if err = t.prepareVector(qctx, tx, r); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(qctx, q, r.Parameters...)
	if err != nil {
		return nil, sanitize(err)
	}
	defer rows.Close()
	result, err := t.collect(rows, maxRows, t.limits.MaxResultBytes)
	if err != nil {
		return nil, err
	}
	result.QueryID = uuid.NewString()
	result.Target = t.cfg.Name
	result.Engine = t.cfg.Engine
	result.Environment = t.cfg.Environment
	result.Consistency = t.cfg.Consistency
	result.Database = t.cfg.Database
	result.DurationMS = time.Since(started).Milliseconds()
	if err = enforceBudget(result, t.limits.MaxResultBytes); err != nil {
		return nil, err
	}
	encoded, _ := json.Marshal(result)
	responseBytes := len(encoded)
	if op == "query_explain" {
		responseBytes += queryplan.Attach(result, t.limits.MaxResultBytes-responseBytes)
	}
	t.audit(qctx, audit.Event{QueryID: result.QueryID, Target: t.cfg.Name, Operation: op, Fingerprint: v.Fingerprint, Tables: v.Tables, Decision: "allowed", Rows: result.RowCount, Truncated: result.Truncated, Duration: time.Since(started), ResponseBytes: responseBytes})
	return result, nil
}
func (t *Target) collect(rows *sql.Rows, maxRows, byteBudget int) (*core.QueryResult, error) {
	names, err := rows.Columns()
	if err != nil {
		return nil, errors.New("read result columns")
	}
	if len(names) > 1024 {
		return nil, errors.New("query result has too many columns")
	}
	types, _ := rows.ColumnTypes()
	names = uniqueNames(names)
	cols := make([]core.Column, len(names))
	for i, n := range names {
		nullable, _ := types[i].Nullable()
		cols[i] = core.Column{Name: n, DatabaseType: types[i].DatabaseTypeName(), Nullable: nullable}
	}
	out := &core.QueryResult{Columns: cols, Rows: make([]map[string]any, 0, min(maxRows, 32))}
	used := 0
	for rows.Next() {
		if len(out.Rows) >= maxRows {
			out.Truncated = true
			break
		}
		vals := make([]any, len(names))
		dest := make([]any, len(names))
		for i := range vals {
			dest[i] = &vals[i]
		}
		if rows.Scan(dest...) != nil {
			return nil, errors.New("scan query result")
		}
		row := map[string]any{}
		for i, v := range vals {
			n, tr := normalize(v, t.limits.MaxCellBytes)
			if t.cfg.PostgreSQL.PGVector != nil && (cols[i].DatabaseType == "VECTOR" || cols[i].DatabaseType == "HALFVEC") {
				var err error
				n, tr, err = normalizeVector(v, strings.ToLower(cols[i].DatabaseType), t.limits.MaxCellBytes)
				if err != nil {
					return nil, err
				}
			}
			if tr {
				out.TruncatedCells++
			}
			row[names[i]] = n
		}
		b, _ := json.Marshal(row)
		if used+len(b) > byteBudget {
			out.Truncated = true
			break
		}
		used += len(b)
		out.Rows = append(out.Rows, row)
	}
	if rows.Err() != nil {
		return nil, sanitize(rows.Err())
	}
	out.RowCount = len(out.Rows)
	return out, nil
}
func normalize(v any, max int) (any, bool) {
	switch x := v.(type) {
	case nil:
		return nil, false
	case time.Time:
		return x.Format(time.RFC3339Nano), false
	case []byte:
		tr := len(x) > max
		if tr {
			x = x[:max]
		}
		if utf8.Valid(x) {
			return string(x), tr
		}
		return "base64:" + base64.StdEncoding.EncodeToString(x), tr
	case string:
		if len(x) <= max {
			return x, false
		}
		cut := max
		for cut > 0 && !utf8.RuneStart(x[cut]) {
			cut--
		}
		return x[:cut], true
	case int64:
		if x > 1<<53-1 || x < -(1<<53-1) {
			return strconv.FormatInt(x, 10), false
		}
		return x, false
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return map[string]string{"type": "float64", "value": strconv.FormatFloat(x, 'g', -1, 64)}, false
		}
		return x, false
	default:
		return fmt.Sprint(x), false
	}
}
func enforceBudget(r *core.QueryResult, max int) error {
	b, err := json.Marshal(r)
	if err != nil {
		return errors.New("encode query result")
	}
	if len(b) <= max {
		return nil
	}
	all := r.Rows
	lo, hi := 0, len(all)
	for lo < hi {
		m := (lo + hi + 1) / 2
		r.Rows = all[:m]
		r.RowCount = m
		b, _ = json.Marshal(r)
		if len(b) <= max {
			lo = m
		} else {
			hi = m - 1
		}
	}
	r.Rows = all[:lo]
	r.RowCount = lo
	r.Truncated = true
	b, _ = json.Marshal(r)
	if len(b) > max {
		return errors.New("query result metadata exceeds configured result-byte limit")
	}
	return nil
}
func uniqueNames(v []string) []string {
	seen := map[string]int{}
	out := make([]string, len(v))
	for i, x := range v {
		seen[x]++
		out[i] = x
		if seen[x] > 1 {
			out[i] = fmt.Sprintf("%s#%d", x, seen[x])
		}
	}
	return out
}
func sanitize(err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return fmt.Errorf("database rejected query (PostgreSQL SQLSTATE %s)", pe.Code)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("query timed out")
	}
	if errors.Is(err, context.Canceled) {
		return errors.New("query was canceled")
	}
	return errors.New("database query failed")
}
func (t *Target) audit(ctx context.Context, e audit.Event) {
	if t.auditor != nil {
		t.auditor.Record(ctx, e)
	}
}
func (t *Target) requireHealthy() error {
	if !t.healthy.Load() {
		return errors.New("PostgreSQL target failed its latest privilege attestation")
	}
	if interval := t.cfg.PostgreSQL.PrivilegeRecheck; interval > 0 {
		lastAttested := t.lastAttested.Load()
		if lastAttested == 0 || time.Since(time.Unix(0, lastAttested)) > 2*interval {
			return errors.New("PostgreSQL target failed its latest privilege attestation")
		}
	}
	return nil
}

// Rechecks share admission and pool budgets with requests, but never wait for
// running queries to release a target-wide lock. Policies are immutable snapshots
// published atomically; health and freshness are atomic as well. New requests
// fail closed after a failed/expired check. Vector requests additionally attest
// their own read-only transaction immediately before binding and execution.
func (t *Target) startPrivilegeRecheck() {
	ctx, cancel := context.WithCancel(context.Background())
	t.maintenanceStop = cancel
	t.maintenanceWG.Add(1)
	go func() {
		defer t.maintenanceWG.Done()
		ticker := time.NewTicker(t.cfg.PostgreSQL.PrivilegeRecheck)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				checkCtx, checkCancel := context.WithTimeout(ctx, t.cfg.Connection.ConnectTimeout)
				permit, err := t.admission.Acquire(checkCtx, t.cfg.Name, admission.Maintenance)
				if err == nil {
					identity, verifyErr := verifyIdentityAndPrivileges(checkCtx, t.db, t.cfg)
					if verifyErr == nil && identity.vector != nil && identity.vector.DenseTypeOIDs() != t.vectorTypes {
						verifyErr = errors.New("vector type identities changed; reopen the target")
					}
					err = verifyErr
					if err == nil {
						t.policy.Store(targetPolicy(t.cfg, t.limits.MaxSQLBytes, identity.safeFunctions))
						t.lastAttested.Store(time.Now().UnixNano())
						t.healthy.Store(true)
					} else {
						t.healthy.Store(false)
					}
					permit.Release()
				} else {
					t.healthy.Store(false)
				}
				checkCancel()
			}
		}
	}()
}

func validateParameters(parameters []any, totalLimit, valueLimit int) error {
	used := 0
	for _, value := range parameters {
		size := 0
		switch x := value.(type) {
		case nil, bool, float64:
			size = 8
		case string:
			size = len(x)
		default:
			return errors.New("parameters must be JSON scalars; encode large integers as strings")
		}
		if valueLimit > 0 && size > valueLimit {
			return errors.New("SQL parameter exceeds the per-value byte limit")
		}
		used += size
		if totalLimit > 0 && used > totalLimit {
			return errors.New("SQL parameters exceed the total byte limit")
		}
	}
	return nil
}
func parameterBytes(parameters []any) int {
	total := 0
	for _, value := range parameters {
		switch x := value.(type) {
		case string:
			total += len(x)
		case nil, bool, float64:
			total += 8
		}
	}
	return total
}

func (t *Target) Close() error {
	if t.maintenanceStop != nil {
		t.maintenanceStop()
		t.maintenanceWG.Wait()
	}
	t.cache.clear()
	return t.db.Close()
}
func postgresPolicyRevision(c *config.TargetConfig) string {
	vector, _ := json.Marshal(c.PostgreSQL.PGVector)
	sum := sha256.Sum256([]byte(strings.ToLower(c.Engine+"\x00"+c.Database+"\x00"+strings.Join(c.AllowedSchemas, "\x00")+"\x00"+strings.Join(c.DeniedTables, "\x00")) + string(vector)))
	return hex.EncodeToString(sum[:12])
}
