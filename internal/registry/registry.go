package registry

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/your-org/readonly-db-mcp/internal/admission"
	"github.com/your-org/readonly-db-mcp/internal/audit"
	"github.com/your-org/readonly-db-mcp/internal/config"
	"github.com/your-org/readonly-db-mcp/internal/core"
	duckdbtarget "github.com/your-org/readonly-db-mcp/internal/dialects/duckdb"
	estarget "github.com/your-org/readonly-db-mcp/internal/dialects/elasticsearch"
	mongodbtarget "github.com/your-org/readonly-db-mcp/internal/dialects/mongodb"
	mysqltarget "github.com/your-org/readonly-db-mcp/internal/dialects/mysql"
	neo4jtarget "github.com/your-org/readonly-db-mcp/internal/dialects/neo4j"
	postgresqltarget "github.com/your-org/readonly-db-mcp/internal/dialects/postgresql"
	qdranttarget "github.com/your-org/readonly-db-mcp/internal/dialects/qdrant"
	redistarget "github.com/your-org/readonly-db-mcp/internal/dialects/redis"
	sqlitetarget "github.com/your-org/readonly-db-mcp/internal/dialects/sqlite"
	sqlservertarget "github.com/your-org/readonly-db-mcp/internal/dialects/sqlserver"
	"github.com/your-org/readonly-db-mcp/internal/metrics"
	"golang.org/x/sync/errgroup"
)

type Registry struct {
	mu      sync.RWMutex
	targets map[string]core.Target
}

func Open(ctx context.Context, cfg *config.Config, auditor audit.Auditor, recorder metrics.Recorder) (*Registry, error) {
	registry := &Registry{targets: make(map[string]core.Target, len(cfg.Targets))}
	controller := admission.New(admission.Config{
		Global: cfg.Limits.GlobalConcurrency, PerTarget: cfg.Limits.PerTargetConcurrency,
		MaxQueued: cfg.Limits.MaxQueuedRequests, QueueTimeout: cfg.Limits.QueueTimeout,
		MetadataReserved: cfg.Limits.WorkloadClasses.MetadataReserved,
		BatchMax:         cfg.Limits.WorkloadClasses.BatchMaxConcurrency,
		MaintenanceMax:   cfg.Limits.WorkloadClasses.MaintenanceMaxConcurrency,
	})
	controller.SetRecorder(recorder)
	names := make([]string, 0, len(cfg.Targets))
	for name := range cfg.Targets {
		names = append(names, name)
	}
	sort.Strings(names)

	targets, err := openAll(names, func(name string) (core.Target, error) {
		return openTarget(ctx, cfg.Targets[name], cfg.Limits, controller, auditor, recorder)
	})
	if err != nil {
		return nil, err
	}
	for i, name := range names {
		registry.targets[name] = targets[i]
	}
	return registry, nil
}

// openAll connects and verifies the named targets side by side, so startup
// costs about as long as the slowest target instead of the sum of all of
// them. Startup stays all-or-nothing: it returns either every target, in the
// order of names, or none of them. On failure it closes the targets that did
// open and reports every failure in the order of names, so the message does
// not depend on which connection happened to finish first.
func openAll(names []string, open func(name string) (core.Target, error)) ([]core.Target, error) {
	targets := make([]core.Target, len(names))
	failures := make([]error, len(names))
	var group errgroup.Group
	group.SetLimit(maxConcurrentOpens)
	for i, name := range names {
		group.Go(func() error {
			targets[i], failures[i] = open(name)
			return nil
		})
	}
	_ = group.Wait()
	if err := errors.Join(failures...); err != nil {
		for _, target := range targets {
			if target != nil {
				_ = target.Close()
			}
		}
		return nil, err
	}
	return targets, nil
}

// maxConcurrentOpens bounds simultaneous handshakes for large configurations.
const maxConcurrentOpens = 8

