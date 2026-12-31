package store

// LEG-12 licence deadline evaluation persistence (migration 000021). Rows are append-only: a permit's evaluations form
// one chain, a successor links to its predecessor, and the chain head is what expected_version names.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/obligations-svc/internal/domain"
	"zoiko.io/obligations-svc/internal/events"
)

const deadlineColumns = `evaluation_id, tenant_id, legal_entity_id, permit_id, permit_version, permit_status, permit_expiry_date::text,
	jurisdiction_code, applicability_decision_id::text, sequence, predecessor_evaluation_id::text, change_reasons, note, result, reasons,
	action_required, resolution, resolution_hash, rule_hash, anchor_date::text, anchor_source, base_date::text, adjustments, due_instant,
	calculation_receipt, receipt_hash, content_hash, as_of, idempotency_key, COALESCE(correlation_id,''), created_by, created_at`

func scanDeadline(row pgx.Row) (*domain.LicenceDeadlineEvaluation, error) {
	var e domain.LicenceDeadlineEvaluation
	var changes, reasons, action, resolution, adjustments, receipt []byte
	if err := row.Scan(&e.EvaluationID, &e.TenantID, &e.LegalEntityID, &e.PermitID, &e.PermitVersion, &e.PermitStatus, &e.PermitExpiryDate,
		&e.JurisdictionCode, &e.ApplicabilityDecisionID, &e.Sequence, &e.PredecessorID, &changes, &e.Note, &e.Result, &reasons,
		&action, &resolution, &e.ResolutionHash, &e.RuleHash, &e.AnchorDate, &e.AnchorSource, &e.BaseDate, &adjustments, &e.DueInstant,
		&receipt, &e.ReceiptHash, &e.ContentHash, &e.AsOf, &e.IdempotencyKey, &e.CorrelationID, &e.CreatedBy, &e.CreatedAt); err != nil {
		return nil, err
	}
	e.ChangeReasons, e.Reasons, e.Adjustments = []string{}, []domain.Gap{}, []domain.DeadlineAdjustment{}
	_ = json.Unmarshal(changes, &e.ChangeReasons)
	_ = json.Unmarshal(reasons, &e.Reasons)
	_ = json.Unmarshal(adjustments, &e.Adjustments)
	if len(action) > 0 {
		e.ActionRequired = &domain.ActionRequired{}
		_ = json.Unmarshal(action, e.ActionRequired)
	}
	if len(resolution) > 0 {
		e.Resolution = &domain.RuleResolution{}
		_ = json.Unmarshal(resolution, e.Resolution)
	}
	if len(receipt) > 0 {
		e.CalculationReceipt = &domain.DeadlineReceipt{}
		_ = json.Unmarshal(receipt, e.CalculationReceipt)
	}
	e.Certified = e.Result == domain.DeadlineCertified
	return &e, nil
}

// DeadlineRequestHash fingerprints a request for idempotent replay.
func DeadlineRequestHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// FindDeadlineEvaluationByKey returns the evaluation recorded under an idempotency key, or (nil, nil).
// ErrLicenceKeyConflict means the key was used for a different request.
func (s *PgStore) FindDeadlineEvaluationByKey(ctx context.Context, tenantID, key, requestHash string) (*domain.LicenceDeadlineEvaluation, error) {
	var out *domain.LicenceDeadlineEvaluation
	err := s.withTenantIDTx(ctx, tenantID, func(tx pgx.Tx) error {
		var hash string
		row := tx.QueryRow(ctx, `SELECT request_hash FROM licence_deadline_evaluations WHERE tenant_id = $1 AND idempotency_key = $2`, tenantID, key)
		if err := row.Scan(&hash); errors.Is(err, pgx.ErrNoRows) {
			return nil
		} else if err != nil {
			return storeErr(err)
		}
		if hash != requestHash {
			return ErrLicenceKeyConflict
		}
		e, err := scanDeadline(tx.QueryRow(ctx, `SELECT `+deadlineColumns+` FROM licence_deadline_evaluations WHERE tenant_id = $1 AND idempotency_key = $2`, tenantID, key))
		if err != nil {
			return storeErr(err)
		}
		out = e
		return nil
	})
	return out, err
}

