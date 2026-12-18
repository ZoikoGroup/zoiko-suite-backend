//go:build integration

// Tracker PC-03f, ACC-16 (SPEC_DEVIATIONS A12/B37, "Events produced: FinancialSnapshotCreated; FinancialSnapshotSealed;
// FinancialSnapshotCertified; SnapshotIntegrityFailed"): each snapshot fact is written to the outbox in the transaction
// that makes it true, once, with the sealed content hash and never the signature. financial-snapshot.superseded is the
// state model's last transition and is published the same way.
package store_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/financial-close-svc/internal/domain"
	"zoiko.io/financial-close-svc/internal/store"
)

const (
	pc03fCreated    = "com.zoikosuite.accounting.financial-snapshot.created"
	pc03fSealed     = "com.zoikosuite.accounting.financial-snapshot.sealed"
	pc03fCertified  = "com.zoikosuite.accounting.financial-snapshot.certified"
	pc03fSuperseded = "com.zoikosuite.accounting.financial-snapshot.superseded"
	// pc03fSignature is the stored signature; no event may carry it.
	pc03fSignature = "pc03f-signature-value"
)

func pc03fDraft() *domain.FinancialSnapshot {
	return &domain.FinancialSnapshot{
		SnapshotID: uuid.NewString(), LegalEntityID: "le-1", Purpose: "statutory_filing", Content: `{"accounts":[]}`,
		SourceReferences: "trial_balance_snapshot_id=tb-1;ledger_watermark=42", Status: domain.SnapshotStatusDraft,
		CreatedAt: time.Now().UTC(), CreatedByPrincipalID: "preparer-1",
	}
}

