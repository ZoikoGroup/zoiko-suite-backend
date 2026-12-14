package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/retention-registry-svc/internal/domain"
	"zoiko.io/retention-registry-svc/internal/outbox"
)

const targetColumns = `target_id, legal_hold_id, target_type, target_ref, created_by_principal_id, created_at,
	receipt_outcome, receipt_scope_revision, receipt_connector_version, receipt_protected_version_count,
	receipt_checkpoint_at, receipt_failure_reason, receipt_recorded_by_principal_id, receipt_recorded_at`

func scanTarget(row pgx.Row, holdScope int) (*domain.HoldTarget, error) {
	t := &domain.HoldTarget{}
	if err := row.Scan(&t.TargetID, &t.LegalHoldID, &t.TargetType, &t.TargetRef, &t.CreatedBy, &t.CreatedAt,
		&t.ReceiptOutcome, &t.ReceiptScopeRevision, &t.ConnectorVersion, &t.ProtectedVersionCount,
		&t.CheckpointAt, &t.FailureReason, &t.ReceiptRecordedBy, &t.ReceiptRecordedAt); err != nil {
		return nil, err
	}
	t.State = domain.ComputeTargetState(t.ReceiptOutcome, t.ReceiptScopeRevision, holdScope)
	return t, nil
}

func isTerminal(status string) bool {
	return status == domain.HoldStatusReleased || status == domain.HoldStatusVoided
}

// AddHoldTarget registers a system the hold must be preserved in.
func (s *PgStore) AddHoldTarget(ctx context.Context, in domain.AddTargetInput, correlationID string, outboxEvents ...outbox.Event) (*domain.HoldTarget, error) {
	var out *domain.HoldTarget
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		h, err := lockHold(ctx, tx, in.HoldID, in.CallerTenantID)
		if err != nil {
			return err
		}
		if isTerminal(h.HoldStatus) {
			return domain.ErrHoldWrongState
		}
		row := tx.QueryRow(ctx, `
			INSERT INTO hold_targets (target_id, legal_hold_id, tenant_id, target_type, target_ref, created_by_principal_id)
			VALUES ($1, $2, $3, $4, $5, $6)
			RETURNING `+targetColumns,
			uuid.NewString(), h.LegalHoldID, h.TenantID, in.TargetType, in.TargetRef, in.Actor)
		t, err := scanTarget(row, h.ScopeRevision)
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return domain.ErrTargetExists
			}
			return err
		}
		if err := insertHoldEvent(ctx, tx, h, "TARGET_ADDED", in.Actor, correlationID,
			map[string]any{"target_id": t.TargetID, "target_type": t.TargetType, "target_ref": t.TargetRef}); err != nil {
			return err
		}
		for _, e := range outboxEvents {
			if err := outbox.Insert(ctx, tx, e); err != nil {
				return fmt.Errorf("insert outbox event: %w", err)
			}
		}
		out = t
		return nil
	})
	return out, passDomain(err, "add hold target")
}

// ListHoldTargets returns the hold's targets and the coverage computed from them.
func (s *PgStore) ListHoldTargets(ctx context.Context, holdID, callerTenantID string) (*domain.HoldCoverage, error) {
	var out domain.HoldCoverage
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		if callerTenantID == "" {
			return domain.ErrTenantMissing
		}
		if _, err := uuid.Parse(holdID); err != nil {
			return domain.ErrLegalHoldNotFound
		}
		var scope int
		err := tx.QueryRow(ctx, `SELECT scope_revision FROM legal_holds
			WHERE legal_hold_id = $1 AND (tenant_id IS NULL OR tenant_id = $2::uuid)`, holdID, callerTenantID).Scan(&scope)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrLegalHoldNotFound
		}
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+targetColumns+` FROM hold_targets WHERE legal_hold_id = $1 ORDER BY created_at, target_id`, holdID)
		if err != nil {
			return err
		}
		defer rows.Close()
		var ts []domain.HoldTarget
		for rows.Next() {
			t, err := scanTarget(rows, scope)
			if err != nil {
				return err
			}
			ts = append(ts, *t)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		out = domain.BuildCoverage(holdID, scope, ts)
		return nil
	})
	if err != nil {
		return nil, passDomain(err, "list hold targets")
	}
	return &out, nil
}

// RecordTargetReceipt stores a repository's receipt. A receipt whose scope_revision
// is not the hold's current one is refused and not recorded, so an acknowledgement
// of the old scope can never count for an amended hold.
func (s *PgStore) RecordTargetReceipt(ctx context.Context, in domain.ReceiptInput, correlationID string, outboxEvents ...outbox.Event) (*domain.HoldTarget, error) {
	var out *domain.HoldTarget
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		h, err := lockHold(ctx, tx, in.HoldID, in.CallerTenantID)
		if err != nil {
			return err
		}
		if !domain.BlocksDisposal(h.HoldStatus) {
			// Only a protecting hold has anything to acknowledge.
			return domain.ErrHoldWrongState
		}
		if in.ScopeRevision != h.ScopeRevision {
			return domain.ErrReceiptStale
		}
		row := tx.QueryRow(ctx, `
			UPDATE hold_targets SET
				receipt_outcome = $3, receipt_scope_revision = $4, receipt_connector_version = NULLIF($5, ''),
				receipt_protected_version_count = $6, receipt_checkpoint_at = $7, receipt_failure_reason = NULLIF($8, ''),
				receipt_recorded_by_principal_id = $9, receipt_recorded_at = now()
			WHERE target_id = $1 AND legal_hold_id = $2
			RETURNING `+targetColumns,
			in.TargetID, h.LegalHoldID, in.Outcome, in.ScopeRevision, in.ConnectorVersion,
			in.ProtectedVersionCount, in.CheckpointAt, in.FailureReason, in.Actor)
		t, err := scanTarget(row, h.ScopeRevision)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrTargetNotFound
		}
		if err != nil {
			return err
		}
		if err := insertHoldEvent(ctx, tx, h, "RECEIPT_RECORDED", in.Actor, correlationID, map[string]any{
			"target_id": t.TargetID, "target_ref": t.TargetRef, "outcome": in.Outcome,
			"scope_revision": in.ScopeRevision, "connector_version": in.ConnectorVersion,
		}); err != nil {
			return err
		}
		for _, e := range outboxEvents {
			if err := outbox.Insert(ctx, tx, e); err != nil {
				return fmt.Errorf("insert outbox event: %w", err)
			}
		}
		out = t
		return nil
	})
	return out, passDomain(err, "record target receipt")
}

