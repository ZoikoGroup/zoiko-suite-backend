package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// BR-04e: the frozen identity snapshot (migration 000045, SPEC_DEVIATIONS B62).

const identityColumns = `snapshot_id::text, run_id::text, population_id::text, origin_count, alias_count, references_checked,
	origins_hash, aliases_hash, origin_source, alias_source, frozen_by, frozen_at`

func scanIdentitySummary(row pgx.Row) (*domain.IdentitySnapshotSummary, error) {
	var s domain.IdentitySnapshotSummary
	if err := row.Scan(&s.SnapshotID, &s.RunID, &s.PopulationID, &s.OriginCount, &s.AliasCount, &s.ReferencesChecked,
		&s.OriginsHash, &s.AliasesHash, &s.OriginSource, &s.AliasSource, &s.FrozenBy, &s.FrozenAt); err != nil {
		return nil, err
	}
	return &s, nil
}

// IdentitySpec says what an identity freeze must read: the run's cash account and statement date for the ledger side, the
// distinct bank references of the run's UNMATCHED lines for the payment side. A run whose pinned rules have no
// STABLE_IDENTITY pass needs none (ErrIdentityNotNeeded).
func (s *PgStore) IdentitySpec(ctx context.Context, tenantID, runID string) (*domain.IdentitySpec, error) {
	var spec *domain.IdentitySpec
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		sp, err := identitySpecTx(ctx, tx, tenantID, runID)
		spec = sp
		return err
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return spec, nil
}

func identitySpecTx(ctx context.Context, tx pgx.Tx, tenantID, runID string) (*domain.IdentitySpec, error) {
	var entity, statementDate string
	var populationID *string
	err := tx.QueryRow(ctx, `
		SELECT legal_entity_id::text, statement_date::text, population_id::text
		FROM reconciliation_runs WHERE run_id = $1::uuid AND tenant_id = $2`, runID, tenantID).Scan(&entity, &statementDate, &populationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrRunNotFound
	}
	if err != nil {
		return nil, err
	}
	if populationID == nil {
		return nil, domain.ErrRunPopulationNotFrozen
	}
	pin, err := loadPin(ctx, tx, tenantID, runID)
	if err != nil {
		return nil, err
	}
	v, err := scanRuleVersion(tx.QueryRow(ctx, `SELECT `+ruleVersionColumns+` FROM matching_rule_versions
		WHERE rule_version_id = $1::uuid AND tenant_id = $2`, pin.RuleVersionID, tenantID))
	if err != nil {
		return nil, err
	}
	if v.RulesSHA256 != pin.RulesSHA256 {
		return nil, domain.ErrMatchingRulesIntegrity
	}
	hasPass := false
	for _, p := range v.Rules.Passes {
		if p.Kind == domain.PassStableIdentity {
			hasPass = true
		}
	}
	if !hasPass {
		return nil, domain.ErrIdentityNotNeeded
	}
	var cash *string
	if err := tx.QueryRow(ctx, `SELECT book_cash_account_code FROM reconciliation_populations
		WHERE population_id = $1::uuid AND tenant_id = $2`, *populationID, tenantID).Scan(&cash); err != nil {
		return nil, err
	}
	if cash == nil || strings.TrimSpace(*cash) == "" {
		return nil, domain.ErrRunPopulationNotFrozen // a bank-only population has no ledger side to tie to
	}
	spec := &domain.IdentitySpec{RunID: runID, LegalEntityID: entity, CashAccountCode: *cash, StatementDate: statementDate}

	lines, err := populationReferences(ctx, tx, tenantID, *populationID, entity)
	if err != nil {
		return nil, err
	}
	byRef := map[string][]string{}
	for id, ref := range lines {
		byRef[ref] = append(byRef[ref], id)
	}
	refs := make([]string, 0, len(byRef))
	for r := range byRef {
		refs = append(refs, r)
	}
	sort.Strings(refs)
	for _, r := range refs {
		ids := byRef[r]
		sort.Strings(ids)
		spec.References = append(spec.References, domain.IdentityReference{Reference: r, LineIDs: ids})
	}
	return spec, nil
}

