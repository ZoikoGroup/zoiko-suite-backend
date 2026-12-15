package store_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"zoiko.io/general-ledger-svc/internal/kernel"
	"zoiko.io/general-ledger-svc/internal/store"
)

// Tracker ID-11: instantiating a rule pack is one unit. A retry after success returns the pack's rule sets; a retry after a partial failure (the old code created each rule set in its own transaction) completes the pack; a rule set already recorded under the same name and version with other content is refused, and the refusal writes nothing.

// rulePack is the pack every test instantiates.
const rulePack = "ap-standard"

// ruleSetCreated is the outbox event type raised once per rule set created.
const ruleSetCreated = "com.zoikosuite.accounting.kernel.rule-set.created"

// instantiate creates the pack's rule sets at version 1.0.0 in the tenant, for the book type.
func (e *kenv) instantiate(tenant, bookType string) (int, map[string]any) {
	return e.call("POST", "/v1/posting-rule-packs/"+rulePack+"/instantiate", tenant, "builder", map[string]any{"version": "1.0.0", "effective_from": "2026-01-01", "book_type": bookType, "accounting_framework_id": "IFRS"})
}

// packSize is the number of rule sets the pack creates, read from the pack itself rather than hard-coded.

func packSize(t *testing.T) int {
	t.Helper()
	p, ok := kernel.PackByName(rulePack)
	if !ok || len(p.Rules) < 2 {
		// a pack of one rule set cannot be left partly created, so the partial-pack test would prove nothing
		t.Fatalf("pack %s must exist and have at least two rule sets for these tests", rulePack)
	}
	return len(p.Rules)
}

// ruleSetIDs lists the posting_rule_set_id of each rule set in an instantiate response, in order. An error response has no rule_sets and gives an empty list instead of panicking.
func ruleSetIDs(t *testing.T, b map[string]any) []string {
	t.Helper()
	sets, _ := b["rule_sets"].([]any)
	ids := make([]string, 0, len(sets))
	for _, s := range sets {
		m, _ := s.(map[string]any)
		id, _ := m["posting_rule_set_id"].(string)
		ids = append(ids, id)
	}
	return ids
}

// test D and E

func TestRulePack_ConcurrentInstantiationsCreateOnePack(t *testing.T) {
	e := newKEnv(t)
	n := packSize(t)

	// 8 identical requests at the same moment, like a client that retried several times while the first was still running.
	// race() (from kernel_idempotency_versioned_integration_test.go) requires exactly one 201, the rest 200, and the same
	// value in the named field for all 8.
	race(t, 8, "first_rule_set_id", func() (int, map[string]any) {
		st, b := e.instantiate(e.tenant, "PRIMARY_STATUTORY")
		// race compares one flat field, but the response holds a list: copy the first rule set's id up to the top level.
		// An error response has no rule sets, so only copy when there is one.
		if ids := ruleSetIDs(t, b); len(ids) > 0 {
			b["first_rule_set_id"] = ids[0]
		}
		return st, b
	})

	// whatever the interleaving, the tenant holds exactly one pack
	if c := e.countIn(t, "posting_rule_sets", e.tenant, ""); c != n {
		t.Fatalf("expected %d rule sets, found %d", n, c)
	}
}

// Test E

func TestRulePack_AnotherTenantGetsItsOwnPack(t *testing.T) {
	e := newKEnv(t)
	n := packSize(t)

	st, mine := e.instantiate(e.tenant, "PRIMARY_STATUTORY")
	if st != http.StatusCreated {
		t.Fatalf("first tenant: %d %v", st, mine)
	}

	// The same pack and version in another tenant is new work there, not a replay of this tenant's pack.
	other := uuid.NewString()
	st, theirs := e.instantiate(other, "PRIMARY_STATUTORY")
	if st != http.StatusCreated {
		t.Fatalf("the same pack and version in another tenant is new work: expected 201, got %d %v", st, theirs)
	}

	// It got its own n rule sets, and none of them is one of this tenant's.
	ids := ruleSetIDs(t, theirs)
	if len(ids) != n {
		t.Fatalf("another tenant got %d rule sets, want %d", len(ids), n)
	}
	for i, id := range ruleSetIDs(t, mine) {
		if ids[i] == id {
			t.Fatalf("another tenant was given this tenant's rule set %s", id)
		}
	}
}

