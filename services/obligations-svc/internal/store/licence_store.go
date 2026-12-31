package store

// LEG-12 licence evaluation persistence (migration 000020): each jurisdiction-rules-svc licences:evaluate answer is
// recorded verbatim with its provenance, and one outbox event announces it in the same transaction.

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

// ErrLicenceKeyConflict is returned when an idempotency key was used with a different request.
var ErrLicenceKeyConflict = errors.New("licence evaluation idempotency key reused with a different request")

const licenceColumns = `evaluation_id, tenant_id, legal_entity_id, obligation_id, jurisdiction_code, licence_code, issue_date::text,
	stated_expiry_date::text, as_of::text, outcome, licence_status, valid_until::text, renewal_window_opens::text, grace_ends_on::text,
	days_to_expiry, renewal_offset_days, grace_offset_days, evidence_required, explanation, decision_id, pack_ref, pack_version,
	pack_version_id, rule_id, rule_content_digest, idempotency_key, COALESCE(correlation_id,''), created_by, created_at`

func scanLicence(row pgx.Row) (*domain.LicenceEvaluation, error) {
	var e domain.LicenceEvaluation
	var ev []byte
	if err := row.Scan(&e.EvaluationID, &e.TenantID, &e.LegalEntityID, &e.ObligationID, &e.JurisdictionCode, &e.LicenceCode, &e.IssueDate,
		&e.StatedExpiryDate, &e.AsOf, &e.Outcome, &e.LicenceStatus, &e.ValidUntil, &e.RenewalWindowOpens, &e.GraceEndsOn,
		&e.DaysToExpiry, &e.RenewalOffsetDays, &e.GraceOffsetDays, &ev, &e.Explanation, &e.DecisionID, &e.PackRef, &e.PackVersion,
		&e.PackVersionID, &e.RuleID, &e.RuleContentDigest, &e.IdempotencyKey, &e.CorrelationID, &e.CreatedBy, &e.CreatedAt); err != nil {
		return nil, err
	}
	e.EvidenceRequired = []string{}
	_ = json.Unmarshal(ev, &e.EvidenceRequired)
	e.DerivedMilestones = domain.LicenceMilestones(e.RenewalOffsetDays, e.GraceOffsetDays)
	e.CertificationStatus = domain.CertificationLegacy
	return &e, nil
}

// LicenceRequestHash fingerprints a request for idempotent replay.
func LicenceRequestHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// FindLicenceEvaluationByKey returns the evaluation recorded under an idempotency key, or (nil, nil) if none.
// ErrLicenceKeyConflict means the key was used for a different request.
func (s *PgStore) FindLicenceEvaluationByKey(ctx context.Context, tenantID, key, requestHash string) (*domain.LicenceEvaluation, error) {
	var out *domain.LicenceEvaluation
	err := s.withTenantIDTx(ctx, tenantID, func(tx pgx.Tx) error {
		var hash string
		e, err := scanLicenceWithHash(tx.QueryRow(ctx, `SELECT `+licenceColumns+`, request_hash FROM licence_evaluations
			WHERE tenant_id = $1 AND idempotency_key = $2`, tenantID, key), &hash)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return storeErr(err)
		}
		if hash != requestHash {
			return ErrLicenceKeyConflict
		}
		out = e
		return nil
	})
	return out, err
}

func scanLicenceWithHash(row pgx.Row, hash *string) (*domain.LicenceEvaluation, error) {
	var e domain.LicenceEvaluation
	var ev []byte
	if err := row.Scan(&e.EvaluationID, &e.TenantID, &e.LegalEntityID, &e.ObligationID, &e.JurisdictionCode, &e.LicenceCode, &e.IssueDate,
		&e.StatedExpiryDate, &e.AsOf, &e.Outcome, &e.LicenceStatus, &e.ValidUntil, &e.RenewalWindowOpens, &e.GraceEndsOn,
		&e.DaysToExpiry, &e.RenewalOffsetDays, &e.GraceOffsetDays, &ev, &e.Explanation, &e.DecisionID, &e.PackRef, &e.PackVersion,
		&e.PackVersionID, &e.RuleID, &e.RuleContentDigest, &e.IdempotencyKey, &e.CorrelationID, &e.CreatedBy, &e.CreatedAt, hash); err != nil {
		return nil, err
	}
	e.EvidenceRequired = []string{}
	_ = json.Unmarshal(ev, &e.EvidenceRequired)
	e.DerivedMilestones = domain.LicenceMilestones(e.RenewalOffsetDays, e.GraceOffsetDays)
	e.CertificationStatus = domain.CertificationLegacy
	return &e, nil
}

