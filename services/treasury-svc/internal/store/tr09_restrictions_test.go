//go:build integration

package store_test

// TR-09 (treasury A14/B37; CTO directive ZS-FIN-CTO-002 T12) against real
// Postgres: an account's restricted cash comes from its restriction
// register, each change approved by a second person; an account with no
// approved attestation has UNKNOWN restrictions, funds no transfer, and
// makes a cash position partial and unpublishable.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// attestAccount records an approved attestation, in force since 2000, that
// the account's restrictions are completely recorded: fixtures not about
// restrictions use it so that their accounts' cash is usable. Idempotent.
func attestAccount(t *testing.T, tenantID, bankAccountID string) {
	t.Helper()
	if _, err := testPool.Exec(context.Background(), `
		INSERT INTO bank_account_restriction_requests (
			request_id, tenant_id, legal_entity_id, bank_account_id, action, effective_from, evidence_ref, reason,
			status, proposed_by_principal_id, decided_by_principal_id, decided_at, request_key, request_hash)
		SELECT gen_random_uuid(), a.tenant_id, a.legal_entity_id, a.bank_account_id, 'ATTEST', DATE '2000-01-01',
		       'fixture-attestation', 'test fixture: no restrictions', 'APPROVED', 'fixture-proposer', 'fixture-approver', now(),
		       'fixture-attest-' || a.bank_account_id::text, 'fixture'
		FROM bank_accounts a
		WHERE a.tenant_id = $1 AND a.bank_account_id::text = $2
		  AND NOT EXISTS (SELECT 1 FROM bank_account_restriction_requests r
		                  WHERE r.tenant_id = a.tenant_id AND r.request_key = 'fixture-attest-' || a.bank_account_id::text)`,
		tenantID, bankAccountID); err != nil {
		t.Fatalf("attest account: %v", err)
	}
}

// seedGovernedRestriction gives the entity an ACTIVE, attested USD account
// with an approved restriction of amount in force since 2000: the governed
// restricted cash a cash position deducts (TR-09).
func seedGovernedRestriction(t *testing.T, ctx context.Context, tenantID, legalEntityID string, amount domain.Decimal) {
	t.Helper()
	acct := newTestAccount(tenantID, legalEntityID)
	if _, err := createBankAccount(t, testStore, ctx, acct); err != nil {
		t.Fatalf("create account: %v", err)
	}
	attestAccount(t, tenantID, acct.BankAccountID)
	if _, err := testPool.Exec(context.Background(), `
		INSERT INTO bank_account_restriction_requests (
			request_id, tenant_id, legal_entity_id, bank_account_id, action, restriction_type, currency_code, amount,
			excluded_by_bank, effective_from, evidence_ref, reason, status, proposed_by_principal_id,
			decided_by_principal_id, decided_at, request_key, request_hash)
		VALUES (gen_random_uuid(), $1, $2, $3::uuid, 'RESTRICT', 'PLEDGE', 'USD', $4::numeric, false, DATE '2000-01-01',
		        'fixture-pledge-' || $3, 'test fixture', 'APPROVED', 'fixture-proposer', 'fixture-approver', now(),
		        'fixture-restrict-' || $3, 'fixture')`,
		tenantID, legalEntityID, acct.BankAccountID, string(amount)); err != nil {
		t.Fatalf("seed restriction: %v", err)
	}
}

func tr09Today() string { return time.Now().UTC().Format("2006-01-02") }

func tr09Day(offset int) string { return time.Now().UTC().AddDate(0, 0, offset).Format("2006-01-02") }

type tr09Fixture struct {
	*tr02Fixture
	t *testing.T
	k int
}