// test C
func TestRulePack_AConflictingRuleSetIsRefusedAndNothingIsWritten(t *testing.T) {
	e := newKEnv(t)
	n := packSize(t)

	// The pack is installed for the statutory book.
	if st, b := e.instantiate(e.tenant, "PRIMARY_STATUTORY"); st != http.StatusCreated {
		t.Fatalf("first: %d %v", st, b)
	}

	// Same pack, same version, but another book type: the rule set names and version are the same, the content is not.
	// That is a different rule set claiming an identity already taken, so it must be refused, never merged.
	if st, b := e.instantiate(e.tenant, "MANAGEMENT"); st != http.StatusConflict {
		t.Fatalf("same version, other content: expected 409, got %d %v", st, b)
	}

	// The refusal wrote nothing: still exactly the first pack, and not a single MANAGEMENT rule set.
	if c := e.countIn(t, "posting_rule_sets", e.tenant, ""); c != n {
		t.Fatalf("the refused request must write nothing: %d rule sets, want %d", c, n)
	}
	if c := e.countIn(t, "posting_rule_sets", e.tenant, "book_type = 'MANAGEMENT'"); c != 0 {
		t.Fatalf("the refused request wrote %d MANAGEMENT rule sets", c)
	}
}

// test B
func TestRulePack_ARetryCompletesAPartiallyCreatedPack(t *testing.T) {
	e := newKEnv(t)
	n := packSize(t)
	p, _ := kernel.PackByName(rulePack)
	from, _ := time.Parse("2006-01-02", "2026-01-01")

	// Recreate the state the old code leaves after a failure part-way through: only the pack's FIRST rule set exists.
	// Drafts() gives exactly the rule sets instantiate would create, with the same body values as e.instantiate sends.
	d := p.Drafts("1.0.0", from, "PRIMARY_STATUTORY", "IFRS")[0]
	st, one := e.call("POST", "/v1/posting-rule-sets", e.tenant, "builder", d)
	if st != http.StatusCreated {
		t.Fatalf("seed the partial pack: %d %v", st, one)
	}

	// The client retries the instantiate. The fix must finish the pack, not refuse it.
	st, b := e.instantiate(e.tenant, "PRIMARY_STATUTORY")
	if st != http.StatusCreated {
		t.Fatalf("the retry must complete the pack: expected 201, got %d %v", st, b)
	}

	// All n rule sets come back, and the first is the one that already existed (reused, not created again).
	ids := ruleSetIDs(t, b)
	if len(ids) != n || ids[0] != one["posting_rule_set_id"] {
		t.Fatalf("expected all %d rule sets with the existing one reused (%v), got %v", n, one["posting_rule_set_id"], ids)
	}

	// Exactly n rows (not n+1), and one created event per rule set: the seed's 1 plus the n-1 the retry created.
	if c := e.countIn(t, "posting_rule_sets", e.tenant, ""); c != n {
		t.Fatalf("expected %d rule sets, found %d", n, c)
	}
	if c := e.countIn(t, "eventing_outbox", e.tenant, "event_type = $2", ruleSetCreated); c != n {
		t.Fatalf("expected one rule-set.created per rule set, found %d for %d", c, n)
	}
}

// test A
func TestRulePack_ARetryAfterSuccessReplaysThePack(t *testing.T) {
	e := newKEnv(t) // fresh tenant, real handler + store + Postgres
	n := packSize(t)

	// first call: creates the whole pack
	st, first := e.instantiate(e.tenant, "PRIMARY_STATUTORY")
	if st != http.StatusCreated || len(ruleSetIDs(t, first)) != n {
		t.Fatalf("first: %d %v", st, first)
	}

	// the retry: same request again, as a client does after losing the response
	st, again := e.instantiate(e.tenant, "PRIMARY_STATUTORY")
	if st != http.StatusOK {
		t.Fatalf("retry: expected 200, got %d %v", st, again)
	}

	// it must return the same rule sets, in the same order
	want, got := ruleSetIDs(t, first), ruleSetIDs(t, again)
	if len(got) != n {
		t.Fatalf("retry returned %d rule sets, want %d", len(got), n)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("rule set %d: retry returned %s, first call created %s", i, got[i], want[i])
		}
	}

	// nothing duplicated in the table, and no event announced twice
	if c := e.countIn(t, "posting_rule_sets", e.tenant, ""); c != n {
		t.Fatalf("expected %d rule sets, found %d", n, c)
	}
	if c := e.countIn(t, "eventing_outbox", e.tenant, "event_type = $2", ruleSetCreated); c != n {
		t.Fatalf("a replay must not raise rule-set.created again: %d events for %d rule sets", c, n)
	}
}

