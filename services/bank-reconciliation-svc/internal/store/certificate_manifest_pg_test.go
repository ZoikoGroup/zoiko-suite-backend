//go:build integration

package store_test

// BR-17e (migration 000031): a certificate carries the evidence it was issued on, and a certification's inputs
// have one total order. Tested as: the real CertifyRun's manifest reproduces every stored certificate field
// from the manifest alone; the manifest stays true after the world moves on (a later run clears the item it
// counted, its run is superseded, a line is unmatched); the manifest is immutable and tamper-evident as the
// runtime role; a certificate cannot commit without it; the evidence sequence and the database clock cannot be
// supplied by a caller; and the migration (mutation check, rollback, re-apply).

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/store"
)

type manifestDoc map[string]any

func parseManifest(t *testing.T, text string) manifestDoc {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var v map[string]any
	require.NoError(t, dec.Decode(&v))
	return v
}

func (m manifestDoc) obj(k string) map[string]any { return m[k].(map[string]any) }
func (m manifestDoc) arr(k string) []any          { return m[k].([]any) }

func rat(t *testing.T, s string) *big.Rat {
	t.Helper()
	r, ok := new(big.Rat).SetString(s)
	require.True(t, ok, "not a decimal: %q", s)
	return r
}

type certRow struct {
	ID, Result, Currency, Closing, Book, ApprAmt, OpenAmt, Unexpl, PopID, RunID string
	Matched, ApprCnt, OpenCnt                                                   int
	Cutoff                                                                      int64
	At                                                                          time.Time
}

func readCertificate(t *testing.T, runID string) certRow {
	t.Helper()
	var c certRow
	require.NoError(t, testPool.QueryRow(context.Background(), `
		SELECT certificate_id::text, matched_line_count, approved_reconciling_item_count, approved_reconciling_item_amount::text,
		       balance_result, balance_currency, statement_closing_balance::text, book_balance::text,
		       open_reconciling_item_count, open_reconciling_item_amount::text, unexplained_difference::text,
		       population_id::text, run_id::text, evidence_cutoff_seq, certified_at
		FROM reconciliation_certificates WHERE run_id = $1`, runID).
		Scan(&c.ID, &c.Matched, &c.ApprCnt, &c.ApprAmt, &c.Result, &c.Currency, &c.Closing, &c.Book, &c.OpenCnt, &c.OpenAmt, &c.Unexpl, &c.PopID, &c.RunID, &c.Cutoff, &c.At))
	return c
}

// requireReproduces rebuilds every stored certificate field from the manifest alone.
func requireReproduces(t *testing.T, c certRow, m manifestDoc) {
	t.Helper()
	cert := m.obj("certificate")
	require.Equal(t, c.ID, cert["certificate_id"])
	require.Equal(t, c.RunID, cert["run_id"])
	require.Equal(t, c.PopID, cert["population_id"])
	require.Equal(t, c.At.UTC().Format("2006-01-02T15:04:05.000000Z"), cert["certified_at"], "certified_at is the database clock's")
	require.Equal(t, json.Number(big.NewInt(c.Cutoff).String()), cert["evidence_cutoff_seq"])

	require.Equal(t, c.Matched, len(m.arr("matched_line_ids")), "matched_line_count")

	var apprCnt int
	appr := new(big.Rat)
	for _, e := range m.arr("book") {
		b := e.(map[string]any)
		if b["state"] == "APPROVED_ITEM" {
			apprCnt++
			appr.Add(appr, rat(t, b["amount"].(string)))
		}
	}
	require.Equal(t, c.ApprCnt, apprCnt, "approved_reconciling_item_count")
	require.Zero(t, appr.Cmp(rat(t, c.ApprAmt)), "approved_reconciling_item_amount %s vs %s", appr.FloatString(4), c.ApprAmt)

	open := new(big.Rat)
	for _, e := range m.arr("items") {
		open.Add(open, rat(t, e.(map[string]any)["amount"].(string)))
	}
	require.Equal(t, c.OpenCnt, len(m.arr("items")), "open_reconciling_item_count")
	require.Zero(t, open.Cmp(rat(t, c.OpenAmt)), "open_reconciling_item_amount")

	bal := m.obj("balance")
	require.Equal(t, c.Result, bal["result"])
	require.Equal(t, c.Currency, bal["currency"])
	require.Zero(t, rat(t, bal["statement_closing_balance"].(string)).Cmp(rat(t, c.Closing)))
	require.Zero(t, rat(t, bal["book_balance"].(string)).Cmp(rat(t, c.Book)))
	diff := new(big.Rat).Sub(rat(t, bal["statement_closing_balance"].(string)), rat(t, bal["book_balance"].(string)))
	diff.Add(diff, open)
	require.Zero(t, diff.Cmp(rat(t, c.Unexpl)), "unexplained_difference is derivable from the manifest's own figures")
}

