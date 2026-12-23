package store

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/eventing/envelope"
	"zoiko.io/eventing/outbox"
	"zoiko.io/intercompany-accounting-svc/internal/domain"
	svcmiddleware "zoiko.io/intercompany-accounting-svc/internal/middleware"
)

// TR-05d2 (ZS-FIN-CTO-003 Q10, SPEC_DEVIATIONS B17): paired intercompany
// corrections, migration 000012. Every write locks the original pair first,
// so corrections of one pair are serialised; the database triggers repeat
// the principal and leg checks as a backstop for any other writer.

// ListCorrectionsLimit caps one recovery-queue read.
const ListCorrectionsLimit = 1000

const correctionColumns = `
	c.correction_id::text, c.tenant_id, c.intercompany_entry_id::text,
	e.source_legal_entity_id, e.target_legal_entity_id, c.correction_ref,
	c.principal::text, c.currency_code, c.counterparty_principal::text, c.counterparty_currency_code,
	c.reason, c.evidence_ref, c.created_by_principal_id, c.created_at,
	COALESCE(c.accountable_actor_id, c.created_by_principal_id), COALESCE(c.created_by_workload, '')`

const correctionFrom = `
	FROM intercompany_corrections c
	JOIN intercompany_entries e ON e.intercompany_entry_id = c.intercompany_entry_id AND e.tenant_id = c.tenant_id`

// loadCorrections reads the corrections matching where (which may use $1 =
// tenant and further args) with their legs, ordered by creation.
func loadCorrections(ctx context.Context, tx pgx.Tx, tenantID, where string, args ...any) ([]domain.IntercompanyCorrection, error) {
	rows, err := tx.Query(ctx, `SELECT `+correctionColumns+correctionFrom+`
		WHERE c.tenant_id = $1 AND `+where+`
		ORDER BY c.created_at, c.correction_id`, append([]any{tenantID}, args...)...)
	if err != nil {
		return nil, err
	}
	var out []domain.IntercompanyCorrection
	index := map[string]int{}
	var ids []string
	for rows.Next() {
		var c domain.IntercompanyCorrection
		if err := rows.Scan(&c.CorrectionID, &c.TenantID, &c.IntercompanyEntryID,
			&c.SourceLegalEntityID, &c.TargetLegalEntityID, &c.CorrectionRef,
			&c.Principal, &c.CurrencyCode, &c.CounterpartyPrincipal, &c.CounterpartyCurrencyCode,
			&c.Reason, &c.EvidenceRef, &c.CreatedByPrincipalID, &c.CreatedAt,
			&c.AccountableActorID, &c.CreatedByWorkload); err != nil {
			rows.Close()
			return nil, err
		}
		canonical(&c.Principal)
		canonical(&c.CounterpartyPrincipal)
		index[c.CorrectionID] = len(out)
		ids = append(ids, c.CorrectionID)
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		lrows, err := tx.Query(ctx, `
			SELECT correction_id::text, leg, legal_entity_id, original_journal_id::text, correction_journal_id::text,
			       amount::text, currency_code, evidence_ref, recorded_by_principal_id, recorded_at,
			       COALESCE(accountable_actor_id, recorded_by_principal_id), COALESCE(recorded_by_workload, '')
			FROM intercompany_correction_legs
			WHERE tenant_id = $1 AND correction_id = ANY($2::uuid[])
			ORDER BY correction_id, leg`, tenantID, ids)
		if err != nil {
			return nil, err
		}
		for lrows.Next() {
			var id string
			var l domain.CorrectionLeg
			if err := lrows.Scan(&id, &l.Leg, &l.LegalEntityID, &l.OriginalJournalID, &l.CorrectionJournalID,
				&l.Amount, &l.CurrencyCode, &l.EvidenceRef, &l.RecordedByPrincipalID, &l.RecordedAt,
				&l.AccountableActorID, &l.RecordedByWorkload); err != nil {
				lrows.Close()
				return nil, err
			}
			canonical(&l.Amount)
			c := &out[index[id]]
			c.Legs = append(c.Legs, l)
		}
		lrows.Close()
		if err := lrows.Err(); err != nil {
			return nil, err
		}
	}
	for i := range out {
		out[i].Derive()
	}
	return out, nil
}

