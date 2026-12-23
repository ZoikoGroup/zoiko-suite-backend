//go:build integration

// Tracker PC-03h, ACC-16 SupersedeSnapshot (SPEC_DEVIATIONS B38): the replacement DRAFT and the prior's supersession
// are one transaction under a claimed Idempotency-Key, so no request can leave a replacement that supersedes nothing.
package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/financial-close-svc/internal/domain"
)

// pc03hExisting counts which of ids exist as snapshots of tenantID.
func pc03hExisting(t *testing.T, pool *pgxpool.Pool, tenantID string, ids []string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM financial_snapshots WHERE tenant_id = $1 AND snapshot_id = ANY($2)`,
		tenantID, ids).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPC03h_SupersedeRetryReplaysTheFirstReplacement(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	prior := pc03fSealedSnapshot(t, s, ctx)
	key := uuid.NewString()
	first := pc03fDraft()
	if replay, err := s.SupersedeFinancialSnapshotClaimed(ctx, prior.SnapshotID, first, "preparer-2", key, testRequestHash, time.Now().UTC()); err != nil || replay {
		t.Fatalf("supersede: %v %v", replay, err)
	}
	retry := pc03fDraft()
	if replay, err := s.SupersedeFinancialSnapshotClaimed(ctx, prior.SnapshotID, retry, "preparer-2", key, testRequestHash, time.Now().UTC()); err != nil || !replay {
		t.Fatalf("retry: %v %v", replay, err)
	}
	if retry.SnapshotID != first.SnapshotID || retry.Status != domain.SnapshotStatusDraft || retry.CreatedByPrincipalID != "preparer-1" {
		t.Fatalf("the retry must load the first replacement: %+v", retry)
	}
	got, err := s.GetFinancialSnapshot(ctx, prior.SnapshotID)
	if err != nil || got.Status != domain.SnapshotStatusSuperseded || got.SupersededBySnapshotID == nil || *got.SupersededBySnapshotID != first.SnapshotID {
		t.Fatalf("prior: %+v %v", got, err)
	}
	pc03dOne(t, pool, tenantID, first.SnapshotID, pc03fCreated)
	pc03dOne(t, pool, tenantID, prior.SnapshotID, pc03fSuperseded)

	// The key used for another request is a conflict, and creates nothing.
	other := pc03fSealedSnapshot(t, s, ctx)
	stray := pc03fDraft()
	if _, err := s.SupersedeFinancialSnapshotClaimed(ctx, other.SnapshotID, stray, "preparer-2", key, "another-hash", time.Now().UTC()); !errors.Is(err, domain.ErrIdempotencyKeyConflict) {
		t.Fatalf("key reused: %v", err)
	}
	// A key used for a plain create is a conflict too: the claims are per command.
	createKey := uuid.NewString()
	if _, err := s.CreateFinancialSnapshotClaimed(ctx, pc03fDraft(), false, createKey, testRequestHash); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SupersedeFinancialSnapshotClaimed(ctx, other.SnapshotID, stray, "preparer-2", createKey, testRequestHash, time.Now().UTC()); !errors.Is(err, domain.ErrIdempotencyKeyConflict) {
		t.Fatalf("create key reused for a supersede: %v", err)
	}
	if n := pc03hExisting(t, pool, tenantID, []string{stray.SnapshotID}); n != 0 {
		t.Fatal("a conflicting supersede created its replacement")
	}
	if _, err := s.SupersedeFinancialSnapshotClaimed(ctx, other.SnapshotID, pc03fDraft(), "preparer-2", "", testRequestHash, time.Now().UTC()); !errors.Is(err, domain.ErrIdempotencyKeyRequired) {
		t.Fatalf("no key: %v", err)
	}
}

// A refused supersession leaves no replacement and no event: a missing prior, a DRAFT, another legal entity, another
// tenant's snapshot.
func TestPC03h_ARefusedSupersedeCreatesNothing(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	draft := pc03fDraft()
	if err := s.CreateFinancialSnapshot(ctx, draft); err != nil {
		t.Fatal(err)
	}
	sealed := pc03fSealedSnapshot(t, s, ctx)
	ctxB, _, _ := tenantPair(t)
	otherEntity := pc03fDraft()
	otherEntity.LegalEntityID = "le-2"
	cases := []struct {
		name    string
		ctx     context.Context
		priorID string
		next    *domain.FinancialSnapshot
		want    error
	}{
		{"missing prior", ctx, uuid.NewString(), pc03fDraft(), domain.ErrFinancialSnapshotNotFound},
		{"draft prior", ctx, draft.SnapshotID, pc03fDraft(), domain.ErrInvalidSnapshotTransition},
		{"another legal entity", ctx, sealed.SnapshotID, otherEntity, domain.ErrInvalidSnapshotTransition},
		{"another tenant", ctxB, sealed.SnapshotID, pc03fDraft(), domain.ErrFinancialSnapshotNotFound},
	}
	var ids []string
	for _, c := range cases {
		if _, err := s.SupersedeFinancialSnapshotClaimed(c.ctx, c.priorID, c.next, "preparer-2", uuid.NewString(), testRequestHash, time.Now().UTC()); !errors.Is(err, c.want) {
			t.Fatalf("%s: got %v, want %v", c.name, err, c.want)
		}
		ids = append(ids, c.next.SnapshotID)
	}
	if n := pc03hExisting(t, pool, tenantID, ids); n != 0 {
		t.Fatalf("refused supersedes left %d replacements", n)
	}
	var events int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM eventing_outbox WHERE aggregate_id = ANY($1) OR (aggregate_id = ANY($2) AND event_type = $3)`,
		ids, []string{draft.SnapshotID, sealed.SnapshotID}, pc03fSuperseded).Scan(&events); err != nil || events != 0 {
		t.Fatalf("refused supersedes published %d events: %v", events, err)
	}
	if got, err := s.GetFinancialSnapshot(ctx, sealed.SnapshotID); err != nil || got.Status != domain.SnapshotStatusSealed {
		t.Fatalf("the sealed snapshot changed: %v %v", got, err)
	}
}

