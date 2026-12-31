package store_test

import (
	"context"
	"errors"
	"testing"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

func eventTypes(t *testing.T, s *store.PgStore, ctx context.Context, id string) map[string]int {
	t.Helper()
	evs, err := s.ListIPEvents(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, e := range evs {
		out[e.EventType]++
	}
	return out
}

func TestIPModel_PriorityIsRecordedOnceAgainstEvidence(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "ip-1"}
	req := domain.RecordIPPriorityRequest{PriorityDate: "2024-01-10", PriorityCountry: "GB", PriorityApplicationNo: "GB-1", EvidenceRef: "prio-doc"}

	tm := newIPAsset(t, s, ctx, domain.IPPending, func(a *domain.IPAsset) { a.FiledOn = "2024-06-01" })
	got, err := s.RecordIPPriority(ctx, tm.AssetID, req, "2026-06-01", au)
	if err != nil || got.PriorityDate != "2024-01-10" || got.PriorityCountry != "GB" || got.PriorityPeriodCheck != "NOT_CHECKED" {
		t.Fatalf("record: %v %+v", err, got)
	}
	if _, err := s.RecordIPPriority(ctx, tm.AssetID, req, "2026-06-01", au); !errors.Is(err, domain.ErrIPPriorityAlreadySet) {
		t.Fatalf("second claim: %v", err)
	}
	if err := mustExec(t, pool, `UPDATE ip_assets SET priority_date = '2020-01-01' WHERE asset_id = '`+tm.AssetID+`'`); err == nil {
		t.Error("database accepted a rewrite of a recorded priority claim")
	}
	ev, _ := s.ListIPEvidence(ctx, tm.AssetID)
	found := false
	for _, e := range ev {
		found = found || e.DocumentRef == "prio-doc"
	}
	if !found {
		t.Errorf("the priority document is not on the asset's evidence: %+v", ev)
	}
	if eventTypes(t, s, ctx, tm.AssetID)["ip.priority_recorded"] != 1 {
		t.Error("no ip.priority_recorded event")
	}

	// the claim cannot be later than the filing it precedes
	late := newIPAsset(t, s, ctx, domain.IPPending, func(a *domain.IPAsset) { a.FiledOn = "2024-06-01" })
	bad := req
	bad.PriorityDate = "2024-07-01"
	if _, err := s.RecordIPPriority(ctx, late.AssetID, bad, "2026-06-01", au); err == nil {
		t.Error("a priority date after the filing date was accepted")
	} else if v := domain.InvalidIPFact(""); !errors.As(err, &v) {
		t.Errorf("should be a caller error, got %v", err)
	}
	cr := newIPAsset(t, s, ctx, domain.IPUnregistered, func(a *domain.IPAsset) { a.IPType = "COPYRIGHT" })
	if _, err := s.RecordIPPriority(ctx, cr.AssetID, req, "2026-06-01", au); !errors.Is(err, domain.ErrIPPriorityNotApplicable) {
		t.Errorf("copyright: %v", err)
	}
}

func TestIPModel_OwnershipHistoryIsAppendOnlyAndOrdered(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "ip-1"}
	a := newIPAsset(t, s, ctx, domain.IPRegistered, nil)

	if d, _ := s.GetIPAssetDetail(ctx, a.AssetID, "2026-06-01"); d.CurrentOwner == nil || d.CurrentOwner.Source != "LEGAL_ENTITY_DEFAULT" || d.OwnershipChanges != 0 {
		t.Fatalf("before any entry the owner is the legal entity, said so: %+v", d.CurrentOwner)
	}
	orig := domain.RecordIPOwnershipRequest{OwnerName: "Founder", Basis: "ORIGINAL", EffectiveFrom: "2019-01-01", EvidenceRef: "form-1"}
	if _, err := s.RecordIPOwnership(ctx, a.AssetID, orig, "2026-06-01", au); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordIPOwnership(ctx, a.AssetID, orig, "2026-06-01", au); !errors.Is(err, domain.ErrIPOriginalOwnerFirst) {
		t.Errorf("a second ORIGINAL: %v", err)
	}
	merger := domain.RecordIPOwnershipRequest{OwnerName: "MergeCo", OwnerLegalEntityID: "le-9", Basis: "MERGER", EffectiveFrom: "2022-03-01", EvidenceRef: "cert-merge"}
	if o, err := s.RecordIPOwnership(ctx, a.AssetID, merger, "2026-06-01", au); err != nil || o.OfficeRecordCheck != "NOT_CHECKED" {
		t.Fatalf("merger: %v %+v", err, o)
	}
	older := merger
	older.OwnerName, older.EffectiveFrom = "Earlier", "2021-01-01"
	if _, err := s.RecordIPOwnership(ctx, a.AssetID, older, "2026-06-01", au); !errors.Is(err, domain.ErrIPOwnershipOutOfOrder) {
		t.Errorf("a back-dated change: %v", err)
	}
	same := merger
	same.OwnerName, same.EffectiveFrom = " mergeco ", "2023-01-01"
	if _, err := s.RecordIPOwnership(ctx, a.AssetID, same, "2026-06-01", au); !errors.Is(err, domain.ErrIPOwnerUnchanged) {
		t.Errorf("same owner: %v", err)
	}
	unexecuted := domain.RecordIPOwnershipRequest{OwnerName: "Buyer", Basis: "ASSIGNMENT", EffectiveFrom: "2024-01-01", ContractID: "no-such", EvidenceRef: "d"}
	if _, err := s.RecordIPOwnership(ctx, a.AssetID, unexecuted, "2026-06-01", au); err == nil {
		t.Error("an assignment on a contract that does not exist was accepted")
	}

	list, _ := s.ListIPOwnership(ctx, a.AssetID)
	if len(list) != 2 || list[0].EffectiveTo != "2022-02-28" || list[0].Current || !list[1].Current {
		t.Fatalf("history: %+v", list)
	}
	d, _ := s.GetIPAssetDetail(ctx, a.AssetID, "2026-06-01")
	if d.CurrentOwner.OwnerName != "MergeCo" || d.CurrentOwner.Source != "OWNERSHIP_HISTORY" || d.OwnershipChanges != 2 {
		t.Errorf("detail: %+v changes %d", d.CurrentOwner, d.OwnershipChanges)
	}
	for _, q := range []string{`UPDATE ip_ownership SET owner_name = 'x'`, `DELETE FROM ip_ownership`} {
		if err := mustExec(t, pool, q); err == nil {
			t.Errorf("database accepted: %s", q)
		}
	}
	if eventTypes(t, s, ctx, a.AssetID)["ip.owner_changed"] != 2 {
		t.Error("each ownership change should be one ip.owner_changed event")
	}
	if _, err := s.ListIPOwnership(tenantCtx("tenant-b"), a.AssetID); err != nil {
		t.Fatal(err)
	} else if other, _ := s.ListIPOwnership(tenantCtx("tenant-b"), a.AssetID); len(other) != 0 {
		t.Errorf("tenant-b sees tenant-a's ownership: %+v", other)
	}
	if _, err := s.RecordIPOwnership(tenantCtx("tenant-b"), a.AssetID, merger, "2026-06-01", au); !errors.Is(err, domain.ErrIPAssetNotFound) {
		t.Errorf("tenant-b wrote to tenant-a's asset: %v", err)
	}
}

