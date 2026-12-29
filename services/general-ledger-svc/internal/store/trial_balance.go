package store

// ACC-15 Trial Balance: generate a dataset at an explicit watermark, validate it against the ledger, supersede the
// older validated dataset of the same scope, and read its generation metadata (migrations 000006, 000039).
//
// The dataset is compiled from journal_lines of the FINALIZED/REVERSED journals; it is validated against
// ledger_entries, the posted ledger (ACC-05), at the ledger watermark captured with it. The two are written by
// different code (journal finalize vs appendLedgerEntries), so agreement is evidence, not a tautology.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/eventing/envelope"
	"zoiko.io/eventing/outbox"
	"zoiko.io/general-ledger-svc/internal/domain"
)

// withRLSSnapshot is withRLS in a REPEATABLE READ transaction: every statement sees the same snapshot, so a dataset's
// lines, totals and watermarks describe one ledger state even while postings commit.
func (s *PgStore) withRLSSnapshot(ctx context.Context, tenantID string, fn func(pgx.Tx) error) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // rollback error discarded intentionally on commit path
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID); err != nil {
		return fmt.Errorf("set_config app.tenant_id: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// enqueueTrialBalanceEvent writes one ACC-15 lifecycle event (com.zoikosuite.accounting.kernel.trial-balance.<fact>).
func (s *PgStore) enqueueTrialBalanceEvent(ctx context.Context, tx pgx.Tx, fact string, snap *domain.TrialBalanceSnapshot, actorID string, data map[string]any) error {
	env, err := envelope.New(envelope.Spec{
		Type:            "com.zoikosuite.accounting.kernel." + fact,
		Service:         "general-ledger-svc",
		SchemaVersion:   "1.0.0",
		OccurredAt:      time.Now().UTC(),
		TenantID:        snap.TenantID,
		LegalEntityID:   snap.LegalEntityID,
		AggregateType:   "trial-balance",
		AggregateID:     snap.TrialBalanceSnapshotID,
		ActorID:         actorID,
		ResidencyRegion: s.eventRegion,
		Classification:  envelope.Confidential,
		Data:            data,
	})
	if err != nil {
		return fmt.Errorf("build %s event: %w", fact, err)
	}
	if err := outbox.Enqueue(ctx, tx, env); err != nil {
		return fmt.Errorf("enqueue %s event: %w", fact, err)
	}
	return nil
}

func tbScopeLockKey(tenantID, legalEntityID, fiscalPeriod, bookID string) string {
	return "tb:" + tenantID + ":" + legalEntityID + ":" + fiscalPeriod + ":" + bookID
}

func strPtr(s string) *string { return &s }

// commandCompileTrialBalance is the command_idempotency.command of ACC-15 GenerateTrialBalance (tracker ID-13).
const commandCompileTrialBalance = "COMPILE_TRIAL_BALANCE"

// errCompileKeyClaimed is a compile whose key a concurrent compile claimed first; nothing was written.
var errCompileKeyClaimed = errors.New("trial-balance compile key claimed by a concurrent request")

// compileRequestHash identifies the request a key was claimed for: the same key may only replay the same scope.
func compileRequestHash(legalEntityID, fiscalPeriod, bookID string) string {
	sum := sha256.Sum256([]byte(legalEntityID + "\x00" + fiscalPeriod + "\x00" + bookID))
	return hex.EncodeToString(sum[:])
}

// CompileTrialBalance generates a dataset (ACC-15 GenerateTrialBalance) under an Idempotency-Key (tracker ID-13).
// A key already used for the same scope returns that dataset as it now stands (validated or superseded since,
// perhaps, but with the lines, totals and watermarks it was compiled with), reporting true, and writes no second
// dataset or event. The same key for another scope or another command is ErrIdempotencyKeyConflict.
//
// The key is looked up first, so the usual retry never opens the REPEATABLE READ transaction. A compile that loses a
// race for the key finds it claimed inside that transaction, which is then rolled back; the winner's dataset is
// read in a new transaction, since the failed one can neither read nor see it.
func (s *PgStore) CompileTrialBalance(ctx context.Context, tenantID, legalEntityID, fiscalPeriod, bookID, principalID, idempotencyKey string) (*domain.TrialBalanceSnapshot, bool, error) {
	if idempotencyKey == "" {
		return nil, false, errors.New("CompileTrialBalance: an Idempotency-Key is required")
	}
	hash := compileRequestHash(legalEntityID, fiscalPeriod, bookID)
	if snap, replayed, err := s.replayCompile(ctx, tenantID, idempotencyKey, hash); replayed || err != nil {
		return snap, replayed, err
	}
	snap, err := s.compileTrialBalance(ctx, tenantID, legalEntityID, fiscalPeriod, bookID, principalID, idempotencyKey, hash)
	if errors.Is(err, errCompileKeyClaimed) {
		snap, replayed, err := s.replayCompile(ctx, tenantID, idempotencyKey, hash)
		if err == nil && !replayed {
			err = fmt.Errorf("CompileTrialBalance: key %q was claimed but is not recorded", idempotencyKey)
		}
		return snap, replayed, err
	}
	return snap, false, err
}

// replayCompile returns the dataset a claimed key compiled; false when the key is unclaimed in the tenant.
func (s *PgStore) replayCompile(ctx context.Context, tenantID, idempotencyKey, requestHash string) (*domain.TrialBalanceSnapshot, bool, error) {
	var command, snapshotID, storedHash string
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT command, account_code, COALESCE(request_hash, '') FROM command_idempotency
			WHERE tenant_id = $1 AND idempotency_key = $2`, tenantID, idempotencyKey).Scan(&command, &snapshotID, &storedHash)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, mapPgError(err)
	}
	if command != commandCompileTrialBalance || storedHash != requestHash {
		return nil, false, domain.ErrIdempotencyKeyConflict
	}
	snap, err := s.GetTrialBalance(ctx, tenantID, snapshotID)
	if err != nil {
		return nil, false, err
	}
	return snap, true, nil
}

// compileTrialBalance compiles and records a dataset under a key not yet claimed. bookID "" is every book of the
// entity. The journal watermark (MAX journal_seq of the journals included), the ledger watermark (MAX ledger
// entry_seq of the scope), the lines and the totals are read in one REPEATABLE READ snapshot and written with the
// dataset; a trial-balance.generated event is raised in the same transaction.
func (s *PgStore) compileTrialBalance(ctx context.Context, tenantID, legalEntityID, fiscalPeriod, bookID, principalID, idempotencyKey, requestHash string) (*domain.TrialBalanceSnapshot, error) {
	snap := &domain.TrialBalanceSnapshot{
		TrialBalanceSnapshotID: uuid.NewString(),
		TenantID:               tenantID,
		LegalEntityID:          legalEntityID,
		FiscalPeriod:           fiscalPeriod,
		CompiledAt:             time.Now().UTC(),
		CompiledByPrincipalID:  principalID,
		Status:                 domain.TrialBalanceGenerated,
	}
	var book *string
	if bookID != "" {
		book = strPtr(bookID)
	}
	snap.BookID = book

	err := s.withRLSSnapshot(ctx, tenantID, func(tx pgx.Tx) error {
		// The key is claimed first, in the dataset's own transaction. A concurrent compile with the same key waits
		// here on the primary key and, once the first commits, fails with a unique violation and nothing written.
		// A plain INSERT reports it as 23505 under REPEATABLE READ too (only ON CONFLICT would turn it into a
		// serialization failure); the held-claim integration test pins that.
		if _, err := tx.Exec(ctx, `
			INSERT INTO command_idempotency (tenant_id, idempotency_key, command, account_code, request_hash)
			VALUES ($1, $2, $3, $4, $5)`,
			tenantID, idempotencyKey, commandCompileTrialBalance, snap.TrialBalanceSnapshotID, requestHash); err != nil {
			if pgCode(err) == "23505" {
				return errCompileKeyClaimed
			}
			return mapPgError(err)
		}
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(MAX(journal_seq), 0)
			FROM journal_headers
			WHERE tenant_id = $1 AND legal_entity_id = $2 AND fiscal_period = $3
			  AND status IN ('FINALIZED', 'REVERSED') AND ($4 = '' OR COALESCE(book_id, '') = $4)
		`, tenantID, legalEntityID, fiscalPeriod, bookID).Scan(&snap.LedgerWatermark); err != nil {
			return mapPgError(err)
		}
		var lew int64
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(MAX(entry_seq), 0) FROM ledger_entries
			WHERE tenant_id = $1 AND legal_entity_id = $2 AND fiscal_period = $3 AND ($4 = '' OR book_id = $4)
		`, tenantID, legalEntityID, fiscalPeriod, bookID).Scan(&lew); err != nil {
			return mapPgError(err)
		}
		snap.LedgerEntryWatermark = &lew

		rows, err := tx.Query(ctx, `
			SELECT jl.account_code,
			       SUM(jl.debit_amount - jl.credit_amount)::text,
			       SUM(jl.debit_amount)::text,
			       SUM(jl.credit_amount)::text
			FROM journal_lines jl
			JOIN journal_headers jh ON jh.journal_id = jl.journal_id
			WHERE jh.tenant_id = $1 AND jh.legal_entity_id = $2 AND jh.fiscal_period = $3
			  AND jh.status IN ('FINALIZED', 'REVERSED') AND jl.tenant_id = $1
			  AND ($4 = '' OR COALESCE(jh.book_id, '') = $4)
			GROUP BY jl.account_code
			ORDER BY jl.account_code ASC
		`, tenantID, legalEntityID, fiscalPeriod, bookID)
		if err != nil {
			return mapPgError(err)
		}
		totalDr, totalCr := new(big.Rat), new(big.Rat)
		for rows.Next() {
			var line domain.TrialBalanceLine
			var dr, cr string
			if err := rows.Scan(&line.AccountCode, &line.NetBalance, &dr, &cr); err != nil {
				rows.Close()
				return mapPgError(err)
			}
			line.DebitTotal, line.CreditTotal = strPtr(dr), strPtr(cr)
			d, _ := new(big.Rat).SetString(dr)
			c, _ := new(big.Rat).SetString(cr)
			totalDr.Add(totalDr, d)
			totalCr.Add(totalCr, c)
			snap.Lines = append(snap.Lines, line)
		}
		rows.Close()
		if err := mapPgError(rows.Err()); err != nil {
			return err
		}
		n := len(snap.Lines)
		snap.LineCount = &n
		snap.TotalDebit, snap.TotalCredit = strPtr(ratText(totalDr)), strPtr(ratText(totalCr))

		if _, err := tx.Exec(ctx, `
			INSERT INTO trial_balance_snapshots (
				trial_balance_snapshot_id, tenant_id, legal_entity_id, fiscal_period,
				ledger_watermark, compiled_at, compiled_by_principal_id,
				book_id, ledger_entry_watermark, total_debit, total_credit, line_count
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::numeric, $11::numeric, $12)
		`, snap.TrialBalanceSnapshotID, tenantID, legalEntityID, fiscalPeriod,
			snap.LedgerWatermark, snap.CompiledAt, principalID,
			book, lew, *snap.TotalDebit, *snap.TotalCredit, n); err != nil {
			return mapPgError(err)
		}
		for _, line := range snap.Lines {
			if _, err := tx.Exec(ctx, `
				INSERT INTO trial_balance_lines (trial_balance_snapshot_id, tenant_id, account_code, net_balance, debit_total, credit_total)
				VALUES ($1, $2, $3, $4::numeric, $5::numeric, $6::numeric)
			`, snap.TrialBalanceSnapshotID, tenantID, line.AccountCode, line.NetBalance, *line.DebitTotal, *line.CreditTotal); err != nil {
				return mapPgError(err)
			}
		}
		fact := "trial-balance.generated"
		return s.enqueueTrialBalanceEvent(ctx, tx, fact, snap, principalID, map[string]any{
			"trial_balance_snapshot_id": snap.TrialBalanceSnapshotID,
			"legal_entity_id":           legalEntityID,
			"fiscal_period":             fiscalPeriod,
			"book_id":                   book,
			"ledger_watermark":          snap.LedgerWatermark,
			"ledger_entry_watermark":    lew,
			"total_debit":               *snap.TotalDebit,
			"total_credit":              *snap.TotalCredit,
			"line_count":                n,
		})
	})
	if err != nil {
		return nil, err
	}
	return snap, nil
}

// ratText renders an exact sum as a plain decimal with at least two places ("100.00"), never rounded.
func ratText(r *big.Rat) string {
	x := new(big.Rat).Set(r)
	places := 0
	for !x.IsInt() && places < 12 {
		x.Mul(x, big.NewRat(10, 1))
		places++
	}
	if places < 2 {
		places = 2
	}
	return r.FloatString(places)
}

const tbSnapshotCols = `trial_balance_snapshot_id, tenant_id, legal_entity_id, fiscal_period, ledger_watermark, compiled_at,
	compiled_by_principal_id, book_id, ledger_entry_watermark, total_debit::text, total_credit::text, line_count`

func scanTBSnapshot(row pgx.Row, snap *domain.TrialBalanceSnapshot) error {
	return row.Scan(&snap.TrialBalanceSnapshotID, &snap.TenantID, &snap.LegalEntityID, &snap.FiscalPeriod,
		&snap.LedgerWatermark, &snap.CompiledAt, &snap.CompiledByPrincipalID,
		&snap.BookID, &snap.LedgerEntryWatermark, &snap.TotalDebit, &snap.TotalCredit, &snap.LineCount)
}

// tbLifecycle derives a dataset's state from its events and returns them oldest first.
func tbLifecycle(ctx context.Context, tx pgx.Tx, tenantID string, snap *domain.TrialBalanceSnapshot) ([]domain.TrialBalanceLifecycleRow, error) {
	rows, err := tx.Query(ctx, `
		SELECT event_type, result, superseded_by::text, actor_id, occurred_at
		FROM trial_balance_events WHERE tenant_id = $1 AND trial_balance_snapshot_id = $2
		ORDER BY occurred_at, trial_balance_event_id`, tenantID, snap.TrialBalanceSnapshotID)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()
	history := []domain.TrialBalanceLifecycleRow{}
	snap.Status = domain.TrialBalanceGenerated
	for rows.Next() {
		var h domain.TrialBalanceLifecycleRow
		if err := rows.Scan(&h.EventType, &h.Result, &h.SupersededBy, &h.ActorID, &h.OccurredAt); err != nil {
			return nil, mapPgError(err)
		}
		history = append(history, h)
		switch h.EventType {
		case "VALIDATED":
			if snap.Status != domain.TrialBalanceSuperseded {
				snap.Status = domain.TrialBalanceValidated
			}
			var v domain.TrialBalanceValidation
			if json.Unmarshal(h.Result, &v) == nil {
				snap.Validation = &v
			}
		case "SUPERSEDED":
			snap.Status = domain.TrialBalanceSuperseded
			snap.SupersededBy = h.SupersededBy
		}
	}
	return history, mapPgError(rows.Err())
}

func (s *PgStore) loadTrialBalance(ctx context.Context, tx pgx.Tx, tenantID, snapshotID string, withLines bool) (*domain.TrialBalanceSnapshot, []domain.TrialBalanceLifecycleRow, error) {
	if _, err := uuid.Parse(snapshotID); err != nil {
		return nil, nil, domain.ErrTrialBalanceNotFound
	}
	var snap domain.TrialBalanceSnapshot
	if err := scanTBSnapshot(tx.QueryRow(ctx, `SELECT `+tbSnapshotCols+` FROM trial_balance_snapshots
		WHERE trial_balance_snapshot_id = $1 AND tenant_id = $2`, snapshotID, tenantID), &snap); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, domain.ErrTrialBalanceNotFound
		}
		return nil, nil, mapPgError(err)
	}
	if withLines {
		rows, err := tx.Query(ctx, `
			SELECT account_code, net_balance::text, debit_total::text, credit_total::text FROM trial_balance_lines
			WHERE trial_balance_snapshot_id = $1 AND tenant_id = $2
			ORDER BY account_code ASC`, snapshotID, tenantID)
		if err != nil {
			return nil, nil, mapPgError(err)
		}
		for rows.Next() {
			var line domain.TrialBalanceLine
			if err := rows.Scan(&line.AccountCode, &line.NetBalance, &line.DebitTotal, &line.CreditTotal); err != nil {
				rows.Close()
				return nil, nil, mapPgError(err)
			}
			snap.Lines = append(snap.Lines, line)
		}
		rows.Close()
		if err := mapPgError(rows.Err()); err != nil {
			return nil, nil, err
		}
	}
	history, err := tbLifecycle(ctx, tx, tenantID, &snap)
	if err != nil {
		return nil, nil, err
	}
	return &snap, history, nil
}

// GetTrialBalance returns one dataset with its lines and current state, or domain.ErrTrialBalanceNotFound.
func (s *PgStore) GetTrialBalance(ctx context.Context, tenantID, snapshotID string) (*domain.TrialBalanceSnapshot, error) {
	var out *domain.TrialBalanceSnapshot
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		snap, _, err := s.loadTrialBalance(ctx, tx, tenantID, snapshotID, true)
		out = snap
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetTrialBalanceMetadata is ACC-15 GetGenerationMetadata: the dataset without its lines, and its lifecycle.
func (s *PgStore) GetTrialBalanceMetadata(ctx context.Context, tenantID, snapshotID string) (*domain.TrialBalanceMetadata, error) {
	var out *domain.TrialBalanceMetadata
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		snap, history, err := s.loadTrialBalance(ctx, tx, tenantID, snapshotID, false)
		if err != nil {
			return err
		}
		out = &domain.TrialBalanceMetadata{Snapshot: snap, History: history}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ValidateTrialBalance is ACC-15 ValidateTrialBalance: reconcile the dataset to ledger_entries at its ledger watermark.
//
// Matched (every account's net balance equal, ledger debits equal credits): the dataset becomes VALIDATED, and every
// older VALIDATED dataset of the same scope (entity, period, book) becomes SUPERSEDED by it; trial-balance.validated
// is raised. A dataset of the scope already validated at a newer watermark refuses (ErrTrialBalanceNewerValidated).
// Validating a VALIDATED dataset again returns it unchanged.
//
// Not matched: the reconciliation is recorded (MISMATCH_DETECTED, trial-balance.mismatch-detected) and the dataset
// stays GENERATED; the call returns the validation and ErrTrialBalanceMismatch. A recorded mismatch is the evidence of
// ACC-15 negative path 1, so it is committed, not rolled back with the refusal.
func (s *PgStore) ValidateTrialBalance(ctx context.Context, tenantID, snapshotID, principalID string) (*domain.TrialBalanceSnapshot, error) {
	var out *domain.TrialBalanceSnapshot
	mismatch := false
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		snap, _, err := s.loadTrialBalance(ctx, tx, tenantID, snapshotID, true)
		if err != nil {
			return err
		}
		book := ""
		if snap.BookID != nil {
			book = *snap.BookID
		}
		// One validation per scope at a time: supersession decides against the other datasets of the scope.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
			tbScopeLockKey(tenantID, snap.LegalEntityID, snap.FiscalPeriod, book)); err != nil {
			return mapPgError(err)
		}
		if _, err := tbLifecycle(ctx, tx, tenantID, snap); err != nil { // re-read under the lock
			return err
		}
		switch snap.Status {
		case domain.TrialBalanceSuperseded:
			return domain.ErrTrialBalanceSuperseded
		case domain.TrialBalanceValidated:
			out = snap
			return nil
		}
		if snap.LedgerEntryWatermark == nil {
			return domain.ErrTrialBalanceNotValidatable
		}

		// A newer validated dataset of the scope wins: this one is not validated over it.
		var newer bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM trial_balance_snapshots o
				JOIN trial_balance_events v ON v.trial_balance_snapshot_id = o.trial_balance_snapshot_id AND v.event_type = 'VALIDATED'
				WHERE o.tenant_id = $1 AND o.legal_entity_id = $2 AND o.fiscal_period = $3 AND COALESCE(o.book_id, '') = $4
				  AND o.trial_balance_snapshot_id <> $5
				  AND (o.ledger_entry_watermark, o.compiled_at) > ($6, $7)
				  AND NOT EXISTS (SELECT 1 FROM trial_balance_events x WHERE x.trial_balance_snapshot_id = o.trial_balance_snapshot_id AND x.event_type = 'SUPERSEDED'))`,
			tenantID, snap.LegalEntityID, snap.FiscalPeriod, book, snap.TrialBalanceSnapshotID, *snap.LedgerEntryWatermark, snap.CompiledAt).Scan(&newer); err != nil {
			return mapPgError(err)
		}
		if newer {
			return domain.ErrTrialBalanceNewerValidated
		}

		v, err := reconcileTrialBalance(ctx, tx, tenantID, snap, book)
		if err != nil {
			return err
		}
		v.ValidatedAt, v.ValidatedBy = time.Now().UTC(), principalID

		if !v.Matched {
			result, _ := json.Marshal(v)
			if _, err := tx.Exec(ctx, `INSERT INTO trial_balance_events (trial_balance_event_id, tenant_id, trial_balance_snapshot_id, event_type, result, actor_id, occurred_at)
				VALUES ($1, $2, $3, 'MISMATCH_DETECTED', $4, $5, $6)`, uuid.NewString(), tenantID, snap.TrialBalanceSnapshotID, result, principalID, v.ValidatedAt); err != nil {
				return mapPgError(err)
			}
			fact := "trial-balance.mismatch-detected"
			if err := s.enqueueTrialBalanceEvent(ctx, tx, fact, snap, principalID, map[string]any{
				"trial_balance_snapshot_id": snap.TrialBalanceSnapshotID,
				"legal_entity_id":           snap.LegalEntityID,
				"fiscal_period":             snap.FiscalPeriod,
				"ledger_entry_watermark":    *snap.LedgerEntryWatermark,
				"difference_count":          len(v.Differences),
				"ledger_total_debit":        v.LedgerTotalDebit,
				"ledger_total_credit":       v.LedgerTotalCredit,
			}); err != nil {
				return err
			}
			snap.Validation = v
			out, mismatch = snap, true
			return nil
		}

		// Supersede the older validated datasets of the scope.
		rows, err := tx.Query(ctx, `
			SELECT o.trial_balance_snapshot_id::text FROM trial_balance_snapshots o
			JOIN trial_balance_events v ON v.trial_balance_snapshot_id = o.trial_balance_snapshot_id AND v.event_type = 'VALIDATED'
			WHERE o.tenant_id = $1 AND o.legal_entity_id = $2 AND o.fiscal_period = $3 AND COALESCE(o.book_id, '') = $4
			  AND o.trial_balance_snapshot_id <> $5
			  AND NOT EXISTS (SELECT 1 FROM trial_balance_events x WHERE x.trial_balance_snapshot_id = o.trial_balance_snapshot_id AND x.event_type = 'SUPERSEDED')
			ORDER BY o.compiled_at`, tenantID, snap.LegalEntityID, snap.FiscalPeriod, book, snap.TrialBalanceSnapshotID)
		if err != nil {
			return mapPgError(err)
		}
		var older []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return mapPgError(err)
			}
			older = append(older, id)
		}
		rows.Close()
		if err := mapPgError(rows.Err()); err != nil {
			return err
		}
		v.Superseded = older
		result, _ := json.Marshal(v)
		if _, err := tx.Exec(ctx, `INSERT INTO trial_balance_events (trial_balance_event_id, tenant_id, trial_balance_snapshot_id, event_type, result, actor_id, occurred_at)
			VALUES ($1, $2, $3, 'VALIDATED', $4, $5, $6)`, uuid.NewString(), tenantID, snap.TrialBalanceSnapshotID, result, principalID, v.ValidatedAt); err != nil {
			return mapPgError(err)
		}
		for _, id := range older {
			if _, err := tx.Exec(ctx, `INSERT INTO trial_balance_events (trial_balance_event_id, tenant_id, trial_balance_snapshot_id, event_type, superseded_by, actor_id, occurred_at)
				VALUES ($1, $2, $3, 'SUPERSEDED', $4, $5, $6)`, uuid.NewString(), tenantID, id, snap.TrialBalanceSnapshotID, principalID, v.ValidatedAt); err != nil {
				return mapPgError(err)
			}
		}
		fact := "trial-balance.validated"
		if err := s.enqueueTrialBalanceEvent(ctx, tx, fact, snap, principalID, map[string]any{
			"trial_balance_snapshot_id": snap.TrialBalanceSnapshotID,
			"legal_entity_id":           snap.LegalEntityID,
			"fiscal_period":             snap.FiscalPeriod,
			"book_id":                   snap.BookID,
			"ledger_watermark":          snap.LedgerWatermark,
			"ledger_entry_watermark":    *snap.LedgerEntryWatermark,
			"total_debit":               v.LedgerTotalDebit,
			"total_credit":              v.LedgerTotalCredit,
			"superseded":                older,
		}); err != nil {
			return err
		}
		snap.Status, snap.Validation = domain.TrialBalanceValidated, v
		out = snap
		return nil
	})
	if err != nil {
		return nil, err
	}
	if mismatch {
		return out, domain.ErrTrialBalanceMismatch
	}
	return out, nil
}