func certifyWithApprovedCheque(t *testing.T) (*scenario, domain.BookItem, *domain.ReconcilingItem) {
	t.Helper()
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)
	item, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)
	_, err = sc.decide(t, item.ReconcilingItemID, "controller-1", true)
	require.NoError(t, err)
	require.NoError(t, sc.certify())
	return sc, cheque, item
}

// ── 1. the manifest of a real certification ──────────────────────────────────

func TestManifest_CertifyWritesAVerifiableManifestThatReproducesTheCertificate(t *testing.T) {
	ctx := context.Background()
	sc, cheque, item := certifyWithApprovedCheque(t)
	c := readCertificate(t, sc.run.RunID)

	m, err := testStore.GetCertificateManifest(ctx, sc.tenantID, sc.run.RunID)
	require.NoError(t, err)
	require.Equal(t, 2, m.SchemaVersion)
	require.Equal(t, c.ID, m.CertificateID)
	require.NotNil(t, m.EvidenceCutoffSeq)
	require.Equal(t, c.Cutoff, *m.EvidenceCutoffSeq)

	sum := sha256.Sum256([]byte(m.ManifestText))
	require.Equal(t, hex.EncodeToString(sum[:]), m.ManifestSHA256, "the digest is SHA-256 over the stored text")

	doc := parseManifest(t, m.ManifestText)
	canon, err := store.CanonicalJSONForTest(map[string]any(doc))
	require.NoError(t, err)
	require.Equal(t, m.ManifestText, string(canon), "the stored text is canonical (RFC 8785): parsing and re-serialising changes nothing")
	require.False(t, bytes.ContainsAny([]byte(m.ManifestText), "\n\t"), "and has no insignificant whitespace")

	requireReproduces(t, c, doc)

	t.Run("it records what the certificate relied on", func(t *testing.T) {
		require.Equal(t, json.Number("2"), doc["schema_version"])
		require.Regexp(t, hex64, doc.obj("protected_fingerprint")["digest"], "the fingerprint the certification was bound to (BR-13 D1)")
		require.Len(t, doc.arr("items"), 1, "the carried approved item")
		got := doc.arr("items")[0].(map[string]any)
		require.Equal(t, item.ReconcilingItemID, got["id"])
		require.Equal(t, "APPROVED", got["status"])
		require.NotNil(t, got["decided_seq"], "stamped by the evidence sequence")
		var cheques int
		for _, e := range doc.arr("book") {
			if b := e.(map[string]any); b["journal_id"] == cheque.JournalID {
				cheques++
				require.Equal(t, "APPROVED_ITEM", b["state"])
				require.Equal(t, item.ReconcilingItemID, b["item_id"])
			}
		}
		require.Equal(t, 1, cheques)
		require.NotEmpty(t, doc.arr("groups"))
		require.NotNil(t, doc.obj("policy")["max_unmatched_pct"], "the policy it was judged against")
		require.Contains(t, doc.obj("certification")["preparers"], "creator-1", "and who prepared it")
		pop := doc.obj("population")
		require.NotEmpty(t, pop["bank"].(map[string]any)["population_hash"])
		require.NotEmpty(t, pop["book"].(map[string]any)["population_hash"])
	})
	t.Run("money is a decimal string, never a number", func(t *testing.T) {
		require.IsType(t, "", doc.obj("balance")["statement_closing_balance"])
		require.IsType(t, "", doc.obj("policy")["max_unresolved_amount"])
	})
	t.Run("a run that was never certified has no manifest", func(t *testing.T) {
		_, err := testStore.GetCertificateManifest(ctx, sc.tenantID, uuid.NewString())
		require.ErrorIs(t, err, domain.ErrCertificateManifestNotFound)
	})
	t.Run("another tenant can't read it", func(t *testing.T) {
		_, err := testStore.GetCertificateManifest(ctx, newTenant(), sc.run.RunID)
		require.ErrorIs(t, err, domain.ErrCertificateManifestNotFound)
	})
}

