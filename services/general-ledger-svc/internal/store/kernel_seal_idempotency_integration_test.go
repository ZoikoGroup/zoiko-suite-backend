package store_test

// ID-14: REOPEN and RESEAL are bound to their Idempotency-Key. A retry replays the seal as it now stands; a retry delivered
// after the period moved on (a REOPEN after the re-seal, a RESEAL after a new reopen) changes nothing.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"zoiko.io/general-ledger-svc/internal/kernel"
	"zoiko.io/general-ledger-svc/internal/store"
)

const sealPeriod = "2026-03"

func (e *kenv) sealKeyIn(key, period, action, authority, reason string) (int, map[string]any) {
	b := map[string]any{"legal_entity_id": e.entity, "fiscal_period": period, "action": action, "authority_ref": authority, "reason": reason}
	return e.callKey("POST", "/v1/period-seals", e.tenant, "close-svc", key, b)
}

func (e *kenv) sealKey(key, action, authority, reason string) (int, map[string]any) {
	return e.sealKeyIn(key, sealPeriod, action, authority, reason)
}

func (e *kenv) mustSeal(t *testing.T, key, action, authority, reason, wantStatus string) {
	t.Helper()
	if st, b := e.sealKey(key, action, authority, reason); (st != 200 && st != 201) || b["status"] != wantStatus {
		t.Fatalf("%s: %d %v", action, st, b)
	}
}