// reconcileTrialBalance recomputes the scope's net balance per account from ledger_entries up to the dataset's ledger
// watermark and compares it exactly with the dataset.
func reconcileTrialBalance(ctx context.Context, tx pgx.Tx, tenantID string, snap *domain.TrialBalanceSnapshot, book string) (*domain.TrialBalanceValidation, error) {
	v := &domain.TrialBalanceValidation{Differences: []domain.TrialBalanceDifference{}}
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(SUM(debit_amount), 0)::text, COALESCE(SUM(credit_amount), 0)::text FROM ledger_entries
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND fiscal_period = $3 AND ($4 = '' OR book_id = $4) AND entry_seq <= $5`,
		tenantID, snap.LegalEntityID, snap.FiscalPeriod, book, *snap.LedgerEntryWatermark).Scan(&v.LedgerTotalDebit, &v.LedgerTotalCredit); err != nil {
		return nil, mapPgError(err)
	}
	rows, err := tx.Query(ctx, `
		WITH ledger AS (
			SELECT account_code, SUM(debit_amount - credit_amount) AS net FROM ledger_entries
			WHERE tenant_id = $1 AND legal_entity_id = $2 AND fiscal_period = $3 AND ($4 = '' OR book_id = $4) AND entry_seq <= $5
			GROUP BY account_code),
		dataset AS (
			SELECT account_code, net_balance AS net FROM trial_balance_lines WHERE tenant_id = $1 AND trial_balance_snapshot_id = $6)
		SELECT COALESCE(d.account_code, l.account_code), COALESCE(d.net, 0)::text, COALESCE(l.net, 0)::text,
		       (COALESCE(d.net, 0) - COALESCE(l.net, 0))::text
		FROM dataset d FULL OUTER JOIN ledger l ON l.account_code = d.account_code
		WHERE COALESCE(d.net, 0) <> COALESCE(l.net, 0)
		ORDER BY 1`, tenantID, snap.LegalEntityID, snap.FiscalPeriod, book, *snap.LedgerEntryWatermark, snap.TrialBalanceSnapshotID)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var d domain.TrialBalanceDifference
		if err := rows.Scan(&d.AccountCode, &d.DatasetNet, &d.LedgerNet, &d.DifferenceNet); err != nil {
			return nil, mapPgError(err)
		}
		v.Differences = append(v.Differences, d)
	}
	if err := mapPgError(rows.Err()); err != nil {
		return nil, err
	}
	dr, _ := new(big.Rat).SetString(v.LedgerTotalDebit)
	cr, _ := new(big.Rat).SetString(v.LedgerTotalCredit)
	v.Matched = len(v.Differences) == 0 && dr != nil && cr != nil && dr.Cmp(cr) == 0
	return v, nil
}