// Concurrency: eight supersedes of one snapshot under eight keys leave one replacement (the losers' replacements are
// rolled back with their refusal); eight under one key all succeed and answer that one replacement.
func TestPC03h_RacingSupersedesLeaveOneReplacement(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	race := func(prior string, key func() string) (ids []string, winners map[string]bool) {
		var wg sync.WaitGroup
		var mu sync.Mutex
		winners = map[string]bool{}
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				next := pc03fDraft()
				mu.Lock()
				ids = append(ids, next.SnapshotID)
				mu.Unlock()
				_, err := s.SupersedeFinancialSnapshotClaimed(ctx, prior, next, "preparer-2", key(), testRequestHash, time.Now().UTC())
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					winners[next.SnapshotID] = true
				case !errors.Is(err, domain.ErrInvalidSnapshotTransition):
					t.Errorf("supersede: %v", err)
				}
			}()
		}
		wg.Wait()
		return ids, winners
	}

	a := pc03fSealedSnapshot(t, s, ctx)
	ids, winners := race(a.SnapshotID, uuid.NewString)
	if len(winners) != 1 || pc03hExisting(t, pool, tenantID, ids) != 1 {
		t.Fatalf("eight keys: %d winners, %d replacements exist; want 1 and 1", len(winners), pc03hExisting(t, pool, tenantID, ids))
	}
	pc03dOne(t, pool, tenantID, a.SnapshotID, pc03fSuperseded)

	// One key: every answer succeeds (one supersedes, seven replay it), none is a 422 for a request that worked.
	b := pc03fSealedSnapshot(t, s, ctx)
	key := uuid.NewString()
	var wg sync.WaitGroup
	var mu sync.Mutex
	answered := map[string]int{}
	ids = nil
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			next := pc03fDraft()
			minted := next.SnapshotID // a replay overwrites next with the stored replacement
			_, err := s.SupersedeFinancialSnapshotClaimed(ctx, b.SnapshotID, next, "preparer-2", key, testRequestHash, time.Now().UTC())
			mu.Lock()
			defer mu.Unlock()
			ids = append(ids, minted)
			if err != nil {
				t.Errorf("same-key supersede: %v", err)
				return
			}
			answered[next.SnapshotID]++
		}()
	}
	wg.Wait()
	if len(answered) != 1 || pc03hExisting(t, pool, tenantID, ids) != 1 {
		t.Fatalf("one key: answers %v, %d replacements exist; want one replacement answered 8 times", answered, pc03hExisting(t, pool, tenantID, ids))
	}
	pc03dOne(t, pool, tenantID, b.SnapshotID, pc03fSuperseded)
}

// Failure and recovery: if the superseded event cannot be written, the replacement is rolled back with it and the key
// stays unused; the same request succeeds once the outbox is back.
func TestPC03h_AFailedSupersededEventRollsBackTheReplacement(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	prior := pc03fSealedSnapshot(t, s, ctx)
	drop := pc03fFailOutbox(t, pool, pc03fSuperseded)
	key := uuid.NewString()
	next := pc03fDraft()
	if _, err := s.SupersedeFinancialSnapshotClaimed(ctx, prior.SnapshotID, next, "preparer-2", key, testRequestHash, time.Now().UTC()); err == nil {
		t.Fatal("want an error when the superseded event cannot be written")
	}
	if n := pc03hExisting(t, pool, tenantID, []string{next.SnapshotID}); n != 0 {
		t.Fatal("the replacement survived its failed supersession")
	}
	if n := pc03fCount(t, pool, next.SnapshotID, pc03fCreated); n != 0 {
		t.Fatalf("created published for a rolled-back replacement: %d", n)
	}
	if got, err := s.GetFinancialSnapshot(ctx, prior.SnapshotID); err != nil || got.Status != domain.SnapshotStatusSealed {
		t.Fatalf("the prior must stay SEALED: %v %v", got, err)
	}
	drop()
	if replay, err := s.SupersedeFinancialSnapshotClaimed(ctx, prior.SnapshotID, next, "preparer-2", key, testRequestHash, time.Now().UTC()); err != nil || replay {
		t.Fatalf("retry after recovery: %v %v", replay, err)
	}
	pc03dOne(t, pool, tenantID, next.SnapshotID, pc03fCreated)
	pc03dOne(t, pool, tenantID, prior.SnapshotID, pc03fSuperseded)
}