func (e *kenv) sealState(t *testing.T) string {
	t.Helper()
	var s string
	if err := e.admin.QueryRow(context.Background(), `SELECT status FROM period_seals WHERE tenant_id = $1::uuid AND legal_entity_id = $2::uuid AND fiscal_period = $3`,
		e.tenant, e.entity, sealPeriod).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func (e *kenv) sealEvents(t *testing.T, kind string) int {
	return e.countIn(t, "period_seal_events", e.tenant, "kind = $2", kind)
}

func (e *kenv) sealOutbox(t *testing.T, fact string) int {
	return e.countIn(t, "eventing_outbox", e.tenant, "event_type = $2", "com.zoikosuite.accounting.kernel."+fact)
}

// sealReplayHeader sends a seal request and returns its Idempotent-Replay header.
func (e *kenv) sealReplayHeader(t *testing.T, key, action, authority, reason string) string {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"legal_entity_id": e.entity, "fiscal_period": sealPeriod, "action": action, "authority_ref": authority, "reason": reason})
	req, _ := http.NewRequest("POST", e.ts.URL+"/v1/period-seals", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-Id", e.tenant)
	req.Header.Set("X-Principal-Id", "close-svc")
	req.Header.Set("X-Legal-Entity-Id", e.entity)
	req.Header.Set("X-Correlation-ID", "corr-k")
	req.Header.Set("Idempotency-Key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.Header.Get("Idempotent-Replay")
}

func TestSealIdempotency_ARetriedReopenOrResealReplays(t *testing.T) {
	e := newKEnv(t)
	e.mustSeal(t, uuid.NewString(), "SEAL", "", "", "SEALED")
	reopen, reseal := uuid.NewString(), uuid.NewString()
	e.mustSeal(t, reopen, "REOPEN", "AUTH-1", "restatement", "REOPENED")
	if st, b := e.sealKey(reopen, "REOPEN", "AUTH-1", "restatement"); st != 200 || b["status"] != "REOPENED" || b["existing"] == true {
		t.Fatalf("a retried reopen replays: %d %v", st, b)
	}
	e.mustSeal(t, reseal, "RESEAL", "", "", "SEALED")
	if st, b := e.sealKey(reseal, "RESEAL", "", ""); st != 200 || b["status"] != "SEALED" || b["seal_count"].(float64) != 2 {
		t.Fatalf("a retried re-seal replays: %d %v", st, b)
	}
	if e.sealEvents(t, "REOPEN") != 1 || e.sealEvents(t, "RESEAL") != 1 || e.sealOutbox(t, "period.reopened") != 1 || e.sealOutbox(t, "period.resealed") != 1 {
		t.Fatal("a replay writes no seal event and raises nothing")
	}
	if h := e.sealReplayHeader(t, reseal, "RESEAL", "", ""); h != "true" {
		t.Fatalf("a replay says so: Idempotent-Replay %q", h)
	}
}

func TestSealIdempotency_AReopenDeliveredAfterTheResealDoesNotReopen(t *testing.T) {
	e := newKEnv(t)
	e.mustSeal(t, uuid.NewString(), "SEAL", "", "", "SEALED")
	reopen := uuid.NewString()
	e.mustSeal(t, reopen, "REOPEN", "AUTH-1", "restatement", "REOPENED")
	e.mustSeal(t, uuid.NewString(), "RESEAL", "", "", "SEALED")

	if st, b := e.sealKey(reopen, "REOPEN", "AUTH-1", "restatement"); st != 200 || b["status"] != "SEALED" {
		t.Fatalf("the late reopen replays the seal as it now stands: %d %v", st, b)
	}
	if e.sealState(t) != "SEALED" || e.sealEvents(t, "REOPEN") != 1 {
		t.Fatal("a late reopen must not reopen the period")
	}
	// a new authority under a new key still reopens
	e.mustSeal(t, uuid.NewString(), "REOPEN", "AUTH-2", "second correction", "REOPENED")
}

func TestSealIdempotency_AResealDeliveredAfterANewReopenDoesNotSeal(t *testing.T) {
	e := newKEnv(t)
	e.mustSeal(t, uuid.NewString(), "SEAL", "", "", "SEALED")
	e.mustSeal(t, uuid.NewString(), "REOPEN", "AUTH-1", "restatement", "REOPENED")
	reseal := uuid.NewString()
	e.mustSeal(t, reseal, "RESEAL", "", "", "SEALED")
	e.mustSeal(t, uuid.NewString(), "REOPEN", "AUTH-2", "second correction", "REOPENED")

	if st, b := e.sealKey(reseal, "RESEAL", "", ""); st != 200 || b["status"] != "REOPENED" {
		t.Fatalf("the late re-seal replays the seal as it now stands: %d %v", st, b)
	}
	if e.sealState(t) != "REOPENED" || e.sealEvents(t, "RESEAL") != 1 {
		t.Fatal("a late re-seal must not close the reopen it was not for")
	}
}

func TestSealIdempotency_TheSameKeyForAnotherRequestIsRefused(t *testing.T) {
	e := newKEnv(t)
	e.mustSeal(t, uuid.NewString(), "SEAL", "", "", "SEALED")
	key := uuid.NewString()
	e.mustSeal(t, key, "REOPEN", "AUTH-1", "r", "REOPENED")
	for name, c := range map[string][3]string{
		"another authority": {"REOPEN", "AUTH-2", "r"},
		"another reason":    {"REOPEN", "AUTH-1", "other"},
		"another action":    {"RESEAL", "", ""},
	} {
		if st, b := e.sealKey(key, c[0], c[1], c[2]); st != 409 || b["error"] != "idempotency_key_conflict" {
			t.Errorf("%s: expected 409 idempotency_key_conflict, got %d %v", name, st, b)
		}
	}
	// XC-15: a refusal by state carries its own code, so a caller can tell "the key was another request" from "the seal is
	// not in a state that allows this" (SEAL of a reopened period)
	if st, b := e.sealKey(uuid.NewString(), "SEAL", "", ""); st != 409 || b["error"] != "state_conflict" {
		t.Errorf("SEAL of a reopened period: expected 409 state_conflict, got %d %v", st, b)
	}
	if st, _ := e.sealKeyIn(uuid.NewString(), "2026-04", "SEAL", "", ""); st != 201 {
		t.Fatal("seal 2026-04")
	}
	if st, b := e.sealKeyIn(key, "2026-04", "REOPEN", "AUTH-1", "r"); st != 409 || b["error"] != "idempotency_key_conflict" {
		t.Errorf("another period: expected 409, got %d %v", st, b)
	}
	if e.sealState(t) != "REOPENED" || e.sealEvents(t, "REOPEN") != 1 || e.sealEvents(t, "RESEAL") != 0 {
		t.Fatal("refusals change nothing")
	}
}

func TestSealIdempotency_EveryActionNeedsAKey(t *testing.T) {
	e := newKEnv(t)
	for _, action := range []string{"SEAL", "REOPEN", "RESEAL"} {
		if st, b := e.sealKey("", action, "AUTH-1", "r"); st != 400 || b["error"] != "missing_idempotency_key" {
			t.Errorf("%s without a key: %d %v", action, st, b)
		}
	}
	if e.countIn(t, "period_seals", e.tenant, "") != 0 {
		t.Fatal("nothing is written without a key")
	}
}

func TestSealIdempotency_ConcurrentRetriesReopenOnce(t *testing.T) {
	e := newKEnv(t)
	e.mustSeal(t, uuid.NewString(), "SEAL", "", "", "SEALED")
	key := uuid.NewString()
	const n = 8
	codes, states := make([]int, n), make([]any, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, b := e.sealKey(key, "REOPEN", "AUTH-1", "r")
			codes[i], states[i] = st, b["status"]
		}()
	}
	wg.Wait()
	for i := range n {
		if codes[i] != 200 || states[i] != "REOPENED" {
			t.Fatalf("request %d: %d %v", i, codes[i], states[i])
		}
	}
	if e.sealEvents(t, "REOPEN") != 1 || e.sealOutbox(t, "period.reopened") != 1 {
		t.Fatal("one reopen, one event")
	}
}