// canonical rewrites a NUMERIC's text ("400.0000") in its canonical form.
func canonical(d *domain.Decimal) {
	if r, err := d.Rat(); err == nil {
		*d = domain.Decimal(domain.CanonicalAmount(r))
	}
}

func loadCorrection(ctx context.Context, tx pgx.Tx, tenantID, id string) (*domain.IntercompanyCorrection, error) {
	if _, err := uuid.Parse(id); err != nil {
		return nil, domain.ErrCorrectionNotFound
	}
	list, err := loadCorrections(ctx, tx, tenantID, `c.correction_id = $2`, id)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, domain.ErrCorrectionNotFound
	}
	return &list[0], nil
}

// lockEntry reads a pair under a row lock: every correction write of a pair
// queues here.
func lockEntry(ctx context.Context, tx pgx.Tx, tenantID, id string) (*domain.IntercompanyEntry, error) {
	if _, err := uuid.Parse(id); err != nil {
		return nil, domain.ErrEntryNotFound
	}
	if _, _, err := lockPair(ctx, tx, tenantID, id); err != nil {
		return nil, err
	}
	return loadEntry(ctx, tx, tenantID, id)
}

// OpenCorrection records a correction of c.IntercompanyEntryID. Idempotent by
// correction_ref: the same ref with the same content returns the recorded
// correction and created=false; with any other content (or another pair) it
// is ErrCorrectionRefConflict. The pair's cumulative corrected principal may
// not exceed its principal on either side (ErrCorrectionExceedsPrincipal),
// whatever its match status. Emits intercompany-correction.opened.
func (s *PgStore) OpenCorrection(ctx context.Context, c *domain.IntercompanyCorrection, actorID, correlationID string) (*domain.IntercompanyCorrection, bool, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, false, domain.ErrIdentityMissing
	}
	var result *domain.IntercompanyCorrection
	created := false
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		entry, err := lockEntry(ctx, tx, tenantID, c.IntercompanyEntryID)
		if err != nil {
			return err
		}
		existing, err := loadCorrections(ctx, tx, tenantID, `c.correction_ref = $2`, c.CorrectionRef)
		if err != nil {
			return err
		}
		if len(existing) > 0 {
			if !existing[0].SameContent(c) {
				return domain.ErrCorrectionRefConflict
			}
			result = &existing[0]
			return nil
		}
		if c.CurrencyCode != entry.CurrencyCode || c.CounterpartyCurrencyCode != entry.CounterpartyCurrencyCode {
			return domain.ErrCorrectionPairChanged
		}

		var corrected, correctedCP string
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(sum(principal), 0)::text, COALESCE(sum(counterparty_principal), 0)::text
			FROM intercompany_corrections WHERE tenant_id = $1 AND intercompany_entry_id = $2`,
			tenantID, entry.IntercompanyEntryID).Scan(&corrected, &correctedCP); err != nil {
			return err
		}
		if over, err := exceeds(entry.Amount, corrected, c.Principal); err != nil || over {
			if err != nil {
				return err
			}
			return domain.ErrCorrectionExceedsPrincipal
		}
		if over, err := exceeds(entry.CounterpartyAmount, correctedCP, c.CounterpartyPrincipal); err != nil || over {
			if err != nil {
				return err
			}
			return domain.ErrCorrectionExceedsPrincipal
		}

		if c.CorrectionID == "" {
			c.CorrectionID = uuid.NewString()
		}
		var corr *string
		if correlationID != "" {
			corr = &correlationID
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO intercompany_corrections (
				correction_id, tenant_id, intercompany_entry_id, correction_ref,
				principal, currency_code, counterparty_principal, counterparty_currency_code,
				reason, evidence_ref, created_by_principal_id, correlation_id, created_at,
				accountable_actor_id, created_by_workload)
			VALUES ($1, $2, $3, $4, $5::numeric, $6, $7::numeric, $8, $9, $10, $11, $12, $13, NULLIF($14, ''), NULLIF($15, ''))`,
			c.CorrectionID, tenantID, entry.IntercompanyEntryID, c.CorrectionRef,
			string(c.Principal), c.CurrencyCode, string(c.CounterpartyPrincipal), c.CounterpartyCurrencyCode,
			c.Reason, c.EvidenceRef, actorID, corr, time.Now().UTC(), c.AccountableActorID, c.CreatedByWorkload); err != nil {
			return mapCorrectionErr(err)
		}
		recorded, err := loadCorrection(ctx, tx, tenantID, c.CorrectionID)
		if err != nil {
			return err
		}
		if err := s.enqueueCorrectionEvent(ctx, tx, "opened", actorID, correlationID, recorded, entry, nil); err != nil {
			return err
		}
		result, created = recorded, true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return result, created, nil
}

