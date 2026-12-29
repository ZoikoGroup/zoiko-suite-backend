//go:build integration

package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/general-ledger-svc/internal/domain"
)

// Linked corrections (tracker TR-05d1; CTO directive ZS-FIN-CTO-003 Q8; SPEC_DEVIATIONS B34; migration 000044) on REAL
// Postgres, through the HTTP surface, as the ordinary (non-superuser) role with row-level security in force.

type tr05dEnv struct {
	*kenv
	journal string // the original: Dr receivable 1000 / Cr cash 1000, FINALIZED
	recLine string
	cshLine string
}

func tr05dSetup(t *testing.T) *tr05dEnv {
	t.Helper()
	e := newKEnv(t)
	for _, a := range [][2]string{{"1000", "ASSET"}, {"1100", "ASSET"}, {"6800", "EXPENSE"}} {
		if err := e.exec(`INSERT INTO chart_of_accounts (account_id, tenant_id, account_code, account_name, account_type, created_by_principal_id) VALUES ($1,$2,$3,$4,$5,'seed')`,
			uuid.NewString(), e.tenant, a[0], a[0]+" account", a[1]); err != nil {
			t.Fatal(err)
		}
	}
	for k, c := range map[string]string{"CASH": "1000", "IC_RECEIVABLE": "1100", "TREASURY_TRANSFER_RETURN_FEE": "6800"} {
		if err := e.exec(`INSERT INTO account_mappings (account_mapping_id, tenant_id, mapping_key, account_code, effective_from, created_by_principal_id) VALUES ($1,$2,$3,$4,'2026-01-01','seed')`,
			uuid.NewString(), e.tenant, k, c); err != nil {
			t.Fatal(err)
		}
	}
	te := &tr05dEnv{kenv: e}
	te.journal, te.recLine, te.cshLine = te.original(t, true)
	return te
}

// original posts Dr IC_RECEIVABLE 1000 / Cr CASH 1000 through the legacy events path, which posts it (FINALIZED); when
// !posted the same journal is written PENDING through the store instead.
func (e *tr05dEnv) original(t *testing.T, posted bool) (journalID, recLine, cshLine string) {
	t.Helper()
	if posted {
		src := "transfer-" + uuid.NewString()
		st, b := e.call("POST", "/v1/postings/events", e.tenant, "treasury-svc", map[string]any{
			"legal_entity_id": e.entity, "fiscal_period": "2026-03", "description": "intercompany transfer", "source_event_id": src,
			"correlation_id": "c-" + src, "transaction_currency": "GBP", "document_date": "2026-03-10", "posting_date": "2026-03-10",
			"lines": []any{map[string]any{"mapping_key": "IC_RECEIVABLE", "debit_amount": "1000.00"}, map[string]any{"mapping_key": "CASH", "credit_amount": "1000.00"}}})
		if st != 201 {
			t.Fatalf("original: %d %v", st, b)
		}
		journalID = b["journal_id"].(string)
		if got := e.scalar(t, `SELECT status FROM journal_headers WHERE journal_id = $1`, journalID); got != "FINALIZED" {
			t.Fatalf("the legacy path posts the original: %s", got)
		}
	} else {
		h, _ := newTestJournal(e.tenant, e.entity, domain.ApprovalStatusPosted)
		h.FiscalPeriod, h.CurrencyCode = "2026-03", "GBP"
		h.TransactionDate, h.PostingDate = domain.NewDate(2026, 3, 10), domain.NewDate(2026, 3, 10)
		if _, _, err := e.pg.CreateJournal(e.ctx(), h, []domain.JournalLine{
			{AccountCode: "1100", DebitAmount: domain.MustAmount("1000")}, {AccountCode: "1000", CreditAmount: domain.MustAmount("1000")}}); err != nil {
			t.Fatal(err)
		}
		journalID = h.JournalID
	}
	recLine = e.scalar(t, `SELECT journal_line_id::text FROM journal_lines WHERE journal_id = $1 AND account_code = '1100'`, journalID)
	cshLine = e.scalar(t, `SELECT journal_line_id::text FROM journal_lines WHERE journal_id = $1 AND account_code = '1000'`, journalID)
	return journalID, recLine, cshLine
}

type tr05dLine = map[string]any

func tr05dDr(line, amount string) tr05dLine {
	return tr05dLine{"corrects_line_id": line, "debit_amount": amount}
}

func tr05dCr(line, amount string) tr05dLine {
	return tr05dLine{"corrects_line_id": line, "credit_amount": amount}
}