// The pack is one transaction: a conflict on its LAST rule set rolls back the ones before it. (The conflict test above refuses on
// the first rule set, which the old one-transaction-per-rule-set code also did; this one would have left all but one behind.)
func TestRulePack_AConflictOnALaterRuleSetRollsBackTheWholePack(t *testing.T) {
	e := newKEnv(t)
	n := packSize(t)
	p, _ := kernel.PackByName(rulePack)
	from, _ := time.Parse("2006-01-02", "2026-01-01")

	// the pack's last rule set already exists, for another book type: same name and version, other rule set
	last := p.Drafts("1.0.0", from, "MANAGEMENT", "IFRS")[n-1]
	if st, b := e.call("POST", "/v1/posting-rule-sets", e.tenant, "builder", last); st != http.StatusCreated {
		t.Fatalf("seed: %d %v", st, b)
	}
	st, b := e.instantiate(e.tenant, "PRIMARY_STATUTORY")
	if st != http.StatusConflict || b["code"] != "RULE_SET_VERSION_CONFLICT" {
		t.Fatalf("expected 409 RULE_SET_VERSION_CONFLICT, got %d %v", st, b)
	}
	if c := e.countIn(t, "posting_rule_sets", e.tenant, ""); c != 1 {
		t.Fatalf("the refused pack left %d rule sets behind; only the seed may exist", c-1)
	}
	if c := e.countIn(t, "eventing_outbox", e.tenant, "event_type = $2", ruleSetCreated); c != 1 {
		t.Fatalf("the refused pack announced rule sets it did not keep: %d events", c)
	}
}