// pc03fSealedSnapshot creates and seals a snapshot under ctx.
func pc03fSealedSnapshot(t *testing.T, s *store.PgStore, ctx context.Context) *domain.FinancialSnapshot {
	t.Helper()
	snap := pc03fDraft()
	if err := s.CreateFinancialSnapshot(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if err := s.SealFinancialSnapshot(ctx, snap.SnapshotID, "hash-"+snap.SnapshotID[:8], pc03fSignature, "k1", "sealer-1", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	return snap
}

func pc03fCount(t *testing.T, pool *pgxpool.Pool, aggregateID string, types ...string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM eventing_outbox WHERE aggregate_id = $1 AND event_type = ANY($2)`,
		aggregateID, types).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPC03f_SnapshotLifecycleEmitsEachFactOnce(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	snap := pc03fDraft()
	snap.HasUnresolvedExceptions = true
	key := uuid.NewString()
	if replay, err := s.CreateFinancialSnapshotClaimed(ctx, snap, true, key, testRequestHash); err != nil || replay {
		t.Fatalf("create: %v %v", replay, err)
	}
	// A retry of the same create replays the stored snapshot; it is not a second fact.
	retry := pc03fDraft()
	if replay, err := s.CreateFinancialSnapshotClaimed(ctx, retry, true, key, testRequestHash); err != nil || !replay || retry.SnapshotID != snap.SnapshotID {
		t.Fatalf("create replay: %v %v %s", replay, err, retry.SnapshotID)
	}
	env, data := pc03dOne(t, pool, tenantID, snap.SnapshotID, pc03fCreated)
	if env["correlation_id"] != "corr-pc03a" || env["actor_id"] != "preparer-1" || env["legal_entity_id"] != "le-1" ||
		env["aggregateid"] != snap.SnapshotID || data["status"] != domain.SnapshotStatusDraft || data["purpose"] != "statutory_filing" ||
		data["source_references"] != snap.SourceReferences || data["has_unresolved_exceptions"] != true || data["created_by_principal_id"] != "preparer-1" {
		t.Fatalf("created: %v %v", env, data)
	}
	if _, has := data["content"]; has {
		t.Fatal("created must not carry the snapshot content")
	}

	if err := s.SealFinancialSnapshot(ctx, snap.SnapshotID, "hash-1", pc03fSignature, "k1", "sealer-1", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	// A second seal finds no DRAFT row: refused, nothing published.
	if err := s.SealFinancialSnapshot(ctx, snap.SnapshotID, "hash-2", "other", "k2", "sealer-2", time.Now().UTC()); !errors.Is(err, domain.ErrInvalidSnapshotTransition) {
		t.Fatalf("second seal: %v", err)
	}
	env, data = pc03dOne(t, pool, tenantID, snap.SnapshotID, pc03fSealed)
	if env["actor_id"] != "sealer-1" || data["sealed_by_principal_id"] != "sealer-1" || data["content_hash"] != "hash-1" ||
		data["signing_key_id"] != "k1" || data["legal_entity_id"] != "le-1" || data["purpose"] != "statutory_filing" {
		t.Fatalf("sealed: %v %v", env, data)
	}
	if _, has := data["signature"]; has {
		t.Fatal("sealed must not carry the signature")
	}

	if err := s.CertifyFinancialSnapshot(ctx, snap.SnapshotID, "certifier-1", "board approved accounts", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := s.CertifyFinancialSnapshot(ctx, snap.SnapshotID, "certifier-2", "again", time.Now().UTC()); !errors.Is(err, domain.ErrInvalidSnapshotTransition) {
		t.Fatalf("second certify: %v", err)
	}
	env, data = pc03dOne(t, pool, tenantID, snap.SnapshotID, pc03fCertified)
	if env["actor_id"] != "certifier-1" || data["certified_by_principal_id"] != "certifier-1" || data["content_hash"] != "hash-1" ||
		data["certification_reason"] != "board approved accounts" {
		t.Fatalf("certified: %v %v", env, data)
	}

	next := pc03fDraft()
	if err := s.CreateFinancialSnapshot(ctx, next); err != nil {
		t.Fatal(err)
	}
	pc03dOne(t, pool, tenantID, next.SnapshotID, pc03fCreated)
	if err := s.SupersedeFinancialSnapshot(ctx, snap.SnapshotID, domain.SnapshotStatusCertified, next.SnapshotID, "preparer-2", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := s.SupersedeFinancialSnapshot(ctx, snap.SnapshotID, domain.SnapshotStatusCertified, uuid.NewString(), "preparer-3", time.Now().UTC()); !errors.Is(err, domain.ErrInvalidSnapshotTransition) {
		t.Fatalf("second supersede: %v", err)
	}
	env, data = pc03dOne(t, pool, tenantID, snap.SnapshotID, pc03fSuperseded)
	if env["actor_id"] != "preparer-2" || data["previous_status"] != domain.SnapshotStatusCertified ||
		data["superseded_by_snapshot_id"] != next.SnapshotID || data["superseded_by_principal_id"] != "preparer-2" {
		t.Fatalf("superseded: %v %v", env, data)
	}

	// No event of this snapshot carries the signature anywhere in its payload.
	var leaked int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM eventing_outbox WHERE aggregate_id = $1 AND strpos(convert_from(payload, 'UTF8'), $2) > 0`,
		snap.SnapshotID, pc03fSignature).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("the signature is in %d events: %v", leaked, err)
	}
}