// RecordLicenceEvaluation stores an answer and writes obligation.licence.evaluated to the outbox in the same
// transaction. created is false when the idempotency key already held the same request (the stored row is returned).
func (s *PgStore) RecordLicenceEvaluation(ctx context.Context, tenantID string, p domain.RecordLicenceParams) (*domain.LicenceEvaluation, bool, error) {
	var out *domain.LicenceEvaluation
	created := false
	err := s.withTenantIDTx(ctx, tenantID, func(tx pgx.Tx) error {
		a := p.Answer
		explain, _ := json.Marshal(nonNil(a.Explanation))
		evidence, _ := json.Marshal(nonNil(a.EvidenceRequired))
		var decision, status, until, renewal, grace any
		if a.Outcome == domain.LicenceOutcomeEvaluated {
			decision, status, until = a.DecisionID, a.Status, a.ValidUntil
			if a.RenewalWindowOpens != "" {
				renewal = a.RenewalWindowOpens
			}
			if a.GraceEndsOn != "" {
				grace = a.GraceEndsOn
			}
		} else if a.DecisionID != "" {
			decision = a.DecisionID
		}
		raw := a.Raw
		if len(raw) == 0 {
			raw = json.RawMessage("{}")
		}
		id := uuid.NewString()
		tag, err := tx.Exec(ctx, `INSERT INTO licence_evaluations (evaluation_id, tenant_id, legal_entity_id, obligation_id, jurisdiction_code,
			licence_code, issue_date, stated_expiry_date, as_of, outcome, licence_status, valid_until, renewal_window_opens, grace_ends_on,
			days_to_expiry, renewal_offset_days, grace_offset_days, evidence_required, explanation, decision_id, pack_ref, pack_version,
			pack_version_id, rule_id, rule_content_digest, upstream_response, request, idempotency_key, request_hash, correlation_id, created_by)
			VALUES ($1,$2,$3,NULLIF($4,'')::uuid,$5,$6,$7::date,NULLIF($8,'')::date,$9::date,$10,$11,$12::date,$13::date,$14::date,
			        $15,$16,$17,$18,$19,$20,NULLIF($21,''),NULLIF($22,''),NULLIF($23,''),NULLIF($24,''),NULLIF($25,''),$26,$27,$28,$29,NULLIF($30,''),$31)
			ON CONFLICT (tenant_id, idempotency_key) DO NOTHING`,
			id, tenantID, p.LegalEntityID, p.ObligationID, p.JurisdictionCode, p.LicenceCode, p.IssueDate, p.StatedExpiryDate, p.AsOf,
			a.Outcome, status, until, renewal, grace, a.DaysToExpiry, p.RenewalOffsetDays, p.GraceOffsetDays, evidence, explain, decision,
			a.PackRef, a.PackVersion, a.PackVersionID, a.RuleID, a.RuleContentDigest, []byte(raw), []byte(p.Request), p.IdempotencyKey,
			p.RequestHash, p.CorrelationID, p.Actor)
		if err != nil {
			return storeErr(err)
		}
		if tag.RowsAffected() == 0 {
			// a concurrent request with the same key won; return its row if it is the same request
			var hash string
			e, err := scanLicenceWithHash(tx.QueryRow(ctx, `SELECT `+licenceColumns+`, request_hash FROM licence_evaluations
				WHERE tenant_id = $1 AND idempotency_key = $2`, tenantID, p.IdempotencyKey), &hash)
			if err != nil {
				return storeErr(err)
			}
			if hash != p.RequestHash {
				return ErrLicenceKeyConflict
			}
			out = e
			return nil
		}
		e, err := scanLicence(tx.QueryRow(ctx, `SELECT `+licenceColumns+` FROM licence_evaluations WHERE evaluation_id = $1 AND tenant_id = $2`, id, tenantID))
		if err != nil {
			return storeErr(err)
		}
		if err := insertLicenceEventTx(ctx, tx, e, p); err != nil {
			return err
		}
		out, created = e, true
		return nil
	})
	return out, created, err
}