// exceeds reports whether corrected + add > total, exactly.
func exceeds(total domain.Decimal, corrected string, add domain.Decimal) (bool, error) {
	t, err := total.Rat()
	if err != nil {
		return false, err
	}
	c, err := domain.ParseAmount(corrected)
	if err != nil {
		return false, err
	}
	a, err := add.Rat()
	if err != nil {
		return false, err
	}
	return new(big.Rat).Add(c, a).Cmp(t) > 0, nil
}

// mapCorrectionErr turns the migration 000012 constraint and trigger errors
// into domain errors. A unique violation on the ref is a concurrent first
// use of the same ref on another pair; on the journal, a journal already
// recorded for another leg; the cumulative-principal trigger raises 23514.
func mapCorrectionErr(err error) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}
	switch {
	case pgErr.Code == "23505" && pgErr.ConstraintName == "uq_intercompany_corrections_ref":
		return domain.ErrCorrectionRefConflict
	case pgErr.Code == "23505" && pgErr.ConstraintName == "uq_intercompany_correction_journal":
		return domain.ErrCorrectionJournalInUse
	case pgErr.Code == "23505":
		return domain.ErrCorrectionLegConflict
	case pgErr.Code == "23514":
		return domain.ErrCorrectionExceedsPrincipal
	}
	return err
}

// RecordCorrectionLeg records leg as one side's booked correction journal.
// leg carries what the handler verified against general-ledger-svc (entity,
// original journal, amount, currency); it is checked again here, under the
// pair lock, against the pair and correction as they now stand
// (ErrCorrectionPairChanged if they moved). Idempotent by (correction, leg):
// the same journal and evidence return the recorded correction and
// created=false; anything else is ErrCorrectionLegConflict. Emits
// intercompany-correction.leg-recorded and, when this leg completes the
// pair, intercompany-correction.completed.
func (s *PgStore) RecordCorrectionLeg(ctx context.Context, correctionID string, leg *domain.CorrectionLeg, actorID, correlationID string) (*domain.IntercompanyCorrection, bool, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, false, domain.ErrIdentityMissing
	}
	var result *domain.IntercompanyCorrection
	created := false
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		c, err := loadCorrection(ctx, tx, tenantID, correctionID)
		if err != nil {
			return err
		}
		entry, err := lockEntry(ctx, tx, tenantID, c.IntercompanyEntryID)
		if err != nil {
			return err
		}
		// Re-read under the lock: a concurrent leg may have committed.
		if c, err = loadCorrection(ctx, tx, tenantID, correctionID); err != nil {
			return err
		}
		if prior := c.Leg(leg.Leg); prior != nil {
			if prior.CorrectionJournalID != leg.CorrectionJournalID || prior.EvidenceRef != leg.EvidenceRef {
				return domain.ErrCorrectionLegConflict
			}
			result = c
			return nil
		}
		expected, err := c.ExpectedLeg(entry, leg.Leg)
		if err != nil {
			return err
		}
		if expected.LegalEntityID != leg.LegalEntityID || expected.OriginalJournalID != leg.OriginalJournalID ||
			expected.CurrencyCode != leg.CurrencyCode || !sameAmount(expected.Amount, leg.Amount) {
			return domain.ErrCorrectionPairChanged
		}
		var inUse bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM intercompany_correction_legs
			WHERE tenant_id = $1 AND correction_journal_id = $2::uuid)`, tenantID, leg.CorrectionJournalID).Scan(&inUse); err != nil {
			return err
		}
		if inUse {
			return domain.ErrCorrectionJournalInUse
		}
		var corr *string
		if correlationID != "" {
			corr = &correlationID
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO intercompany_correction_legs (
				correction_id, leg, tenant_id, intercompany_entry_id, legal_entity_id,
				original_journal_id, correction_journal_id, amount, currency_code,
				evidence_ref, recorded_by_principal_id, correlation_id, recorded_at,
				accountable_actor_id, recorded_by_workload)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8::numeric, $9, $10, $11, $12, $13, NULLIF($14, ''), NULLIF($15, ''))`,
			c.CorrectionID, leg.Leg, tenantID, c.IntercompanyEntryID, leg.LegalEntityID,
			leg.OriginalJournalID, leg.CorrectionJournalID, string(leg.Amount), leg.CurrencyCode,
			leg.EvidenceRef, actorID, corr, time.Now().UTC(), leg.AccountableActorID, leg.RecordedByWorkload); err != nil {
			return mapCorrectionErr(err)
		}
		recorded, err := loadCorrection(ctx, tx, tenantID, correctionID)
		if err != nil {
			return err
		}
		if err := s.enqueueCorrectionEvent(ctx, tx, "leg-recorded", actorID, correlationID, recorded, entry, recorded.Leg(leg.Leg)); err != nil {
			return err
		}
		if recorded.Status == domain.CorrectionStatusComplete {
			if err := s.enqueueCorrectionEvent(ctx, tx, "completed", actorID, correlationID, recorded, entry, nil); err != nil {
				return err
			}
		}
		result, created = recorded, true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return result, created, nil
}

