package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

func newIPAsset(t *testing.T, s *store.PgStore, ctx context.Context, status domain.IPStatus, mod func(*domain.IPAsset)) *domain.IPAsset {
	t.Helper()
	a := &domain.IPAsset{LegalEntityID: "le-1", IPType: "TRADEMARK", Title: "ZOIKO", Jurisdiction: "EU", Status: status}
	switch status {
	case domain.IPRegistered:
		a.RegistrationNo, a.RegisteredOn, a.ExpiresOn = "R-1", "2020-01-01", "2030-01-01"
	case domain.IPPending:
		a.ApplicationNo = "A-1"
	}
	if status == domain.IPRegistered || status == domain.IPPending {
		a.SourceEvidenceRef = "office-doc-1" // a registration or application is recorded against the office's document
	}
	if mod != nil {
		mod(a)
	}
	if err := s.CreateIPAsset(ctx, a, store.Audit{ActorID: "ip-1"}); err != nil {
		t.Fatalf("create asset: %v", err)
	}
	return a
}

func TestIP_RegistrationLifecycleAndDerivedExpiry(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "ip-1"}

	a := newIPAsset(t, s, ctx, domain.IPPending, nil)
	if a.Status != domain.IPPending || a.RegistryVerified {
		t.Fatalf("new asset: %+v", a)
	}
	reg, err := s.RecordIPRegistration(ctx, a.AssetID, domain.RecordRegistrationRequest{RegistrationNo: "R-9", RegisteredOn: "2025-02-01", ExpiresOn: "2026-01-01", EvidenceRef: "cert-9"}, "2025-06-01", au)
	if err != nil || reg.Status != domain.IPRegistered || reg.EffectiveStatus != "REGISTERED" {
		t.Fatalf("register: %v %+v", err, reg)
	}
	// the same row read after its expiry date is EXPIRED, with nothing rewritten
	late, _ := s.GetIPAsset(ctx, a.AssetID, "2026-01-02")
	if late.EffectiveStatus != "EXPIRED" || late.Status != domain.IPRegistered {
		t.Fatalf("after expiry: %+v", late)
	}
	if _, err := s.RecordIPRegistration(ctx, a.AssetID, domain.RecordRegistrationRequest{RegistrationNo: "R-10", RegisteredOn: "2025-03-01", EvidenceRef: "cert-10"}, "2025-06-01", au); !errors.Is(err, domain.ErrIPAssetWrongStatus) {
		t.Fatalf("registering twice: %v", err)
	}
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events WHERE aggregate_type = 'ip_asset' AND aggregate_id = $1`, a.AssetID).Scan(&n); err != nil || n != 2 {
		t.Fatalf("outbox events = %d (%v), want 2", n, err)
	}
}

func TestIP_ListFiltersIncludingDerivedExpired(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	live := newIPAsset(t, s, ctx, domain.IPRegistered, func(a *domain.IPAsset) { a.ExpiresOn = "2026-06-20" })
	gone := newIPAsset(t, s, ctx, domain.IPRegistered, func(a *domain.IPAsset) { a.ExpiresOn = "2026-05-01" })
	far := newIPAsset(t, s, ctx, domain.IPRegistered, func(a *domain.IPAsset) { a.ExpiresOn = "2029-01-01" })
	pend := newIPAsset(t, s, ctx, domain.IPPending, nil)
	ids := func(f store.IPFilter) map[string]bool {
		f.LegalEntityID, f.Today = "le-1", "2026-06-01"
		l, err := s.ListIPAssets(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]bool{}
		for _, a := range l {
			m[a.AssetID] = true
		}
		return m
	}
	if g := ids(store.IPFilter{Status: "EXPIRED"}); len(g) != 1 || !g[gone.AssetID] {
		t.Errorf("EXPIRED filter: %v", g)
	}
	if g := ids(store.IPFilter{Status: "REGISTERED"}); g[gone.AssetID] || !g[live.AssetID] || !g[far.AssetID] || len(g) != 2 {
		t.Errorf("REGISTERED filter must exclude the derived-expired: %v", g)
	}
	if g := ids(store.IPFilter{ExpiringWithinDays: 30}); len(g) != 1 || !g[live.AssetID] {
		t.Errorf("expiring in 30 days: %v", g)
	}
	if g := ids(store.IPFilter{Status: "PENDING"}); len(g) != 1 || !g[pend.AssetID] {
		t.Errorf("PENDING: %v", g)
	}
	if other, _ := s.ListIPAssets(tenantCtx("tenant-b"), store.IPFilter{LegalEntityID: "le-1", Today: "2026-06-01"}); len(other) != 0 {
		t.Errorf("tenant-b sees %d assets", len(other))
	}
}

func TestIP_RenewalMovesExpiryWithEvidence(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "ip-1"}
	a := newIPAsset(t, s, ctx, domain.IPRegistered, func(a *domain.IPAsset) { a.ExpiresOn = "2026-09-01" })
	d, err := s.AddIPDeadline(ctx, a.AssetID, domain.AddIPDeadlineRequest{Kind: "RENEWAL", Title: "Renew EU mark", DueDate: "2026-08-01", Basis: "Art 53 EUTMR"}, au)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		req  domain.CompleteIPDeadlineRequest
		want error
	}{
		{"no new expiry", domain.CompleteIPDeadlineRequest{CompletedOn: "2026-07-01", EvidenceRef: "rcpt-1"}, domain.ErrIPRenewalNeedsExpiry},
		{"expiry not extended", domain.CompleteIPDeadlineRequest{CompletedOn: "2026-07-01", EvidenceRef: "rcpt-1", NewExpiresOn: "2026-09-01"}, domain.ErrIPExpiryNotExtended},
	}
	for _, c := range cases {
		if _, err := s.CompleteIPDeadline(ctx, a.AssetID, d.DeadlineID, c.req, "2026-07-01", au); !errors.Is(err, c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	if got, _ := s.GetIPAsset(ctx, a.AssetID, "2026-07-01"); got.ExpiresOn != "2026-09-01" {
		t.Fatalf("a refused renewal changed the expiry to %s", got.ExpiresOn)
	}
	done, err := s.CompleteIPDeadline(ctx, a.AssetID, d.DeadlineID, domain.CompleteIPDeadlineRequest{CompletedOn: "2026-07-01", EvidenceRef: "rcpt-1", NewExpiresOn: "2036-09-01"}, "2026-07-01", au)
	if err != nil || done.EffectiveStatus != "COMPLETED" {
		t.Fatalf("renew: %v %+v", err, done)
	}
	got, _ := s.GetIPAsset(ctx, a.AssetID, "2026-07-01")
	if got.ExpiresOn != "2036-09-01" {
		t.Fatalf("expiry = %s", got.ExpiresOn)
	}
	evs, _ := s.ListIPEvents(ctx, a.AssetID)
	var kept bool
	for _, e := range evs {
		if e.EventType == "ip.deadline_completed" && e.Detail["previous_expires_on"] == "2026-09-01" {
			kept = true
		}
	}
	if !kept {
		t.Errorf("the replaced expiry date is not kept in the history: %+v", evs)
	}
	if _, err := s.CompleteIPDeadline(ctx, a.AssetID, d.DeadlineID, domain.CompleteIPDeadlineRequest{CompletedOn: "2026-07-02", EvidenceRef: "x", NewExpiresOn: "2040-01-01"}, "2026-07-02", au); !errors.Is(err, domain.ErrIPDeadlineCompleted) {
		t.Fatalf("completing twice: %v", err)
	}
	if err := mustExec(t, pool, `UPDATE ip_asset_deadlines SET due_date = '2030-01-01'`); err == nil {
		t.Error("database accepted an edited deadline date")
	}
}

func TestIP_RegisterWideDeadlinesSkipFinalAssets(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "ip-1"}
	live := newIPAsset(t, s, ctx, domain.IPRegistered, nil)
	dead := newIPAsset(t, s, ctx, domain.IPRegistered, nil)
	for _, c := range []struct {
		a   *domain.IPAsset
		due string
	}{{live, "2026-05-01"}, {live, "2026-06-15"}, {live, "2027-06-15"}, {dead, "2026-06-10"}} {
		if _, err := s.AddIPDeadline(ctx, c.a.AssetID, domain.AddIPDeadlineRequest{Kind: "MAINTENANCE_FEE", Title: "fee", DueDate: c.due, Basis: "office notice"}, au); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AbandonIPAsset(ctx, dead.AssetID, domain.AbandonIPAssetRequest{AbandonedOn: "2026-06-02", Reason: "no longer used"}, "2026-06-02", au); err != nil {
		t.Fatal(err)
	}
	all, _ := s.ListRegisterDeadlines(ctx, "le-1", "2026-06-01", 0)
	if len(all) != 3 || all[0].EffectiveStatus != "OVERDUE" || all[0].AssetTitle == "" {
		t.Fatalf("register deadlines: %+v", all)
	}
	soon, _ := s.ListRegisterDeadlines(ctx, "le-1", "2026-06-01", 30)
	if len(soon) != 2 {
		t.Fatalf("within 30 days (overdue included): %d", len(soon))
	}
	if _, err := s.AddIPDeadline(ctx, dead.AssetID, domain.AddIPDeadlineRequest{Kind: "OTHER", Title: "t", DueDate: "2027-01-01", Basis: "b"}, au); !errors.Is(err, domain.ErrIPAssetWrongStatus) {
		t.Fatalf("deadline on an abandoned asset: %v", err)
	}
}

func TestIP_LicencesExclusivityAndTermination(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "ip-1"}
	a := newIPAsset(t, s, ctx, domain.IPRegistered, nil)
	lic := func(dir, terr string, excl bool, from, to string) domain.AddLicenceRequest {
		return domain.AddLicenceRequest{Direction: dir, CounterpartyName: "Acme", Territory: terr, Exclusive: excl, StartsOn: from, EndsOn: to}
	}
	first, err := s.AddIPLicence(ctx, a.AssetID, lic("OUT", "EU", false, "2026-01-01", "2026-12-31"), "2026-06-01", au)
	if err != nil || first.EffectiveStatus != "ACTIVE" {
		t.Fatalf("first licence: %v %+v", err, first)
	}
	if _, err := s.AddIPLicence(ctx, a.AssetID, lic("OUT", "eu", true, "2026-06-01", "2029-12-31"), "2026-06-01", au); !errors.Is(err, domain.ErrIPExclusiveConflict) {
		t.Fatalf("exclusive over a non-exclusive licence in the same territory: %v", err)
	}
	if _, err := s.AddIPLicence(ctx, a.AssetID, lic("OUT", "US", true, "2026-06-01", "2029-12-31"), "2026-06-01", au); err != nil {
		t.Fatalf("exclusive in another territory: %v", err)
	}
	if _, err := s.AddIPLicence(ctx, a.AssetID, lic("IN", "EU", true, "2026-06-01", "2029-12-31"), "2026-06-01", au); err != nil {
		t.Fatalf("an inbound licence is not an outbound exclusivity conflict: %v", err)
	}
	if _, err := s.AddIPLicence(ctx, a.AssetID, lic("OUT", "EU", true, "2027-01-01", "2029-12-31"), "2026-06-01", au); err != nil {
		t.Fatalf("exclusive after the first has ended: %v", err)
	}
	term, err := s.TerminateIPLicence(ctx, a.AssetID, first.LicenceID, domain.TerminateLicenceRequest{TerminatedOn: "2026-06-01", Reason: "breach"}, "2026-06-01", au)
	if err != nil || term.EffectiveStatus != "TERMINATED" || term.TerminatedBy != "ip-1" {
		t.Fatalf("terminate: %v %+v", err, term)
	}
	if _, err := s.TerminateIPLicence(ctx, a.AssetID, first.LicenceID, domain.TerminateLicenceRequest{TerminatedOn: "2026-06-02", Reason: "again"}, "2026-06-02", au); !errors.Is(err, domain.ErrIPLicenceTerminated) {
		t.Fatalf("terminating twice: %v", err)
	}
	if err := mustExec(t, pool, `UPDATE ip_licences SET territory = 'WORLD'`); err == nil {
		t.Error("database accepted an edit to a licence's terms")
	}
	// licence to a contract of another legal entity is refused
	other := newContract("le-other", "u")
	if err := s.CreateContract(ctx, other, store.Audit{ActorID: "u"}); err != nil {
		t.Fatal(err)
	}
	r := lic("IN", "JP", false, "2026-06-01", "")
	r.ContractID = other.ContractID
	if _, err := s.AddIPLicence(ctx, a.AssetID, r, "2026-06-01", au); !errors.Is(err, domain.ErrContractNotFound) {
		t.Fatalf("licence linked to another entity's contract: %v", err)
	}
	d, _ := s.GetIPAssetDetail(ctx, a.AssetID, "2026-06-01")
	if d.ActiveLicences != 2 {
		t.Errorf("active licences = %d, want 2 (US out and EU in; the first is terminated and the 2027 one is only scheduled)", d.ActiveLicences)
	}
}

func TestIP_DisposalIsFinal(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "ip-1"}
	a := newIPAsset(t, s, ctx, domain.IPRegistered, nil)
	if _, err := s.AddIPLicence(ctx, a.AssetID, domain.AddLicenceRequest{Direction: "OUT", CounterpartyName: "Acme", Territory: "EU", StartsOn: "2026-01-01", EndsOn: "2029-12-31"}, "2026-06-01", au); err != nil {
		t.Fatal(err)
	}
	inst := executedContract(t, pool, s, ctx)
	out, err := s.AssignIPAsset(ctx, a.AssetID, domain.AssignIPAssetRequest{Assignee: "Buyer Ltd", AssignedOn: "2026-06-01", ContractID: inst.ContractID, AssignmentRef: "deed-4"}, "2026-06-01", au)
	if err != nil || out.Status != domain.IPAssignedOut || out.Assignee != "Buyer Ltd" {
		t.Fatalf("assign: %v %+v", err, out)
	}
	evs, _ := s.ListIPEvents(ctx, a.AssetID)
	if last := evs[len(evs)-1]; last.EventType != "ip.assigned_out" || last.Detail["licences_not_ended"] != float64(1) {
		t.Errorf("the licence left running is not recorded: %+v", last)
	}
	if _, err := s.AbandonIPAsset(ctx, a.AssetID, domain.AbandonIPAssetRequest{AbandonedOn: "2026-06-02", Reason: "x"}, "2026-06-02", au); !errors.Is(err, domain.ErrIPAssetWrongStatus) {
		t.Fatalf("abandon after assignment: %v", err)
	}
	if _, err := s.AddIPLicence(ctx, a.AssetID, domain.AddLicenceRequest{Direction: "OUT", CounterpartyName: "B", Territory: "US", StartsOn: "2026-06-02"}, "2026-06-02", au); !errors.Is(err, domain.ErrIPAssetWrongStatus) {
		t.Fatalf("licence on an assigned-out asset: %v", err)
	}
	if err := mustExec(t, pool, `UPDATE ip_assets SET title = 'renamed'`); err == nil {
		t.Error("database accepted an edit to a final asset")
	}
	for _, q := range []string{`DELETE FROM ip_events`, `UPDATE ip_events SET actor_id = 'x'`, `DELETE FROM ip_assets`} {
		if err := mustExec(t, pool, q); err == nil {
			t.Errorf("database accepted: %s", q)
		}
	}
	if _, err := s.GetIPAsset(tenantCtx("tenant-b"), a.AssetID, "2026-06-01"); !errors.Is(err, domain.ErrIPAssetNotFound) {
		t.Fatalf("another tenant read the asset: %v", err)
	}
}

func TestIP_LicenceCannotOutliveItsAsset(t *testing.T) {
	s := store.NewPgStore(openTestPool(t))
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "ip-1"}
	a := newIPAsset(t, s, ctx, domain.IPRegistered, func(a *domain.IPAsset) { a.ExpiresOn = "2027-06-30" })
	lic := func(to string) domain.AddLicenceRequest {
		return domain.AddLicenceRequest{Direction: "OUT", CounterpartyName: "Acme", Territory: "EU", StartsOn: "2026-07-01", EndsOn: to}
	}
	for name, to := range map[string]string{"open ended": "", "one day past expiry": "2027-07-01"} {
		if _, err := s.AddIPLicence(ctx, a.AssetID, lic(to), "2026-06-01", au); !errors.Is(err, domain.ErrIPLicenceBeyondExpiry) {
			t.Errorf("%s: got %v, want ErrIPLicenceBeyondExpiry", name, err)
		}
	}
	if _, err := s.AddIPLicence(ctx, a.AssetID, lic("2027-06-30"), "2026-06-01", au); err != nil {
		t.Fatalf("a licence ending on the expiry date is allowed: %v", err)
	}
	// Renewing moves the expiry later; a longer licence is then possible.
	dl, err := s.AddIPDeadline(ctx, a.AssetID, domain.AddIPDeadlineRequest{Kind: "RENEWAL", Title: "Renew", DueDate: "2027-05-01", Basis: "statute"}, au)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompleteIPDeadline(ctx, a.AssetID, dl.DeadlineID, domain.CompleteIPDeadlineRequest{CompletedOn: "2027-04-01", EvidenceRef: "rcpt-1", NewExpiresOn: "2037-06-30"}, "2027-04-01", au); err != nil {
		t.Fatal(err)
	}
	r := lic("2030-01-01")
	r.Territory = "US"
	if _, err := s.AddIPLicence(ctx, a.AssetID, r, "2027-04-02", au); err != nil {
		t.Fatalf("after the renewal a licence to 2030 fits: %v", err)
	}
	// An asset with no expiry date has nothing to check against.
	trade := newIPAsset(t, s, ctx, domain.IPUnregistered, nil)
	if _, err := s.AddIPLicence(ctx, trade.AssetID, lic(""), "2026-06-01", au); err != nil {
		t.Fatalf("a licence on an asset with no expiry is accepted: %v", err)
	}
}

func TestIP_FeesLifecycleEvidenceAndFinality(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "ip-1"}
	a := newIPAsset(t, s, ctx, domain.IPRegistered, nil)
	dl, err := s.AddIPDeadline(ctx, a.AssetID, domain.AddIPDeadlineRequest{Kind: "RENEWAL", Title: "Renew", DueDate: "2026-07-01", Basis: "statute"}, au)
	if err != nil {
		t.Fatal(err)
	}
	fee, err := s.AddIPFee(ctx, a.AssetID, domain.AddIPFeeRequest{FeeType: "RENEWAL", Description: "Year 6", Amount: "450.00", Currency: "GBP", DueDate: "2026-07-01", DeadlineID: dl.DeadlineID}, "2026-06-01", au)
	if err != nil || fee.EffectiveStatus != "DUE" || fee.Amount != "450.00" || fee.PaymentVerified {
		t.Fatalf("add: %v %+v", err, fee)
	}
	if _, err := s.AddIPFee(ctx, a.AssetID, domain.AddIPFeeRequest{FeeType: "OTHER", Description: "x", Amount: "1.00", Currency: "GBP", DueDate: "2026-07-01", DeadlineID: "ipd-nope"}, "2026-06-01", au); !errors.Is(err, domain.ErrIPDeadlineNotFound) {
		t.Fatalf("a fee naming a deadline that is not the asset's: %v", err)
	}
	late, _ := s.ListIPFees(ctx, a.AssetID, "2026-08-01")
	if len(late) != 1 || late[0].EffectiveStatus != "OVERDUE" {
		t.Fatalf("a past-due fee is OVERDUE on read: %+v", late)
	}
	paid, err := s.PayIPFee(ctx, a.AssetID, fee.FeeID, domain.PayIPFeeRequest{PaidOn: "2026-06-20", PaymentRef: "rcpt-77"}, "2026-06-20", au)
	if err != nil || paid.Status != "PAID" || paid.PaidBy != "ip-1" || paid.PaymentVerified {
		t.Fatalf("pay: %v %+v", err, paid)
	}
	if _, err := s.PayIPFee(ctx, a.AssetID, fee.FeeID, domain.PayIPFeeRequest{PaidOn: "2026-06-21", PaymentRef: "again"}, "2026-06-21", au); !errors.Is(err, domain.ErrIPFeeSettled) {
		t.Fatalf("paying twice: %v", err)
	}
	if _, err := s.WaiveIPFee(ctx, a.AssetID, fee.FeeID, domain.WaiveIPFeeRequest{Reason: "x"}, "2026-06-21", au); !errors.Is(err, domain.ErrIPFeeSettled) {
		t.Fatalf("waiving a paid fee: %v", err)
	}
	if _, err := s.PayIPFee(ctx, a.AssetID, "ipf-nope", domain.PayIPFeeRequest{PaidOn: "2026-06-21", PaymentRef: "r"}, "2026-06-21", au); !errors.Is(err, domain.ErrIPFeeNotFound) {
		t.Fatalf("unknown fee: %v", err)
	}
	w, err := s.AddIPFee(ctx, a.AssetID, domain.AddIPFeeRequest{FeeType: "ANNUITY", Description: "Year 7", Amount: "99.99", Currency: "EUR", DueDate: "2027-07-01"}, "2026-06-21", au)
	if err != nil {
		t.Fatal(err)
	}
	waived, err := s.WaiveIPFee(ctx, a.AssetID, w.FeeID, domain.WaiveIPFeeRequest{Reason: "office fee waiver granted"}, "2026-06-21", au)
	if err != nil || waived.Status != "WAIVED" || waived.WaivedBy != "ip-1" {
		t.Fatalf("waive: %v %+v", err, waived)
	}
	evs, _ := s.ListIPEvents(ctx, a.AssetID)
	var types []string
	for _, e := range evs {
		types = append(types, e.EventType)
	}
	for _, want := range []string{"ip.fee_added", "ip.fee_paid", "ip.fee_waived"} {
		found := false
		for _, g := range types {
			found = found || g == want
		}
		if !found {
			t.Errorf("event %s not recorded: %v", want, types)
		}
	}
	for name, q := range map[string]string{
		"edit the amount":   `UPDATE ip_asset_fees SET amount = 1`,
		"delete":            `DELETE FROM ip_asset_fees`,
		"reopen a paid fee": `UPDATE ip_asset_fees SET status = 'DUE' WHERE status = 'PAID'`,
	} {
		if err := mustExec(t, pool, q); err == nil {
			t.Errorf("database accepted: %s", name)
		}
	}
}

func TestIP_RegisterFeesFilterAndSkipFinalAssets(t *testing.T) {
	s := store.NewPgStore(openTestPool(t))
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "ip-1"}
	live := newIPAsset(t, s, ctx, domain.IPRegistered, nil)
	gone := newIPAsset(t, s, ctx, domain.IPRegistered, nil)
	add := func(id, due string) *domain.IPFee {
		f, err := s.AddIPFee(ctx, id, domain.AddIPFeeRequest{FeeType: "MAINTENANCE", Description: "m", Amount: "10.00", Currency: "GBP", DueDate: due}, "2026-06-01", au)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	past, future, onGone := add(live.AssetID, "2026-05-01"), add(live.AssetID, "2026-09-01"), add(gone.AssetID, "2026-05-01")
	_ = onGone
	if _, err := s.PayIPFee(ctx, live.AssetID, past.FeeID, domain.PayIPFeeRequest{PaidOn: "2026-06-01", PaymentRef: "r"}, "2026-06-01", au); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AbandonIPAsset(ctx, gone.AssetID, domain.AbandonIPAssetRequest{AbandonedOn: "2026-06-01", Reason: "not renewing"}, "2026-06-01", au); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddIPFee(ctx, gone.AssetID, domain.AddIPFeeRequest{FeeType: "OTHER", Description: "x", Amount: "1.00", Currency: "GBP", DueDate: "2026-09-01"}, "2026-06-02", au); !errors.Is(err, domain.ErrIPAssetWrongStatus) {
		t.Fatalf("a fee on an abandoned asset: %v", err)
	}
	count := func(status string) int {
		l, err := s.ListRegisterFees(ctx, "le-1", status, "2026-06-02")
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range l {
			if f.AssetTitle == "" || f.AssetID == gone.AssetID {
				t.Errorf("register fee list: asset title missing or an abandoned asset's fee included: %+v", f)
			}
		}
		return len(l)
	}
	if got := count(""); got != 2 {
		t.Errorf("all fees on live assets: %d, want 2 (the abandoned asset's is excluded)", got)
	}
	if got := count("DUE"); got != 1 {
		t.Errorf("DUE: %d, want 1 (%s)", got, future.FeeID)
	}
	if got := count("PAID"); got != 1 {
		t.Errorf("PAID: %d, want 1", got)
	}
	if got := count("OVERDUE"); got != 0 {
		t.Errorf("OVERDUE: %d, want 0 (the past-due fee was paid)", got)
	}
	if other, _ := s.ListRegisterFees(tenantCtx("tenant-b"), "le-1", "", "2026-06-02"); len(other) != 0 {
		t.Errorf("tenant-b sees %d of tenant-a's fees", len(other))
	}
}

// executedContract makes a contract of le-1 that has been executed: only an executed contract is an instrument.
func executedContract(t *testing.T, pool *pgxpool.Pool, s *store.PgStore, ctx context.Context) *domain.Contract {
	t.Helper()
	c := newContract("le-1", "u")
	if err := s.CreateContract(ctx, c, store.Audit{ActorID: "u"}); err != nil {
		t.Fatal(err)
	}
	execCommitted(t, pool, "UPDATE contracts SET status = 'EXECUTED', executed_at = now() WHERE contract_id = '"+c.ContractID+"'")
	return c
}

// execCommitted runs a statement in tenant-a and commits it. mustExec never commits: it exists to prove refusals.
func execCommitted(t *testing.T, pool *pgxpool.Pool, sql string) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', 'tenant-a', true)"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestIP_ApplicationAndRegistrationNeedTheOfficesDocument(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "ip-1"}

	// created with a registration number and no document: refused, and nothing is stored
	bare := &domain.IPAsset{LegalEntityID: "le-1", IPType: "TRADEMARK", Title: "ZOIKO", Status: domain.IPRegistered, RegistrationNo: "R-1", RegisteredOn: "2020-01-01", ExpiresOn: "2030-01-01"}
	if err := s.CreateIPAsset(ctx, bare, au); !errors.Is(err, domain.ErrIPEvidenceRequired) {
		t.Fatalf("a registration with no office document: %v", err)
	}
	pend := &domain.IPAsset{LegalEntityID: "le-1", IPType: "PATENT", Title: "P", Status: domain.IPPending, ApplicationNo: "A-1"}
	if err := s.CreateIPAsset(ctx, pend, au); !errors.Is(err, domain.ErrIPEvidenceRequired) {
		t.Fatalf("an application with no office document: %v", err)
	}
	if list, _ := s.ListIPAssets(ctx, store.IPFilter{LegalEntityID: "le-1", Today: "2026-06-01"}); len(list) != 0 {
		t.Fatalf("a refused creation left %d assets behind", len(list))
	}
	// with the document, the asset and its evidence land together, and the link is not shown as verified
	pend.SourceEvidenceRef = "filing-receipt-7"
	if err := s.CreateIPAsset(ctx, pend, au); err != nil {
		t.Fatal(err)
	}
	ev, _ := s.ListIPEvidence(ctx, pend.AssetID)
	if len(ev) != 1 || ev[0].DocumentRef != "filing-receipt-7" || ev[0].LinkVerified {
		t.Fatalf("the office document is not recorded as unverified evidence: %+v", ev)
	}
	// a registration needs a certificate as well; a refused one changes nothing
	if _, err := s.RecordIPRegistration(ctx, pend.AssetID, domain.RecordRegistrationRequest{RegistrationNo: "R-2", RegisteredOn: "2026-03-01", ExpiresOn: "2036-03-01"}, "2026-06-01", au); !errors.Is(err, domain.ErrIPEvidenceRequired) {
		t.Fatalf("a registration with no certificate: %v", err)
	}
	if got, _ := s.GetIPAsset(ctx, pend.AssetID, "2026-06-01"); got.Status != domain.IPPending || got.RegistrationNo != "" {
		t.Fatalf("a refused registration changed the asset: %+v", got)
	}
	reg, err := s.RecordIPRegistration(ctx, pend.AssetID, domain.RecordRegistrationRequest{RegistrationNo: "R-2", RegisteredOn: "2026-03-01", ExpiresOn: "2036-03-01", EvidenceRef: "cert-2"}, "2026-06-01", au)
	if err != nil || reg.Status != domain.IPRegistered {
		t.Fatalf("registration with its certificate: %v %+v", err, reg)
	}
	if ev, _ := s.ListIPEvidence(ctx, pend.AssetID); len(ev) != 2 {
		t.Fatalf("the certificate was not added to the evidence: %+v", ev)
	}
	// an asset with no filing needs no document
	if err := s.CreateIPAsset(ctx, &domain.IPAsset{LegalEntityID: "le-1", IPType: "COPYRIGHT", Title: "Manual", Status: domain.IPUnregistered}, au); err != nil {
		t.Fatalf("an unregistered asset needs no office document: %v", err)
	}
}

func TestIP_AssignmentAndLicenceNeedAnExecutedInstrument(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "ip-1"}
	a := newIPAsset(t, s, ctx, domain.IPRegistered, nil)

	draft := newContract("le-1", "u")
	if err := s.CreateContract(ctx, draft, store.Audit{ActorID: "u"}); err != nil {
		t.Fatal(err)
	}
	foreign := newContract("le-other", "u")
	if err := s.CreateContract(ctx, foreign, store.Audit{ActorID: "u"}); err != nil {
		t.Fatal(err)
	}
	asg := func(id string) domain.AssignIPAssetRequest {
		return domain.AssignIPAssetRequest{Assignee: "Buyer Ltd", AssignedOn: "2026-06-01", ContractID: id}
	}
	if _, err := s.AssignIPAsset(ctx, a.AssetID, asg(draft.ContractID), "2026-06-01", au); !errors.Is(err, domain.ErrIPInstrumentNotExecuted) {
		t.Fatalf("assignment on a contract that was only drafted: %v", err)
	}
	if _, err := s.AssignIPAsset(ctx, a.AssetID, asg(foreign.ContractID), "2026-06-01", au); !errors.Is(err, domain.ErrContractNotFound) {
		t.Fatalf("assignment on another entity's contract: %v", err)
	}
	if _, err := s.AssignIPAsset(ctx, a.AssetID, asg("ctr-nope"), "2026-06-01", au); !errors.Is(err, domain.ErrContractNotFound) {
		t.Fatalf("assignment on a contract that does not exist: %v", err)
	}
	if got, _ := s.GetIPAsset(ctx, a.AssetID, "2026-06-01"); got.Status != domain.IPRegistered || got.Assignee != "" {
		t.Fatalf("a refused assignment changed the owner: %+v", got)
	}

	// a licence may name no contract, but if it names one the contract must have been executed
	lic := domain.AddLicenceRequest{Direction: "OUT", CounterpartyName: "Beta", Territory: "EU", StartsOn: "2026-01-01", EndsOn: "2029-12-31"}
	if _, err := s.AddIPLicence(ctx, a.AssetID, lic, "2026-06-01", au); err != nil {
		t.Fatalf("a licence with no contract is allowed: %v", err)
	}
	lic.Territory, lic.ContractID = "US", draft.ContractID
	if _, err := s.AddIPLicence(ctx, a.AssetID, lic, "2026-06-01", au); !errors.Is(err, domain.ErrIPInstrumentNotExecuted) {
		t.Fatalf("a licence on a drafted contract: %v", err)
	}
	inst := executedContract(t, pool, s, ctx)
	lic.ContractID = inst.ContractID
	if _, err := s.AddIPLicence(ctx, a.AssetID, lic, "2026-06-01", au); err != nil {
		t.Fatalf("a licence on an executed contract: %v", err)
	}

	out, err := s.AssignIPAsset(ctx, a.AssetID, asg(inst.ContractID), "2026-06-01", au)
	if err != nil || out.Status != domain.IPAssignedOut || out.AssignmentContractID != inst.ContractID {
		t.Fatalf("assignment on the executed contract: %v %+v", err, out)
	}
	evs, _ := s.ListIPEvents(ctx, a.AssetID)
	if last := evs[len(evs)-1]; last.EventType != "ip.assigned_out" || last.Detail["contract_id"] != inst.ContractID {
		t.Errorf("the instrument is not in the history: %+v", last)
	}
}

func TestIP_ExpiryAndCancellationAreRecordedAgainstTheOfficesEvidenceAndAreFinal(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "ip-1"}
	a := newIPAsset(t, s, ctx, domain.IPRegistered, func(a *domain.IPAsset) { a.ExpiresOn = "2026-12-31" })
	if _, err := s.AddIPDeadline(ctx, a.AssetID, domain.AddIPDeadlineRequest{Kind: "RENEWAL", Title: "Renew", DueDate: "2026-11-30", Basis: "statute"}, au); err != nil {
		t.Fatal(err)
	}

	// past its date it is reported as expired, and says that is only the date
	late, _ := s.GetIPAsset(ctx, a.AssetID, "2027-01-05")
	if late.EffectiveStatus != "EXPIRED" || late.Status != domain.IPRegistered || late.ExpiryBasis != "DATE_ONLY" {
		t.Fatalf("date-derived expiry must say it is date only: %+v", late)
	}
	// the office's expiry needs the office's evidence
	if _, err := s.RecordIPExpiry(ctx, a.AssetID, domain.RecordIPExpiryRequest{ExpiredOn: "2027-01-02", Reason: "lapsed"}, "2027-01-05", au); !errors.Is(err, domain.ErrIPEvidenceRequired) {
		t.Fatalf("expiry without evidence: %v", err)
	}
	exp, err := s.RecordIPExpiry(ctx, a.AssetID, domain.RecordIPExpiryRequest{ExpiredOn: "2027-01-02", EvidenceRef: "office-notice-3", Reason: "Notice of lapse"}, "2027-01-05", au)
	if err != nil || exp.Status != domain.IPExpired || exp.ExpiryBasis != "AUTHORITY_EVIDENCE" || exp.OfficeEndedOn != "2027-01-02" || exp.OfficeEndReason == "" {
		t.Fatalf("record expiry: %v %+v", err, exp)
	}
	if ev, _ := s.ListIPEvidence(ctx, a.AssetID); len(ev) != 2 || ev[1].DocumentRef != "office-notice-3" || ev[1].LinkVerified {
		t.Fatalf("the office's evidence is not on the record as unverified: %+v", ev)
	}
	// final: nothing new can be done to it, and its open deadline no longer appears as something to do
	if _, err := s.RecordIPExpiry(ctx, a.AssetID, domain.RecordIPExpiryRequest{ExpiredOn: "2027-01-03", EvidenceRef: "e", Reason: "again"}, "2027-01-05", au); !errors.Is(err, domain.ErrIPAssetWrongStatus) {
		t.Fatalf("expiry twice: %v", err)
	}
	if _, err := s.AddIPDeadline(ctx, a.AssetID, domain.AddIPDeadlineRequest{Kind: "OTHER", Title: "x", DueDate: "2027-02-01", Basis: "b"}, au); !errors.Is(err, domain.ErrIPAssetWrongStatus) {
		t.Fatalf("a deadline on an expired asset: %v", err)
	}
	if _, err := s.CancelIPRight(ctx, a.AssetID, domain.CancelIPRightRequest{CancelledOn: "2027-01-04", EvidenceRef: "e", Reason: "r"}, "2027-01-05", au); !errors.Is(err, domain.ErrIPAssetWrongStatus) {
		t.Fatalf("cancelling an expired asset: %v", err)
	}
	if reg, _ := s.ListRegisterDeadlines(ctx, "le-1", "2027-01-05", 0); len(reg) != 0 {
		t.Fatalf("an expired asset's open deadline is still listed: %+v", reg)
	}
	if err := mustExec(t, pool, `UPDATE ip_assets SET status = 'REGISTERED' WHERE status = 'EXPIRED'`); err == nil {
		t.Error("database accepted reopening an expired asset")
	}
	// only a registered right expires
	pend := newIPAsset(t, s, ctx, domain.IPPending, nil)
	if _, err := s.RecordIPExpiry(ctx, pend.AssetID, domain.RecordIPExpiryRequest{ExpiredOn: "2027-01-02", EvidenceRef: "e", Reason: "r"}, "2027-01-05", au); !errors.Is(err, domain.ErrIPAssetWrongStatus) {
		t.Fatalf("expiry of an application: %v", err)
	}

	// cancellation: a pending application or a registered right, with evidence and a reason; never an unregistered idea
	if _, err := s.CancelIPRight(ctx, pend.AssetID, domain.CancelIPRightRequest{CancelledOn: "2027-01-04", EvidenceRef: "refusal-letter", Reason: "Application refused"}, "2027-01-05", au); err != nil {
		t.Fatalf("cancelling a pending application: %v", err)
	}
	reg2 := newIPAsset(t, s, ctx, domain.IPRegistered, nil)
	c, err := s.CancelIPRight(ctx, reg2.AssetID, domain.CancelIPRightRequest{CancelledOn: "2027-01-04", EvidenceRef: "invalidity-decision", Reason: "Invalidated by the office"}, "2027-01-05", au)
	if err != nil || c.Status != domain.IPCancelled || c.OfficeEndReason != "Invalidated by the office" {
		t.Fatalf("cancelling a registered right: %v %+v", err, c)
	}
	idea := newIPAsset(t, s, ctx, domain.IPUnregistered, nil)
	if _, err := s.CancelIPRight(ctx, idea.AssetID, domain.CancelIPRightRequest{CancelledOn: "2027-01-04", EvidenceRef: "e", Reason: "r"}, "2027-01-05", au); !errors.Is(err, domain.ErrIPAssetWrongStatus) {
		t.Fatalf("cancelling an unregistered idea: %v", err)
	}

	// the EXPIRED filter finds the office-recorded one and the date-derived one
	dateOnly := newIPAsset(t, s, ctx, domain.IPRegistered, func(a *domain.IPAsset) { a.ExpiresOn = "2026-06-30" })
	list, _ := s.ListIPAssets(ctx, store.IPFilter{LegalEntityID: "le-1", Status: "EXPIRED", Today: "2027-01-05"})
	ids := map[string]bool{}
	for _, x := range list {
		ids[x.AssetID] = true
	}
	if !ids[a.AssetID] || !ids[dateOnly.AssetID] || ids[reg2.AssetID] {
		t.Fatalf("EXPIRED filter: %v", ids)
	}
}

func ipNotices(t *testing.T, s *store.PgStore, ctx context.Context, id string) []string {
	t.Helper()
	evs, err := s.ListIPEvents(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range evs {
		if e.EventType == "ip.renewal_due" || e.EventType == "ip.expired" {
			out = append(out, e.EventType)
		}
	}
	return out
}

func TestIP_DateSweepAnnouncesRenewalDueAndExpiryOnceAndChangesNoStatus(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctxA, ctxB := tenantCtx("tenant-a"), tenantCtx("tenant-b")
	day := func(v string) time.Time { d, _ := time.Parse("2006-01-02", v); return d }
	soon := func(a *domain.IPAsset) { a.ExpiresOn = "2026-07-01" }

	a := newIPAsset(t, s, ctxA, domain.IPRegistered, soon)
	b := newIPAsset(t, s, ctxB, domain.IPRegistered, soon)
	far := newIPAsset(t, s, ctxA, domain.IPRegistered, nil) // expires 2030
	pending := newIPAsset(t, s, ctxA, domain.IPPending, nil)

	n, err := s.SweepIPDates(context.Background(), day("2026-05-10"), 100)
	if err != nil || n != 2 {
		t.Fatalf("first sweep wrote %d (%v), want 2: one per tenant", n, err)
	}
	if got := ipNotices(t, s, ctxA, a.AssetID); len(got) != 1 || got[0] != "ip.renewal_due" {
		t.Fatalf("tenant-a notices: %v", got)
	}
	if got := ipNotices(t, s, ctxB, b.AssetID); len(got) != 1 {
		t.Fatalf("tenant-b notices: %v", got)
	}
	for _, id := range []string{far.AssetID, pending.AssetID} {
		if got := ipNotices(t, s, ctxA, id); len(got) != 0 {
			t.Fatalf("asset %s was announced: %v", id, got)
		}
	}
	if n, _ := s.SweepIPDates(context.Background(), day("2026-05-11"), 100); n != 0 {
		t.Fatalf("a second sweep repeated the notice: %d", n)
	}

	if n, err := s.SweepIPDates(context.Background(), day("2026-07-05"), 100); err != nil || n != 2 {
		t.Fatalf("expiry sweep wrote %d (%v), want 2", n, err)
	}
	if n, _ := s.SweepIPDates(context.Background(), day("2026-07-06"), 100); n != 0 {
		t.Fatalf("expiry notice repeated: %d", n)
	}
	if got := ipNotices(t, s, ctxA, a.AssetID); len(got) != 2 || got[1] != "ip.expired" {
		t.Fatalf("notices after expiry: %v", got)
	}
	if got, _ := s.GetIPAsset(ctxA, a.AssetID, "2026-07-05"); got.Status != domain.IPRegistered {
		t.Fatalf("the sweep changed the stored status to %s", got.Status)
	}
}
