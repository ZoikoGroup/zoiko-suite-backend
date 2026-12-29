// Control links (migration 000018, 30 Nov 2026): which policy-svc control
// evidences an obligation. The link is the obligation's; the control is
// policy-svc's and is only referenced by control_ref. A link is ended, never
// deleted or edited, and each change is announced as obligation.updated with
// "control_links" in changed_fields (Doc 03 s8.5: obligation.updated covers
// attribute edits and link changes).
package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"zoiko.io/obligations-svc/internal/domain"
)

const controlLinkColumns = `link_id::text, obligation_id::text, control_ref, control_title, linked_by, linked_at,
	correlation_id, ended_at, ended_by, end_reason`

func scanControlLink(row pgx.Row) (*domain.ControlLink, error) {
	l := &domain.ControlLink{}
	err := row.Scan(&l.LinkID, &l.ObligationID, &l.ControlRef, &l.ControlTitle, &l.LinkedBy, &l.LinkedAt,
		&l.CorrelationID, &l.EndedAt, &l.EndedBy, &l.EndReason)
	return l, err
}

// lockObligationTx reads the obligation the link hangs off, under the
// caller's tenant, locked so a concurrent close and link cannot interleave.
func lockObligationTx(ctx context.Context, tx pgx.Tx, tenantID, obligationID string) (*domain.Obligation, error) {
	o, err := scanObligation(tx.QueryRow(ctx,
		`SELECT `+obligationColumns+` FROM obligations WHERE obligation_id = $1 AND tenant_id = $2 FOR UPDATE;`,
		obligationID, tenantID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(mapPgError(err), domain.ErrInvalidIdentifier) {
			return nil, domain.ErrObligationNotFound
		}
		return nil, fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
	}
	return o, nil
}

func controlLinkEvent(ctx context.Context, tx pgx.Tx, tenantID, change, actor, correlationID string, o *domain.Obligation, l *domain.ControlLink) error {
	return insertOutboxEventTx(ctx, tx, tenantID, "obligation.updated", correlationID,
		o.LegalEntityID, o.JurisdictionID, actor, map[string]any{
			"obligation_id":     o.ObligationID,
			"obligation_status": o.ObligationStatus,
			"changed_fields":    []string{"control_links"},
			"control_link": map[string]any{
				"change":      change,
				"link_id":     l.LinkID,
				"control_ref": l.ControlRef,
				"linked_at":   l.LinkedAt,
				"ended_at":    l.EndedAt,
				"end_reason":  l.EndReason,
			},
			"version": o.Version,
		})
}

// LinkControl records a live link. A control already linked (live) to the
// obligation is ErrControlLinkExists; a CLOSED obligation is final.
func (s *PgStore) LinkControl(ctx context.Context, p domain.LinkControlParams) (*domain.ControlLink, error) {
	var out *domain.ControlLink
	err := s.withTenantTx(ctx, func(tx pgx.Tx, tenantID string) error {
		o, err := lockObligationTx(ctx, tx, tenantID, p.ObligationID)
		if err != nil {
			return err
		}
		if domain.IsFinalObligationStatus(o.ObligationStatus) {
			return domain.ErrObligationClosed
		}
		title := strings.TrimSpace(p.ControlTitle)
		var titlePtr *string
		if title != "" {
			titlePtr = &title
		}
		var corr *string
		if p.CorrelationID != "" {
			corr = &p.CorrelationID
		}
		out, err = scanControlLink(tx.QueryRow(ctx, `
			INSERT INTO obligation_control_links (tenant_id, obligation_id, control_ref, control_title, linked_by, correlation_id)
			VALUES ($1, $2, $3, $4, $5, $6)
			RETURNING `+controlLinkColumns+`;`,
			tenantID, p.ObligationID, strings.TrimSpace(p.ControlRef), titlePtr, p.ActorPrincipalID, corr))
		if err != nil {
			if isUniqueViolation(err, "obligation_control_links_live_uq") {
				return domain.ErrControlLinkExists
			}
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
		}
		return controlLinkEvent(ctx, tx, tenantID, "linked", p.ActorPrincipalID, p.CorrelationID, o, out)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListControlLinks returns an obligation's links, oldest first. Ended links
// are included unless liveOnly: the history is the audit trail.
func (s *PgStore) ListControlLinks(ctx context.Context, obligationID string, liveOnly bool) ([]*domain.ControlLink, error) {
	var out []*domain.ControlLink
	err := s.withTenantTx(ctx, func(tx pgx.Tx, tenantID string) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM obligations WHERE obligation_id = $1 AND tenant_id = $2)`,
			obligationID, tenantID).Scan(&exists); err != nil {
			if errors.Is(mapPgError(err), domain.ErrInvalidIdentifier) {
				return domain.ErrObligationNotFound
			}
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
		}
		if !exists {
			return domain.ErrObligationNotFound
		}
		q := `SELECT ` + controlLinkColumns + ` FROM obligation_control_links WHERE tenant_id = $1 AND obligation_id = $2`
		if liveOnly {
			q += ` AND ended_at IS NULL`
		}
		rows, err := tx.Query(ctx, q+` ORDER BY linked_at, link_id`, tenantID, obligationID)
		if err != nil {
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
		}
		defer rows.Close()
		for rows.Next() {
			l, err := scanControlLink(rows)
			if err != nil {
				return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
			}
			out = append(out, l)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// EndControlLink ends a live link once. Ending an ended link is
// ErrControlLinkEnded, not a silent success: the first end's reason stands.
func (s *PgStore) EndControlLink(ctx context.Context, p domain.EndControlLinkParams) (*domain.ControlLink, error) {
	var out *domain.ControlLink
	err := s.withTenantTx(ctx, func(tx pgx.Tx, tenantID string) error {
		o, err := lockObligationTx(ctx, tx, tenantID, p.ObligationID)
		if err != nil {
			return err
		}
		cur, err := scanControlLink(tx.QueryRow(ctx,
			`SELECT `+controlLinkColumns+` FROM obligation_control_links
			 WHERE tenant_id = $1 AND obligation_id = $2 AND link_id = $3 FOR UPDATE;`,
			tenantID, p.ObligationID, p.LinkID))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) || errors.Is(mapPgError(err), domain.ErrInvalidIdentifier) {
				return domain.ErrControlLinkNotFound
			}
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
		}
		if cur.EndedAt != nil {
			return domain.ErrControlLinkEnded
		}
		out, err = scanControlLink(tx.QueryRow(ctx, `
			UPDATE obligation_control_links SET ended_at = now(), ended_by = $1, end_reason = $2
			WHERE tenant_id = $3 AND link_id = $4
			RETURNING `+controlLinkColumns+`;`,
			p.ActorPrincipalID, strings.TrimSpace(p.Reason), tenantID, p.LinkID))
		if err != nil {
			return fmt.Errorf("%w: %w", domain.ErrStoreUnavailable, err)
		}
		return controlLinkEvent(ctx, tx, tenantID, "ended", p.ActorPrincipalID, p.CorrelationID, o, out)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
