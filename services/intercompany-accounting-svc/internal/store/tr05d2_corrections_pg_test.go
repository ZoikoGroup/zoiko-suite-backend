package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/intercompany-accounting-svc/internal/domain"
	svcmiddleware "zoiko.io/intercompany-accounting-svc/internal/middleware"
	"zoiko.io/intercompany-accounting-svc/internal/store"
)

// TR-05d2 (SPEC_DEVIATIONS B17): paired intercompany corrections against a
// real Postgres, migration 000012.

type tr05d2Env struct {
	pool   *pgxpool.Pool
	s      *store.PgStore
	tenant string
	ctx    context.Context
}

func newTR05d2Env(t *testing.T) *tr05d2Env {
	t.Helper()
	pool := openTestPool(t)
	tenant := uuid.NewString()
	return &tr05d2Env{pool: pool, s: store.New(pool, store.WithEventRegion("test")), tenant: tenant,
		ctx: svcmiddleware.WithTenant(context.Background(), tenant)}
}

// pair creates a 5000 USD pair le-us → le-uk in period 2026-12; matched
// with a target journal when matched is true.
func (e *tr05d2Env) pair(t *testing.T, matched bool) *domain.IntercompanyEntry {
	t.Helper()
	entry := newTestEntry(e.tenant, uuid.NewString())
	period := "2026-12"
	entry.FiscalPeriod = &period
	if _, err := e.s.CreateEntry(e.ctx, entry, "creator", "c0"); err != nil {
		t.Fatal(err)
	}
	if matched {
		tj := uuid.NewString()
		entry.TargetJournalID = &tj
		entry.MatchStatus = domain.MatchStatusMatched
		if _, err := e.s.UpdateMatch(e.ctx, entry, testAttempt(entry), "match-"+entry.IntercompanyEntryID, "matcher", "c1"); err != nil {
			t.Fatal(err)
		}
	}
	got, err := e.s.GetEntry(e.ctx, entry.IntercompanyEntryID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func (e *tr05d2Env) open(t *testing.T, entry *domain.IntercompanyEntry, ref, principal string) (*domain.IntercompanyCorrection, bool, error) {
	t.Helper()
	c, err := domain.ValidateOpenCorrection(entry, domain.OpenCorrectionRequest{CorrectionRef: ref, Principal: domain.Decimal(principal), Reason: "returned", EvidenceRef: "bnk07:" + ref})
	if err != nil {
		t.Fatal(err)
	}
	return e.s.OpenCorrection(e.ctx, c, "treasury-operator", "corr-"+ref)
}

func (e *tr05d2Env) leg(t *testing.T, entry *domain.IntercompanyEntry, c *domain.IntercompanyCorrection, leg, journal, evidence string) (*domain.IntercompanyCorrection, bool, error) {
	t.Helper()
	exp, err := c.ExpectedLeg(entry, leg)
	if err != nil {
		return nil, false, err
	}
	exp.CorrectionJournalID, exp.EvidenceRef = journal, evidence
	return e.s.RecordCorrectionLeg(e.ctx, c.CorrectionID, exp, "operator-"+leg, "corr-leg")
}

func (e *tr05d2Env) eventTypes(t *testing.T, correctionID string) []string {
	t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT event_type FROM eventing_outbox WHERE tenant_id = $1 AND aggregate_id = $2 ORDER BY outbox_id`, e.tenant, correctionID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var typ string
		if err := rows.Scan(&typ); err != nil {
			t.Fatal(err)
		}
		out = append(out, strings.TrimPrefix(typ, "com.zoikosuite.accounting.intercompany-correction."))
	}
	return out
}

func TestTR05d2OpenAndRecordLegsEndToEnd(t *testing.T) {
	e := newTR05d2Env(t)
	entry := e.pair(t, true)

	c, created, err := e.open(t, entry, "treasury-return:r1", "400")
	if err != nil || !created || c.Status != domain.CorrectionStatusIncomplete || c.Principal != "400" || len(c.MissingLegs) != 2 {
		t.Fatalf("open: %+v %v %v", c, created, err)
	}
	// Same ref, same content: the recorded correction, nothing new.
	again, created, err := e.open(t, entry, "treasury-return:r1", "400.0000")
	if err != nil || created || again.CorrectionID != c.CorrectionID {
		t.Fatalf("replay: %+v %v %v", again, created, err)
	}
	if _, _, err := e.open(t, entry, "treasury-return:r1", "401"); !errors.Is(err, domain.ErrCorrectionRefConflict) {
		t.Fatalf("different content: %v", err)
	}
	other := e.pair(t, false)
	if _, _, err := e.open(t, other, "treasury-return:r1", "400"); !errors.Is(err, domain.ErrCorrectionRefConflict) {
		t.Fatalf("same ref on another pair: %v", err)
	}

	srcJ := uuid.NewString()
	got, created, err := e.leg(t, entry, c, domain.LegSource, srcJ, "payer-bank:e1")
	if err != nil || !created || got.Status != domain.CorrectionStatusIncomplete || got.MissingLegs[0] != domain.LegTarget {
		t.Fatalf("source leg: %+v %v %v", got, created, err)
	}
	if got, created, err = e.leg(t, entry, c, domain.LegSource, srcJ, "payer-bank:e1"); err != nil || created {
		t.Fatalf("leg replay: %v %v", created, err)
	}
	if _, _, err = e.leg(t, entry, c, domain.LegSource, uuid.NewString(), "payer-bank:e1"); !errors.Is(err, domain.ErrCorrectionLegConflict) {
		t.Fatalf("leg conflict: %v", err)
	}
	// The source correction journal cannot also be the target leg.
	if _, _, err = e.leg(t, entry, c, domain.LegTarget, srcJ, "receiver-bank:e2"); !errors.Is(err, domain.ErrCorrectionJournalInUse) {
		t.Fatalf("journal reuse: %v", err)
	}
	tgtJ := uuid.NewString()
	got, created, err = e.leg(t, entry, c, domain.LegTarget, tgtJ, "receiver-bank:e2")
	if err != nil || !created || got.Status != domain.CorrectionStatusComplete || len(got.Legs) != 2 || got.Legs[0].Leg != "source" {
		t.Fatalf("target leg: %+v %v %v", got, created, err)
	}
	if got.Legs[1].RecordedByPrincipalID != "operator-target" || got.Legs[1].OriginalJournalID != *entry.TargetJournalID || got.Legs[1].Amount != "400" {
		t.Fatalf("target leg recorded as %+v", got.Legs[1])
	}

	if ev := strings.Join(e.eventTypes(t, c.CorrectionID), ","); ev != "opened,leg-recorded,leg-recorded,completed" {
		t.Fatalf("events %s", ev)
	}

	ec, err := e.s.ListEntryCorrections(e.ctx, entry.IntercompanyEntryID)
	if err != nil || ec.CorrectedPrincipal != "400" || ec.UncorrectedPrincipal != "4600" || ec.IncompleteCount != 0 || len(ec.Corrections) != 1 {
		t.Fatalf("entry corrections %+v %v", ec, err)
	}
	// History is not rewritten, and the lifecycle still works: the pair
	// can still be closed.
	if _, err := e.s.ClosePair(e.ctx, entry.IntercompanyEntryID, "close-1", "closer", "period consolidated", "c9"); err != nil {
		t.Fatalf("close after correction: %v", err)
	}
	if after, _ := e.s.GetEntry(e.ctx, entry.IntercompanyEntryID); after.Amount != entry.Amount {
		t.Fatalf("pair amount changed: %s", after.Amount)
	}
	// A closed pair can still be corrected (CTO Q10).
	if _, _, err := e.open(t, entry, "treasury-return:r2", "4600"); err != nil {
		t.Fatalf("correct closed pair to zero: %v", err)
	}
	if _, _, err := e.open(t, entry, "treasury-return:r3", "0.0001"); !errors.Is(err, domain.ErrCorrectionExceedsPrincipal) {
		t.Fatalf("beyond zero: %v", err)
	}

	// The recovery queue.
	inc, _, err := e.s.ListCorrections(e.ctx, "le-uk", domain.CorrectionStatusIncomplete)
	if err != nil || len(inc) != 1 || inc[0].CorrectionRef != "treasury-return:r2" {
		t.Fatalf("incomplete queue %+v %v", inc, err)
	}
	done, _, err := e.s.ListCorrections(e.ctx, "le-us", domain.CorrectionStatusComplete)
	if err != nil || len(done) != 1 || done[0].CorrectionID != c.CorrectionID {
		t.Fatalf("complete queue %+v %v", done, err)
	}
	if all, _, _ := e.s.ListCorrections(e.ctx, "le-other", ""); len(all) != 0 {
		t.Fatalf("unrelated entity sees %d", len(all))
	}
}

func TestTR05d2TargetLegNeedsTheReceiversJournal(t *testing.T) {
	e := newTR05d2Env(t)
	entry := e.pair(t, false)
	c, _, err := e.open(t, entry, "r-unbooked", "100")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.leg(t, entry, c, domain.LegTarget, uuid.NewString(), "ev"); !errors.Is(err, domain.ErrCorrectionTargetNotBooked) {
		t.Fatalf("target without journal: %v", err)
	}
	// Forcing it past the store is refused by the database.
	_, err = e.pool.Exec(context.Background(), `INSERT INTO intercompany_correction_legs
		(correction_id, leg, tenant_id, intercompany_entry_id, legal_entity_id, original_journal_id, correction_journal_id, amount, currency_code, evidence_ref, recorded_by_principal_id)
		VALUES ($1, 'target', $2, $3, 'le-uk', $4, $5, 100, 'USD', 'ev', 'x')`,
		c.CorrectionID, e.tenant, entry.IntercompanyEntryID, uuid.NewString(), uuid.NewString())
	if err == nil || !strings.Contains(err.Error(), "no target journal") {
		t.Fatalf("db target guard: %v", err)
	}
	// A leg the handler verified against a pair that has since changed is
	// refused (here: the leg names the wrong original journal).
	exp, _ := c.ExpectedLeg(entry, domain.LegSource)
	exp.OriginalJournalID, exp.CorrectionJournalID, exp.EvidenceRef = uuid.NewString(), uuid.NewString(), "ev"
	if _, _, err := e.s.RecordCorrectionLeg(e.ctx, c.CorrectionID, exp, "x", ""); !errors.Is(err, domain.ErrCorrectionPairChanged) {
		t.Fatalf("stale leg: %v", err)
	}
	// A correction built against other currencies than the pair's is refused.
	wrong := *c
	wrong.CorrectionID, wrong.CorrectionRef, wrong.CurrencyCode = "", "r-wrong-currency", "EUR"
	if _, _, err := e.s.OpenCorrection(e.ctx, &wrong, "x", ""); !errors.Is(err, domain.ErrCorrectionPairChanged) {
		t.Fatalf("currency drift: %v", err)
	}
	if _, _, err := e.s.RecordCorrectionLeg(e.ctx, uuid.NewString(), exp, "x", ""); !errors.Is(err, domain.ErrCorrectionNotFound) {
		t.Fatalf("unknown correction: %v", err)
	}
	if _, err := e.s.GetCorrection(e.ctx, "not-a-uuid"); !errors.Is(err, domain.ErrCorrectionNotFound) {
		t.Fatalf("bad id: %v", err)
	}
}

func TestTR05d2CumulativePrincipalNeverExceeded(t *testing.T) {
	e := newTR05d2Env(t)
	entry := e.pair(t, true)
	if _, _, err := e.open(t, entry, "a", "3000"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.open(t, entry, "b", "2000.0001"); !errors.Is(err, domain.ErrCorrectionExceedsPrincipal) {
		t.Fatalf("over by 0.0001: %v", err)
	}
	if _, _, err := e.open(t, entry, "c", "2000"); err != nil {
		t.Fatalf("exactly to zero: %v", err)
	}
	// Bypassing the store: the trigger refuses as well.
	_, err := e.pool.Exec(context.Background(), `INSERT INTO intercompany_corrections
		(correction_id, tenant_id, intercompany_entry_id, correction_ref, principal, currency_code, counterparty_principal, counterparty_currency_code, reason, evidence_ref, created_by_principal_id)
		VALUES ($1, $2, $3, 'raw', 0.0001, 'USD', 0.0001, 'USD', 'r', 'e', 'x')`, uuid.NewString(), e.tenant, entry.IntercompanyEntryID)
	if err == nil || !strings.Contains(err.Error(), "exceed") {
		t.Fatalf("db cumulative guard: %v", err)
	}

	// Cross-currency: each side is bounded by its own amount.
	cross := newTestEntry(e.tenant, uuid.NewString())
	cross.CounterpartyCurrencyCode, cross.CounterpartyAmount = "EUR", "4500"
	if _, err := e.s.CreateEntry(e.ctx, cross, "creator", "c"); err != nil {
		t.Fatal(err)
	}
	mk := func(ref, p, cp string) error {
		d := domain.Decimal(cp)
		c, err := domain.ValidateOpenCorrection(cross, domain.OpenCorrectionRequest{CorrectionRef: ref, Principal: domain.Decimal(p), CounterpartyPrincipal: &d, Reason: "r", EvidenceRef: "e"})
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = e.s.OpenCorrection(e.ctx, c, "x", "")
		return err
	}
	if err := mk("x1", "1000", "4500"); err != nil {
		t.Fatal(err)
	}
	if err := mk("x2", "1", "0.0001"); !errors.Is(err, domain.ErrCorrectionExceedsPrincipal) {
		t.Fatalf("counterparty side exhausted: %v", err)
	}
}

func TestTR05d2ConcurrentCorrectionsNeverOverCorrect(t *testing.T) {
	e := newTR05d2Env(t)
	entry := e.pair(t, true)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, refused := 0, 0
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c, _ := domain.ValidateOpenCorrection(entry, domain.OpenCorrectionRequest{CorrectionRef: "race-" + uuid.NewString(), Principal: "1000", Reason: "r", EvidenceRef: "e"})
			_, _, err := e.s.OpenCorrection(e.ctx, c, "x", "")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, domain.ErrCorrectionExceedsPrincipal):
				refused++
			default:
				t.Errorf("unexpected: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if ok != 5 || refused != 5 {
		t.Fatalf("ok %d refused %d", ok, refused)
	}

	// Ten concurrent retries of one ref: one correction.
	other := e.pair(t, true)
	created := 0
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, _ := domain.ValidateOpenCorrection(other, domain.OpenCorrectionRequest{CorrectionRef: "same-ref", Principal: "10", Reason: "r", EvidenceRef: "e"})
			_, was, err := e.s.OpenCorrection(e.ctx, c, "x", "")
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Errorf("retry: %v", err)
			}
			if was {
				created++
			}
		}()
	}
	wg.Wait()
	ec, _ := e.s.ListEntryCorrections(e.ctx, other.IntercompanyEntryID)
	if created != 1 || len(ec.Corrections) != 1 {
		t.Fatalf("created %d, corrections %d", created, len(ec.Corrections))
	}
}

func TestTR05d2DatabaseGuards(t *testing.T) {
	e := newTR05d2Env(t)
	entry := e.pair(t, true)
	c, _, err := e.open(t, entry, "g1", "400")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	insCorr := `INSERT INTO intercompany_corrections
		(correction_id, tenant_id, intercompany_entry_id, correction_ref, principal, currency_code, counterparty_principal, counterparty_currency_code, reason, evidence_ref, created_by_principal_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'r', 'e', 'x')`
	for name, args := range map[string][]any{
		"currency":         {uuid.NewString(), e.tenant, entry.IntercompanyEntryID, "g-cur", "1", "EUR", "1", "USD"},
		"same ccy differs": {uuid.NewString(), e.tenant, entry.IntercompanyEntryID, "g-cp", "1", "USD", "2", "USD"},
		"other tenant":     {uuid.NewString(), "someone-else", entry.IntercompanyEntryID, "g-ten", "1", "USD", "1", "USD"},
	} {
		if _, err := e.pool.Exec(ctx, insCorr, args...); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	insLeg := `INSERT INTO intercompany_correction_legs
		(correction_id, leg, tenant_id, intercompany_entry_id, legal_entity_id, original_journal_id, correction_journal_id, amount, currency_code, evidence_ref, recorded_by_principal_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'ev', 'x')`
	src, tgt := entry.SourceJournalID, *entry.TargetJournalID
	for name, args := range map[string][]any{
		"source wrong entity":   {c.CorrectionID, "source", e.tenant, entry.IntercompanyEntryID, "le-uk", src, uuid.NewString(), "400", "USD"},
		"source wrong original": {c.CorrectionID, "source", e.tenant, entry.IntercompanyEntryID, "le-us", tgt, uuid.NewString(), "400", "USD"},
		"source wrong amount":   {c.CorrectionID, "source", e.tenant, entry.IntercompanyEntryID, "le-us", src, uuid.NewString(), "399", "USD"},
		"source wrong currency": {c.CorrectionID, "source", e.tenant, entry.IntercompanyEntryID, "le-us", src, uuid.NewString(), "400", "EUR"},
		"target wrong original": {c.CorrectionID, "target", e.tenant, entry.IntercompanyEntryID, "le-uk", src, uuid.NewString(), "400", "USD"},
		"journal is original":   {c.CorrectionID, "source", e.tenant, entry.IntercompanyEntryID, "le-us", src, src, "400", "USD"},
		"wrong pair":            {c.CorrectionID, "source", e.tenant, uuid.NewString(), "le-us", src, uuid.NewString(), "400", "USD"},
		"bad leg":               {c.CorrectionID, "both", e.tenant, entry.IntercompanyEntryID, "le-us", src, uuid.NewString(), "400", "USD"},
	} {
		if _, err := e.pool.Exec(ctx, insLeg, args...); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, _, err := e.leg(t, entry, c, domain.LegTarget, uuid.NewString(), "ev"); err != nil {
		t.Fatal(err)
	}
	for name, sql := range map[string]string{
		"update correction": `UPDATE intercompany_corrections SET principal = 1 WHERE correction_id = $1`,
		"delete correction": `DELETE FROM intercompany_corrections WHERE correction_id = $1`,
		"update leg":        `UPDATE intercompany_correction_legs SET amount = 1 WHERE correction_id = $1`,
		"delete leg":        `DELETE FROM intercompany_correction_legs WHERE correction_id = $1`,
	} {
		if _, err := e.pool.Exec(ctx, sql, c.CorrectionID); err == nil || !strings.Contains(err.Error(), "immutable") {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, sql := range map[string]string{
		"target journal moved": `UPDATE intercompany_entries SET target_journal_id = gen_random_uuid() WHERE intercompany_entry_id = $1`,
		"amount changed":       `UPDATE intercompany_entries SET amount = 6000 WHERE intercompany_entry_id = $1`,
		"currency changed":     `UPDATE intercompany_entries SET counterparty_currency_code = 'EUR' WHERE intercompany_entry_id = $1`,
	} {
		if _, err := e.pool.Exec(ctx, sql, entry.IntercompanyEntryID); err == nil || !strings.Contains(err.Error(), "fixed") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := e.pool.Exec(ctx, `UPDATE intercompany_entries SET updated_at = now() WHERE intercompany_entry_id = $1`, entry.IntercompanyEntryID); err != nil {
		t.Fatalf("an ordinary update is refused: %v", err)
	}
	// A pair without corrections keeps its old behaviour.
	free := e.pair(t, true)
	if _, err := e.pool.Exec(ctx, `UPDATE intercompany_entries SET target_journal_id = gen_random_uuid() WHERE intercompany_entry_id = $1`, free.IntercompanyEntryID); err != nil {
		t.Fatalf("uncorrected pair: %v", err)
	}
}

func TestTR05d2TenantIsolation(t *testing.T) {
	e := newTR05d2Env(t)
	entry := e.pair(t, true)
	c, _, err := e.open(t, entry, "iso", "1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.leg(t, entry, c, domain.LegSource, uuid.NewString(), "ev"); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"intercompany_corrections", "intercompany_correction_legs"} {
		if n := rlsVisibleRows(t, e.pool, table, e.tenant, entry.IntercompanyEntryID); n != 1 {
			t.Errorf("%s: own tenant sees %d", table, n)
		}
		if n := rlsVisibleRows(t, e.pool, table, "other-tenant", entry.IntercompanyEntryID); n != 0 {
			t.Errorf("%s: other tenant sees %d", table, n)
		}
	}
	otherCtx := svcmiddleware.WithTenant(context.Background(), "other-tenant")
	if _, err := e.s.GetCorrection(otherCtx, c.CorrectionID); !errors.Is(err, domain.ErrCorrectionNotFound) {
		t.Fatalf("cross-tenant read: %v", err)
	}
	if _, err := e.s.ListEntryCorrections(otherCtx, entry.IntercompanyEntryID); !errors.Is(err, domain.ErrEntryNotFound) {
		t.Fatalf("cross-tenant entry corrections: %v", err)
	}
	if list, _, _ := e.s.ListCorrections(otherCtx, "le-us", ""); len(list) != 0 {
		t.Fatalf("cross-tenant queue: %d", len(list))
	}
	if _, _, err := e.s.OpenCorrection(otherCtx, c, "x", ""); !errors.Is(err, domain.ErrEntryNotFound) {
		t.Fatalf("cross-tenant open: %v", err)
	}
}

func recordsByID(t *testing.T, e *tr05d2Env, le, leg string) (map[string]domain.ControlRecord, *domain.ControlPopulationPage) {
	t.Helper()
	page, err := e.s.ControlPopulation(e.ctx, domain.ControlPopulationQuery{TenantID: e.tenant, LegalEntityID: le, Leg: leg, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]domain.ControlRecord{}
	for _, r := range page.Records {
		out[r.RecordID] = r
	}
	return out, page
}

func TestTR05d2ControlPopulationAndReciprocalBalances(t *testing.T) {
	e := newTR05d2Env(t)
	entry := e.pair(t, true)
	c, _, err := e.open(t, entry, "cp1", "400")
	if err != nil {
		t.Fatal(err)
	}
	// Opened, nothing booked: no correction record yet on either side.
	src, page := recordsByID(t, e, "le-us", "source")
	if len(src) != 1 || page.DeclaredTotals.Totals["USD"] != "5000.0000" {
		t.Fatalf("opened only: %+v", page)
	}
	watermark := page.Watermark

	srcJ := uuid.NewString()
	if _, _, err := e.leg(t, entry, c, domain.LegSource, srcJ, "ev"); err != nil {
		t.Fatal(err)
	}
	src, page = recordsByID(t, e, "le-us", "source")
	r := src[c.CorrectionID+":source"]
	if r.Reference != srcJ || r.Amount != "-400.0000" || r.Attributes["correction_status"] != "RECORDED" ||
		r.Attributes["intercompany_entry_id"] != entry.IntercompanyEntryID || r.Attributes["correction_id"] != c.CorrectionID ||
		page.DeclaredTotals.Totals["USD"] != "4600.0000" || page.Watermark == watermark {
		t.Fatalf("recorded source %+v / %+v", r, page.DeclaredTotals)
	}
	if _, has := src[entry.IntercompanyEntryID].Attributes["correction_id"]; has {
		t.Fatal("pair record gained correction attributes")
	}
	// The receiver has not booked: a pending break on its side.
	tgt, _ := recordsByID(t, e, "le-uk", "target")
	p := tgt[c.CorrectionID+":target"]
	if p.Reference != "correction:"+c.CorrectionID || p.Amount != "-400.0000" || p.Attributes["correction_status"] != "PENDING" {
		t.Fatalf("pending target %+v", p)
	}

	groups, err := e.s.ReciprocalBalances(e.ctx, "le-us", "le-uk", "2026-12")
	if err != nil {
		t.Fatal(err)
	}
	bal, err := domain.BuildReciprocalBalances("le-us", "le-uk", "2026-12", groups)
	if err != nil {
		t.Fatal(err)
	}
	if len(bal.ByMatchStatus) != 2 || bal.ByMatchStatus[0].MatchStatus != "MATCHED" || bal.ByMatchStatus[0].EntityAToEntityB[0].Amount != "4600" ||
		bal.ByMatchStatus[1].MatchStatus != "CORRECTION_INCOMPLETE" || bal.ByMatchStatus[1].EntityAToEntityB[0].Amount != "400" {
		t.Fatalf("reciprocal incomplete %+v", bal.ByMatchStatus)
	}

	tgtJ := uuid.NewString()
	if _, _, err := e.leg(t, entry, c, domain.LegTarget, tgtJ, "ev2"); err != nil {
		t.Fatal(err)
	}
	tgt, page = recordsByID(t, e, "le-uk", "target")
	if r := tgt[c.CorrectionID+":target"]; r.Reference != tgtJ || r.Attributes["correction_status"] != "RECORDED" || len(tgt) != 2 ||
		page.DeclaredTotals.Totals["USD"] != "4600.0000" {
		t.Fatalf("recorded target %+v", tgt)
	}
	groups, _ = e.s.ReciprocalBalances(e.ctx, "le-us", "le-uk", "2026-12")
	bal, _ = domain.BuildReciprocalBalances("le-us", "le-uk", "2026-12", groups)
	if len(bal.ByMatchStatus) != 1 || bal.ByMatchStatus[0].EntityAToEntityB[0].Amount != "4600" {
		t.Fatalf("reciprocal complete %+v", bal.ByMatchStatus)
	}

	// A pair whose receiver never booked: a source leg leaves no target
	// record at all (the target leg is not in the population).
	unbooked := e.pair(t, false)
	u, _, _ := e.open(t, unbooked, "cp2", "1")
	if _, _, err := e.leg(t, unbooked, u, domain.LegSource, uuid.NewString(), "ev"); err != nil {
		t.Fatal(err)
	}
	tgt, _ = recordsByID(t, e, "le-uk", "target")
	if _, has := tgt[u.CorrectionID+":target"]; has {
		t.Fatal("pending target record for a pair with no target journal")
	}
	// The other tenant sees none of it.
	other := svcmiddleware.WithTenant(context.Background(), "other")
	if page, err := e.s.ControlPopulation(other, domain.ControlPopulationQuery{TenantID: "other", LegalEntityID: "le-us", Leg: "source", Limit: 10}); err != nil || len(page.Records) != 0 {
		t.Fatalf("other tenant population %v %v", page, err)
	}
}

func TestTR05d2MigrationRollback(t *testing.T) {
	e := newTR05d2Env(t)
	_, file, _, _ := runtime.Caller(0)
	down, err := os.ReadFile(filepath.Join(filepath.Dir(file), "../../deployments/migrations/000012_intercompany_corrections.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// Migrations roll back newest first: 000013 (TR-05d4b) before 000012.
	down13, err := os.ReadFile(filepath.Join(filepath.Dir(file), "../../deployments/migrations/000013_correction_accountable_actor.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, string(down13)); err != nil {
		t.Fatalf("000013 down with no corrections: %v", err)
	}
	if _, err := e.pool.Exec(ctx, string(down)); err != nil {
		t.Fatalf("down with no corrections: %v", err)
	}
	var n int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname = 'trigger_intercompany_entry_corrected_guard'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("guard trigger left behind: %d %v", n, err)
	}
	applyMigrations(t, e.pool, "000012_intercompany_corrections.up.sql", "000013_correction_accountable_actor.up.sql")
	entry := e.pair(t, true)
	if _, _, err := e.open(t, entry, "rb", "1"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, string(down)); err == nil || !strings.Contains(err.Error(), "cannot roll back 000012") {
		t.Fatalf("down with corrections: %v", err)
	}
	// The refusal left everything in place, FORCE included.
	var force bool
	if err := e.pool.QueryRow(ctx, `SELECT relforcerowsecurity FROM pg_class WHERE relname = 'intercompany_corrections'`).Scan(&force); err != nil || !force {
		t.Fatalf("FORCE row level security lost: %v %v", force, err)
	}
}

// The guards hold for a non-superuser application role under FORCE row
// level security, not only for the superuser the other tests connect as.
func TestTR05d2GuardsHoldForTheAppRole(t *testing.T) {
	e := newTR05d2Env(t)
	entry := e.pair(t, true)
	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, `DO $$ BEGIN CREATE ROLE intercompany_app_probe NOLOGIN NOSUPERUSER NOBYPASSRLS;
		EXCEPTION WHEN duplicate_object THEN NULL; END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `GRANT SELECT, INSERT, UPDATE ON intercompany_entries, intercompany_corrections, intercompany_correction_legs TO intercompany_app_probe`); err != nil {
		t.Fatal(err)
	}
	ins := `INSERT INTO intercompany_corrections
		(correction_id, tenant_id, intercompany_entry_id, correction_ref, principal, currency_code, counterparty_principal, counterparty_currency_code, reason, evidence_ref, created_by_principal_id)
		VALUES ($1, $2, $3, $4, $5, 'USD', $5, 'USD', 'r', 'e', 'x')`
	run := func(tenant, ref, amount string) error {
		tx, err := e.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SET LOCAL ROLE intercompany_app_probe`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, ins, uuid.NewString(), e.tenant, entry.IntercompanyEntryID, ref, amount); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if err := run(e.tenant, "app-1", "4000"); err != nil {
		t.Fatalf("valid insert as app role: %v", err)
	}
	if err := run(e.tenant, "app-2", "1000.0001"); err == nil || !strings.Contains(err.Error(), "exceed") {
		t.Fatalf("over-correction as app role: %v", err)
	}
	// Another tenant's session cannot correct this tenant's pair.
	if err := run("other-tenant", "app-3", "1"); err == nil {
		t.Fatal("cross-tenant insert accepted")
	}
}

// One correction_ref used at the same moment on two different pairs: each
// write locks only its own pair, so both can pass the ref lookup and the
// unique constraint decides. The loser must get ErrCorrectionRefConflict,
// never a raw database error.
func TestTR05d2SameRefOnTwoPairsRace(t *testing.T) {
	e := newTR05d2Env(t)
	for i := 0; i < 20; i++ {
		a, b := e.pair(t, false), e.pair(t, false)
		ref := "race-" + uuid.NewString()
		start := make(chan struct{})
		errs := make([]error, 2)
		var wg sync.WaitGroup
		for j, p := range []*domain.IntercompanyEntry{a, b} {
			wg.Add(1)
			go func(j int, p *domain.IntercompanyEntry) {
				defer wg.Done()
				c, _ := domain.ValidateOpenCorrection(p, domain.OpenCorrectionRequest{CorrectionRef: ref, Principal: "1", Reason: "r", EvidenceRef: "e"})
				<-start
				_, _, errs[j] = e.s.OpenCorrection(e.ctx, c, "x", "")
			}(j, p)
		}
		close(start)
		wg.Wait()
		okN, conflictN := 0, 0
		for _, err := range errs {
			switch {
			case err == nil:
				okN++
			case errors.Is(err, domain.ErrCorrectionRefConflict):
				conflictN++
			default:
				t.Fatalf("iteration %d: unexpected %v", i, err)
			}
		}
		if okN != 1 || conflictN != 1 {
			t.Fatalf("iteration %d: ok %d conflict %d", i, okN, conflictN)
		}
	}
}