// populationReferences maps each UNMATCHED line of the run's frozen population that has a bank reference to that
// reference (trimmed).
func populationReferences(ctx context.Context, tx pgx.Tx, tenantID, populationID, entity string) (map[string]string, error) {
	rows, err := tx.Query(ctx, `
		SELECT sl.statement_line_id::text, btrim(COALESCE(sl.bank_reference, ''))
		FROM reconciliation_population_lines pl
		JOIN statement_lines sl ON sl.tenant_id = pl.tenant_id AND sl.statement_line_id = pl.statement_line_id
		WHERE pl.tenant_id = $1 AND pl.population_id = $2::uuid AND pl.included
		  AND sl.status = 'UNMATCHED' AND sl.legal_entity_id::text = $3`, tenantID, populationID, entity)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, ref string
		if err := rows.Scan(&id, &ref); err != nil {
			return nil, err
		}
		if ref != "" {
			out[id] = ref
		}
	}
	return out, rows.Err()
}

// GetIdentitySnapshot returns the run's frozen snapshot summary, or ErrIdentitySnapshotNotFrozen.
func (s *PgStore) GetIdentitySnapshot(ctx context.Context, tenantID, runID string) (*domain.IdentitySnapshotSummary, error) {
	var out *domain.IdentitySnapshotSummary
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		sum, err := scanIdentitySummary(tx.QueryRow(ctx, `SELECT `+identityColumns+` FROM reconciliation_identity_snapshots
			WHERE run_id = $1::uuid AND tenant_id = $2`, runID, tenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrIdentitySnapshotNotFrozen
		}
		out = sum
		return err
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return out, nil
}

// FreezeIdentitySnapshot stores what the sources answered, once. A second call returns the stored snapshot and writes
// nothing: frozen evidence is never replaced. Only evidence that agrees with what the run froze is kept:
//   - an origin is kept only for a journal whose frozen postings are ALL offered with the same record id, amount and
//     currency, and which all carry the same origin; any disagreement leaves the journal with no origin (never matchable
//     by identity), it does not fail the freeze;
//   - an alias is kept only for a line of the frozen population that is UNMATCHED and carries exactly that reference.
func (s *PgStore) FreezeIdentitySnapshot(ctx context.Context, tenantID, runID, principal string, in domain.IdentityFreeze) (*domain.IdentitySnapshotSummary, bool, error) {
	principal = strings.TrimSpace(principal)
	if principal == "" {
		return nil, false, domain.ErrIdentityInconsistent
	}
	var out *domain.IdentitySnapshotSummary
	created := false
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var status string
		var populationID *string
		err := tx.QueryRow(ctx, `SELECT status, population_id::text FROM reconciliation_runs
			WHERE run_id = $1::uuid AND tenant_id = $2 FOR SHARE`, runID, tenantID).Scan(&status, &populationID)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrRunNotFound
		}
		if err != nil {
			return err
		}
		switch status {
		case "CERTIFIED", "SUPERSEDED", "FAILED", "REPERFORMED":
			return domain.ErrRunInvalidTransition
		}
		if existing, err := scanIdentitySummary(tx.QueryRow(ctx, `SELECT `+identityColumns+` FROM reconciliation_identity_snapshots
			WHERE run_id = $1::uuid AND tenant_id = $2`, runID, tenantID)); err == nil {
			out = existing
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		spec, err := identitySpecTx(ctx, tx, tenantID, runID)
		if err != nil {
			return err
		}
		if len(spec.References) > domain.MaxIdentityReferences {
			return domain.ErrIdentityTooLarge
		}

		// What the run froze on the book side, per record.
		type frozenRec struct {
			journal  string
			amount   exact.Decimal
			currency string
		}
		rows, err := tx.Query(ctx, `SELECT record_id, lower(journal_id), amount::text, currency
			FROM reconciliation_book_population_lines WHERE tenant_id = $1 AND population_id = $2::uuid`, tenantID, *populationID)
		if err != nil {
			return err
		}
		frozen := map[string]frozenRec{}
		perJournal := map[string]int{}
		for rows.Next() {
			var id, j, amt, cur string
			if err := rows.Scan(&id, &j, &amt, &cur); err != nil {
				rows.Close()
				return err
			}
			a, perr := exact.Parse(amt)
			if perr != nil {
				rows.Close()
				return perr
			}
			frozen[id] = frozenRec{j, a, cur}
			perJournal[j]++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		type seenOrigin struct {
			system, objType, objID string
			records                int
			ok                     bool
		}
		seen := map[string]*seenOrigin{}
		offered := map[string]bool{}
		for _, o := range in.Origins {
			f, known := frozen[o.RecordID]
			if !known || offered[o.RecordID] {
				continue // not in the run's frozen population (or offered twice): never evidence
			}
			offered[o.RecordID] = true
			j := strings.ToLower(strings.TrimSpace(o.JournalID))
			so := seen[j]
			if so == nil {
				so = &seenOrigin{system: o.System, objType: o.ObjectType, objID: o.ObjectID, ok: true}
				seen[j] = so
			}
			so.records++
			if f.journal != j || f.amount.Rat().Cmp(o.Amount.Rat()) != 0 || f.currency != o.Currency ||
				strings.TrimSpace(o.ObjectID) == "" || strings.TrimSpace(o.ObjectType) == "" ||
				o.System != so.system || o.ObjectType != so.objType || o.ObjectID != so.objID {
				so.ok = false
			}
		}
		snap := domain.IdentitySnapshot{}
		journals := make([]string, 0, len(seen))
		for j := range seen {
			journals = append(journals, j)
		}
		sort.Strings(journals)
		for _, j := range journals {
			so := seen[j]
			if !so.ok || so.records != perJournal[j] {
				continue // the journal's postings are not all accounted for, or disagree: no origin
			}
			snap.Origins = append(snap.Origins, domain.IdentityOrigin{JournalID: j, System: so.system, ObjectType: so.objType, ObjectID: so.objID})
		}

		lineRef, err := populationReferences(ctx, tx, tenantID, *populationID, spec.LegalEntityID)
		if err != nil {
			return err
		}
		aliasSeen := map[string]bool{}
		for _, a := range in.Aliases {
			ref, ok := lineRef[a.LineID]
			key := a.LineID + "|" + a.EvidenceID
			if !ok || ref != strings.TrimSpace(a.Reference) || aliasSeen[key] || a.PaymentID == "" || a.EvidenceID == "" ||
				strings.TrimSpace(a.SourceReference) == "" {
				continue
			}
			aliasSeen[key] = true
			a.Reference = ref
			snap.Aliases = append(snap.Aliases, a)
		}

		var snapshotID string
		err = tx.QueryRow(ctx, `
			INSERT INTO reconciliation_identity_snapshots (tenant_id, run_id, population_id, origin_count, alias_count, references_checked,
				origins_hash, aliases_hash, origin_source, alias_source, frozen_by)
			VALUES ($1, $2::uuid, $3::uuid, $4, $5, $6, $7, $8, $9, $10, $11)
			ON CONFLICT (run_id) DO NOTHING
			RETURNING snapshot_id::text`,
			tenantID, runID, *populationID, len(snap.Origins), len(snap.Aliases), in.ReferencesChecked,
			snap.OriginsHash(), snap.AliasesHash(), in.OriginSource, in.AliasSource, principal).Scan(&snapshotID)
		if errors.Is(err, pgx.ErrNoRows) {
			// A concurrent freeze won: return what it stored.
			existing, qerr := scanIdentitySummary(tx.QueryRow(ctx, `SELECT `+identityColumns+` FROM reconciliation_identity_snapshots
				WHERE run_id = $1::uuid AND tenant_id = $2`, runID, tenantID))
			out = existing
			return qerr
		}
		if err != nil {
			return err
		}
		for _, o := range snap.Origins {
			if _, err := tx.Exec(ctx, `INSERT INTO reconciliation_identity_origins (snapshot_id, tenant_id, journal_id, origin_system, origin_type, origin_id)
				VALUES ($1::uuid, $2, $3, $4, $5, $6)`, snapshotID, tenantID, o.JournalID, o.System, o.ObjectType, o.ObjectID); err != nil {
				return err
			}
		}
		for _, a := range snap.Aliases {
			if _, err := tx.Exec(ctx, `INSERT INTO reconciliation_identity_aliases (snapshot_id, tenant_id, statement_line_id, reference, payment_id,
					source_reference, evidence_id, evidence_hash, mapping_version)
				VALUES ($1::uuid, $2, $3::uuid, $4, $5, $6, $7, $8, $9)`,
				snapshotID, tenantID, a.LineID, a.Reference, a.PaymentID, a.SourceReference, a.EvidenceID, a.EvidenceHash, a.MappingVersion); err != nil {
				return err
			}
		}
		sum, err := scanIdentitySummary(tx.QueryRow(ctx, `SELECT `+identityColumns+` FROM reconciliation_identity_snapshots
			WHERE snapshot_id = $1::uuid AND tenant_id = $2`, snapshotID, tenantID))
		out, created = sum, true
		return err
	})
	if err != nil {
		return nil, false, mapPgError(err)
	}
	return out, created, nil
}