// What the certificate said stays what the manifest says, whatever happens to the live rows afterwards.
func TestManifest_StaysTrueAfterTheWorldMovesOn(t *testing.T) {
	ctx := context.Background()
	sc, cheque, item := certifyWithApprovedCheque(t)
	before, err := testStore.GetCertificateManifest(ctx, sc.tenantID, sc.run.RunID)
	require.NoError(t, err)
	c := readCertificate(t, sc.run.RunID)

	// A later day clears the item the certificate counted.
	next := sc.nextDay(t, "2026-12-02")
	presented := lineIn("EUR", "-300")
	_, _, err = testStore.FreezePopulation(ctx, next.tenantID, next.run.RunID, "freezer-1", newCorr(),
		withGL(book(), next.date, "EUR", "13500"), bnk03Bank("EUR", "13800", presented))
	require.NoError(t, err)
	require.NoError(t, testStore.MatchStatementLine(next.ctx, next.tenantID, presented.LineID, cheque.JournalID, "matcher-1"))
	require.NoError(t, next.certify())
	var status string
	var clearedSeq *int64
	require.NoError(t, testPool.QueryRow(ctx, `SELECT status, cleared_seq FROM reconciling_items WHERE reconciling_item_id = $1`, item.ReconcilingItemID).Scan(&status, &clearedSeq))
	require.Equal(t, "CLEARED", status, "the live item moved on")
	require.NotNil(t, clearedSeq)

	// The later day's own manifest names the item it cleared.
	nextM, err := testStore.GetCertificateManifest(ctx, next.tenantID, next.run.RunID)
	require.NoError(t, err)
	require.Contains(t, nextM.ManifestText, item.ReconcilingItemID)
	require.Contains(t, nextM.ManifestText, `"cleared_by_this_run":[{`)

	// The certified day's run is superseded and one of its lines unmatched.
	_, err = testStore.SupersedeRun(ctx, sc.tenantID, sc.run.RunID, "reperformer-1", newCorr())
	require.NoError(t, err)
	var line string
	require.NoError(t, testPool.QueryRow(ctx, `SELECT statement_line_id::text FROM statement_lines WHERE tenant_id = $1 AND status = 'MATCHED' AND statement_date = $2::date LIMIT 1`, sc.tenantID, sc.date).Scan(&line))
	require.NoError(t, testStore.UnmatchWithReason(ctx, sc.tenantID, line, "late correction", "unmatcher-1"))

	after, err := testStore.GetCertificateManifest(ctx, sc.tenantID, sc.run.RunID)
	require.NoError(t, err)
	require.Equal(t, before.ManifestText, after.ManifestText, "not a byte changed")
	require.Equal(t, before.ManifestSHA256, after.ManifestSHA256)
	requireReproduces(t, c, parseManifest(t, after.ManifestText))
	var doc = parseManifest(t, after.ManifestText)
	require.Equal(t, "APPROVED", doc.arr("items")[0].(map[string]any)["status"], "it still says the item was open when it counted it")
}

// ── 2. immutability and tamper evidence, as the runtime role ─────────────────