func sameAmount(a, b domain.Decimal) bool {
	ra, errA := a.Rat()
	rb, errB := b.Rat()
	return errA == nil && errB == nil && ra.Cmp(rb) == 0
}

// GetCorrection reads one correction with its legs.
func (s *PgStore) GetCorrection(ctx context.Context, id string) (*domain.IntercompanyCorrection, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	var out *domain.IntercompanyCorrection
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var err error
		out, err = loadCorrection(ctx, tx, tenantID, id)
		return err
	})
	return out, err
}

// ListEntryCorrections reads every correction of a pair, with the pair's
// corrected and uncorrected principal, from one transaction.
func (s *PgStore) ListEntryCorrections(ctx context.Context, entryID string) (*domain.EntryCorrections, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	if _, err := uuid.Parse(entryID); err != nil {
		return nil, domain.ErrEntryNotFound
	}
	var out *domain.EntryCorrections
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		entry, err := loadEntry(ctx, tx, tenantID, entryID)
		if err != nil {
			return err
		}
		list, err := loadCorrections(ctx, tx, tenantID, `c.intercompany_entry_id = $2`, entryID)
		if err != nil {
			return err
		}
		if list == nil {
			list = []domain.IntercompanyCorrection{}
		}
		out = &domain.EntryCorrections{
			IntercompanyEntryID: entry.IntercompanyEntryID,
			Amount:              entry.Amount, CurrencyCode: entry.CurrencyCode,
			CounterpartyAmount: entry.CounterpartyAmount, CounterpartyCurrencyCode: entry.CounterpartyCurrencyCode,
			Corrections: list,
		}
		canonical(&out.Amount)
		canonical(&out.CounterpartyAmount)
		return out.Residuals()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListCorrections is the recovery queue: the corrections of pairs in which
// legalEntityID is either side, optionally only those with status
// (INCOMPLETE or COMPLETE), oldest first, at most ListCorrectionsLimit.
// truncated reports that more exist.
func (s *PgStore) ListCorrections(ctx context.Context, legalEntityID, status string) ([]domain.IntercompanyCorrection, bool, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, false, domain.ErrIdentityMissing
	}
	where := `(e.source_legal_entity_id = $2 OR e.target_legal_entity_id = $2)`
	const legs = `(SELECT count(*) FROM intercompany_correction_legs l WHERE l.tenant_id = c.tenant_id AND l.correction_id = c.correction_id)`
	switch status {
	case "":
	case domain.CorrectionStatusIncomplete:
		where += ` AND ` + legs + ` < 2`
	case domain.CorrectionStatusComplete:
		where += ` AND ` + legs + ` = 2`
	default:
		return nil, false, fmt.Errorf("%w: status must be INCOMPLETE or COMPLETE", domain.ErrCorrectionInvalid)
	}
	where += fmt.Sprintf(` AND c.correction_id IN (SELECT c.correction_id %s WHERE c.tenant_id = $1 AND %s ORDER BY c.created_at, c.correction_id LIMIT %d)`,
		correctionFrom, where, ListCorrectionsLimit+1)
	var out []domain.IntercompanyCorrection
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var err error
		out, err = loadCorrections(ctx, tx, tenantID, where, legalEntityID)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	truncated := len(out) > ListCorrectionsLimit
	if truncated {
		out = out[:ListCorrectionsLimit]
	}
	if out == nil {
		out = []domain.IntercompanyCorrection{}
	}
	return out, truncated, nil
}

