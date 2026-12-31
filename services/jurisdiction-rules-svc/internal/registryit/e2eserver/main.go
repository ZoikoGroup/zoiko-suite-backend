//go:build integration

// Command e2eserver runs the REAL jurisdiction-rules-svc HTTP handlers (production routes, the production unit of work, the
// production §4 envelope middleware in strict mode) against a Postgres the caller names, and nothing else. It exists so a test
// in another module (obligations-svc, whose module cannot import this one's internal packages) can exercise the real rule
// resolution over its public HTTP surface. Only the authorization decision is stubbed (it permits every action, as the
// suite's recordingAuthz does) and events are not published. It is never built without the integration tag.
//
//	E2E_JUR_DSN   Postgres DSN (a database whose name contains "test"); the migrations are applied to it when E2E_MIGRATE=1
//	E2E_ADDR      listen address (default 127.0.0.1:0)
//
// It prints "LISTENING http://host:port" once it serves.
package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/jurisdiction-rules-svc/internal/domain"
	"zoiko.io/jurisdiction-rules-svc/internal/envelope"
	"zoiko.io/jurisdiction-rules-svc/internal/events"
	"zoiko.io/jurisdiction-rules-svc/internal/handler"
	"zoiko.io/jurisdiction-rules-svc/internal/store"
)

type allowAll struct{}

func (allowAll) Authorize(context.Context, string, string, string, string, *envelope.Envelope) error {
	return nil
}

// noEvents publishes nothing: no broker is part of this run.
type noEvents struct{}

func (noEvents) PublishJurisdictionCreated(context.Context, domain.Jurisdiction, string) error {
	return nil
}
func (noEvents) PublishJurisdictionDeactivated(context.Context, domain.Jurisdiction, string) error {
	return nil
}
func (noEvents) PublishRuleUpdated(context.Context, domain.JurisdictionRule, string) error {
	return nil
}
func (noEvents) PublishRuleActivated(context.Context, domain.JurisdictionRule, string) error {
	return nil
}
func (noEvents) PublishLegalDriftDetected(context.Context, domain.JurisdictionRule, domain.DriftEvent, string) error {
	return nil
}
func (noEvents) FlushPending(context.Context, store.Querier) error { return nil }

var _ events.Publisher = noEvents{}

func (noEvents) PublishRegistryEvent(context.Context, string, string, string, string, map[string]any) error {
	return nil
}

func main() {
	ctx := context.Background()
	dsn := os.Getenv("E2E_JUR_DSN")
	if dsn == "" || !strings.Contains(strings.ToLower(dsn), "test") {
		fmt.Fprintln(os.Stderr, "E2E_JUR_DSN must name a database whose name contains \"test\"")
		os.Exit(2)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		fmt.Fprintln(os.Stderr, "pool:", err)
		os.Exit(1)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "ping:", err)
		os.Exit(1)
	}
	if os.Getenv("E2E_MIGRATE") == "1" {
		_, self, _, _ := runtime.Caller(0)
		files, _ := filepath.Glob(filepath.Join(filepath.Dir(self), "..", "..", "..", "deployments", "migrations", "*.up.sql"))
		sort.Strings(files)
		if len(files) == 0 {
			fmt.Fprintln(os.Stderr, "no migrations found")
			os.Exit(1)
		}
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err == nil {
				_, err = pool.Exec(ctx, string(b))
			}
			if err != nil {
				fmt.Fprintf(os.Stderr, "migration %s: %v\n", filepath.Base(f), err)
				os.Exit(1)
			}
		}
	}
	log := zap.NewNop()
	st := store.New(pool, log)
	r := chi.NewRouter()
	r.Use(envelope.MiddlewareWithMode(envelope.WithReadOnlyPosts(envelope.ServicePolicy()), envelope.ModeStrict, nil))
	r.Use(handler.UnitOfWork(st, log))
	pub := noEvents{}
	h := handler.New(st, allowAll{}, pub, "platform-scope", log).WithRegistry(st, pub).WithAggregateVersions(st)
	handler.RegisterRoutes(r, h)

	addr := os.Getenv("E2E_ADDR")
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "listen:", err)
		os.Exit(1)
	}
	fmt.Printf("LISTENING http://%s\n", ln.Addr().String())
	_ = os.Stdout.Sync()
	if err := http.Serve(ln, r); err != nil {
		fmt.Fprintln(os.Stderr, "serve:", err)
		os.Exit(1)
	}
}