func openTarget(ctx context.Context, targetCfg *config.TargetConfig, limits config.Limits, controller *admission.Controller, auditor audit.Auditor, recorder metrics.Recorder) (core.Target, error) {
	switch targetCfg.Engine {
	case config.EngineElasticsearch:
		return asTarget(estarget.Open(ctx, targetCfg, limits, controller, auditor, recorder))
	case config.EngineQdrant:
		return asTarget(qdranttarget.Open(ctx, targetCfg, limits, controller, auditor, recorder))
	case config.EngineMongoDB:
		return asTarget(mongodbtarget.Open(ctx, targetCfg, limits, controller, auditor, recorder))
	case config.EngineMySQL:
		return asTarget(mysqltarget.Open(ctx, targetCfg, limits, controller, auditor, recorder))
	case config.EnginePostgreSQL:
		return asTarget(postgresqltarget.Open(ctx, targetCfg, limits, controller, auditor, recorder))
	case config.EngineSQLServer:
		return asTarget(sqlservertarget.Open(ctx, targetCfg, limits, controller, auditor, recorder))
	case config.EngineRedis:
		return asTarget(redistarget.Open(ctx, targetCfg, limits, controller, auditor, recorder))
	case config.EngineSQLite:
		return asTarget(sqlitetarget.Open(ctx, targetCfg, limits, controller, auditor, recorder))
	case config.EngineDuckDB:
		return asTarget(duckdbtarget.Open(ctx, targetCfg, limits, controller, auditor, recorder))
	case config.EngineNeo4j:
		return asTarget(neo4jtarget.Open(ctx, targetCfg, limits, controller, auditor, recorder))
	default:
		return nil, fmt.Errorf("unsupported database engine %q", targetCfg.Engine)
	}
}

// asTarget keeps a failed Open's nil pointer from becoming a non-nil
// core.Target, which openAll would then try to close.
func asTarget[T core.Target](target T, err error) (core.Target, error) {
	if err != nil {
		return nil, err
	}
	return target, nil
}

func (r *Registry) GetNeo4j(name string) (core.Neo4jTarget, error) {
	target, err := r.Get(name)
	if err != nil {
		return nil, err
	}
	n, ok := target.(core.Neo4jTarget)
	if !ok {
		return nil, errors.New("selected target is not Neo4j")
	}
	return n, nil
}

func (r *Registry) GetMySQLVector(name string) (core.MySQLVectorTarget, error) {
	target, err := r.Get(name)
	if err != nil {
		return nil, err
	}
	m, ok := target.(core.MySQLVectorTarget)
	if !ok {
		return nil, errors.New("selected target is not MySQL")
	}
	return m, nil
}

func (r *Registry) GetMongoDB(name string) (core.MongoDBTarget, error) {
	target, err := r.Get(name)
	if err != nil {
		return nil, err
	}
	m, ok := target.(core.MongoDBTarget)
	if !ok {
		return nil, errors.New("selected target is not MongoDB")
	}
	return m, nil
}

func (r *Registry) GetQdrant(name string) (core.QdrantTarget, error) {
	target, err := r.Get(name)
	if err != nil {
		return nil, err
	}
	q, ok := target.(core.QdrantTarget)
	if !ok {
		return nil, errors.New("selected target is not Qdrant")
	}
	return q, nil
}

func (r *Registry) GetElasticsearch(name string) (core.ElasticsearchTarget, error) {
	target, err := r.Get(name)
	if err != nil {
		return nil, err
	}
	es, ok := target.(core.ElasticsearchTarget)
	if !ok {
		return nil, errors.New("selected target is not Elasticsearch")
	}
	return es, nil
}

func (r *Registry) GetSQL(name string) (core.SQLTarget, error) {
	target, err := r.Get(name)
	if err != nil {
		return nil, err
	}
	sqlTarget, ok := target.(core.SQLTarget)
	if !ok {
		return nil, errors.New("selected target is not a SQL database")
	}
	return sqlTarget, nil
}

func (r *Registry) GetRedis(name string) (core.RedisTarget, error) {
	target, err := r.Get(name)
	if err != nil {
		return nil, err
	}
	redisTarget, ok := target.(core.RedisTarget)
	if !ok {
		return nil, errors.New("selected target is not Redis")
	}
	return redisTarget, nil
}

func (r *Registry) Get(name string) (core.Target, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if name == "" {
		return nil, errors.New("target is required")
	}
	target, ok := r.targets[name]
	if !ok {
		return nil, fmt.Errorf("target %q is not configured; call list_targets", name)
	}
	return target, nil
}

func (r *Registry) List() []core.TargetInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make([]core.TargetInfo, 0, len(r.targets))
	for _, target := range r.targets {
		result = append(result, target.Info())
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result
}

func (r *Registry) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	var errs []error
	for name, target := range r.targets {
		if err := target.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close target %q: %w", name, err))
		}
		delete(r.targets, name)
	}
	return errors.Join(errs...)
}