func TestManifest_ImmutableAndTamperEvidentAsTheRuntimeRole(t *testing.T) {
	ctx := context.Background()
	sc, _, _ := certifyWithApprovedCheque(t)
	c := readCertificate(t, sc.run.RunID)
	refused := func(name, fragment string, fn func(tx pgx.Tx) error) {
		t.Run(name, func(t *testing.T) {
			err := asApp(t, sc.tenantID, fn)
			require.Error(t, err)
			require.Contains(t, err.Error(), fragment)
		})
	}
	refused("UPDATE", "append-only", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE reconciliation_certificate_manifests SET schema_version = schema_version WHERE certificate_id = $1`, c.ID)
		return err
	})
	refused("DELETE", "append-only", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM reconciliation_certificate_manifests WHERE certificate_id = $1`, c.ID)
		return err
	})

	sha := func(s string) string { x := sha256.Sum256([]byte(s)); return hex.EncodeToString(x[:]) }
	good := `{"schema_version":1}`
	takeLocks := func(tx pgx.Tx, tenant, acct, date string) error {
		_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(bankrec_account_key($1::uuid, $2::uuid)), pg_advisory_xact_lock(bankrec_account_day_key($1::uuid, $2::uuid, $3::date))`, tenant, acct, date)
		return err
	}
	refused("a second manifest for the same certificate", "duplicate key", func(tx pgx.Tx) error {
		if err := takeLocks(tx, sc.tenantID, sc.acctID, sc.date); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO reconciliation_certificate_manifests (certificate_id, tenant_id, run_id, bank_account_id, statement_date,
			schema_version, manifest_text, manifest_sha256) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::date, 1, $6, $7)`,
			c.ID, sc.tenantID, sc.run.RunID, sc.acctID, sc.date, good, sha(good))
		return err
	})

	// A certificate that has no manifest yet, in a RUNNING run, written under the locks in the same transaction.
	g := newPopulated(t, "RUNNING")
	bad := func(name, fragment, text, digest string, version int, run string) {
		t.Run(name, func(t *testing.T) {
			err := asApp(t, g.tenant, func(tx pgx.Tx) error {
				if err := takeLocks(tx, g.tenant, g.acct, g.date); err != nil {
					return err
				}
				if err := g.insertCertificate(ctx, tx, true); err != nil {
					return err
				}
				var certID string
				if err := tx.QueryRow(ctx, `SELECT certificate_id::text FROM reconciliation_certificates WHERE run_id = $1`, g.run).Scan(&certID); err != nil {
					return err
				}
				_, err := tx.Exec(ctx, `INSERT INTO reconciliation_certificate_manifests (certificate_id, tenant_id, run_id, bank_account_id, statement_date,
					schema_version, manifest_text, manifest_sha256) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::date, $6, $7, $8)`,
					certID, g.tenant, run, g.acct, g.date, version, text, digest)
				return err
			})
			require.Error(t, err)
			require.Contains(t, err.Error(), fragment)
		})
	}
	bad("a digest that doesn't match the text", "manifest_sha256_matches", good, sha("something else"), 1, g.run)
	bad("a digest of the wrong shape", "manifest_sha256_format", good, "ABC", 1, g.run)
	bad("text that is not a JSON object", "manifest_is_an_object", `[1]`, sha(`[1]`), 1, g.run)
	bad("a schema version that disagrees with the text", "manifest_is_an_object", good, sha(good), 2, g.run)
	bad("a manifest of another run than its certificate's", "evidence_insert_guard", good, sha(good), 1, uuid.NewString())
}

// ── 3. a certificate cannot commit without its manifest ──────────────────────