func TestIPModel_AssignmentAppendsOwnershipAndAnEncumbranceBlocksDisposal(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "ip-1"}
	inst := executedContract(t, pool, s, ctx)

	a := newIPAsset(t, s, ctx, domain.IPRegistered, nil)
	enc, err := s.AddIPEncumbrance(ctx, a.AssetID, domain.AddIPEncumbranceRequest{Kind: "SECURITY_INTEREST", HolderName: "Bank plc", GrantedOn: "2025-01-01", ContractID: inst.ContractID, EvidenceRef: "charge-deed"}, "2026-06-01", au)
	if err != nil || enc.Status != "ACTIVE" || enc.OfficeRegisterCheck != "NOT_CHECKED" {
		t.Fatalf("add encumbrance: %v %+v", err, enc)
	}
	assign := domain.AssignIPAssetRequest{Assignee: "Buyer Ltd", AssignedOn: "2026-06-01", ContractID: inst.ContractID, AssignmentRef: "deed-4"}
	if _, err := s.AssignIPAsset(ctx, a.AssetID, assign, "2026-06-01", au); !errors.Is(err, domain.ErrIPEncumbered) {
		t.Fatalf("assign while encumbered: %v", err)
	}
	if _, err := s.AbandonIPAsset(ctx, a.AssetID, domain.AbandonIPAssetRequest{AbandonedOn: "2026-06-01", Reason: "x"}, "2026-06-01", au); !errors.Is(err, domain.ErrIPEncumbered) {
		t.Fatalf("abandon while encumbered: %v", err)
	}
	if got, _ := s.GetIPAsset(ctx, a.AssetID, "2026-06-01"); got.Status != domain.IPRegistered {
		t.Fatalf("a refused disposal changed the asset: %+v", got)
	}
	if list, _ := s.ListIPOwnership(ctx, a.AssetID); len(list) != 0 {
		t.Fatalf("a refused assignment left an ownership entry: %+v", list)
	}

	if _, err := s.ReleaseIPEncumbrance(ctx, a.AssetID, enc.EncumbranceID, domain.ReleaseIPEncumbranceRequest{ReleasedOn: "2024-01-01", Reason: "repaid", EvidenceRef: "r"}, "2026-06-01", au); err == nil {
		t.Error("a release before the grant was accepted")
	}
	rel, err := s.ReleaseIPEncumbrance(ctx, a.AssetID, enc.EncumbranceID, domain.ReleaseIPEncumbranceRequest{ReleasedOn: "2026-05-01", Reason: "loan repaid", EvidenceRef: "release-deed"}, "2026-06-01", au)
	if err != nil || rel.Status != "RELEASED" || rel.ReleaseEvidenceRef != "release-deed" {
		t.Fatalf("release: %v %+v", err, rel)
	}
	if _, err := s.ReleaseIPEncumbrance(ctx, a.AssetID, enc.EncumbranceID, domain.ReleaseIPEncumbranceRequest{Reason: "again", EvidenceRef: "r"}, "2026-06-01", au); !errors.Is(err, domain.ErrIPEncumbranceReleased) {
		t.Errorf("releasing twice: %v", err)
	}
	if err := mustExec(t, pool, `UPDATE ip_encumbrances SET holder_name = 'someone else'`); err == nil {
		t.Error("database accepted an edit to an encumbrance's terms")
	}

	out, err := s.AssignIPAsset(ctx, a.AssetID, assign, "2026-06-01", au)
	if err != nil || out.Status != domain.IPAssignedOut {
		t.Fatalf("assign after release: %v %+v", err, out)
	}
	list, _ := s.ListIPOwnership(ctx, a.AssetID)
	if len(list) != 1 || list[0].OwnerName != "Buyer Ltd" || list[0].Basis != "ASSIGNMENT" || list[0].ContractID != inst.ContractID || list[0].EvidenceRef != "deed-4" || list[0].EffectiveFrom != "2026-06-01" {
		t.Fatalf("the assignment is not in the ownership history: %+v", list)
	}
	if _, err := s.AddIPEncumbrance(ctx, a.AssetID, domain.AddIPEncumbranceRequest{Kind: "LIEN", HolderName: "X", GrantedOn: "2026-06-01", EvidenceRef: "d"}, "2026-06-01", au); !errors.Is(err, domain.ErrIPAssetWrongStatus) {
		t.Errorf("encumbrance on an assigned-out asset: %v", err)
	}

	// an assignment dated before a recorded ownership change is refused whole, with a clear reason
	b := newIPAsset(t, s, ctx, domain.IPRegistered, nil)
	if _, err := s.RecordIPOwnership(ctx, b.AssetID, domain.RecordIPOwnershipRequest{OwnerName: "Founder", Basis: "ORIGINAL", EffectiveFrom: "2026-07-01", EvidenceRef: "f"}, "2026-07-02", au); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AssignIPAsset(ctx, b.AssetID, assign, "2026-07-02", au); !errors.Is(err, domain.ErrIPOwnershipOutOfOrder) {
		t.Errorf("assignment dated before the latest ownership entry: %v", err)
	}
	if got, _ := s.GetIPAsset(ctx, b.AssetID, "2026-07-02"); got.Status != domain.IPRegistered {
		t.Errorf("the refused assignment still changed the asset: %+v", got)
	}
}