// newTR09Fixture: two USD accounts of one tenant; the source holds
// `available` as of an hour ago, and NO attestation is recorded.
func newTR09Fixture(t *testing.T, available domain.Decimal) *tr09Fixture {
	t.Helper()
	f := newTR02Fixture(t, "")
	if err := testStore.CreateCashBalance(f.ctx, &domain.CashBalance{
		BalanceID: uuid.New().String(), TenantID: f.tenantID, BankAccountID: f.src,
		LedgerBalance: available, AvailableBalance: available, AsOfTimestamp: time.Now().UTC().Add(-time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	return &tr09Fixture{tr02Fixture: f, t: t}
}

func (f *tr09Fixture) propose(p domain.ProposeRestrictionParams) (*domain.RestrictionRequest, error) {
	f.t.Helper()
	f.k++
	p.TenantID = f.tenantID
	if p.BankAccountID == "" {
		p.BankAccountID = f.src
	}
	if p.ProposedBy == "" {
		p.ProposedBy = "maker-1"
	}
	if p.RequestKey == "" {
		p.RequestKey = fmt.Sprintf("tr09-%s-%d", uuid.NewString(), f.k)
	}
	if p.RequestHash == "" {
		p.RequestHash = "hash-" + p.RequestKey
	}
	if p.EvidenceRef == "" {
		p.EvidenceRef = fmt.Sprintf("evidence-%d", f.k)
	}
	if p.Reason == "" {
		p.Reason = "test"
	}
	if err := domain.ValidateRestrictionProposal(&p); err != nil {
		f.t.Fatalf("invalid test proposal: %v", err)
	}
	r, _, err := testStore.ProposeRestriction(f.ctx, p)
	return r, err
}

func (f *tr09Fixture) mustPropose(p domain.ProposeRestrictionParams) *domain.RestrictionRequest {
	f.t.Helper()
	r, err := f.propose(p)
	if err != nil {
		f.t.Fatalf("propose %s: %v", p.Action, err)
	}
	return r
}

func (f *tr09Fixture) decide(requestID, decider string, approve bool, reason string) (*domain.RestrictionRequest, error) {
	return testStore.DecideRestriction(f.ctx, domain.DecideRestrictionParams{
		TenantID: f.tenantID, BankAccountID: f.src, RequestID: requestID, DeciderID: decider, Approve: approve, Reason: reason,
	})
}

func (f *tr09Fixture) approve(r *domain.RestrictionRequest) {
	f.t.Helper()
	if _, err := f.decide(r.RequestID, "checker-1", true, ""); err != nil {
		f.t.Fatalf("approve %s: %v", r.Action, err)
	}
}

func (f *tr09Fixture) attest(from string) *domain.RestrictionRequest {
	f.t.Helper()
	r := f.mustPropose(domain.ProposeRestrictionParams{Action: domain.RestrictionActionAttest, EffectiveFrom: from})
	f.approve(r)
	return r
}

func (f *tr09Fixture) restrict(amount domain.Decimal, excluded bool, from, to string) *domain.RestrictionRequest {
	f.t.Helper()
	return f.mustPropose(domain.ProposeRestrictionParams{Action: domain.RestrictionActionRestrict, RestrictionType: "PLEDGE",
		CurrencyCode: "USD", Amount: amount, ExcludedByBank: &excluded, EffectiveFrom: from, EffectiveTo: to})
}

func (f *tr09Fixture) status() *domain.AccountRestrictions {
	f.t.Helper()
	got, err := testStore.GetAccountRestrictions(f.ctx, f.tenantID, f.src, time.Now())
	if err != nil {
		f.t.Fatal(err)
	}
	return got
}

func (f *tr09Fixture) wantRestricted(want domain.Decimal) {
	f.t.Helper()
	got := f.status()
	if cmp, _ := got.RestrictedAmount.Cmp(want); cmp != 0 {
		f.t.Fatalf("restricted %s, want %s", got.RestrictedAmount, want)
	}
}

// A proposal takes effect only when someone else approves it; the
// proposer's approval is refused by the service and by the database; a
// rejection needs a reason and the proposer may withdraw their own request.
func TestTR09_ARestrictionNeedsASecondPerson(t *testing.T) {
	f := newTR09Fixture(t, "1000")
	f.attest(tr09Today())
	r := f.restrict("600", false, tr09Today(), "")
	if r.Status != domain.RestrictionRequestPending || r.LegalEntityID != f.legalEntityID {
		t.Fatalf("proposed: %+v", r)
	}
	if _, err := f.decide(r.RequestID, "maker-1", true, ""); !errors.Is(err, domain.ErrRestrictionSelfApproval) {
		t.Fatalf("self-approval: %v", err)
	}
	if _, err := f.decide(r.RequestID, "checker-1", false, "  "); !errors.Is(err, domain.ErrRestrictionReasonRequired) {
		t.Fatalf("reject without reason: %v", err)
	}
	got, err := f.decide(r.RequestID, "checker-1", true, "")
	if err != nil || got.Status != domain.RestrictionRequestApproved || got.DecidedBy != "checker-1" || got.DecidedAt == nil {
		t.Fatalf("approve: %+v %v", got, err)
	}
	// The same decision again answers the recorded one; any other is refused.
	if again, err := f.decide(r.RequestID, "checker-1", true, ""); err != nil || again.Status != domain.RestrictionRequestApproved {
		t.Fatalf("repeat approval: %+v %v", again, err)
	}
	if _, err := f.decide(r.RequestID, "checker-2", true, ""); !errors.Is(err, domain.ErrRestrictionRequestNotPending) {
		t.Fatalf("second approver: %v", err)
	}
	if _, err := f.decide(r.RequestID, "checker-1", false, "changed my mind"); !errors.Is(err, domain.ErrRestrictionRequestNotPending) {
		t.Fatalf("reject after approval: %v", err)
	}

	// The proposer may withdraw (reject) their own pending request.
	w := f.restrict("5", false, tr09Today(), "")
	if got, err := f.decide(w.RequestID, "maker-1", false, "entered in error"); err != nil || got.Status != domain.RestrictionRequestRejected {
		t.Fatalf("withdraw: %+v %v", got, err)
	}
	if _, err := f.decide(uuid.NewString(), "checker-1", true, ""); !errors.Is(err, domain.ErrRestrictionRequestNotFound) {
		t.Fatalf("unknown request: %v", err)
	}
	if _, err := f.decide("not-a-uuid", "checker-1", true, ""); !errors.Is(err, domain.ErrRestrictionRequestNotFound) {
		t.Fatalf("malformed id: %v", err)
	}
}

// With no approved attestation the account's restrictions are UNKNOWN,
// never zero: it funds no transfer. A pending or future-dated attestation
// does not count; a released one stops counting.
func TestTR09_UnknownRestrictionsFundNothing(t *testing.T) {
	f := newTR09Fixture(t, "1000")
	if got := f.status(); got.Status != domain.RestrictionStatusUnknown {
		t.Fatalf("no attestation: %s", got.Status)
	}
	_, err := f.create("10", false)
	mustRefuse(t, err, domain.ErrRestrictionsUnknown, "no attestation")
	if n := f.transferCount(t); n != 0 {
		t.Fatalf("a refused transfer wrote %d rows", n)
	}

	pending := f.mustPropose(domain.ProposeRestrictionParams{Action: domain.RestrictionActionAttest, EffectiveFrom: tr09Today()})
	_, err = f.create("10", false)
	mustRefuse(t, err, domain.ErrRestrictionsUnknown, "pending attestation")

	future := f.mustPropose(domain.ProposeRestrictionParams{Action: domain.RestrictionActionAttest, EffectiveFrom: tr09Day(1)})
	f.approve(future)
	_, err = f.create("10", false)
	mustRefuse(t, err, domain.ErrRestrictionsUnknown, "attestation from tomorrow")

	f.approve(pending)
	if got := f.status(); got.Status != domain.RestrictionStatusKnown {
		t.Fatalf("attested: %s", got.Status)
	}
	if _, err := f.create("10", false); err != nil {
		t.Fatalf("attested account: %v", err)
	}

	// Releasing every attestation in force makes it unknown again.
	for _, a := range []*domain.RestrictionRequest{pending, future} {
		rel := f.mustPropose(domain.ProposeRestrictionParams{Action: domain.RestrictionActionRelease, TargetRequestID: a.RequestID, EffectiveFrom: a.EffectiveFrom})
		f.approve(rel)
	}
	if got := f.status(); got.Status != domain.RestrictionStatusUnknown {
		t.Fatalf("released attestations: %s", got.Status)
	}
	_, err = f.create("10", false)
	mustRefuse(t, err, domain.ErrRestrictionsUnknown, "released attestation")

	// An approved transfer is re-decided at execution: the same refusal.
	if err := testStore.CheckTransferLiquidity(f.ctx, f.tenantID, firstTransfer(t, f.tenantID)); !errors.Is(err, domain.ErrRestrictionsUnknown) {
		t.Fatalf("recheck: %v", err)
	}
}

func firstTransfer(t *testing.T, tenantID string) string {
	t.Helper()
	var id string
	if err := testPool.QueryRow(context.Background(), `SELECT transfer_id::text FROM treasury_transfers WHERE tenant_id = $1 LIMIT 1`, tenantID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// Liquidity deducts what is restricted today: approved restrictions in
// force and new ones awaiting approval; not rejected, expired, future,
// released or bank-excluded ones. A supersession replaces the amount only
// once approved.
func TestTR09_LiquidityDeductsTheRestrictionsInForce(t *testing.T) {
	f := newTR09Fixture(t, "1000")
	f.attest(tr09Today())

	approved := f.restrict("600", false, tr09Day(-10), "")
	f.approve(approved)
	f.wantRestricted("600")
	_, err := f.create("400.01", false)
	mustRefuse(t, err, domain.ErrInsufficientLiquidity, "1000 - 600 cannot cover 400.01")
	if _, err := f.create("400", false); err != nil {
		t.Fatalf("1000 - 600 covers 400: %v", err)
	}

	// Counted while pending; not once rejected.
	pending := f.restrict("100", false, tr09Today(), "")
	f.wantRestricted("700")
	if _, err := f.decide(pending.RequestID, "checker-1", false, "no agreement"); err != nil {
		t.Fatal(err)
	}
	f.wantRestricted("600")

	// Not counted: already excluded by the bank, ended yesterday, starts
	// tomorrow.
	for _, r := range []*domain.RestrictionRequest{
		f.restrict("50", true, tr09Today(), ""),
		f.restrict("60", false, tr09Day(-5), tr09Day(-1)),
		f.restrict("70", false, tr09Day(1), ""),
	} {
		f.approve(r)
	}
	f.wantRestricted("600")
	// Ending today still counts today.
	f.approve(f.restrict("80", false, tr09Day(-5), tr09Today()))
	f.wantRestricted("680")

	// A pending supersession leaves the original counting; approved, it
	// replaces it.
	sup := f.mustPropose(domain.ProposeRestrictionParams{Action: domain.RestrictionActionRestrict, TargetRequestID: approved.RequestID,
		RestrictionType: "PLEDGE", CurrencyCode: "USD", Amount: "250", ExcludedByBank: new(bool), EffectiveFrom: tr09Today()})
	f.wantRestricted("680")
	f.approve(sup)
	f.wantRestricted("330")

	// A release ends it from its date.
	rel := f.mustPropose(domain.ProposeRestrictionParams{Action: domain.RestrictionActionRelease, TargetRequestID: sup.RequestID, EffectiveFrom: tr09Today()})
	f.wantRestricted("330")
	f.approve(rel)
	f.wantRestricted("80")
}

// What a release or supersession can name, and one change per target.
func TestTR09_TargetsAreChecked(t *testing.T) {
	f := newTR09Fixture(t, "1000")
	att := f.attest(tr09Day(-30))
	r := f.restrict("10", false, tr09Day(-10), "")
	release := func(target, from string) error {
		_, err := f.propose(domain.ProposeRestrictionParams{Action: domain.RestrictionActionRelease, TargetRequestID: target, EffectiveFrom: from})
		return err
	}
	// Not yet approved, unknown, malformed.
	for name, err := range map[string]error{
		"pending target":   release(r.RequestID, tr09Today()),
		"unknown target":   release(uuid.NewString(), tr09Today()),
		"malformed target": release("nope", tr09Today()),
	} {
		if !errors.Is(err, domain.ErrRestrictionTargetInvalid) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	f.approve(r)
	if err := release(r.RequestID, tr09Day(-11)); !errors.Is(err, domain.ErrRestrictionTargetInvalid) {
		t.Fatalf("release before the restriction began: %v", err)
	}
	// A superseding RESTRICT cannot name an attestation.
	if _, err := f.propose(domain.ProposeRestrictionParams{Action: domain.RestrictionActionRestrict, TargetRequestID: att.RequestID,
		RestrictionType: "PLEDGE", CurrencyCode: "USD", Amount: "1", ExcludedByBank: new(bool), EffectiveFrom: tr09Today()}); !errors.Is(err, domain.ErrRestrictionTargetInvalid) {
		t.Fatalf("supersede an attestation: %v", err)
	}
	// One change at a time.
	first, err := f.propose(domain.ProposeRestrictionParams{Action: domain.RestrictionActionRelease, TargetRequestID: r.RequestID, EffectiveFrom: tr09Today()})
	if err != nil {
		t.Fatal(err)
	}
	if err := release(r.RequestID, tr09Today()); !errors.Is(err, domain.ErrRestrictionChangePending) {
		t.Fatalf("second pending release: %v", err)
	}
	f.approve(first)
	if err := release(r.RequestID, tr09Today()); !errors.Is(err, domain.ErrRestrictionChangePending) {
		t.Fatalf("release of a released restriction: %v", err)
	}
	// A RELEASE cannot itself be released.
	if err := release(first.RequestID, tr09Today()); !errors.Is(err, domain.ErrRestrictionTargetInvalid) {
		t.Fatalf("release of a release: %v", err)
	}
	// Another account's request is not found on this one.
	other := newTestAccount(f.tenantID, f.legalEntityID)
	if _, err := createBankAccount(t, testStore, f.ctx, other); err != nil {
		t.Fatal(err)
	}
	if _, err := f.propose(domain.ProposeRestrictionParams{BankAccountID: other.BankAccountID, Action: domain.RestrictionActionRelease,
		TargetRequestID: att.RequestID, EffectiveFrom: tr09Today()}); !errors.Is(err, domain.ErrRestrictionTargetInvalid) {
		t.Fatalf("release across accounts: %v", err)
	}
}

// The same restriction cannot be recorded twice (double deduction), a
// restriction is in the account's currency, and an unknown account is not
// found.
func TestTR09_DuplicatesCurrencyAndAccount(t *testing.T) {
	f := newTR09Fixture(t, "1000")
	dup := domain.ProposeRestrictionParams{Action: domain.RestrictionActionRestrict, RestrictionType: "ESCROW", CurrencyCode: "USD",
		Amount: "10.50", ExcludedByBank: new(bool), EffectiveFrom: tr09Today(), EvidenceRef: "escrow-1"}
	first := f.mustPropose(dup)
	if _, err := f.propose(dup); !errors.Is(err, domain.ErrRestrictionDuplicate) {
		t.Fatalf("duplicate: %v", err)
	}
	if _, err := f.decide(first.RequestID, "checker-1", false, "wrong amount"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.propose(dup); err != nil {
		t.Fatalf("after the first was rejected: %v", err)
	}
	eur := dup
	eur.CurrencyCode, eur.EvidenceRef = "EUR", "escrow-2"
	if _, err := f.propose(eur); !errors.Is(err, domain.ErrRestrictionInvalid) {
		t.Fatalf("EUR on a USD account: %v", err)
	}
	missing := dup
	missing.BankAccountID, missing.EvidenceRef = uuid.NewString(), "escrow-3"
	if _, err := f.propose(missing); !errors.Is(err, domain.ErrBankAccountNotFound) {
		t.Fatalf("unknown account: %v", err)
	}
	if _, err := testStore.GetAccountRestrictions(f.ctx, f.tenantID, uuid.NewString(), time.Now()); !errors.Is(err, domain.ErrBankAccountNotFound) {
		t.Fatalf("read unknown account: %v", err)
	}
	// A request is decided only under its own account: the handler authorizes the decider on the account in the URL, so a
	// request of another account (another entity's, possibly) named under it is not found and stays pending.
	pending := f.mustPropose(domain.ProposeRestrictionParams{Action: domain.RestrictionActionRestrict, RestrictionType: "PLEDGE",
		CurrencyCode: "USD", Amount: "3", ExcludedByBank: new(bool), EffectiveFrom: tr09Today(), EvidenceRef: "pledge-x"})
	if _, err := testStore.DecideRestriction(f.ctx, domain.DecideRestrictionParams{TenantID: f.tenantID, BankAccountID: f.tgt,
		RequestID: pending.RequestID, DeciderID: "checker-1", Approve: true}); !errors.Is(err, domain.ErrRestrictionRequestNotFound) {
		t.Fatalf("decide under another account: %v", err)
	}
	for _, r := range f.status().Requests {
		if r.RequestID == pending.RequestID && r.Status != domain.RestrictionRequestPending {
			t.Fatalf("decided under another account: %+v", r)
		}
	}
}

// The Idempotency-Key: a retry answers the first request, another request
// under the key is refused, and concurrent retries record one request.
func TestTR09_ProposalsAreIdempotent(t *testing.T) {
	f := newTR09Fixture(t, "1000")
	p := domain.ProposeRestrictionParams{Action: domain.RestrictionActionAttest, EffectiveFrom: tr09Today(), RequestKey: "key-1", RequestHash: "h1"}
	first := f.mustPropose(p)
	p.TenantID = f.tenantID
	p.BankAccountID = f.src
	p.ProposedBy = "maker-1"
	p.EvidenceRef, p.Reason = "e", "r"
	again, replayed, err := testStore.ProposeRestriction(f.ctx, p)
	if err != nil || !replayed || again.RequestID != first.RequestID {
		t.Fatalf("retry: %v %v %v", again, replayed, err)
	}
	p.RequestHash = "h2"
	if _, _, err := testStore.ProposeRestriction(f.ctx, p); !errors.Is(err, domain.ErrRestrictionKeyReused) {
		t.Fatalf("key reused: %v", err)
	}

	p.RequestKey, p.RequestHash = "key-concurrent", "hc"
	var wg sync.WaitGroup
	ids := make([]string, 6)
	errs := make([]error, 6)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r, _, err := testStore.ProposeRestriction(f.ctx, p)
			errs[i] = err
			if r != nil {
				ids[i] = r.RequestID
			}
		}(i)
	}
	wg.Wait()
	for i := range ids {
		if errs[i] != nil || ids[i] != ids[0] {
			t.Fatalf("concurrent retry %d: %s %v (first %s)", i, ids[i], errs[i], ids[0])
		}
	}
	var n int
	if err := testPool.QueryRow(context.Background(), `SELECT count(*) FROM bank_account_restriction_requests WHERE tenant_id = $1 AND request_key = 'key-concurrent'`, f.tenantID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d requests recorded (%v)", n, err)
	}
}

// Two approvers deciding at once: one decision is recorded.
func TestTR09_ConcurrentDecisionsRecordOne(t *testing.T) {
	f := newTR09Fixture(t, "1000")
	r := f.restrict("10", false, tr09Today(), "")
	var wg sync.WaitGroup
	results := make([]error, 6)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, results[i] = f.decide(r.RequestID, fmt.Sprintf("checker-%d", i), i%2 == 0, "reason")
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, err := range results {
		switch {
		case err == nil:
			ok++
		case !errors.Is(err, domain.ErrRestrictionRequestNotPending):
			t.Fatalf("unexpected: %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d decisions succeeded, want 1", ok)
	}
}

// An approval publishes bank-account-restriction.approved, without the
// evidence reference or the reason.
func TestTR09_ApprovalIsPublishedWithoutTheEvidence(t *testing.T) {
	f := newTR09Fixture(t, "1000")
	r := f.restrict("12.34", false, tr09Today(), "")
	f.approve(r)
	var raw, schema string
	if err := testPool.QueryRow(context.Background(), `SELECT convert_from(payload, 'UTF8'), convert_from(payload, 'UTF8')::jsonb->>'dataschema' FROM eventing_outbox
		WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type = 'com.zoikosuite.treasury.bank-account-restriction.approved'`,
		f.tenantID, f.src).Scan(&raw, &schema); err != nil {
		t.Fatalf("event: %v", err)
	}
	var e struct {
		LegalEntityID string         `json:"legalentityid"`
		ActorID       string         `json:"actorid"`
		Data          map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &e); err != nil {
		t.Fatal(err)
	}
	if e.LegalEntityID != f.legalEntityID || e.ActorID != "checker-1" || e.Data["amount"] != "12.34" || e.Data["action"] != "RESTRICT" ||
		e.Data["approved_by_principal_id"] != "checker-1" || e.Data["proposed_by_principal_id"] != "maker-1" || !strings.HasSuffix(schema, ":1.0.0") {
		t.Fatalf("event %s (schema %s)", raw, schema)
	}
	if strings.Contains(raw, r.EvidenceRef) || strings.Contains(raw, "evidence_ref") || strings.Contains(raw, `"reason"`) {
		t.Fatalf("the event carries restricted detail: %s", raw)
	}
	// A rejection publishes nothing.
	w := f.restrict("1", false, tr09Today(), "")
	if _, err := f.decide(w.RequestID, "checker-1", false, "no"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := testPool.QueryRow(context.Background(), `SELECT count(*) FROM eventing_outbox WHERE tenant_id = $1 AND event_type LIKE '%bank-account-restriction%'`, f.tenantID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d restriction events, want 1: %v", n, err)
	}
}

// A cash position deducts the governed restrictions, not the caller's
// figure, which is kept only as declared metadata; an account with unknown
// restrictions makes it partial: recorded, never published.
func TestTR09_CashPositionsUseTheGovernedRestrictions(t *testing.T) {
	f := newTR09Fixture(t, "1000")
	f.attest(tr09Today())
	f.approve(f.restrict("200", false, tr09Today(), ""))
	calc := domain.CashPositionCalculation{BankBalance: "1000", PendingAPCommitments: "100", PayrollObligations: "0", TaxLiabilities: "0",
		AvailableCash: "999999", AsOfTimestamp: time.Now().UTC()}
	params := domain.CalculateCashPositionParams{TenantID: f.tenantID, LegalEntityID: f.legalEntityID, ReportingCurrency: "USD",
		DeclaredRestrictedAmount: "0", ActorPrincipalID: "ops-1"}

	// The target account (same entity, USD, ACTIVE) has no attestation.
	snap, err := testStore.CreateCashPositionSnapshot(f.ctx, params, calc)
	if err != nil {
		t.Fatal(err)
	}
	if snap.RestrictedAmount != "200" || snap.AvailableCash != "700" || !snap.RestrictionsUnknown || snap.DeclaredRestrictedAmount != "0" {
		t.Fatalf("partial snapshot %+v", snap)
	}
	if _, err := testStore.PublishCashPositionSnapshot(f.ctx, domain.PublishCashPositionParams{TenantID: f.tenantID, SnapshotID: snap.SnapshotID, ActorPrincipalID: "ops-2"}); !errors.Is(err, domain.ErrCashPositionRestrictionsUnknown) {
		t.Fatalf("publish partial: %v", err)
	}
	rec, err := testStore.RecalculateCashPosition(f.ctx, params, calc)
	if err != nil || rec.Status != domain.CashPositionCalculated || !rec.RestrictionsUnknown {
		t.Fatalf("recalculated partial: %+v %v", rec, err)
	}

	// Attest the target too: complete, and the recompute publishes.
	attestAccount(t, f.tenantID, f.tgt)
	params.DeclaredRestrictedAmount = ""
	rec, err = testStore.RecalculateCashPosition(f.ctx, params, calc)
	if err != nil || rec.Status != domain.CashPositionPublished || rec.RestrictionsUnknown || rec.RestrictedAmount != "200" || rec.DeclaredRestrictedAmount != "" {
		t.Fatalf("recalculated: %+v %v", rec, err)
	}
	var unknown bool
	if err := testPool.QueryRow(context.Background(), `SELECT (convert_from(payload, 'UTF8')::jsonb->'data'->>'restrictions_unknown')::boolean FROM eventing_outbox
		WHERE aggregate_id = $1 AND event_type = 'com.zoikosuite.treasury.cash-position.calculated'`, snap.SnapshotID).Scan(&unknown); err != nil || !unknown {
		t.Fatalf("calculated event restrictions_unknown %v (%v)", unknown, err)
	}

	var schema string
	if err := testPool.QueryRow(context.Background(), `SELECT convert_from(payload, 'UTF8')::jsonb->>'dataschema' FROM eventing_outbox
		WHERE aggregate_id = $1 AND event_type = 'com.zoikosuite.treasury.cash-position.calculated'`, snap.SnapshotID).Scan(&schema); err != nil || !strings.HasSuffix(schema, ":1.2.0") {
		t.Fatalf("calculated event schema %q (%v), want 1.2.0 (TR-08)", schema, err)
	}

	// Effective cash: the same restriction. Accounts a position does not
	// compose (not ACTIVE, or in another currency) do not make it partial.
	pendingAcct := newTestAccount(f.tenantID, f.legalEntityID)
	pendingAcct.AccountStatus = domain.BankAccountPendingVerification
	eurAcct := newTestAccount(f.tenantID, f.legalEntityID)
	eurAcct.CurrencyCode = "EUR"
	for _, a := range []*domain.BankAccount{pendingAcct, eurAcct} {
		if _, err := createBankAccount(t, testStore, f.ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	er, err := testStore.GetEntityRestrictions(f.ctx, f.tenantID, f.legalEntityID, "usd", time.Now())
	if err != nil || er.RestrictedAmount != "200" || len(er.UnknownAccounts) != 0 {
		t.Fatalf("entity restrictions %+v %v", er, err)
	}
	if er, err := testStore.GetEntityRestrictions(f.ctx, f.tenantID, f.legalEntityID, "EUR", time.Now()); err != nil || len(er.UnknownAccounts) != 1 || er.UnknownAccounts[0] != eurAcct.BankAccountID {
		t.Fatalf("EUR entity restrictions %+v %v", er, err)
	}
}

// Raw SQL cannot change a decided request, delete one, self-approve, or
// publish a partial position; another tenant sees nothing.
func TestTR09_TheDatabaseHoldsTheRules(t *testing.T) {
	f := newTR09Fixture(t, "1000")
	r := f.restrict("10", false, tr09Today(), "")
	f.approve(r)
	ctx := context.Background()
	for name, q := range map[string]string{
		"change a decided amount":    `UPDATE bank_account_restriction_requests SET amount = 1 WHERE request_id = '` + r.RequestID + `'`,
		"undecide":                   `UPDATE bank_account_restriction_requests SET status = 'PENDING_APPROVAL', decided_by_principal_id = NULL, decided_at = NULL WHERE request_id = '` + r.RequestID + `'`,
		"delete":                     `DELETE FROM bank_account_restriction_requests WHERE request_id = '` + r.RequestID + `'`,
		"approve as the proposer":    `INSERT INTO bank_account_restriction_requests (request_id, tenant_id, legal_entity_id, bank_account_id, action, effective_from, evidence_ref, reason, status, proposed_by_principal_id, decided_by_principal_id, decided_at, request_key, request_hash) VALUES (gen_random_uuid(), '` + f.tenantID + `', 'e', '` + f.src + `', 'ATTEST', current_date, 'e', 'r', 'APPROVED', 'p', 'p', now(), 'raw-1', 'h')`,
		"attest with an amount":      `INSERT INTO bank_account_restriction_requests (request_id, tenant_id, legal_entity_id, bank_account_id, action, amount, effective_from, evidence_ref, reason, proposed_by_principal_id, request_key, request_hash) VALUES (gen_random_uuid(), '` + f.tenantID + `', 'e', '` + f.src + `', 'ATTEST', 5, current_date, 'e', 'r', 'p', 'raw-2', 'h')`,
		"restrict without a type":    `INSERT INTO bank_account_restriction_requests (request_id, tenant_id, legal_entity_id, bank_account_id, action, currency_code, amount, excluded_by_bank, effective_from, evidence_ref, reason, proposed_by_principal_id, request_key, request_hash) VALUES (gen_random_uuid(), '` + f.tenantID + `', 'e', '` + f.src + `', 'RESTRICT', 'USD', 5, false, current_date, 'e', 'r', 'p', 'raw-3', 'h')`,
		"reject without a reason":    `INSERT INTO bank_account_restriction_requests (request_id, tenant_id, legal_entity_id, bank_account_id, action, effective_from, evidence_ref, reason, status, proposed_by_principal_id, decided_by_principal_id, decided_at, request_key, request_hash) VALUES (gen_random_uuid(), '` + f.tenantID + `', 'e', '` + f.src + `', 'ATTEST', current_date, 'e', 'r', 'REJECTED', 'p', 'q', now(), 'raw-4', 'h')`,
		"publish a partial position": `INSERT INTO cash_position_snapshots (snapshot_id, tenant_id, legal_entity_id, reporting_currency, as_of_timestamp, bank_balance, restricted_amount, pending_ap_commitments, payroll_obligations, tax_liabilities, available_cash, account_breakdown, status, has_stale_component, calculated_by_principal_id, restrictions_unknown, published_by_principal_id, published_at) VALUES (gen_random_uuid(), '` + f.tenantID + `', '` + f.legalEntityID + `', 'USD', now(), 0, 0, 0, 0, 0, 0, '[]', 'PUBLISHED', false, 'p', true, 'p', now())`,
	} {
		if _, err := testPool.Exec(ctx, q); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// The same raw writes, made valid, are accepted: the refusals above are
	// the rules, not a malformed statement.
	for name, q := range map[string]string{
		"approve as someone else":     `INSERT INTO bank_account_restriction_requests (request_id, tenant_id, legal_entity_id, bank_account_id, action, effective_from, evidence_ref, reason, status, proposed_by_principal_id, decided_by_principal_id, decided_at, request_key, request_hash) VALUES (gen_random_uuid(), '` + f.tenantID + `', 'e', '` + f.src + `', 'ATTEST', DATE '2001-01-01', 'e', 'r', 'APPROVED', 'p', 'q', now(), 'raw-ok-1', 'h')`,
		"restrict with a type":        `INSERT INTO bank_account_restriction_requests (request_id, tenant_id, legal_entity_id, bank_account_id, action, restriction_type, currency_code, amount, excluded_by_bank, effective_from, evidence_ref, reason, proposed_by_principal_id, request_key, request_hash) VALUES (gen_random_uuid(), '` + f.tenantID + `', 'e', '` + f.src + `', 'RESTRICT', 'PLEDGE', 'USD', 5, false, DATE '2001-01-01', 'raw-e', 'r', 'p', 'raw-ok-2', 'h')`,
		"publish a complete position": `INSERT INTO cash_position_snapshots (snapshot_id, tenant_id, legal_entity_id, reporting_currency, as_of_timestamp, bank_balance, restricted_amount, pending_ap_commitments, payroll_obligations, tax_liabilities, available_cash, account_breakdown, status, has_stale_component, calculated_by_principal_id, restrictions_unknown, published_by_principal_id, published_at) VALUES (gen_random_uuid(), '` + f.tenantID + `', '` + f.legalEntityID + `', 'USD', now(), 0, 0, 0, 0, 0, 0, '[]', 'PUBLISHED', false, 'p', false, 'p', now())`,
	} {
		if _, err := testPool.Exec(ctx, q); err != nil {
			t.Errorf("%s (control): %v", name, err)
		}
	}

	// Another tenant: not found, nothing decided, nothing read.
	otherCtx := svcmiddleware.WithTenant(context.Background(), uuid.NewString())
	other := svcmiddleware.TenantFromContext(otherCtx)
	if _, err := testStore.GetAccountRestrictions(otherCtx, other, f.src, time.Now()); !errors.Is(err, domain.ErrBankAccountNotFound) {
		t.Fatalf("other tenant read: %v", err)
	}
	pending := f.restrict("1", false, tr09Today(), "")
	if _, err := testStore.DecideRestriction(otherCtx, domain.DecideRestrictionParams{TenantID: other, BankAccountID: f.src, RequestID: pending.RequestID, DeciderID: "x", Approve: true}); !errors.Is(err, domain.ErrRestrictionRequestNotFound) {
		t.Fatalf("other tenant decide: %v", err)
	}
	if _, _, err := testStore.ProposeRestriction(otherCtx, domain.ProposeRestrictionParams{TenantID: other, BankAccountID: f.src, ProposedBy: "x",
		Action: domain.RestrictionActionAttest, EffectiveFrom: tr09Today(), EvidenceRef: "e", Reason: "r", RequestKey: "k", RequestHash: "h"}); !errors.Is(err, domain.ErrBankAccountNotFound) {
		t.Fatalf("other tenant propose: %v", err)
	}
	if er, err := testStore.GetEntityRestrictions(otherCtx, other, f.legalEntityID, "USD", time.Now()); err != nil || er.RestrictedAmount != "0" || len(er.UnknownAccounts) != 0 {
		t.Fatalf("other tenant entity: %+v %v", er, err)
	}
}

// Migration 000027 down is refused while restrictions or a position's
// restriction status are recorded; without them it reverts, and up applies
// again. Run in a transaction that is rolled back.
func TestTR09_MigrationDownAndUp(t *testing.T) {
	f := newTR09Fixture(t, "1000")
	f.attest(tr09Today())
	read := func(name string) string {
		b, err := os.ReadFile("../../deployments/migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	down, up := read("000027_bank_account_restrictions.down.sql"), read("000027_bank_account_restrictions.up.sql")
	ctx := context.Background()
	refused := func(prep ...string) error {
		tx, err := testPool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck // never committed; releases the DDL locks even on failure
		for _, q := range append(prep, down) {
			if _, err = tx.Exec(ctx, q); err != nil {
				return err
			}
		}
		return nil
	}
	if err := refused(); err == nil || !strings.Contains(err.Error(), "restrictions are recorded") {
		t.Fatalf("down with restrictions recorded: %v", err)
	}
	if _, err := testStore.CreateCashPositionSnapshot(f.ctx, domain.CalculateCashPositionParams{TenantID: f.tenantID, LegalEntityID: f.legalEntityID, ReportingCurrency: "USD", ActorPrincipalID: "ops-1"},
		domain.CashPositionCalculation{BankBalance: "1", AsOfTimestamp: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := refused(`SET LOCAL session_replication_role = replica`, `DELETE FROM bank_account_restriction_requests`); err == nil || !strings.Contains(err.Error(), "record restriction status") {
		t.Fatalf("down with a partial position: %v", err)
	}

	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // rolled back on purpose
	for _, q := range []string{
		`SET LOCAL session_replication_role = replica`,
		`DELETE FROM bank_account_restriction_requests`,
		`UPDATE cash_position_snapshots SET restrictions_unknown = false, declared_restricted_amount = NULL`,
		down, up,
	} {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatalf("down/up: %v", err)
		}
	}
}