// commitCertificate writes a certificate (and, if withManifest, a minimal manifest) in a real transaction as the
// runtime role and COMMITS, so the deferred constraint runs.
func commitCertificate(t *testing.T, g *guardRun, withManifest bool) error {
	t.Helper()
	ctx := context.Background()
	tx, err := appRole(t).Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, g.tenant)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(bankrec_account_key($1::uuid, $2::uuid)), pg_advisory_xact_lock(bankrec_account_day_key($1::uuid, $2::uuid, $3::date))`, g.tenant, g.acct, g.date)
	require.NoError(t, err)
	require.NoError(t, g.insertCertificate(ctx, tx, true))
	if withManifest {
		var certID string
		require.NoError(t, tx.QueryRow(ctx, `SELECT certificate_id::text FROM reconciliation_certificates WHERE run_id = $1`, g.run).Scan(&certID))
		text := `{"schema_version":1}`
		sum := sha256.Sum256([]byte(text))
		_, err = tx.Exec(ctx, `INSERT INTO reconciliation_certificate_manifests (certificate_id, tenant_id, run_id, bank_account_id, statement_date, schema_version, manifest_text, manifest_sha256)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::date, 1, $6, $7)`, certID, g.tenant, g.run, g.acct, g.date, text, hex.EncodeToString(sum[:]))
		require.NoError(t, err)
	}
	return tx.Commit(ctx)
}

func TestManifest_ACertificateCannotCommitWithoutIt(t *testing.T) {
	ctx := context.Background()
	t.Run("without a manifest the commit fails", func(t *testing.T) {
		g := newPopulated(t, "RUNNING")
		err := commitCertificate(t, g, false)
		requireInsertGuard(t, err, "no manifest")
		require.Contains(t, err.Error(), "certificate_manifest_required")
		var n int
		require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM reconciliation_certificates WHERE run_id = $1`, g.run).Scan(&n))
		require.Zero(t, n, "and nothing was stored")
	})
	t.Run("with its manifest it commits", func(t *testing.T) {
		g := newPopulated(t, "RUNNING")
		require.NoError(t, commitCertificate(t, g, true))
	})
	t.Run("mutation check: without the deferred trigger a bare certificate commits", func(t *testing.T) {
		up := readMigrationFile(t, "000031_certificate_manifests.up.sql")
		t.Cleanup(func() { _, _ = testPool.Exec(ctx, up) })
		_, err := testPool.Exec(ctx, `DROP TRIGGER trg_certificate_requires_manifest ON reconciliation_certificates`)
		require.NoError(t, err)
		g := newPopulated(t, "RUNNING")
		require.NoError(t, commitCertificate(t, g, false), "that trigger is what refuses it")

		// That bare certificate is now committed, so the manifest guard's own lock rule can be shown: a
		// manifest for it is refused from a transaction that does not hold the exclusive locks, and accepted
		// from one that does.
		var certID string
		require.NoError(t, testPool.QueryRow(ctx, `SELECT certificate_id::text FROM reconciliation_certificates WHERE run_id = $1`, g.run).Scan(&certID))
		text := `{"schema_version":1}`
		sum := sha256.Sum256([]byte(text))
		put := func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO reconciliation_certificate_manifests (certificate_id, tenant_id, run_id, bank_account_id, statement_date, schema_version, manifest_text, manifest_sha256)
				VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::date, 1, $6, $7)`, certID, g.tenant, g.run, g.acct, g.date, text, hex.EncodeToString(sum[:]))
			return err
		}
		err = asApp(t, g.tenant, put)
		requireInsertGuard(t, err, "a manifest without the locks")
		require.Contains(t, err.Error(), "exclusive account and account-day locks")
		require.NoError(t, asApp(t, g.tenant, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(bankrec_account_key($1::uuid, $2::uuid)), pg_advisory_xact_lock(bankrec_account_day_key($1::uuid, $2::uuid, $3::date))`, g.tenant, g.acct, g.date); err != nil {
				return err
			}
			return put(tx)
		}), "and with them")
	})
	t.Run("a legacy certificate (no run) needs no manifest", func(t *testing.T) {
		g := newRunOnly(t, "DRAFT")
		tx, err := appRole(t).Begin(ctx)
		require.NoError(t, err)
		defer tx.Rollback(ctx)
		_, err = tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, g.tenant)
		require.NoError(t, err)
		require.NoError(t, g.insertCertificate(ctx, tx, false))
		require.NoError(t, tx.Commit(ctx))
	})
}

