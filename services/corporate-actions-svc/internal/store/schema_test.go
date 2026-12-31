package store_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func migrationsDir() string {
	_, filename, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(filename), "../../deployments/migrations")
}

// migrationFiles returns the migration files with the given suffix, in version order.
func migrationFiles(t *testing.T, suffix string) []string {
	t.Helper()
	all, err := filepath.Glob(filepath.Join(migrationsDir(), "*"+suffix))
	if err != nil || len(all) == 0 {
		t.Fatalf("no %s migrations found: %v", suffix, err)
	}
	sort.Strings(all)
	return all
}

func applyMigrationFile(t *testing.T, pool *pgxpool.Pool, path string) {
	t.Helper()
	sql, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), string(sql)); err != nil {
		t.Fatalf("apply migration %s: %v", filepath.Base(path), err)
	}
}

// resetSchema gives the test an empty database with every migration applied, in order, so each test runs against
// the schema the service actually ships (row_version included), not a hand-picked subset of it.
func resetSchema(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatalf("reset schema: %v", err)
	}
	for _, f := range migrationFiles(t, ".up.sql") {
		applyMigrationFile(t, pool, f)
	}
}