// loadIdentitySnapshotTx reads the run's frozen snapshot and re-derives both hashes from the stored rows: a snapshot whose
// content no longer matches what was frozen is never used (fail closed).
func loadIdentitySnapshotTx(ctx context.Context, tx pgx.Tx, tenantID, runID string) (*domain.IdentitySnapshotSummary, *domain.IdentitySnapshot, error) {
	sum, err := scanIdentitySummary(tx.QueryRow(ctx, `SELECT `+identityColumns+` FROM reconciliation_identity_snapshots
		WHERE run_id = $1::uuid AND tenant_id = $2`, runID, tenantID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, domain.ErrIdentitySnapshotNotFrozen
	}
	if err != nil {
		return nil, nil, err
	}
	snap := &domain.IdentitySnapshot{}
	orows, err := tx.Query(ctx, `SELECT journal_id, origin_system, origin_type, origin_id FROM reconciliation_identity_origins
		WHERE snapshot_id = $1::uuid AND tenant_id = $2 ORDER BY journal_id`, sum.SnapshotID, tenantID)
	if err != nil {
		return nil, nil, err
	}
	for orows.Next() {
		var o domain.IdentityOrigin
		if err := orows.Scan(&o.JournalID, &o.System, &o.ObjectType, &o.ObjectID); err != nil {
			orows.Close()
			return nil, nil, err
		}
		snap.Origins = append(snap.Origins, o)
	}
	orows.Close()
	if err := orows.Err(); err != nil {
		return nil, nil, err
	}
	arows, err := tx.Query(ctx, `SELECT statement_line_id::text, reference, payment_id, source_reference, evidence_id, evidence_hash, mapping_version
		FROM reconciliation_identity_aliases WHERE snapshot_id = $1::uuid AND tenant_id = $2 ORDER BY statement_line_id, evidence_id`, sum.SnapshotID, tenantID)
	if err != nil {
		return nil, nil, err
	}
	for arows.Next() {
		var a domain.IdentityAlias
		if err := arows.Scan(&a.LineID, &a.Reference, &a.PaymentID, &a.SourceReference, &a.EvidenceID, &a.EvidenceHash, &a.MappingVersion); err != nil {
			arows.Close()
			return nil, nil, err
		}
		snap.Aliases = append(snap.Aliases, a)
	}
	arows.Close()
	if err := arows.Err(); err != nil {
		return nil, nil, err
	}
	if len(snap.Origins) != sum.OriginCount || len(snap.Aliases) != sum.AliasCount ||
		snap.OriginsHash() != sum.OriginsHash || snap.AliasesHash() != sum.AliasesHash {
		return nil, nil, fmt.Errorf("%w", domain.ErrIdentityIntegrity)
	}
	return sum, snap, nil
}