// heldRuleSet inserts, in an open transaction, a copy of another tenant's rule set into this tenant, so an instantiation of the
// same pack blocks on it. It returns the transaction and the held rule set's id.
func (e *kenv) heldRuleSet(t *testing.T, fromTenant, name string) (interface {
	Commit(context.Context) error
	Rollback(context.Context) error
}, string) {
	t.Helper()
	ctx := context.Background()
	id := uuid.NewString()
	tx, err := e.admin.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO posting_rule_sets (posting_rule_set_id, tenant_id, name, domain, event_type, book_type, accounting_framework_id, version, status,
		effective_from, effective_to, content, content_hash, test_pack, test_pack_id, source_authority_refs, created_by, row_version, created_at, updated_at, jurisdiction)
		SELECT $1::uuid, $2::uuid, name, domain, event_type, book_type, accounting_framework_id, version, status, effective_from, effective_to, content, content_hash,
		test_pack, test_pack_id, source_authority_refs, created_by, row_version, created_at, updated_at, jurisdiction
		FROM posting_rule_sets WHERE tenant_id = $3::uuid AND name = $4`, id, e.tenant, fromTenant, name); err != nil {
		tx.Rollback(ctx)
		t.Fatal(err)
	}
	return tx, id
}

// waitBlockedOnRuleSet waits until a request is blocked inserting a rule set, or fails when the request finished first.
func (e *kenv) waitBlockedOnRuleSet(t *testing.T, done <-chan struct{}) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		var waiting int
		if err := e.admin.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%INSERT INTO posting_rule_sets%'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
		select {
		case <-done:
			t.Fatal("the instantiation finished without waiting on the held rule set")
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the instantiation never blocked on the held rule set")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The concurrent path, deterministically: the goroutine race above reaches it only when the requests overlap. A rule set of the pack
// is held uncommitted, the instantiation blocks on it; when the holder commits, the instantiation must reuse the committed rule set;
// when the holder rolls back, the instantiation must insert it itself.
func TestRulePack_AnInstantiationWaitingOnAConcurrentOneReusesOrInsertsAfterIt(t *testing.T) {
	e := newKEnv(t)
	n := packSize(t)
	p, _ := kernel.PackByName(rulePack)
	first := p.Rules[0].Name
	source := uuid.NewString() // a tenant whose instantiated rule set is copied, so the held row has the pack's exact content
	if st, b := e.instantiate(source, "PRIMARY_STATUTORY"); st != http.StatusCreated {
		t.Fatalf("source pack: %d %v", st, b)
	}

	for _, commit := range []bool{true, false} {
		e.tenant = uuid.NewString()
		tx, heldID := e.heldRuleSet(t, source, first)
		type res struct {
			st int
			b  map[string]any
		}
		out := make(chan res, 1)
		done := make(chan struct{})
		go func() {
			st, b := e.instantiate(e.tenant, "PRIMARY_STATUTORY")
			out <- res{st, b}
			close(done)
		}()
		e.waitBlockedOnRuleSet(t, done)
		if commit {
			if err := tx.Commit(context.Background()); err != nil {
				t.Fatal(err)
			}
		} else if err := tx.Rollback(context.Background()); err != nil {
			t.Fatal(err)
		}
		r := <-out
		ids := ruleSetIDs(t, r.b)
		if r.st != http.StatusCreated || len(ids) != n {
			t.Fatalf("commit=%v: expected 201 with %d rule sets, got %d %v", commit, n, r.st, r.b)
		}
		if commit && ids[0] != heldID {
			t.Fatalf("the committed concurrent rule set must be reused: got %s, held %s", ids[0], heldID)
		}
		if !commit && ids[0] == heldID {
			t.Fatal("a rolled-back rule set cannot be returned")
		}
		if c := e.countIn(t, "posting_rule_sets", e.tenant, ""); c != n {
			t.Fatalf("commit=%v: expected %d rule sets, found %d", commit, n, c)
		}
	}
}

// In production the service connects as a superuser, which bypasses row-level security: the explicit tenant filter is then the only
// thing keeping a retry from being answered with another tenant's rule sets. The store is driven here as the superuser, with
// two tenants holding the same pack, the other tenant's rows first in both heap and index order.
func TestRulePack_AReplayAsSuperuserNeverReturnsAnotherTenantsRuleSets(t *testing.T) {
	e := newKEnv(t)
	n := packSize(t)
	p, _ := kernel.PackByName(rulePack)
	from, _ := time.Parse("2006-01-02", "2026-01-01")
	super := store.NewKernelRepo(e.admin, "uk")
	rest := uuid.NewString()[8:]
	other, mine := "00000000"+rest, "ffffffff"+rest

	drafts := func(tenant string) []kernel.RuleSet {
		sets := p.Drafts("1.0.0", from, "PRIMARY_STATUTORY", "IFRS")
		for i := range sets {
			r := &sets[i]
			r.RuleSetID, r.TenantID, r.Status, r.CreatedBy, r.RowVersion = uuid.NewString(), tenant, kernel.RuleDraft, "builder", 1
			r.CreatedAt, r.UpdatedAt = time.Now(), time.Now()
			r.ContentHash = kernel.HashContent(r.Content, r.TestPack)
		}
		return sets
	}
	anySame := func(stored, wanted *kernel.RuleSet) error { return nil }
	events := func(r *kernel.RuleSet) (kernel.RuleEvent, kernel.OutEvent) {
		return kernel.RuleEvent{Kind: "CREATED", Actor: "builder", At: r.CreatedAt}, kernel.OutEvent{}
	}
	ctx := context.Background()
	for _, tenant := range []string{other, mine} {
		if created, err := super.InstantiateRuleSets(ctx, tenant, drafts(tenant), anySame, events); err != nil || !created {
			t.Fatalf("instantiate for %s: created=%v err=%v", tenant, created, err)
		}
	}
	replay := drafts(mine)
	created, err := super.InstantiateRuleSets(ctx, mine, replay, anySame, events)
	if err != nil || created {
		t.Fatalf("replay: created=%v err=%v", created, err)
	}
	for i, r := range replay {
		if r.TenantID != mine {
			t.Fatalf("rule set %d of the replay belongs to tenant %s, not %s", i, r.TenantID, mine)
		}
	}
	if len(replay) != n {
		t.Fatalf("replay returned %d rule sets, want %d", len(replay), n)
	}
}