// LatestDeadlineEvaluation returns the head of a permit's chain, or (nil, nil) when it has none.
func (s *PgStore) LatestDeadlineEvaluation(ctx context.Context, tenantID, permitID string) (*domain.LicenceDeadlineEvaluation, error) {
	var out *domain.LicenceDeadlineEvaluation
	err := s.withTenantIDTx(ctx, tenantID, func(tx pgx.Tx) error {
		e, err := latestDeadlineTx(ctx, tx, tenantID, permitID)
		out = e
		return err
	})
	return out, err
}

func latestDeadlineTx(ctx context.Context, tx pgx.Tx, tenantID, permitID string) (*domain.LicenceDeadlineEvaluation, error) {
	e, err := scanDeadline(tx.QueryRow(ctx, `SELECT `+deadlineColumns+` FROM licence_deadline_evaluations
		WHERE tenant_id = $1 AND permit_id = $2 ORDER BY sequence DESC LIMIT 1`, tenantID, permitID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, storeErr(err)
	}
	return e, nil
}

func nz[T comparable](v T) any {
	var zero T
	if v == zero {
		return nil
	}
	return v
}

// RecordDeadlineEvaluation appends an evaluation to the permit's chain in one transaction with its outbox events.
// p.ExpectedVersion must equal the head's sequence (0 when there is none), else domain.ErrDeadlineVersionConflict.
// When the head already holds the same conclusion (same content hash) nothing is appended and the head is returned
// with created=false and Unchanged set: re-evaluating unchanged inputs is a replay, not a new fact.
func (s *PgStore) RecordDeadlineEvaluation(ctx context.Context, tenantID string, p domain.RecordDeadlineParams) (*domain.LicenceDeadlineEvaluation, bool, error) {
	var out *domain.LicenceDeadlineEvaluation
	created := false
	err := s.withTenantIDTx(ctx, tenantID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 21))`, tenantID+":"+p.PermitID); err != nil {
			return storeErr(err)
		}
		head, err := latestDeadlineTx(ctx, tx, tenantID, p.PermitID)
		if err != nil {
			return err
		}
		seq := 0
		if head != nil {
			seq = head.Sequence
		}
		if seq != p.ExpectedVersion {
			return domain.ErrDeadlineVersionConflict
		}
		o, in := p.Outcome, p.Inputs
		if head != nil && head.ContentHash == o.ContentHash {
			head.Unchanged = true
			out = head
			return nil
		}
		changes := domain.DeadlineChangeReasons(head, in, o)
		changesJSON, _ := json.Marshal(changes)
		reasons, _ := json.Marshal(o.Reasons)
		adjust, _ := json.Marshal(nonNilAdj(o.Adjustments))
		var action, resolution, receipt any
		if o.Action != nil {
			b, _ := json.Marshal(o.Action)
			action = b
		}
		if o.Resolution != nil {
			b, _ := json.Marshal(o.Resolution)
			resolution = b
		}
		if o.Receipt != nil {
			b, _ := json.Marshal(o.Receipt)
			receipt = b
		}
		var pv, ps, pe, pj any
		if in.Permit != nil {
			pv, ps, pe, pj = nz(in.Permit.PermitVersion), nz(in.Permit.Status), nz(in.Permit.ExpiryDate), nz(in.Permit.Jurisdiction)
		}
		var pred any
		if head != nil {
			pred = head.EvaluationID
		}
		r := o.Resolution
		if r == nil || o.Result != domain.DeadlineCertified {
			// uncertified rows keep the resolution verbatim in `resolution` only; the typed columns stay empty
			r = &domain.RuleResolution{}
		}
		var mag any
		if r.Magnitude != nil {
			mag = *r.Magnitude
		}
		var calVer any = nz(r.CalendarVersion)
		var due any
		if o.DueInstant != nil {
			due = o.DueInstant.UTC()
		}
		id := uuid.NewString()
		_, err = tx.Exec(ctx, `INSERT INTO licence_deadline_evaluations (evaluation_id, tenant_id, legal_entity_id, permit_id, permit_version,
			permit_status, permit_expiry_date, jurisdiction_code, applicability_decision_id, sequence, predecessor_evaluation_id, change_reasons, note,
			result, reasons, action_required, resolution, resolution_hash, rule_id, rule_version, rule_hash, pack_ref, pack_version, regime,
			anchor_date, anchor_source, anchor_precision, direction, magnitude, unit, calendar_code, calendar_version, timezone, cutoff_time,
			effective_date, source_citation, approver, base_date, adjustments, due_instant, calculation_receipt, receipt_hash, content_hash, as_of,
			request, idempotency_key, request_hash, correlation_id, created_by)
			VALUES ($1,$2,$3,$4,$5,$6,$7::date,$8,NULLIF($9,'')::uuid,$10,$11::uuid,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,
			        $25::date,$26,$27,$28,$29,$30,$31,$32,$33,$34,$35::date,$36,$37,$38::date,$39,$40,$41,$42,$43,$44,$45,$46,$47,NULLIF($48,''),$49)`,
			id, tenantID, p.LegalEntityID, p.PermitID, pv, ps, pe, pj, p.DecisionID, seq+1, pred, changesJSON, p.Note,
			o.Result, reasons, action, resolution, nz(resolutionHashFor(o)), nz(r.RuleID), nz(r.RuleVersion), nz(r.RuleHash), nz(r.PackRef), nz(r.PackVersion), nz(r.Regime),
			nz(o.AnchorDate), nz(o.AnchorSource), nz(anchorPrecision(o)), nz(r.Direction), mag, nz(r.Unit), nz(r.CalendarCode), calVer, nz(r.Timezone), nz(r.CutoffTime),
			nz(r.EffectiveDate), nz(r.SourceCitation), nz(r.Approver), nz(o.BaseDate), adjust, due, receipt, nz(o.ReceiptHash), o.ContentHash, in.Now.UTC(),
			[]byte(p.Request), p.IdempotencyKey, p.RequestHash, p.CorrelationID, p.Actor)
		if err != nil {
			return storeErr(err)
		}
		e, err := scanDeadline(tx.QueryRow(ctx, `SELECT `+deadlineColumns+` FROM licence_deadline_evaluations WHERE evaluation_id = $1 AND tenant_id = $2`, id, tenantID))
		if err != nil {
			return storeErr(err)
		}
		if err := insertDeadlineEventsTx(ctx, tx, e, p.CorrelationID); err != nil {
			return err
		}
		out, created = e, true
		return nil
	})
	return out, created, err
}

func resolutionHashFor(o *domain.DeadlineOutcome) string {
	if o.Resolution == nil || o.Result != domain.DeadlineCertified {
		return ""
	}
	return o.ResolutionHash
}

func anchorPrecision(o *domain.DeadlineOutcome) string {
	if o.Result == domain.DeadlineCertified && o.Resolution != nil {
		return o.Resolution.AnchorPrecision
	}
	return ""
}

func nonNilAdj(a []domain.DeadlineAdjustment) []domain.DeadlineAdjustment {
	if a == nil {
		return []domain.DeadlineAdjustment{}
	}
	return a
}

func insertDeadlineEventsTx(ctx context.Context, tx pgx.Tx, e *domain.LicenceDeadlineEvaluation, correlation string) error {
	payload := map[string]any{"evaluation_id": e.EvaluationID, "permit_id": e.PermitID, "sequence": e.Sequence, "result": e.Result,
		"certified": e.Certified, "predecessor_evaluation_id": e.PredecessorID, "change_reasons": e.ChangeReasons, "due_instant": e.DueInstant,
		"rule_hash": e.RuleHash, "applicability_decision_id": e.ApplicabilityDecisionID, "permit_version": e.PermitVersion}
	if err := insertDeadlineEventTx(ctx, tx, e, "obligation.licence_deadline.evaluated", payload, correlation); err != nil {
		return err
	}
	if e.Result != domain.DeadlineCertified && e.ActionRequired != nil {
		return insertDeadlineEventTx(ctx, tx, e, "obligation.licence_deadline.action_required", map[string]any{"evaluation_id": e.EvaluationID,
			"permit_id": e.PermitID, "result": e.Result, "action_type": e.ActionRequired.ActionType, "assignee": e.ActionRequired.Assignee,
			"summary": e.ActionRequired.Summary, "reason_codes": e.ActionRequired.Codes}, correlation)
	}
	return nil
}

func insertDeadlineEventTx(ctx context.Context, tx pgx.Tx, e *domain.LicenceDeadlineEvaluation, eventType string, payloadMap map[string]any, correlation string) error {
	payload, err := json.Marshal(payloadMap)
	if err != nil {
		return fmt.Errorf("event %q: marshal payload: %w", eventType, err)
	}
	sum := sha256.Sum256(payload)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	jur := ""
	if e.JurisdictionCode != nil {
		jur = *e.JurisdictionCode
	}
	env := map[string]any{
		"event_id": "evt-" + uuid.NewString(), "event_type": eventType, "event_name": eventType, "event_version": "1.0",
		"payload_schema_version": "1.0", "schema_version": "1.0", "event_time": now, "emitted_at": now,
		"source_service": "obligations-svc", "emitting_service": "obligations-svc", "tenant_id": e.TenantID,
		"legal_entity_id": e.LegalEntityID, "jurisdiction": jur, "actor_id": e.CreatedBy,
		"subject":        map[string]any{"type": "LICENCE_DEADLINE_EVALUATION", "id": e.EvaluationID},
		"correlation_id": correlation, "idempotency_key": e.IdempotencyKey + ":" + eventType,
		"rule_refs":    map[string]any{"rule_hash": e.RuleHash, "resolution_hash": e.ResolutionHash, "applicability_decision_id": e.ApplicabilityDecisionID},
		"payload_hash": "sha256:" + hex.EncodeToString(sum[:]), "payload": json.RawMessage(payload),
	}
	raw, err := json.Marshal(events.Canonical(env))
	if err != nil {
		return fmt.Errorf("event %q: marshal envelope: %w", eventType, err)
	}
	if correlation == "" {
		correlation = "licence-deadline-" + e.EvaluationID
	}
	if _, err := tx.Exec(ctx, `INSERT INTO event_outbox (tenant_id, event_type, event_payload, correlation_id, destination)
		VALUES ($1, $2, $3, $4, 'KAFKA')`, e.TenantID, eventType, raw, correlation); err != nil {
		return storeErr(err)
	}
	return nil
}

// GetDeadlineEvaluation reads one evaluation of the tenant.
func (s *PgStore) GetDeadlineEvaluation(ctx context.Context, tenantID, id string) (*domain.LicenceDeadlineEvaluation, error) {
	var out *domain.LicenceDeadlineEvaluation
	err := s.withTenantIDTx(ctx, tenantID, func(tx pgx.Tx) error {
		e, err := scanDeadline(tx.QueryRow(ctx, `SELECT `+deadlineColumns+` FROM licence_deadline_evaluations WHERE evaluation_id = $1 AND tenant_id = $2`, id, tenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrDeadlineEvaluationNotFound
		}
		if err != nil {
			return storeErr(err)
		}
		out = e
		return nil
	})
	return out, err
}

// ListDeadlineEvaluations lists a legal entity's evaluations, newest first; permitID narrows to one permit's chain.
func (s *PgStore) ListDeadlineEvaluations(ctx context.Context, tenantID, legalEntityID, permitID string, limit int) ([]*domain.LicenceDeadlineEvaluation, error) {
	out := []*domain.LicenceDeadlineEvaluation{}
	err := s.withTenantIDTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+deadlineColumns+` FROM licence_deadline_evaluations
			WHERE tenant_id = $1 AND legal_entity_id = $2 AND ($3 = '' OR permit_id::text = $3)
			ORDER BY permit_id, sequence DESC LIMIT $4`, tenantID, legalEntityID, permitID, limit)
		if err != nil {
			return storeErr(err)
		}
		defer rows.Close()
		for rows.Next() {
			e, err := scanDeadline(rows)
			if err != nil {
				return storeErr(err)
			}
			out = append(out, e)
		}
		return storeErr(rows.Err())
	})
	return out, err
}

// GetApplicabilityFacts reads the parts of an applicability decision the deadline engine needs.
func (s *PgStore) GetApplicabilityFacts(ctx context.Context, tenantID, id string) (*domain.ApplicabilityFacts, error) {
	var f domain.ApplicabilityFacts
	err := s.withTenantIDTx(ctx, tenantID, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT applicability_decision_id::text, decision, jurisdiction_code, entity_ref, source_rule_ref,
			source_rule_version, effective_from, effective_to, review_required
			FROM applicability_decisions WHERE applicability_decision_id = $1`, id).Scan(&f.ApplicabilityDecisionID, &f.Decision,
			&f.JurisdictionCode, &f.EntityRef, &f.SourceRuleRef, &f.SourceRuleVersion, &f.EffectiveFrom, &f.EffectiveTo, &f.ReviewRequired)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrApplicabilityMismatch
		}
		return storeErr(err)
	})
	if err != nil {
		return nil, err
	}
	return &f, nil
}
