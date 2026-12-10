package registry

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/your-org/readonly-db-mcp/internal/config"
	"github.com/your-org/readonly-db-mcp/internal/core"
)

type fakeTarget struct {
	name   string
	closed atomic.Int32
}

func (f *fakeTarget) Info() core.TargetInfo { return core.TargetInfo{Name: f.name} }
func (f *fakeTarget) Close() error          { f.closed.Add(1); return nil }

// Every open call waits until all of them are in flight. Opening targets one
// at a time could never satisfy that, so this does not depend on timing.
func TestOpenAllRunsTargetsConcurrently(t *testing.T) {
	names := []string{"a", "b", "c", "d"}
	var inFlight sync.WaitGroup
	inFlight.Add(len(names))
	together := make(chan struct{})
	go func() { inFlight.Wait(); close(together) }()

	targets, err := openAll(names, func(name string) (core.Target, error) {
		inFlight.Done()
		select {
		case <-together:
			return &fakeTarget{name: name}, nil
		case <-time.After(10 * time.Second):
			return nil, errors.New("targets were opened one at a time")
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, name := range names {
		if targets[i].Info().Name != name {
			t.Fatalf("target %d is %q, want %q", i, targets[i].Info().Name, name)
		}
	}
}

func TestOpenAllIsAllOrNothing(t *testing.T) {
	names := []string{"a", "b", "c", "d", "e"}
	var mu sync.Mutex
	opened := map[string]*fakeTarget{}
	targets, err := openAll(names, func(name string) (core.Target, error) {
		switch name {
		case "b":
			// The later-named failure finishes first; the report must not care.
			time.Sleep(30 * time.Millisecond)
			return nil, errors.New(`target "b" is unreachable`)
		case "d":
			return nil, errors.New(`target "d" is not read-only`)
		}
		target := &fakeTarget{name: name}
		mu.Lock()
		opened[name] = target
		mu.Unlock()
		return target, nil
	})
	if targets != nil {
		t.Fatalf("partial startup returned %d targets", len(targets))
	}
	if err == nil || err.Error() != "target \"b\" is unreachable\ntarget \"d\" is not read-only" {
		t.Fatalf("failures were not reported together in name order: %v", err)
	}
	for _, name := range []string{"a", "c", "e"} {
		if closed := opened[name].closed.Load(); closed != 1 {
			t.Fatalf("target %q that did open was closed %d times", name, closed)
		}
	}
}

func TestOpenAllBoundsConcurrentHandshakes(t *testing.T) {
	names := make([]string, 4*maxConcurrentOpens)
	for i := range names {
		names[i] = fmt.Sprintf("target-%02d", i)
	}
	var current, peak atomic.Int32
	if _, err := openAll(names, func(name string) (core.Target, error) {
		now := current.Add(1)
		for {
			seen := peak.Load()
			if now <= seen || peak.CompareAndSwap(seen, now) {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
		current.Add(-1)
		return &fakeTarget{name: name}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if peak.Load() > maxConcurrentOpens {
		t.Fatalf("%d targets were opening at once, limit is %d", peak.Load(), maxConcurrentOpens)
	}
}

func sqliteRegistryConfig(t *testing.T, files ...string) (*config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	yaml := "server:\n  transport: stdio\n  strict_startup: true\ntargets:\n"
	for _, file := range files {
		writer, err := sql.Open("sqlite3", filepath.Join(dir, file+".db"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Exec("CREATE TABLE items(name TEXT); INSERT INTO items(name) VALUES ('" + file + "')"); err != nil {
			t.Fatal(err)
		}
		writer.Close()
		yaml += "  " + file + ":\n    engine: sqlite\n    environment: local\n    sqlite:\n      root: .\n      file: " + file + ".db\n"
	}
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, dir
}

func TestOpenStartsEveryConfiguredTarget(t *testing.T) {
	files := []string{"alpha", "bravo", "charlie", "delta", "echo"}
	cfg, _ := sqliteRegistryConfig(t, files...)
	r, err := Open(context.Background(), cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if listed := r.List(); len(listed) != len(files) {
		t.Fatalf("listed %d targets, want %d", len(listed), len(files))
	}
	for _, file := range files {
		target, err := r.GetSQL(file)
		if err != nil {
			t.Fatal(err)
		}
		result, err := target.Query(context.Background(), core.QueryRequest{SQL: "SELECT name FROM items"})
		if err != nil || result.RowCount != 1 || result.Rows[0]["name"] != file {
			t.Fatalf("target %q answered %#v, %v", file, result, err)
		}
	}
}

func TestOpenFailsWhenOneTargetCannotStart(t *testing.T) {
	cfg, dir := sqliteRegistryConfig(t, "alpha", "bravo", "charlie")
	if err := os.Remove(filepath.Join(dir, "bravo.db")); err != nil {
		t.Fatal(err)
	}
	r, err := Open(context.Background(), cfg, nil, nil)
	if err == nil {
		r.Close()
		t.Fatal("registry started without one of its targets")
	}
	if r != nil || !strings.Contains(err.Error(), "bravo") {
		t.Fatalf("registry=%v err=%v", r, err)
	}
}