// Through a superuser connection RLS does not apply: only the explicit tenant filter keeps tenant B's key apart from A's.
func TestSealIdempotency_AnotherTenantsKeyIsItsOwn(t *testing.T) {
	a, b := newKEnv(t), newKEnv(t)
	su := store.NewKernelRepo(a.admin, "uk")
	ctx, key := context.Background(), uuid.NewString()
	for _, e := range []*kenv{a, b} {
		if _, err := su.ApplySeal(ctx, e.tenant, e.entity, sealPeriod, "SEAL", "close-svc", "", "", uuid.NewString(), time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		s, err := su.ApplySeal(ctx, e.tenant, e.entity, sealPeriod, "REOPEN", "close-svc", "AUTH-1", "r", key, time.Now().UTC())
		if err != nil || s.Replayed || s.Status != "REOPENED" {
			t.Fatalf("tenant %s reopens under its own key: %+v %v", e.tenant, s, err)
		}
	}
}

// The period's lock serialises requests on one period only. The same key used at the same moment on another period is held by an
// uncommitted claim that the look-up cannot see; the claim insert waits for it. If the holder commits, the key belongs to another
// request: 409 and nothing changes. If it rolls back, the key is free and the reopen goes ahead. Deterministic: the test waits until
// the request is blocked on the held claim before it lets the holder finish.
func TestSealIdempotency_AReopenWaitingOnAKeyHeldForAnotherPeriod(t *testing.T) {
	for _, commit := range []bool{true, false} {
		name := map[bool]string{true: "the holder commits", false: "the holder rolls back"}[commit]
		t.Run(name, func(t *testing.T) {
			e := newKEnv(t)
			ctx := context.Background()
			e.mustSeal(t, uuid.NewString(), "SEAL", "", "", "SEALED")
			key := uuid.NewString()
			holder, err := e.admin.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Rollback(ctx) //nolint:errcheck
			if _, err := holder.Exec(ctx, `INSERT INTO command_idempotency (tenant_id, idempotency_key, command, account_code, request_hash)
				VALUES ($1::uuid, $2, 'REOPEN_PERIOD', $3, 'another-request')`, e.tenant, key, e.entity+":2026-04"); err != nil {
				t.Fatal(err)
			}
			type answer struct {
				st int
				b  map[string]any
			}
			done := make(chan answer, 1)
			go func() {
				st, b := e.sealKey(key, "REOPEN", "AUTH-1", "r")
				done <- answer{st, b}
			}()
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				var n int
				if err := e.admin.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
					WHERE wait_event_type = 'Lock' AND query LIKE '%INSERT INTO command_idempotency%'`).Scan(&n); err != nil {
					t.Fatal(err)
				}
				if n > 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the reopen never waited on the held claim")
				}
			}
			if commit {
				err = holder.Commit(ctx)
			} else {
				err = holder.Rollback(ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			a := <-done
			if commit {
				if a.st != 409 || e.sealState(t) != "SEALED" || e.sealEvents(t, "REOPEN") != 0 || e.sealOutbox(t, "period.reopened") != 0 {
					t.Fatalf("a key another request holds is refused and changes nothing: %d %v", a.st, a.b)
				}
				return
			}
			if a.st != 200 || a.b["status"] != "REOPENED" || e.sealEvents(t, "REOPEN") != 1 {
				t.Fatalf("a key the holder released is free: %d %v", a.st, a.b)
			}
		})
	}
}

// A key another command claimed is refused even when its stored hash is the one this request would have: the command is compared
// on its own, not only through the hash.
func TestSealIdempotency_AKeyAnotherCommandClaimedIsRefused(t *testing.T) {
	e := newKEnv(t)
	e.mustSeal(t, uuid.NewString(), "SEAL", "", "", "SEALED")
	key := uuid.NewString()
	hash := kernel.RequestHash([]string{e.entity, sealPeriod, "REOPEN", "AUTH-1", "r"})
	if _, err := e.admin.Exec(context.Background(), `INSERT INTO command_idempotency (tenant_id, idempotency_key, command, account_code, request_hash)
		VALUES ($1::uuid, $2, 'COMPILE_TRIAL_BALANCE', $3, $4)`, e.tenant, key, uuid.NewString(), hash); err != nil {
		t.Fatal(err)
	}
	if st, b := e.sealKey(key, "REOPEN", "AUTH-1", "r"); st != 409 || e.sealState(t) != "SEALED" || e.sealEvents(t, "REOPEN") != 0 {
		t.Fatalf("another command's key: %d %v", st, b)
	}
}