// A snapshot sealed by a signer that reports no key id publishes an empty signing_key_id, and a SEALED (never
// certified) snapshot superseded says so.
func TestPC03f_SealWithoutKeyIDAndSupersedeFromSealed(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	snap := pc03fDraft()
	if err := s.CreateFinancialSnapshot(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if err := s.SealFinancialSnapshot(ctx, snap.SnapshotID, "hash-legacy", pc03fSignature, "", "sealer-1", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, data := pc03dOne(t, pool, tenantID, snap.SnapshotID, pc03fSealed); data["signing_key_id"] != "" {
		t.Fatalf("sealed without key: %v", data)
	}
	// Certifying a DRAFT or superseding with the wrong from-status publishes nothing.
	draft := pc03fDraft()
	if err := s.CreateFinancialSnapshot(ctx, draft); err != nil {
		t.Fatal(err)
	}
	if err := s.CertifyFinancialSnapshot(ctx, draft.SnapshotID, "certifier-1", "r", time.Now().UTC()); !errors.Is(err, domain.ErrInvalidSnapshotTransition) {
		t.Fatalf("certify a draft: %v", err)
	}
	if err := s.SupersedeFinancialSnapshot(ctx, snap.SnapshotID, domain.SnapshotStatusCertified, draft.SnapshotID, "p", time.Now().UTC()); !errors.Is(err, domain.ErrInvalidSnapshotTransition) {
		t.Fatalf("supersede with a stale from-status: %v", err)
	}
	if n := pc03fCount(t, pool, draft.SnapshotID, pc03fCertified) + pc03fCount(t, pool, snap.SnapshotID, pc03fSuperseded); n != 0 {
		t.Fatalf("refused transitions published %d events", n)
	}
	if err := s.SupersedeFinancialSnapshot(ctx, snap.SnapshotID, domain.SnapshotStatusSealed, draft.SnapshotID, "preparer-2", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, data := pc03dOne(t, pool, tenantID, snap.SnapshotID, pc03fSuperseded); data["previous_status"] != domain.SnapshotStatusSealed {
		t.Fatalf("superseded from sealed: %v", data)
	}
}

// Tenant isolation: another tenant can neither move this tenant's snapshot nor publish facts about it.
func TestPC03f_AnotherTenantPublishesNothingAboutThisTenantsSnapshot(t *testing.T) {
	pool, s, ctxA, _ := pc03aStore(t)
	snap := pc03fDraft()
	if err := s.CreateFinancialSnapshot(ctxA, snap); err != nil {
		t.Fatal(err)
	}
	ctxB, _, _ := tenantPair(t)
	if err := s.SealFinancialSnapshot(ctxB, snap.SnapshotID, "forged", "forged", "", "intruder", time.Now().UTC()); !errors.Is(err, domain.ErrInvalidSnapshotTransition) {
		t.Fatalf("B sealing A's snapshot: %v", err)
	}
	sealed := pc03fSealedSnapshot(t, s, ctxA)
	if err := s.CertifyFinancialSnapshot(ctxB, sealed.SnapshotID, "intruder", "forged", time.Now().UTC()); !errors.Is(err, domain.ErrInvalidSnapshotTransition) {
		t.Fatalf("B certifying A's snapshot: %v", err)
	}
	if err := s.SupersedeFinancialSnapshot(ctxB, sealed.SnapshotID, domain.SnapshotStatusSealed, uuid.NewString(), "intruder", time.Now().UTC()); !errors.Is(err, domain.ErrInvalidSnapshotTransition) {
		t.Fatalf("B superseding A's snapshot: %v", err)
	}
	if n := pc03fCount(t, pool, snap.SnapshotID, pc03fSealed) + pc03fCount(t, pool, sealed.SnapshotID, pc03fCertified, pc03fSuperseded); n != 0 {
		t.Fatalf("events after another tenant's attempts: %d", n)
	}
	if got, err := s.GetFinancialSnapshot(ctxA, sealed.SnapshotID); err != nil || got.Status != domain.SnapshotStatusSealed {
		t.Fatalf("A's snapshot changed under B: %v %v", got, err)
	}
}

// Concurrency: eight racing creates under one key make one snapshot and one created event; eight racing seals,
// certifies and supersedes of one snapshot each succeed once and publish once.
func TestPC03f_RacingSnapshotCommandsPublishOnce(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	key := uuid.NewString()
	var wg sync.WaitGroup
	var mu sync.Mutex
	ids := map[string]bool{}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			snap := pc03fDraft()
			_, err := s.CreateFinancialSnapshotClaimed(ctx, snap, false, key, testRequestHash)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Errorf("create: %v", err)
				return
			}
			ids[snap.SnapshotID] = true
		}()
	}
	wg.Wait()
	if len(ids) != 1 {
		t.Fatalf("racing creates answered %d snapshots, want 1", len(ids))
	}
	var id string
	for k := range ids {
		id = k
	}
	pc03dOne(t, pool, tenantID, id, pc03fCreated)

	race := func(name string, op func(i int) error, wantErr error) {
		t.Helper()
		var won atomic.Int32
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				switch err := op(i); {
				case err == nil:
					won.Add(1)
				case !errors.Is(err, wantErr):
					t.Errorf("%s: %v", name, err)
				}
			}(i)
		}
		wg.Wait()
		if won.Load() != 1 {
			t.Fatalf("%s: %d winners, want 1", name, won.Load())
		}
	}
	race("seal", func(i int) error {
		return s.SealFinancialSnapshot(ctx, id, "hash", pc03fSignature, "k1", "sealer-1", time.Now().UTC())
	}, domain.ErrInvalidSnapshotTransition)
	race("certify", func(i int) error {
		return s.CertifyFinancialSnapshot(ctx, id, "certifier-1", "r", time.Now().UTC())
	}, domain.ErrInvalidSnapshotTransition)
	var replacements [8]string
	for i := range replacements {
		next := pc03fDraft()
		if err := s.CreateFinancialSnapshot(ctx, next); err != nil {
			t.Fatal(err)
		}
		replacements[i] = next.SnapshotID
	}
	race("supersede", func(i int) error {
		return s.SupersedeFinancialSnapshot(ctx, id, domain.SnapshotStatusCertified, replacements[i], "preparer-2", time.Now().UTC())
	}, domain.ErrInvalidSnapshotTransition)
	pc03dOne(t, pool, tenantID, id, pc03fSealed)
	pc03dOne(t, pool, tenantID, id, pc03fCertified)
	pc03dOne(t, pool, tenantID, id, pc03fSuperseded)
}