func TestIPModel_ClassesAreWithdrawnNotEdited(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "ip-1"}
	a := newIPAsset(t, s, ctx, domain.IPRegistered, nil)

	c, err := s.AddIPClass(ctx, a.AssetID, domain.AddIPClassRequest{Scheme: "nice", ClassCode: "9", Description: "Software"}, "2026-06-01", au)
	if err != nil || c.Scheme != "NICE" || c.Status != "ACTIVE" || c.SchemeCheck != "NOT_CHECKED" {
		t.Fatalf("add: %v %+v", err, c)
	}
	if _, err := s.AddIPClass(ctx, a.AssetID, domain.AddIPClassRequest{Scheme: "NICE", ClassCode: "9", Description: "again"}, "2026-06-01", au); !errors.Is(err, domain.ErrIPClassDuplicate) {
		t.Errorf("duplicate: %v", err)
	}
	if _, err := s.AddIPClass(ctx, a.AssetID, domain.AddIPClassRequest{Scheme: "LOCARNO", ClassCode: "02", Description: "x"}, "2026-06-01", au); err == nil {
		t.Error("a Locarno class on a trademark was accepted")
	}
	if err := mustExec(t, pool, `UPDATE ip_asset_classes SET description = 'broader'`); err == nil {
		t.Error("database accepted an edit to a class specification")
	}
	w, err := s.WithdrawIPClass(ctx, a.AssetID, c.ClassID, domain.WithdrawIPClassRequest{WithdrawnOn: "2026-05-01", Reason: "narrowed"}, "2026-06-01", au)
	if err != nil || w.Status != "WITHDRAWN" || w.WithdrawnBy != "ip-1" {
		t.Fatalf("withdraw: %v %+v", err, w)
	}
	if _, err := s.WithdrawIPClass(ctx, a.AssetID, c.ClassID, domain.WithdrawIPClassRequest{Reason: "x", WithdrawnOn: "2026-06-01"}, "2026-06-01", au); !errors.Is(err, domain.ErrIPClassWithdrawn) {
		t.Errorf("withdraw twice: %v", err)
	}
	if _, err := s.WithdrawIPClass(ctx, a.AssetID, "ipc-none", domain.WithdrawIPClassRequest{Reason: "x", WithdrawnOn: "2026-06-01"}, "2026-06-01", au); !errors.Is(err, domain.ErrIPClassNotFound) {
		t.Errorf("unknown class: %v", err)
	}
	// a withdrawn class can be taken up again, as a new row; the old one stays in the list
	if _, err := s.AddIPClass(ctx, a.AssetID, domain.AddIPClassRequest{Scheme: "NICE", ClassCode: "9", Description: "Software again"}, "2026-06-01", au); err != nil {
		t.Fatalf("re-adding a withdrawn class: %v", err)
	}
	list, _ := s.ListIPClasses(ctx, a.AssetID)
	if len(list) != 2 {
		t.Fatalf("classes: %+v", list)
	}
	if d, _ := s.GetIPAssetDetail(ctx, a.AssetID, "2026-06-01"); d.ActiveClasses != 1 {
		t.Errorf("active classes = %d, want 1", d.ActiveClasses)
	}
	if _, err := s.AbandonIPAsset(ctx, a.AssetID, domain.AbandonIPAssetRequest{AbandonedOn: "2026-06-01", Reason: "x"}, "2026-06-01", au); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddIPClass(ctx, a.AssetID, domain.AddIPClassRequest{Scheme: "NICE", ClassCode: "10", Description: "x"}, "2026-06-01", au); !errors.Is(err, domain.ErrIPAssetWrongStatus) {
		t.Errorf("class on an abandoned asset: %v", err)
	}
	ev := eventTypes(t, s, ctx, a.AssetID)
	if ev["ip.class_added"] != 2 || ev["ip.class_withdrawn"] != 1 {
		t.Errorf("events: %v", ev)
	}
}