// ── 4. the evidence sequence and the database clock ──────────────────────────

func TestEvidenceSequence_StampsEveryDecisionInOneTotalOrder(t *testing.T) {
	ctx := context.Background()
	e := newEFX(t, confirmAndProposeRules)

	var stamps []int64
	seq := func(sql string, args ...any) int64 {
		var v *int64
		require.NoError(t, testPool.QueryRow(ctx, sql, args...).Scan(&v))
		require.NotNil(t, v, sql)
		stamps = append(stamps, *v)
		return *v
	}

	// A rule-confirmed group is born CONFIRMED and stamped at birth.
	g1, _, err := e.record(e.exactReceipt())
	require.NoError(t, err)
	seq(`SELECT decided_seq FROM bank_match_groups WHERE match_group_id = $1`, g1.MatchGroupID)
	// A proposal confirmed by a human is stamped at the decision, later than the birth of g1.
	g2 := e.proposed(t, e.payment, e.j2, "-1200")
	var none *int64
	require.NoError(t, testPool.QueryRow(ctx, `SELECT decided_seq FROM bank_match_groups WHERE match_group_id = $1`, g2.MatchGroupID).Scan(&none))
	require.Nil(t, none, "a proposal has no decision yet")
	_, err = e.st.ConfirmMatchGroup(e.ctx, e.tenant, g2.MatchGroupID, "checker-1")
	require.NoError(t, err)
	seq(`SELECT decided_seq FROM bank_match_groups WHERE match_group_id = $1`, g2.MatchGroupID)
	// A reversal is stamped separately.
	_, err = e.st.ReverseMatchGroup(e.ctx, e.tenant, g2.MatchGroupID, "reverser-1", "wrong")
	require.NoError(t, err)
	seq(`SELECT reversed_seq FROM bank_match_groups WHERE match_group_id = $1`, g2.MatchGroupID)

	// Items: approval, then clearing by a later run (the scenario of TestManifest_StaysTrue...).
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)
	item, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)
	var pending *int64
	require.NoError(t, testPool.QueryRow(ctx, `SELECT decided_seq FROM reconciling_items WHERE reconciling_item_id = $1`, item.ReconcilingItemID).Scan(&pending))
	require.Nil(t, pending)
	_, err = sc.decide(t, item.ReconcilingItemID, "controller-1", true)
	require.NoError(t, err)
	seq(`SELECT decided_seq FROM reconciling_items WHERE reconciling_item_id = $1`, item.ReconcilingItemID)
	require.NoError(t, sc.certify())
	cutoff := readCertificate(t, sc.run.RunID).Cutoff
	stamps = append(stamps, cutoff)
	next := sc.nextDay(t, "2026-12-02")
	presented := lineIn("EUR", "-300")
	_, _, err = testStore.FreezePopulation(ctx, next.tenantID, next.run.RunID, "freezer-1", newCorr(), withGL(book(), next.date, "EUR", "13500"), bnk03Bank("EUR", "13800", presented))
	require.NoError(t, err)
	require.NoError(t, testStore.MatchStatementLine(next.ctx, next.tenantID, presented.LineID, cheque.JournalID, "matcher-1"))
	require.NoError(t, next.certify())
	seq(`SELECT cleared_seq FROM reconciling_items WHERE reconciling_item_id = $1`, item.ReconcilingItemID)

	for i := 1; i < len(stamps); i++ {
		require.Greater(t, stamps[i], stamps[i-1], "stamp %d must come after stamp %d: %v", i, i-1, stamps)
	}
}