// pc03fFailOutbox makes every insert of eventType into the outbox fail until the returned func drops the trigger.
func pc03fFailOutbox(t *testing.T, pool *pgxpool.Pool, eventType string) (drop func()) {
	t.Helper()
	bg := context.Background()
	if _, err := pool.Exec(bg, `
		CREATE OR REPLACE FUNCTION pc03f_fail_outbox() RETURNS trigger AS $$
		BEGIN
			IF NEW.event_type = '`+eventType+`' THEN
				RAISE EXCEPTION 'pc03f: outbox unavailable';
			END IF;
			RETURN NEW;
		END $$ LANGUAGE plpgsql;
		CREATE TRIGGER pc03f_fail_outbox BEFORE INSERT ON eventing_outbox FOR EACH ROW EXECUTE FUNCTION pc03f_fail_outbox();`); err != nil {
		t.Fatal(err)
	}
	dropped := false
	drop = func() {
		if !dropped {
			if _, err := pool.Exec(bg, `DROP TRIGGER IF EXISTS pc03f_fail_outbox ON eventing_outbox; DROP FUNCTION IF EXISTS pc03f_fail_outbox();`); err != nil {
				t.Fatal(err)
			}
			dropped = true
		}
	}
	t.Cleanup(drop)
	return drop
}

// Failure and recovery: if an event cannot be written, the transition it reports does not happen either (a create
// leaves no snapshot and no claim, a certify leaves the snapshot SEALED); once the outbox is back the same call succeeds
// and publishes once.
func TestPC03f_AFailedEventLeavesTheSnapshotUnchanged(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)

	drop := pc03fFailOutbox(t, pool, pc03fCreated)
	snap := pc03fDraft()
	key := uuid.NewString()
	if _, err := s.CreateFinancialSnapshotClaimed(ctx, snap, false, key, testRequestHash); err == nil {
		t.Fatal("want an error when the created event cannot be written")
	}
	if _, err := s.GetFinancialSnapshot(ctx, snap.SnapshotID); !errors.Is(err, domain.ErrFinancialSnapshotNotFound) {
		t.Fatalf("the snapshot must not exist without its event: %v", err)
	}
	if prior, err := s.ReplayFinancialSnapshot(ctx, false, key, testRequestHash); err != nil || prior != nil {
		t.Fatalf("the key must stay unused: %v %v", prior, err)
	}
	drop()
	if replay, err := s.CreateFinancialSnapshotClaimed(ctx, snap, false, key, testRequestHash); err != nil || replay {
		t.Fatalf("create after recovery: %v %v", replay, err)
	}
	if err := s.SealFinancialSnapshot(ctx, snap.SnapshotID, "hash", pc03fSignature, "k1", "sealer-1", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	drop = pc03fFailOutbox(t, pool, pc03fCertified)
	if err := s.CertifyFinancialSnapshot(ctx, snap.SnapshotID, "certifier-1", "r", time.Now().UTC()); err == nil {
		t.Fatal("want an error when the certified event cannot be written")
	}
	if got, err := s.GetFinancialSnapshot(ctx, snap.SnapshotID); err != nil || got.Status != domain.SnapshotStatusSealed || got.CertifiedByPrincipalID != nil {
		t.Fatalf("the snapshot must stay SEALED: %v %v", got, err)
	}
	drop()
	if err := s.CertifyFinancialSnapshot(ctx, snap.SnapshotID, "certifier-1", "r", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	pc03dOne(t, pool, tenantID, snap.SnapshotID, pc03fCreated)
	pc03dOne(t, pool, tenantID, snap.SnapshotID, pc03fSealed)
	pc03dOne(t, pool, tenantID, snap.SnapshotID, pc03fCertified)
}