func TestIPModel_TerritoriesMoveForwardOnEvidence(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "ip-1"}
	a := newIPAsset(t, s, ctx, domain.IPPending, nil)

	gb, err := s.AddIPTerritory(ctx, a.AssetID, domain.AddIPTerritoryRequest{Territory: "gb"}, "2026-06-01", au)
	if err != nil || gb.Status != "CLAIMED" || gb.CodeCheck != "NOT_CHECKED" {
		t.Fatalf("claimed: %v %+v", err, gb)
	}
	if _, err := s.AddIPTerritory(ctx, a.AssetID, domain.AddIPTerritoryRequest{Territory: "GB"}, "2026-06-01", au); !errors.Is(err, domain.ErrIPTerritoryDuplicate) {
		t.Errorf("duplicate: %v", err)
	}
	eu, err := s.AddIPTerritory(ctx, a.AssetID, domain.AddIPTerritoryRequest{Territory: "EU", Status: "FILED", ReferenceNo: "EU-77", EvidenceRef: "filing-receipt", StatusOn: "2026-02-01"}, "2026-06-01", au)
	if err != nil || eu.Status != "FILED" || eu.ReferenceNo != "EU-77" {
		t.Fatalf("filed: %v %+v", err, eu)
	}
	if _, err := s.RecordIPTerritoryStatus(ctx, a.AssetID, gb.TerritoryID, domain.RecordIPTerritoryStatusRequest{Status: "GRANTED", ReferenceNo: "R", EvidenceRef: "c", StatusOn: "2026-06-01"}, "2026-06-01", au); !errors.Is(err, domain.ErrIPTerritoryTransition) {
		t.Errorf("CLAIMED -> GRANTED: %v", err)
	}
	g, err := s.RecordIPTerritoryStatus(ctx, a.AssetID, eu.TerritoryID, domain.RecordIPTerritoryStatusRequest{Status: "GRANTED", ReferenceNo: "EU-R-5", EvidenceRef: "certificate", StatusOn: "2026-05-01"}, "2026-06-01", au)
	if err != nil || g.Status != "GRANTED" || g.ReferenceNo != "EU-R-5" || g.UpdatedBy != "ip-1" || g.UpdatedAt == nil {
		t.Fatalf("granted: %v %+v", err, g)
	}
	l, err := s.RecordIPTerritoryStatus(ctx, a.AssetID, eu.TerritoryID, domain.RecordIPTerritoryStatusRequest{Status: "LAPSED", EvidenceRef: "notice", StatusOn: "2026-06-01"}, "2026-06-01", au)
	if err != nil || l.Status != "LAPSED" {
		t.Fatalf("lapsed: %v %+v", err, l)
	}
	if _, err := s.RecordIPTerritoryStatus(ctx, a.AssetID, eu.TerritoryID, domain.RecordIPTerritoryStatusRequest{Status: "GRANTED", ReferenceNo: "x", EvidenceRef: "c", StatusOn: "2026-06-01"}, "2026-06-01", au); !errors.Is(err, domain.ErrIPTerritoryFinal) {
		t.Errorf("a lapsed territory moved: %v", err)
	}
	if _, err := s.RecordIPTerritoryStatus(ctx, a.AssetID, "ipt-none", domain.RecordIPTerritoryStatusRequest{Status: "FILED", ReferenceNo: "x", EvidenceRef: "c", StatusOn: "2026-06-01"}, "2026-06-01", au); !errors.Is(err, domain.ErrIPTerritoryNotFound) {
		t.Errorf("unknown territory: %v", err)
	}
	if err := mustExec(t, pool, `UPDATE ip_asset_territories SET territory = 'US'`); err == nil {
		t.Error("database accepted a change of territory code")
	}
	list, _ := s.ListIPTerritories(ctx, a.AssetID)
	if len(list) != 2 {
		t.Fatalf("territories: %+v", list)
	}
	ev := eventTypes(t, s, ctx, a.AssetID)
	if ev["ip.territory_added"] != 2 || ev["ip.territory_status_recorded"] != 2 {
		t.Errorf("events: %v", ev)
	}
}

