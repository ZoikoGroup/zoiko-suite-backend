// Package idemarchive is the scheduled archiver of completed idempotency claims (CTO directive D7). It only COPIES: nothing in
// this service deletes a claim, and no purge is shipped. It runs only for the tenants it is explicitly given (the table is
// FORCE row-level secured, so the service cannot discover tenants itself, and archiving a tenant nobody named would be a guess),
// archives only claims that completed at least the 30-day minimum ago, and after every pass verifies the archive against the
// hot rows and reports the monitoring figures the directive asks for.
package idemarchive

import (
	"context"
	"time"

	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/store"
)

// Store is the slice of PgStore the archiver uses.
type Store interface {
	ArchiveCompletedCommands(ctx context.Context, tenantID string, olderThan time.Time, limit int) (int, error)
	VerifyCommandArchive(ctx context.Context, tenantID string, limit int) ([]string, error)
	IdempotencyStats(ctx context.Context, tenantID string) (*store.IdempotencyStats, error)
}

// Config of one archiver. Age is clamped UP to store.MinIdempotencyArchiveAge, never below it.
type Config struct {
	Tenants  []string
	Interval time.Duration
	Age      time.Duration
	Batch    int
}

// Result of one pass over one tenant, returned so a caller (and the tests) can see exactly what happened.
type Result struct {
	TenantID    string
	Archived    int
	Differences []string
	Stats       *store.IdempotencyStats
	Err         error
}

// Pass archives (in batches until a batch comes back short), then verifies and reads the stats, for one tenant. A failure of any
// step is reported in Result.Err and stops that tenant's pass; it never affects another tenant's.
func Pass(ctx context.Context, st Store, tenantID string, age time.Duration, batch int, now time.Time) Result {
	res := Result{TenantID: tenantID}
	if age < store.MinIdempotencyArchiveAge {
		age = store.MinIdempotencyArchiveAge
	}
	if batch <= 0 {
		batch = 1000
	}
	cutoff := now.Add(-age)
	for {
		n, err := st.ArchiveCompletedCommands(ctx, tenantID, cutoff, batch)
		res.Archived += n
		if err != nil {
			res.Err = err
			return res
		}
		if n < batch || ctx.Err() != nil {
			break
		}
	}
	diffs, err := st.VerifyCommandArchive(ctx, tenantID, 1000)
	if err != nil {
		res.Err = err
		return res
	}
	res.Differences = diffs
	res.Stats, res.Err = st.IdempotencyStats(ctx, tenantID)
	return res
}

// Run archives for each configured tenant every Interval until ctx ends. With no tenants or no interval it returns at once.
func Run(ctx context.Context, st Store, cfg Config, log *zap.Logger) {
	if len(cfg.Tenants) == 0 || cfg.Interval <= 0 {
		return
	}
	pass := func() {
		for _, t := range cfg.Tenants {
			if ctx.Err() != nil {
				return
			}
			r := Pass(ctx, st, t, cfg.Age, cfg.Batch, time.Now())
			switch {
			case r.Err != nil:
				log.Error("idempotency archive pass failed", zap.String("tenant_id", t), zap.Error(r.Err))
			case len(r.Differences) > 0:
				// The archive disagrees with a hot row: the directive forbids any later purge until this is explained.
				log.Error("idempotency archive DIFFERS from the hot claims", zap.String("tenant_id", t), zap.Strings("keys", r.Differences))
			default:
				fields := []zap.Field{zap.String("tenant_id", t), zap.Int("archived", r.Archived)}
				if s := r.Stats; s != nil {
					fields = append(fields, zap.Int64("hot", s.HotClaims), zap.Int64("archived_total", s.ArchivedClaims),
						zap.Int64("unfinished", s.UnfinishedClaims), zap.Int64("holds", s.ActiveLegalHolds),
						zap.Int64("hot_bytes", s.HotResultBytes), zap.Int64("archive_bytes", s.ArchivedResultSize))
					if s.OldestUnarchived != nil {
						fields = append(fields, zap.Time("oldest_unarchived", *s.OldestUnarchived))
					}
				}
				log.Info("idempotency archive pass", fields...)
			}
		}
	}
	pass()
	t := time.NewTicker(cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pass()
		}
	}
}