// enqueueCorrectionEvent writes one intercompany-correction event to the
// outbox inside tx, the transaction that made the change it reports.
func (s *PgStore) enqueueCorrectionEvent(ctx context.Context, tx pgx.Tx, fact, actorID, correlationID string,
	c *domain.IntercompanyCorrection, entry *domain.IntercompanyEntry, leg *domain.CorrectionLeg) error {
	data := map[string]any{
		"correction_id":              c.CorrectionID,
		"intercompany_entry_id":      c.IntercompanyEntryID,
		"tenant_id":                  c.TenantID,
		"correction_ref":             c.CorrectionRef,
		"principal":                  c.Principal,
		"currency_code":              c.CurrencyCode,
		"counterparty_principal":     c.CounterpartyPrincipal,
		"counterparty_currency_code": c.CounterpartyCurrencyCode,
		"reason":                     c.Reason,
		"evidence_ref":               c.EvidenceRef,
		"source_legal_entity_id":     entry.SourceLegalEntityID,
		"target_legal_entity_id":     entry.TargetLegalEntityID,
		"source_journal_id":          entry.SourceJournalID,
		"status":                     c.Status,
		"missing_legs":               c.MissingLegs,
		"timestamp":                  time.Now().UTC(),
		// TR-05d4b: the person accountable for the correction, apart from the actor that created it.
		"accountable_actor_id": c.AccountableActorID,
	}
	if c.CreatedByWorkload != "" {
		data["created_by_workload"] = c.CreatedByWorkload
	}
	if entry.TargetJournalID != nil {
		data["target_journal_id"] = *entry.TargetJournalID
	}
	if entry.FiscalPeriod != nil {
		data["fiscal_period"] = *entry.FiscalPeriod
	}
	if leg != nil {
		data["leg"] = legPayload(leg)
	}
	if fact == "completed" {
		legs := make([]map[string]any, 0, len(c.Legs))
		for i := range c.Legs {
			legs = append(legs, legPayload(&c.Legs[i]))
		}
		data["legs"] = legs
	}
	env, err := envelope.New(envelope.Spec{
		Type:            "com.zoikosuite.accounting.intercompany-correction." + fact,
		Service:         "intercompany-accounting-svc",
		SchemaVersion:   "1.0.0",
		OccurredAt:      time.Now().UTC(),
		TenantID:        c.TenantID,
		AggregateType:   "intercompany-correction",
		AggregateID:     c.CorrectionID,
		CorrelationID:   correlationID,
		ActorID:         actorID,
		ResidencyRegion: s.eventRegion,
		Classification:  envelope.Confidential,
		Data:            data,
	})
	if err != nil {
		return fmt.Errorf("build intercompany-correction.%s event: %w", fact, err)
	}
	if err := outbox.Enqueue(ctx, tx, env); err != nil {
		return fmt.Errorf("enqueue intercompany-correction.%s event: %w", fact, err)
	}
	return nil
}

func legPayload(l *domain.CorrectionLeg) map[string]any {
	out := map[string]any{
		"leg":                   l.Leg,
		"legal_entity_id":       l.LegalEntityID,
		"original_journal_id":   l.OriginalJournalID,
		"correction_journal_id": l.CorrectionJournalID,
		"amount":                l.Amount,
		"currency_code":         l.CurrencyCode,
		"evidence_ref":          l.EvidenceRef,
		"accountable_actor_id":  l.AccountableActorID,
	}
	if l.RecordedByWorkload != "" {
		out["recorded_by_workload"] = l.RecordedByWorkload
	}
	return out
}