// AmendLegalHold changes what a hold says under the row lock. Enforcement scope
// (record class, tenant, entity) is not an input, so a protecting hold keeps
// protecting throughout. scope_revision moves only when scope text or custodians
// change, which makes earlier receipts stale.
func (s *PgStore) AmendLegalHold(ctx context.Context, in domain.AmendInput, correlationID string, outboxEvents ...outbox.Event) (*domain.LegalHold, error) {
	var out *domain.LegalHold
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		h, err := lockHold(ctx, tx, in.ID, in.CallerTenantID)
		if err != nil {
			return err
		}
		if err := checkRevision(h, &in.ExpectedRevision); err != nil {
			return err
		}
		if h.HoldStatus != domain.HoldStatusDraft && h.HoldStatus != domain.HoldStatusActive {
			return domain.ErrHoldWrongState
		}
		reason, ok := domain.NormaliseText(in.Reason)
		if !ok {
			return domain.ErrHoldReasonRequired
		}
		changes := map[string]any{}
		scopeChanged := false
		if in.ScopeDescription != nil && *in.ScopeDescription != h.ScopeDescription {
			changes["scope_description"] = map[string]any{"from": h.ScopeDescription, "to": *in.ScopeDescription}
			h.ScopeDescription, scopeChanged = *in.ScopeDescription, true
		}
		if in.CustodiansObjects != nil && !sameStrings(*in.CustodiansObjects, h.CustodiansObjects) {
			changes["custodians_objects"] = map[string]any{"from": h.CustodiansObjects, "to": *in.CustodiansObjects}
			h.CustodiansObjects, scopeChanged = *in.CustodiansObjects, true
		}
		if in.Authority != nil && *in.Authority != h.Authority {
			changes["authority"] = map[string]any{"from": h.Authority, "to": *in.Authority}
			h.Authority = *in.Authority
		}
		strChange := func(name string, cur **string, next *string) {
			if next != nil && (*cur == nil || **cur != *next) {
				changes[name] = map[string]any{"from": *cur, "to": *next}
				v := *next
				*cur = &v
			}
		}
		strChange("title", &h.Title, in.Title)
		strChange("matter_ref", &h.MatterRef, in.MatterRef)
		strChange("owner_principal_id", &h.OwnerPrincipalID, in.OwnerPrincipalID)
		if in.ReviewCadenceDays != nil && (h.ReviewCadenceDays == nil || *h.ReviewCadenceDays != *in.ReviewCadenceDays) {
			changes["review_cadence_days"] = map[string]any{"from": h.ReviewCadenceDays, "to": *in.ReviewCadenceDays}
			v := *in.ReviewCadenceDays
			h.ReviewCadenceDays = &v
		}
		if len(changes) == 0 {
			return domain.ErrAmendNoChange
		}
		h.Revision++
		if scopeChanged {
			h.ScopeRevision++
		}
		custodians := h.CustodiansObjects
		if custodians == nil {
			custodians = []string{}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE legal_holds SET scope_description = $2, custodians_objects = $3, authority = $4,
				title = $5, matter_ref = $6, owner_principal_id = $7, review_cadence_days = $8,
				revision = $9, scope_revision = $10
			WHERE legal_hold_id = $1`,
			h.LegalHoldID, h.ScopeDescription, mustJSON(custodians), h.Authority,
			h.Title, h.MatterRef, h.OwnerPrincipalID, h.ReviewCadenceDays, h.Revision, h.ScopeRevision); err != nil {
			return err
		}
		if err := insertHoldEvent(ctx, tx, h, "AMENDED", in.Actor, correlationID,
			map[string]any{"reason": reason, "changes": changes, "scope_revision": h.ScopeRevision}); err != nil {
			return err
		}
		for _, e := range outboxEvents {
			if err := outbox.Insert(ctx, tx, e); err != nil {
				return fmt.Errorf("insert outbox event: %w", err)
			}
		}
		h.Decorate(time.Now().UTC())
		out = h
		return nil
	})
	return out, passDomain(err, "amend legal hold")
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if strings.TrimSpace(a[i]) != strings.TrimSpace(b[i]) {
			return false
		}
	}
	return true
}

// passDomain returns domain errors unchanged and wraps anything else.
func passDomain(err error, what string) error {
	if err == nil {
		return nil
	}
	for _, d := range []error{domain.ErrLegalHoldNotFound, domain.ErrTenantMissing, domain.ErrHoldWrongState,
		domain.ErrHoldStaleRevision, domain.ErrHoldReasonRequired, domain.ErrHoldSelfDecision,
		domain.ErrTargetNotFound, domain.ErrTargetExists, domain.ErrReceiptStale, domain.ErrAmendNoChange} {
		if errors.Is(err, d) {
			return err
		}
	}
	return fmt.Errorf("%s: %w", what, err)
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("[]")
	}
	return b
}