func insertLicenceEventTx(ctx context.Context, tx pgx.Tx, e *domain.LicenceEvaluation, p domain.RecordLicenceParams) error {
	const eventType = "obligation.licence.evaluated"
	payload, err := json.Marshal(map[string]any{"evaluation_id": e.EvaluationID, "licence_code": e.LicenceCode, "outcome": e.Outcome,
		"licence_status": e.LicenceStatus, "valid_until": e.ValidUntil, "renewal_window_opens": e.RenewalWindowOpens,
		"grace_ends_on": e.GraceEndsOn, "renewal_offset_days": e.RenewalOffsetDays, "grace_offset_days": e.GraceOffsetDays,
		"obligation_id": e.ObligationID, "decision_id": e.DecisionID})
	if err != nil {
		return fmt.Errorf("event %q: marshal payload: %w", eventType, err)
	}
	sum := sha256.Sum256(payload)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	env := map[string]any{
		"event_id": "evt-" + uuid.NewString(), "event_type": eventType, "event_name": eventType, "event_version": "1.0",
		"payload_schema_version": "1.0", "schema_version": "1.0", "event_time": now, "emitted_at": now,
		"source_service": "obligations-svc", "emitting_service": "obligations-svc", "tenant_id": e.TenantID,
		"legal_entity_id": e.LegalEntityID, "jurisdiction": e.JurisdictionCode, "actor_id": e.CreatedBy,
		"subject":        map[string]any{"type": "LICENCE_EVALUATION", "id": e.EvaluationID},
		"correlation_id": p.CorrelationID, "idempotency_key": e.IdempotencyKey,
		"rule_refs": map[string]any{"decision_id": e.DecisionID, "pack_version_id": e.PackVersionID, "rule_id": e.RuleID,
			"rule_content_digest": e.RuleContentDigest},
		"payload_hash": "sha256:" + hex.EncodeToString(sum[:]), "payload": json.RawMessage(payload),
	}
	raw, err := json.Marshal(events.Canonical(env))
	if err != nil {
		return fmt.Errorf("event %q: marshal envelope: %w", eventType, err)
	}
	corr := p.CorrelationID
	if corr == "" {
		corr = "licence-" + e.EvaluationID
	}
	if _, err := tx.Exec(ctx, `INSERT INTO event_outbox (tenant_id, event_type, event_payload, correlation_id, destination)
		VALUES ($1, $2, $3, $4, 'KAFKA')`, e.TenantID, eventType, raw, corr); err != nil {
		return storeErr(err)
	}
	return nil
}

// GetLicenceEvaluation reads one evaluation of the tenant.
func (s *PgStore) GetLicenceEvaluation(ctx context.Context, tenantID, id string) (*domain.LicenceEvaluation, error) {
	var out *domain.LicenceEvaluation
	err := s.withTenantIDTx(ctx, tenantID, func(tx pgx.Tx) error {
		e, err := scanLicence(tx.QueryRow(ctx, `SELECT `+licenceColumns+` FROM licence_evaluations WHERE evaluation_id = $1 AND tenant_id = $2`, id, tenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrLicenceEvaluationNotFound
		}
		if err != nil {
			return storeErr(err)
		}
		out = e
		return nil
	})
	return out, err
}

// ListLicenceEvaluations lists a legal entity's evaluations, soonest expiry first.
func (s *PgStore) ListLicenceEvaluations(ctx context.Context, tenantID, legalEntityID, licenceCode string, limit int) ([]*domain.LicenceEvaluation, error) {
	out := []*domain.LicenceEvaluation{}
	err := s.withTenantIDTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+licenceColumns+` FROM licence_evaluations
			WHERE tenant_id = $4 AND legal_entity_id = $1 AND ($2 = '' OR licence_code = $2)
			ORDER BY valid_until NULLS LAST, evaluation_id LIMIT $3`, legalEntityID, licenceCode, limit, tenantID)
		if err != nil {
			return storeErr(err)
		}
		defer rows.Close()
		for rows.Next() {
			e, err := scanLicence(rows)
			if err != nil {
				return storeErr(err)
			}
			out = append(out, e)
		}
		return storeErr(rows.Err())
	})
	return out, err
}