func (e *tr05dEnv) body(src, journal, kind string, lines ...tr05dLine) map[string]any {
	ls := make([]any, len(lines))
	for i, l := range lines {
		ls[i] = l
	}
	return map[string]any{
		"legal_entity_id": e.entity, "fiscal_period": "2026-03", "description": "transfer returned", "source_event_id": src,
		"correlation_id": "c-" + src, "transaction_currency": "GBP", "document_date": "2026-03-15", "posting_date": "2026-03-15",
		"correction": map[string]any{"corrects_journal_id": journal, "correction_type": kind, "correction_reason": "transfer returned by the bank", "evidence_ref": "bank-return:" + src},
		"lines":      ls,
	}
}

func (e *tr05dEnv) correct(body map[string]any) (int, map[string]any) {
	return e.call("POST", "/v1/postings/events", e.tenant, "treasury-svc", body)
}

func (e *tr05dEnv) residuals(t *testing.T, journal string) map[string]map[string]any {
	t.Helper()
	st, b := e.call("GET", "/v1/journals/"+journal+"/corrections", e.tenant, "auditor", nil)
	if st != 200 {
		t.Fatalf("corrections of %s: %d %v", journal, st, b)
	}
	out := map[string]map[string]any{}
	for _, l := range b["lines"].([]any) {
		m := l.(map[string]any)
		out[m["journal_line_id"].(string)] = m
	}
	return out
}

func tr05dDec(t *testing.T, v any) string {
	t.Helper()
	a, err := domain.ParseAmount(fmt.Sprint(v))
	if err != nil {
		t.Fatalf("%v: %v", v, err)
	}
	return a.Rat().FloatString(2)
}