func TestEvidenceSequence_AndTheClockCannotBeSuppliedByACaller(t *testing.T) {
	ctx := context.Background()
	sc := newScenario(t, 0, "0", "0")
	cheque := sc.withCheque(t)
	item, _, err := sc.declare(t, cheque.RecordID, domain.ReconcilingCategoryOutstandingPayment, "2026-12-03", "preparer-1")
	require.NoError(t, err)

	t.Run("an item decision", func(t *testing.T) {
		var seq int64
		var at time.Time
		require.NoError(t, asApp(t, sc.tenantID, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `UPDATE reconciling_items SET status = 'APPROVED', decided_by_principal_id = 'controller-1', decided_at = '2000-01-01T00:00:00Z',
				decided_seq = 0, cleared_seq = 7, version = version + 1 WHERE reconciling_item_id = $1 RETURNING decided_seq, decided_at`, item.ReconcilingItemID).Scan(&seq, &at); err != nil {
				return err
			}
			var cleared *int64
			if err := tx.QueryRow(ctx, `SELECT cleared_seq FROM reconciling_items WHERE reconciling_item_id = $1`, item.ReconcilingItemID).Scan(&cleared); err != nil {
				return err
			}
			require.Nil(t, cleared, "a forged cleared_seq is discarded")
			return nil
		}))
		require.Greater(t, seq, int64(0), "the forged 0 is replaced by the sequence")
		require.WithinDuration(t, time.Now(), at, time.Minute, "the forged 2000-01-01 is replaced by the database clock")
	})
	t.Run("a certificate", func(t *testing.T) {
		g := newPopulated(t, "RUNNING")
		var seq int64
		var at time.Time
		require.NoError(t, asApp(t, g.tenant, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(bankrec_account_key($1::uuid, $2::uuid)), pg_advisory_xact_lock(bankrec_account_day_key($1::uuid, $2::uuid, $3::date))`, g.tenant, g.acct, g.date); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `INSERT INTO reconciliation_certificates (certificate_id, tenant_id, legal_entity_id, bank_account_id, statement_date,
				matched_line_count, certified_by_principal_id, certified_at, correlation_id, run_id, population_id, population_version,
				approved_reconciling_item_count, approved_reconciling_item_amount, balance_result, balance_currency, statement_closing_balance, book_balance,
				open_reconciling_item_count, open_reconciling_item_amount, unexplained_difference, evidence_cutoff_seq)
				VALUES (gen_random_uuid(), $1,$2,$3,$4::date,0,'certifier-1','2000-01-01T00:00:00Z','c',$5,$6,1,0,0,'PASS','EUR',0,0,0,0,0, 1)
				RETURNING evidence_cutoff_seq, certified_at`, g.tenant, g.entity, g.acct, g.date, g.run, g.pop).Scan(&seq, &at)
		}), "(the deferred manifest check never runs: asApp rolls back)")
		require.Greater(t, seq, int64(1), "a forged cutoff of 1 is replaced")
		require.WithinDuration(t, time.Now(), at, time.Minute)
	})
}

// ── 5. the migration ─────────────────────────────────────────────────────────

// The rollback keeps the evidence (ZS-QA-001 §18, ZS-CONTROL-001 inv 13): the manifests stay, append-only, under a
// retained name; the sequence columns stay; only behaviour is removed. Applying the migration again restores them.
func TestManifestMigration_RollbackKeepsTheEvidenceAndReapplyRestoresIt(t *testing.T) {
	ctx := context.Background()
	up, down := readMigrationFile(t, "000031_certificate_manifests.up.sql"), readMigrationFile(t, "000031_certificate_manifests.down.sql")
	// Recreating the sequence loses its grants; production restores them with ALTER DEFAULT PRIVILEGES
	// (create-app-roles.sh), the test role of this package needs the same. The down keeps the sequence, so this is
	// belt and braces.
	regrant := func() {
		_, err := testPool.Exec(ctx, `DO $do$ BEGIN IF EXISTS (SELECT FROM pg_roles WHERE rolname = 'bankrec_evidence_app') THEN
			GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO bankrec_evidence_app; END IF; END $do$`)
		require.NoError(t, err)
	}
	t.Cleanup(func() { _, _ = testPool.Exec(ctx, up); regrant() })
	exists := func(name string) (b bool) {
		require.NoError(t, testPool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, name).Scan(&b))
		return
	}
	count := func(q string) (n int) {
		require.NoError(t, testPool.QueryRow(ctx, q).Scan(&n))
		return
	}
	const behaviour = `SELECT count(*) FROM pg_trigger WHERE tgname IN ('trg_stamp_group_evidence', 'trg_stamp_item_evidence',
		'trg_stamp_certificate', 'trg_guard_certificate_manifest', 'trg_certificate_requires_manifest')`
	const columns = `SELECT count(*) FROM information_schema.columns WHERE table_schema = 'public' AND
		((table_name = 'bank_match_groups' AND column_name IN ('decided_seq', 'reversed_seq'))
		 OR (table_name = 'reconciling_items' AND column_name IN ('decided_seq', 'cleared_seq'))
		 OR (table_name = 'reconciliation_certificates' AND column_name = 'evidence_cutoff_seq'))`
	require.True(t, exists("reconciliation_certificate_manifests"))
	require.Equal(t, 5, count(behaviour))
	require.Equal(t, 5, count(columns))

	// A real certificate and its manifest, issued before the rollback.
	sc, _, _ := certifyWithApprovedCheque(t)
	before, err := testStore.GetCertificateManifest(ctx, sc.tenantID, sc.run.RunID)
	require.NoError(t, err)

	_, err = testPool.Exec(ctx, down)
	require.NoError(t, err, "the down migration runs cleanly")
	require.False(t, exists("reconciliation_certificate_manifests"), "the live name is gone")
	require.True(t, exists("reconciliation_certificate_manifests_retained"), "but the table is kept")
	require.Zero(t, count(behaviour), "the stamping and guard behaviour is removed")
	require.Equal(t, 5, count(columns), "the recorded sequence values are kept")
	require.True(t, exists("bankrec_evidence_seq"), "and so is the sequence")
	var kept int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM reconciliation_certificate_manifests_retained WHERE run_id = $1`, sc.run.RunID).Scan(&kept))
	require.Equal(t, 1, kept, "the manifest issued before the rollback is still there")

	t.Run("the retained evidence is still append-only", func(t *testing.T) {
		_, err := testPool.Exec(ctx, `UPDATE reconciliation_certificate_manifests_retained SET schema_version = schema_version WHERE run_id = $1`, sc.run.RunID)
		require.Error(t, err)
		require.Contains(t, err.Error(), "append-only")
		_, err = testPool.Exec(ctx, `DELETE FROM reconciliation_certificate_manifests_retained WHERE run_id = $1`, sc.run.RunID)
		require.Error(t, err)
		require.Contains(t, err.Error(), "append-only")
	})
	t.Run("running the down migration twice is harmless", func(t *testing.T) {
		_, err := testPool.Exec(ctx, down)
		require.NoError(t, err)
		require.True(t, exists("reconciliation_certificate_manifests_retained"))
	})

	_, err = testPool.Exec(ctx, up)
	require.NoError(t, err, "the up migration applies again")
	_, err = testPool.Exec(ctx, up)
	require.NoError(t, err, "and is re-runnable")
	regrant()
	require.True(t, exists("reconciliation_certificate_manifests"))
	require.False(t, exists("reconciliation_certificate_manifests_retained"), "the retained table was brought back, not duplicated")
	require.Equal(t, 5, count(behaviour))
	after, err := testStore.GetCertificateManifest(ctx, sc.tenantID, sc.run.RunID)
	require.NoError(t, err, "the manifest issued before the rollback is readable again")
	require.Equal(t, before.ManifestText, after.ManifestText)
	require.Equal(t, before.ManifestSHA256, after.ManifestSHA256)

	// And it works end to end again.
	sc2, _, _ := certifyWithApprovedCheque(t)
	_, err = testStore.GetCertificateManifest(ctx, sc2.tenantID, sc2.run.RunID)
	require.NoError(t, err)
}