func TestIPModel_RegisterEncumbrancesAndOutboxAreTenantScoped(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctxA, ctxB := tenantCtx("tenant-a"), tenantCtx("tenant-b")
	au := store.Audit{ActorID: "ip-1"}
	a := newIPAsset(t, s, ctxA, domain.IPRegistered, nil)
	e1, err := s.AddIPEncumbrance(ctxA, a.AssetID, domain.AddIPEncumbranceRequest{Kind: "LIEN", HolderName: "Lender", GrantedOn: "2026-01-01", EvidenceRef: "d1"}, "2026-06-01", au)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddIPEncumbrance(ctxA, a.AssetID, domain.AddIPEncumbranceRequest{Kind: "PLEDGE", HolderName: "Other", GrantedOn: "2026-03-01", EvidenceRef: "d2"}, "2026-06-01", au); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReleaseIPEncumbrance(ctxA, a.AssetID, e1.EncumbranceID, domain.ReleaseIPEncumbranceRequest{ReleasedOn: "2026-04-01", Reason: "paid", EvidenceRef: "rel"}, "2026-06-01", au); err != nil {
		t.Fatal(err)
	}
	all, _ := s.ListRegisterEncumbrances(ctxA, "le-1", "")
	active, _ := s.ListRegisterEncumbrances(ctxA, "le-1", "ACTIVE")
	if len(all) != 2 || len(active) != 1 || active[0].HolderName != "Other" || active[0].AssetTitle != "ZOIKO" {
		t.Fatalf("register list: all %d active %+v", len(all), active)
	}
	if other, _ := s.ListRegisterEncumbrances(ctxB, "le-1", ""); len(other) != 0 {
		t.Errorf("tenant-b sees tenant-a's encumbrances: %+v", other)
	}
	if d, _ := s.GetIPAssetDetail(ctxA, a.AssetID, "2026-06-01"); d.ActiveEncumbrances != 1 {
		t.Errorf("active encumbrances = %d, want 1", d.ActiveEncumbrances)
	}
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events WHERE aggregate_id = $1 AND event_type LIKE 'ip.encumbrance_%'`, a.AssetID).Scan(&n); err != nil || n != 3 {
		t.Errorf("outbox encumbrance events = %d (%v), want 3", n, err)
	}
	if _, err := s.AddIPEncumbrance(ctxA, a.AssetID, domain.AddIPEncumbranceRequest{Kind: "LIEN", HolderName: "H", GrantedOn: "2026-01-01", ContractID: "no-such-contract", EvidenceRef: "d"}, "2026-06-01", au); err == nil {
		t.Error("an encumbrance naming a contract that does not exist was accepted")
	}
}

func TestIPModel_JurisdictionChecksAreStoredForPriorityCountryAndTerritory(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "ip-1"}

	tm := newIPAsset(t, s, ctx, domain.IPPending, func(a *domain.IPAsset) { a.FiledOn = "2024-06-01" })
	if tm.PriorityCountryCheck != "NOT_CHECKED" {
		t.Fatalf("a new asset starts NOT_CHECKED, got %q", tm.PriorityCountryCheck)
	}
	got, err := s.RecordIPPriority(ctx, tm.AssetID, domain.RecordIPPriorityRequest{PriorityDate: "2024-01-10", PriorityCountry: "GB", PriorityApplicationNo: "GB-1", EvidenceRef: "d", CountryCheck: "VERIFIED"}, "2026-06-01", au)
	if err != nil || got.PriorityCountryCheck != "VERIFIED" {
		t.Fatalf("priority: %v %+v", err, got)
	}
	reread, err := s.GetIPAsset(ctx, tm.AssetID, "2026-06-01")
	if err != nil || reread.PriorityCountryCheck != "VERIFIED" {
		t.Errorf("not persisted: %v %+v", err, reread)
	}
	var detail string
	for _, e := range eventTypesDetail(t, s, ctx, tm.AssetID, "ip.priority_recorded") {
		detail = e
	}
	if detail != "VERIFIED" {
		t.Errorf("the recorded event does not carry the check: %q", detail)
	}

	for i, c := range []string{"", "VERIFIED", "UNKNOWN_TO_RULES_SERVICE", "RETIRED", "AMBIGUOUS"} {
		want := c
		if want == "" {
			want = "NOT_CHECKED"
		}
		a := newIPAsset(t, s, ctx, domain.IPPending, nil)
		tr, err := s.AddIPTerritory(ctx, a.AssetID, domain.AddIPTerritoryRequest{Territory: "T" + string(rune('A'+i)), CodeCheck: c}, "2026-06-01", au)
		if err != nil || tr.CodeCheck != want {
			t.Errorf("%q: %v %+v", c, err, tr)
		}
	}
	a := newIPAsset(t, s, ctx, domain.IPPending, nil)
	if _, err := s.AddIPTerritory(ctx, a.AssetID, domain.AddIPTerritoryRequest{Territory: "TZ", CodeCheck: "MAYBE"}, "2026-06-01", au); err == nil {
		t.Error("a made-up check value was stored")
	}
	if err := mustExec(t, pool, `UPDATE ip_assets SET priority_country_check = 'MAYBE' WHERE asset_id = '`+tm.AssetID+`'`); err == nil {
		t.Error("database accepted a made-up priority_country_check")
	}
}

// eventTypesDetail returns the priority_country_check carried by each event of the given type.
func eventTypesDetail(t *testing.T, s *store.PgStore, ctx context.Context, id, typ string) []string {
	t.Helper()
	evs, err := s.ListIPEvents(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range evs {
		if e.EventType == typ {
			v, _ := e.Detail["priority_country_check"].(string)
			out = append(out, v)
		}
	}
	return out
}