// The directive's own example: 400 of a 1000 transfer comes back, 10 of it withheld as a bank fee. The cash line is
// reversed by 400 (390 back in cash, 10 to the fee account), the receivable by 400, and 600 of each line remains.
func TestTR05dPartialReturnWithFeeIsPostedLinkedAndIdempotent(t *testing.T) {
	e := tr05dSetup(t)
	ret := e.body("return-1", e.journal, domain.CorrectionTypeAdjustment,
		tr05dDr(e.cshLine, "390.00"),
		tr05dLine{"corrects_line_id": e.cshLine, "mapping_key": "TREASURY_TRANSFER_RETURN_FEE", "debit_amount": "10.00"},
		tr05dCr(e.recLine, "400.00"))
	st, b := e.correct(ret)
	if st != 201 || b["status"] != "COMMITTED" {
		t.Fatalf("partial return: %d %v", st, b)
	}
	corr := b["journal_id"].(string)

	// The correcting journal is posted, typed, linked, and its fee line is on the fee account.
	if got := e.scalar(t, `SELECT concat_ws('|', status, journal_type, COALESCE(correction_of_journal_id::text, 'none'), COALESCE(correction_kind, ''), (journal_number IS NOT NULL)::text) FROM journal_headers WHERE journal_id = $1`, corr); got != "FINALIZED|ADJUSTMENT|"+e.journal+"||true" {
		t.Fatalf("correcting journal: %s", got)
	}
	if got := e.scalar(t, `SELECT string_agg(account_code||':'||debit_amount::numeric(18,2)||'/'||credit_amount::numeric(18,2), ',' ORDER BY line_number) FROM journal_lines WHERE journal_id = $1`, corr); got != "1000:390.00/0.00,6800:10.00/0.00,1100:0.00/400.00" {
		t.Fatalf("correcting lines: %s", got)
	}
	if got := e.scalar(t, `SELECT correction_type||'|'||source_event_id||'|'||evidence_ref FROM journal_corrections WHERE correction_journal_id = $1`, corr); got != "ADJUSTMENT|return-1|bank-return:return-1" {
		t.Fatalf("link: %s", got)
	}
	if n := e.count(t, `SELECT count(*) FROM journal_correction_allocations WHERE correction_journal_id = $1 AND corrects_journal_id = $2`, corr, e.journal); n != 3 {
		t.Fatalf("allocations: %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM ledger_entries WHERE journal_id = $1`, corr); n != 3 {
		t.Fatalf("the correcting journal reaches the ledger: %d entries", n)
	}
	if got := e.scalar(t, `SELECT status FROM journal_headers WHERE journal_id = $1`, e.journal); got != "FINALIZED" {
		t.Fatalf("the corrected journal stays posted: %s", got)
	}
	r := e.residuals(t, e.journal)
	for _, line := range []string{e.cshLine, e.recLine} {
		if tr05dDec(t, r[line]["corrected"]) != "400.00" || tr05dDec(t, r[line]["residual"]) != "600.00" {
			t.Fatalf("residual of %s: %v", line, r[line])
		}
	}

	// journal.adjusted names the original, the correction and each allocation.
	var payload []byte
	if err := e.admin.QueryRow(context.Background(), `SELECT payload FROM eventing_outbox WHERE event_type = 'com.zoikosuite.accounting.journal.adjusted' AND convert_from(payload, 'UTF8')::jsonb->'data'->>'correction_journal_id' = $1`, corr).Scan(&payload); err != nil {
		t.Fatalf("journal.adjusted: %v", err)
	}
	var ev struct {
		Data struct {
			JournalID   string           `json:"journal_id"`
			Type        string           `json:"correction_type"`
			Allocations []map[string]any `json:"allocations"`
		} `json:"data"`
	}
	if err := json.Unmarshal(payload, &ev); err != nil || ev.Data.JournalID != e.journal || ev.Data.Type != "ADJUSTMENT" || len(ev.Data.Allocations) != 3 {
		t.Fatalf("journal.adjusted payload: %v %s", err, payload)
	}

	// The same event again is the same result; the same source with anything different is a conflict.
	if st, b := e.correct(ret); st != 200 || b["journal_id"] != corr {
		t.Fatalf("replay: %d %v", st, b)
	}
	changed := e.body("return-1", e.journal, domain.CorrectionTypeAdjustment, tr05dDr(e.cshLine, "400.00"), tr05dCr(e.recLine, "400.00"))
	if st, b := e.correct(changed); st != 409 || b["error"] != "source_event_conflict" {
		t.Fatalf("same source, different request: %d %v", st, b)
	}
	if n := e.count(t, `SELECT count(*) FROM journal_corrections WHERE corrects_journal_id = $1`, e.journal); n != 1 {
		t.Fatalf("replays posted nothing more: %d", n)
	}

	// More than remains is refused before anything is recorded.
	if st, b := e.correct(e.body("return-over", e.journal, domain.CorrectionTypeAdjustment, tr05dDr(e.cshLine, "600.01"), tr05dCr(e.recLine, "600.01"))); st != 409 || b["error"] != "correction_exceeds_residual" {
		t.Fatalf("over the residual: %d %v", st, b)
	}
	if n := e.count(t, `SELECT count(*) FROM posting_executions WHERE source_event_id = 'return-over'`); n != 0 {
		t.Fatalf("a refused correction leaves no execution behind: %d", n)
	}

	// The whole journal cannot be reversed once it carries corrections, through either route.
	if st, b := e.call("POST", "/v1/journals/"+e.journal+"/reverse", e.tenant, "reviewer", map[string]any{"reason": "undo", "correlation_id": "rev-corrected", "correction_kind": "ERROR_CORRECTION", "posting_date": "2026-03-20"}); st != 409 || b["error"] != "journal_has_corrections" {
		t.Fatalf("reversing a corrected journal: %d %v", st, b)
	}

	// The rest comes back: what remains is consumed exactly, and the journal is then fully corrected.
	if st, b := e.correct(e.body("return-2", e.journal, domain.CorrectionTypeAdjustment, tr05dDr(e.cshLine, "600.00"), tr05dCr(e.recLine, "600.00"))); st != 201 {
		t.Fatalf("the rest: %d %v", st, b)
	}
	r = e.residuals(t, e.journal)
	if tr05dDec(t, r[e.cshLine]["residual"]) != "0.00" || tr05dDec(t, r[e.recLine]["residual"]) != "0.00" {
		t.Fatalf("fully corrected: %v", r)
	}
	if st, b := e.correct(e.body("return-3", e.journal, domain.CorrectionTypeAdjustment, tr05dDr(e.cshLine, "0.01"), tr05dCr(e.recLine, "0.01"))); st != 409 || b["error"] != "correction_exceeds_residual" {
		t.Fatalf("nothing remains: %d %v", st, b)
	}
	// The ledger nets the original and its corrections to zero on both lines, and the fee sits on its own account.
	if got := e.scalar(t, `SELECT string_agg(account_code||'='||s::numeric(18,2), ',' ORDER BY account_code) FROM (
		SELECT account_code, sum(debit_amount - credit_amount) s FROM ledger_entries WHERE tenant_id = $1 GROUP BY account_code) x`, e.tenant); got != "1000=-10.00,1100=0.00,6800=10.00" {
		t.Fatalf("ledger: %s", got)
	}
}

// An exact reversal undoes every line in full to its own account as the first correction; once it exists nothing more
// can be corrected, and a full reversal sent as an ADJUSTMENT (or the reverse) is refused.
func TestTR05dExactReversal(t *testing.T) {
	e := tr05dSetup(t)
	full := []tr05dLine{tr05dDr(e.cshLine, "1000.00"), tr05dCr(e.recLine, "1000.00")}
	if st, b := e.correct(e.body("exact-as-adj", e.journal, domain.CorrectionTypeAdjustment, full...)); st != 422 || b["error"] != "correction_is_exact_reversal" {
		t.Fatalf("full reversal sent as an adjustment: %d %v", st, b)
	}
	if st, b := e.correct(e.body("partial-as-exact", e.journal, domain.CorrectionTypeExactReversal, tr05dDr(e.cshLine, "999.00"), tr05dCr(e.recLine, "999.00"))); st != 422 || b["error"] != "correction_not_exact_reversal" {
		t.Fatalf("partial reversal sent as exact: %d %v", st, b)
	}
	st, b := e.correct(e.body("exact-1", e.journal, domain.CorrectionTypeExactReversal, full...))
	if st != 201 {
		t.Fatalf("exact reversal: %d %v", st, b)
	}
	if got := e.scalar(t, `SELECT journal_type FROM journal_headers WHERE journal_id = $1`, b["journal_id"].(string)); got != "REVERSAL" {
		t.Fatalf("exact reversal journal type: %s", got)
	}
	if st, b := e.correct(e.body("after-exact", e.journal, domain.CorrectionTypeAdjustment, tr05dDr(e.cshLine, "1.00"), tr05dCr(e.recLine, "1.00"))); st != 409 || b["error"] != "correction_exceeds_residual" {
		t.Fatalf("after an exact reversal: %d %v", st, b)
	}

	// An exact reversal after a partial correction is refused: it is the first correction or none.
	j2, rec2, csh2 := e.original(t, true)
	if st, b := e.correct(e.body("part-j2", j2, domain.CorrectionTypeAdjustment, tr05dDr(csh2, "100.00"), tr05dCr(rec2, "100.00"))); st != 201 {
		t.Fatalf("%d %v", st, b)
	}
	if st, b := e.correct(e.body("exact-j2", j2, domain.CorrectionTypeExactReversal, tr05dDr(csh2, "900.00"), tr05dCr(rec2, "900.00"))); st != 422 || b["error"] != "correction_not_exact_reversal" {
		t.Fatalf("exact after a partial correction: %d %v", st, b)
	}
}

// What cannot be corrected: a journal not posted yet, one already reversed, an unknown one, another tenant's, one in a
// closed or sealed period, and lines that do not reverse their original.
func TestTR05dRefusedCorrectionsWriteNothing(t *testing.T) {
	e := tr05dSetup(t)
	pending, pRec, pCsh := e.original(t, false)
	if st, b := e.correct(e.body("c-pending", pending, domain.CorrectionTypeAdjustment, tr05dDr(pCsh, "1.00"), tr05dCr(pRec, "1.00"))); st != 409 || b["error"] != "correction_original_not_posted" {
		t.Fatalf("not posted: %d %v", st, b)
	}
	reversed, vRec, vCsh := e.original(t, true)
	if st, b := e.call("POST", "/v1/journals/"+reversed+"/reverse", e.tenant, "reviewer", map[string]any{"reason": "wrong", "correlation_id": "rev-" + reversed, "correction_kind": "ERROR_CORRECTION", "posting_date": "2026-03-20"}); st != 201 {
		t.Fatalf("reverse: %d %v", st, b)
	}
	if st, b := e.correct(e.body("c-reversed", reversed, domain.CorrectionTypeAdjustment, tr05dDr(vCsh, "1.00"), tr05dCr(vRec, "1.00"))); st != 409 || b["error"] != "correction_original_not_posted" {
		t.Fatalf("already reversed: %d %v", st, b)
	}
	if st, b := e.correct(e.body("c-unknown", uuid.NewString(), domain.CorrectionTypeAdjustment, tr05dDr(e.cshLine, "1.00"), tr05dCr(e.recLine, "1.00"))); st != 404 {
		t.Fatalf("unknown journal: %d %v", st, b)
	}
	other := e.body("c-other-tenant", e.journal, domain.CorrectionTypeAdjustment, tr05dDr(e.cshLine, "1.00"), tr05dCr(e.recLine, "1.00"))
	if st, b := e.call("POST", "/v1/postings/events", uuid.NewString(), "treasury-svc", other); st != 404 {
		t.Fatalf("another tenant's journal: %d %v", st, b)
	}
	if st, _ := e.call("GET", "/v1/journals/"+e.journal+"/corrections", uuid.NewString(), "auditor", nil); st != 404 {
		t.Fatalf("another tenant reads no corrections: %d", st)
	}
	for name, lines := range map[string][]tr05dLine{
		"same side":        {tr05dCr(e.cshLine, "5.00"), tr05dDr(e.recLine, "5.00")},
		"unbalanced":       {tr05dDr(e.cshLine, "5.00"), tr05dCr(e.recLine, "4.00")},
		"unknown line":     {tr05dDr(uuid.NewString(), "5.00"), tr05dCr(e.recLine, "5.00")},
		"another journal":  {tr05dDr(vCsh, "5.00"), tr05dCr(e.recLine, "5.00")},
		"nothing reversed": {{"mapping_key": "CASH", "debit_amount": "5.00"}, {"mapping_key": "IC_RECEIVABLE", "credit_amount": "5.00"}},
	} {
		if st, b := e.correct(e.body("c-"+name, e.journal, domain.CorrectionTypeAdjustment, lines...)); st != 422 || b["error"] != "invalid_correction_line" {
			t.Fatalf("%s: %d %v", name, st, b)
		}
	}
	// The account restrictions apply to a correction's lines as to any posting: a fee moved to a restricted control
	// account is refused before anything is recorded.
	if st, b := e.call("PUT", "/v1/account-applicability/6800", e.tenant, "chart-admin", map[string]any{"control_type": "CLEARING"}); st != 200 {
		t.Fatalf("restrict 6800: %d %v", st, b)
	}
	if st, b := e.correct(e.body("c-restricted", e.journal, domain.CorrectionTypeAdjustment, tr05dDr(e.cshLine, "1.00"),
		tr05dLine{"corrects_line_id": e.cshLine, "mapping_key": "TREASURY_TRANSFER_RETURN_FEE", "debit_amount": "1.00"}, tr05dCr(e.recLine, "2.00"))); st < 400 || st >= 500 {
		t.Fatalf("restricted fee account: %d %v", st, b)
	}
	if n := e.count(t, `SELECT count(*) FROM posting_executions WHERE source_event_id = 'c-restricted'`); n != 0 {
		t.Fatalf("a refused correction leaves no execution: %d", n)
	}
	date := e.body("c-early", e.journal, domain.CorrectionTypeAdjustment, tr05dDr(e.cshLine, "1.00"), tr05dCr(e.recLine, "1.00"))
	date["document_date"], date["posting_date"] = "2026-03-01", "2026-03-01"
	if st, b := e.correct(date); st != 422 || b["error"] != "correction_date_before_original" {
		t.Fatalf("dated before the original: %d %v", st, b)
	}
	ccy := e.body("c-ccy", e.journal, domain.CorrectionTypeAdjustment, tr05dDr(e.cshLine, "1.00"), tr05dCr(e.recLine, "1.00"))
	ccy["transaction_currency"] = "USD"
	if st, b := e.correct(ccy); st != 422 || b["error"] != "correction_scope_mismatch" {
		t.Fatalf("another currency: %d %v", st, b)
	}

	// A closed period is refused by the close gate before anything is recorded (Q11: an automated correction is never
	// posted into a closed period).
	e.periods.set("2026-03", "CLOSED")
	if st, b := e.correct(e.body("c-closed", e.journal, domain.CorrectionTypeAdjustment, tr05dDr(e.cshLine, "1.00"), tr05dCr(e.recLine, "1.00"))); st < 400 {
		t.Fatalf("closed period: %d %v", st, b)
	}
	e.periods.set("2026-03", "")
	// A period sealed in the ledger is refused inside the posting transaction: the execution records the failure and
	// no correction exists.
	if err := e.exec(`INSERT INTO period_seals (tenant_id, legal_entity_id, fiscal_period, status, watermark, sealed_by, sealed_at) VALUES ($1::uuid, $2::uuid, '2026-03', 'SEALED', 0, 'closer-1', now())`, e.tenant, e.entity); err != nil {
		t.Fatal(err)
	}
	if st, b := e.correct(e.body("c-sealed", e.journal, domain.CorrectionTypeAdjustment, tr05dDr(e.cshLine, "1.00"), tr05dCr(e.recLine, "1.00"))); st < 400 {
		t.Fatalf("sealed period: %d %v", st, b)
	}
	if got := e.scalar(t, `SELECT status FROM posting_executions WHERE source_event_id = 'c-sealed'`); got != "FAILED" {
		t.Fatalf("sealed: execution %s", got)
	}
	if n := e.count(t, `SELECT count(*) FROM journal_corrections WHERE tenant_id = $1`, e.tenant); n != 0 {
		t.Fatalf("no refused correction was written: %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM journal_headers WHERE tenant_id = $1 AND correction_of_journal_id IS NOT NULL`, e.tenant); n != 0 {
		t.Fatalf("no correcting journal was written: %d", n)
	}
}

// Many corrections of the same journal at once consume exactly what there is: the original is locked while each plans.
func TestTR05dConcurrentCorrectionsNeverOverCorrect(t *testing.T) {
	e := tr05dSetup(t)
	var wg sync.WaitGroup
	codes := make([]int, 10)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i], _ = e.correct(e.body("race-"+uuid.NewString(), e.journal, domain.CorrectionTypeAdjustment, tr05dDr(e.cshLine, "200.00"), tr05dCr(e.recLine, "200.00")))
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, c := range codes {
		switch c {
		case 201:
			ok++
		case 409:
		default:
			t.Fatalf("unexpected answer: %v", codes)
		}
	}
	if ok != 5 {
		t.Fatalf("exactly five 200s fit in 1000: %v", codes)
	}
	if got := e.scalar(t, `SELECT sum(amount)::numeric(18,2)::text FROM journal_correction_allocations WHERE original_line_id = $1`, e.cshLine); got != "1000.00" {
		t.Fatalf("cash line corrected by %s", got)
	}
}

// The database refuses what the service would never write, as the application role: allocations that do not reverse
// their line, over-correction, edits of the record, an exact reversal that is not first, and reversing a corrected
// journal whole.
func TestTR05dDatabaseGuards(t *testing.T) {
	e := tr05dSetup(t)
	other, _, otherCsh := e.original(t, true)
	if st, b := e.correct(e.body("db-1", e.journal, domain.CorrectionTypeAdjustment, tr05dDr(e.cshLine, "990.00"), tr05dCr(e.recLine, "990.00"))); st != 201 {
		t.Fatalf("%d %v", st, b)
	}
	// A hand-made correcting journal and its link, written as the service would but with nothing allocated yet.
	h, _ := newTestJournal(e.tenant, e.entity, domain.ApprovalStatusPosted)
	h.FiscalPeriod, h.CurrencyCode = "2026-03", "GBP"
	lines := []domain.JournalLine{
		{AccountCode: "1000", DebitAmount: domain.MustAmount("5")}, {AccountCode: "1100", CreditAmount: domain.MustAmount("5")},
		{AccountCode: "1000", DebitAmount: domain.MustAmount("50")}, {AccountCode: "1100", CreditAmount: domain.MustAmount("50")},
	}
	if _, _, err := e.pg.CreateJournal(e.ctx(), h, lines); err != nil {
		t.Fatal(err)
	}
	line := func(n int) string {
		return e.scalar(t, `SELECT journal_line_id::text FROM journal_lines WHERE journal_id = $1 AND line_number = $2`, h.JournalID, n)
	}
	dr5, cr5, dr50 := line(1), line(2), line(3)
	link := `INSERT INTO journal_corrections (correction_journal_id, tenant_id, legal_entity_id, corrects_journal_id, correction_type, correction_reason, evidence_ref, source_event_id, created_by_principal_id, created_at, accountable_actor_id)
		VALUES ($1, $2, $3, $4, $5, 'r', 'ev', $6, 'p', now(), 'p')`
	if err := e.asApp(e.tenant, link, h.JournalID, e.tenant, e.entity, e.journal, "ADJUSTMENT", "db-hand"); err != nil {
		t.Fatalf("link: %v", err)
	}
	alloc := `INSERT INTO journal_correction_allocations (correction_line_id, tenant_id, correction_journal_id, corrects_journal_id, original_line_id, currency_code, amount) VALUES ($1, $2, $3, $4, $5, $6, $7)`
	refused := func(what, contains string, err error) {
		t.Helper()
		var pg *pgconn.PgError
		if err == nil || !errors.As(err, &pg) || !strings.Contains(err.Error(), contains) {
			t.Fatalf("%s: want refusal containing %q, got %v", what, contains, err)
		}
	}
	refused("same side as the original", "does not reverse", e.asApp(e.tenant, alloc, cr5, e.tenant, h.JournalID, e.journal, e.cshLine, "GBP", "5"))
	refused("another currency", "currency", e.asApp(e.tenant, alloc, dr5, e.tenant, h.JournalID, e.journal, e.cshLine, "USD", "5"))
	refused("amount not the line's", "does not reverse", e.asApp(e.tenant, alloc, dr5, e.tenant, h.JournalID, e.journal, e.cshLine, "GBP", "4"))
	refused("line of another journal", "journal", e.asApp(e.tenant, alloc, dr5, e.tenant, h.JournalID, e.journal, otherCsh, "GBP", "5"))
	refused("link to another original", "", e.asApp(e.tenant, alloc, dr5, e.tenant, h.JournalID, other, otherCsh, "GBP", "5"))
	refused("correction line not in the correcting journal", "", e.asApp(e.tenant, alloc, e.recLine, e.tenant, h.JournalID, e.journal, e.cshLine, "GBP", "5"))
	// A line of another journal, on the right side and for the right amount, is still not the correcting journal's.
	h3, _ := newTestJournal(e.tenant, e.entity, domain.ApprovalStatusPosted)
	h3.FiscalPeriod, h3.CurrencyCode = "2026-03", "GBP"
	if _, _, err := e.pg.CreateJournal(e.ctx(), h3, []domain.JournalLine{{AccountCode: "1000", DebitAmount: domain.MustAmount("5")}, {AccountCode: "1100", CreditAmount: domain.MustAmount("5")}}); err != nil {
		t.Fatal(err)
	}
	h3Dr := e.scalar(t, `SELECT journal_line_id::text FROM journal_lines WHERE journal_id = $1 AND line_number = 1`, h3.JournalID)
	refused("line of a journal that is not the correction", "not a line of correcting journal", e.asApp(e.tenant, alloc, h3Dr, e.tenant, h.JournalID, e.journal, e.cshLine, "GBP", "5"))
	// A journal that is not posted cannot be corrected, even by a hand-made link.
	pending, _, pendingCsh := e.original(t, false)
	if err := e.asApp(e.tenant, link, h3.JournalID, e.tenant, e.entity, pending, "ADJUSTMENT", "db-pending"); err != nil {
		t.Fatalf("link to a pending journal: %v", err)
	}
	refused("original not posted", "only a FINALIZED journal", e.asApp(e.tenant, alloc, h3Dr, e.tenant, h3.JournalID, pending, pendingCsh, "GBP", "5"))
	refused("more than remains", "more than its", e.asApp(e.tenant, alloc, dr50, e.tenant, h.JournalID, e.journal, e.cshLine, "GBP", "50"))
	if err := e.asApp(e.tenant, alloc, dr5, e.tenant, h.JournalID, e.journal, e.cshLine, "GBP", "5"); err != nil {
		t.Fatalf("a valid allocation is accepted: %v", err)
	}
	if err := e.asApp(e.tenant, alloc, cr5, e.tenant, h.JournalID, e.journal, e.recLine, "GBP", "5"); err != nil {
		t.Fatalf("995 of the receivable's 1000 is within it: %v", err)
	}
	refused("cumulative over the line", "more than its", e.asApp(e.tenant, alloc, dr50, e.tenant, h.JournalID, e.journal, e.cshLine, "GBP", "50"))
	refused("allocated twice", "", e.asApp(e.tenant, alloc, dr5, e.tenant, h.JournalID, e.journal, e.cshLine, "GBP", "5"))
	for _, q := range []string{
		`UPDATE journal_corrections SET correction_reason = 'x' WHERE correction_journal_id = '` + h.JournalID + `'`,
		`DELETE FROM journal_corrections WHERE correction_journal_id = '` + h.JournalID + `'`,
		`UPDATE journal_correction_allocations SET amount = 1 WHERE correction_line_id = '` + dr5 + `'`,
		`DELETE FROM journal_correction_allocations WHERE correction_line_id = '` + dr5 + `'`,
	} {
		refused(q, "append-only", e.asApp(e.tenant, q))
	}
	// An exact reversal that is not the first correction.
	h2, _ := newTestJournal(e.tenant, e.entity, domain.ApprovalStatusPosted)
	h2.FiscalPeriod, h2.CurrencyCode = "2026-03", "GBP"
	if _, _, err := e.pg.CreateJournal(e.ctx(), h2, []domain.JournalLine{{AccountCode: "1000", DebitAmount: domain.MustAmount("1")}, {AccountCode: "1100", CreditAmount: domain.MustAmount("1")}}); err != nil {
		t.Fatal(err)
	}
	refused("exact reversal not first", "exact reversal must be the first", e.asApp(e.tenant, link, h2.JournalID, e.tenant, e.entity, e.journal, "EXACT_REVERSAL", "db-exact"))
	// A journal cannot correct itself.
	refused("self correction", "", e.asApp(e.tenant, link, e.journal, e.tenant, e.entity, e.journal, "ADJUSTMENT", "db-self"))
	// Reversing the corrected journal whole, straight in the database.
	refused("reverse a corrected journal", "", e.asApp(e.tenant, `UPDATE journal_headers SET status = 'REVERSED' WHERE journal_id = '`+e.journal+`'`))
	if got := e.scalar(t, `SELECT status FROM journal_headers WHERE journal_id = $1`, e.journal); got != "FINALIZED" {
		t.Fatalf("corrected journal: %s", got)
	}

	// Row security: another tenant sees nothing and cannot write under this tenant's id.
	stranger := uuid.NewString()
	if n := e.countAs(stranger, `SELECT count(*) FROM journal_corrections`) + e.countAs(stranger, `SELECT count(*) FROM journal_correction_allocations`); n != 0 {
		t.Fatalf("another tenant sees %d rows", n)
	}
	refused("write under another tenant", "", e.asApp(stranger, link, h2.JournalID, e.tenant, e.entity, e.journal, "ADJUSTMENT", "db-stranger"))
}

// The down migration refuses while corrections exist, and runs down and up cleanly when none do.
func TestTR05dMigrationRollback(t *testing.T) {
	_, filename, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(filename), "..", "..", "deployments", "migrations")
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	down, up := read("000044_journal_corrections.down.sql"), read("000044_journal_corrections.up.sql")

	e := tr05dSetup(t)
	if st, b := e.correct(e.body("mig-1", e.journal, domain.CorrectionTypeAdjustment, tr05dDr(e.cshLine, "1.00"), tr05dCr(e.recLine, "1.00"))); st != 201 {
		t.Fatalf("%d %v", st, b)
	}
	ctx := context.Background()
	if _, err := e.admin.Exec(ctx, down); err == nil || !strings.Contains(err.Error(), "cannot roll back 000044") {
		t.Fatalf("down with corrections recorded: %v", err)
	}

	// A database with no correction rolls back and forward.
	fresh := openTestPool(t)
	if _, err := fresh.Exec(ctx, down); err != nil {
		t.Fatalf("down without corrections: %v", err)
	}
	var n int
	if err := fresh.QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE tablename IN ('journal_corrections','journal_correction_allocations')`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("down left %d tables (%v)", n, err)
	}
	if err := fresh.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname = 'trg_guard_reversal_of_corrected_journal'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("down left the reversal guard (%d, %v)", n, err)
	}
	if _, err := fresh.Exec(ctx, up); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if err := fresh.QueryRow(ctx, `SELECT count(*) FROM pg_tables WHERE tablename IN ('journal_corrections','journal_correction_allocations')`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("up created %d tables (%v)", n, err)
	}
}

// The store, called directly: the planner sees what earlier corrections already took, a repeated source returns the
// earlier correcting journal without writing, and a planner that ignores earlier corrections is still stopped by the
// database, reported as the refusal it is.
func TestTR05dStoreReplanAndReplay(t *testing.T) {
	e := tr05dSetup(t)
	post := func(src string, plan domain.CorrectionPlanner) (string, bool, error) {
		reason := "transfer returned"
		h := &domain.JournalHeader{JournalID: uuid.NewString(), TenantID: e.tenant, LegalEntityID: e.entity, FiscalPeriod: "2026-03",
			Status: domain.JournalStatusFinalized, JournalType: domain.JournalTypeAdjustment, CurrencyCode: "GBP",
			TransactionDate: domain.NewDate(2026, 3, 15), PostingDate: domain.NewDate(2026, 3, 15), CreatedByPrincipalID: "treasury-svc",
			CorrelationID: "posting-correction:" + src, CorrectionOfJournalID: &e.journal, ReversalReason: &reason,
			ApprovalStatus: domain.ApprovalStatusPosted}
		return e.pg.PostCorrectionJournal(e.ctx(), e.tenant, h, &domain.JournalCorrection{CorrectsJournalID: e.journal,
			CorrectionType: domain.CorrectionTypeAdjustment, CorrectionReason: reason, EvidenceRef: "ev-" + src, SourceEventID: src,
			CreatedByPrincipalID: "treasury-svc", AccountableActorID: "treasury-svc"}, plan)
	}
	var seen map[string]domain.Amount
	planner := func(amount string) domain.CorrectionPlanner {
		return func(orig *domain.JournalHeader, lines []domain.JournalLine, corrected map[string]domain.Amount) ([]domain.JournalLine, []domain.CorrectionAllocation, error) {
			seen = corrected
			return domain.PlanCorrection(orig, lines, corrected, e.entity, "GBP", domain.NewDate(2026, 3, 15),
				&domain.PostingCorrection{CorrectionType: domain.CorrectionTypeAdjustment},
				[]domain.CorrectionLine{{CorrectsLineID: e.cshLine, DebitAmount: domain.MustAmount(amount)}, {CorrectsLineID: e.recLine, CreditAmount: domain.MustAmount(amount)}})
		}
	}
	first, created, err := post("store-1", planner("700"))
	if err != nil || !created {
		t.Fatalf("first: %v %v", created, err)
	}
	again, created, err := post("store-1", planner("700"))
	if err != nil || created || again != first {
		t.Fatalf("a repeated source returns the earlier correction unwritten: %s %v %v (first %s)", again, created, err, first)
	}
	if _, _, err := post("store-2", planner("300.01")); !errors.Is(err, domain.ErrCorrectionExceedsResidual) {
		t.Fatalf("over what remains: %v", err)
	}
	if seen[e.cshLine].String() != "700" || seen[e.recLine].String() != "700" {
		t.Fatalf("the planner is given what earlier corrections took: %v", seen)
	}
	// A planner that ignores what was already corrected: the database refuses, and the refusal is reported as such.
	blind := func(orig *domain.JournalHeader, lines []domain.JournalLine, _ map[string]domain.Amount) ([]domain.JournalLine, []domain.CorrectionAllocation, error) {
		return planner("300.01")(orig, lines, nil)
	}
	if _, _, err := post("store-3", blind); !errors.Is(err, domain.ErrCorrectionExceedsResidual) {
		t.Fatalf("the database backstop: %v", err)
	}
	if n := e.count(t, `SELECT count(*) FROM journal_corrections WHERE corrects_journal_id = $1`, e.journal); n != 1 {
		t.Fatalf("only the first correction exists: %d", n)
	}
}
