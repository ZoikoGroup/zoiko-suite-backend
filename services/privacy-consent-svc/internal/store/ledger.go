package store

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"zoiko.io/privacy-consent-svc/internal/domain"
)

// derivedLedgerCTE yields one row per (subject_ref, purpose_id) with the status derived
// by the same rule as resolveTx: INVALIDATED beats WITHDRAWN beats EXPIRED beats the
// receipt's own captured action. Keep the two in step.
const derivedLedgerCTE = `
	WITH latest AS (
		SELECT DISTINCT ON (subject_ref, purpose_id)
			consent_receipt_id, subject_ref, purpose_id, notice_version_id, action, capture_channel,
			created_at, is_proxy, is_offline_import, receipt_integrity_hash, expires_at
		FROM consent_receipts
		ORDER BY subject_ref, purpose_id, created_at DESC, consent_receipt_id DESC
	), derived AS (
		SELECT l.*,
			w.withdrawal_receipt_id, w.created_at AS withdrawn_at, w.propagation_correlation_id,
			i.created_at AS invalidated_at,
			COALESCE(p.total, 0) AS prop_total, COALESCE(p.acked, 0) AS prop_acked, COALESCE(p.failed, 0) AS prop_failed,
			CASE
				WHEN i.consent_receipt_id IS NOT NULL THEN 'INVALIDATED'
				WHEN w.consent_receipt_id IS NOT NULL THEN 'WITHDRAWN'
				WHEN l.expires_at IS NOT NULL AND l.expires_at <= now() THEN 'EXPIRED'
				ELSE l.action
			END AS status
		FROM latest l
		LEFT JOIN withdrawal_receipts w ON w.consent_receipt_id = l.consent_receipt_id
		LEFT JOIN consent_invalidations i ON i.consent_receipt_id = l.consent_receipt_id
		LEFT JOIN (
			SELECT withdrawal_receipt_id, count(*) AS total,
			       count(*) FILTER (WHERE status = 'ACKNOWLEDGED') AS acked,
			       count(*) FILTER (WHERE status = 'FAILED') AS failed
			FROM withdrawal_propagation_targets GROUP BY withdrawal_receipt_id
		) p ON p.withdrawal_receipt_id = w.withdrawal_receipt_id
	)`

// ListLedger returns one page of the tenant's consent ledger, newest first.
func (s *PgStore) ListLedger(ctx context.Context, f domain.LedgerFilter) (*domain.LedgerPage, error) {
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var after any
	if f.AfterCreatedAt != nil {
		after = *f.AfterCreatedAt
	}
	var afterID any
	if f.AfterReceiptID != "" {
		afterID = f.AfterReceiptID
	}
	page := &domain.LedgerPage{Data: []domain.LedgerEntry{}}
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, derivedLedgerCTE+`
			SELECT consent_receipt_id, subject_ref, purpose_id, status, action, capture_channel, notice_version_id,
			       created_at, expires_at, is_proxy, is_offline_import, receipt_integrity_hash,
			       withdrawn_at, withdrawal_receipt_id, propagation_correlation_id, invalidated_at,
			       prop_total, prop_acked, prop_failed
			FROM derived
			WHERE ($1 = '' OR status = $1)
			  AND ($2 = '' OR purpose_id = $2)
			  AND ($3 = '' OR capture_channel = $3)
			  AND ($4::timestamptz IS NULL OR (created_at, consent_receipt_id) < ($4, $5::uuid))
			ORDER BY created_at DESC, consent_receipt_id DESC
			LIMIT $6`,
			string(f.Status), f.PurposeID, f.CaptureChannel, after, afterID, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e domain.LedgerEntry
			var pTotal, pAcked, pFailed int
			if err := rows.Scan(&e.ConsentReceiptID, &e.SubjectRef, &e.PurposeID, &e.Status, &e.CapturedAction, &e.CaptureChannel,
				&e.NoticeVersionID, &e.CapturedAt, &e.ExpiresAt, &e.IsProxy, &e.IsOfflineImport, &e.EvidenceHash,
				&e.WithdrawnAt, &e.WithdrawalReceiptID, &e.PropagationCorrelationID, &e.InvalidatedAt,
				&pTotal, &pAcked, &pFailed); err != nil {
				return err
			}
			e.PropagationState = domain.PropagationNotApplicable
			if e.Status == domain.ConsentStatusWithdrawn {
				e.PropagationState = domain.ComputePropagationState(pTotal, pAcked, pFailed)
			}
			page.Data = append(page.Data, e)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg ListLedger failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if len(page.Data) > limit {
		page.Data = page.Data[:limit]
		last := page.Data[limit-1]
		page.NextCursor = EncodeLedgerCursor(last.CapturedAt, last.ConsentReceiptID)
	}
	return page, nil
}

// SummariseLedger counts the tenant's subject/purpose pairs by derived status.
func (s *PgStore) SummariseLedger(ctx context.Context, now time.Time) (*domain.LedgerSummary, error) {
	sum := &domain.LedgerSummary{AsOf: now, ByStatus: map[string]int{}, WithdrawnByPropagation: map[string]int{},
		PropagationNote: "a withdrawal is CONFIRMED only when at least one downstream target is declared and every declared target has acknowledged; with none declared it stays UNCONFIRMED"}
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, derivedLedgerCTE+` SELECT status, prop_total, prop_acked, prop_failed FROM derived`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var st string
			var pTotal, pAcked, pFailed int
			if err := rows.Scan(&st, &pTotal, &pAcked, &pFailed); err != nil {
				return err
			}
			sum.ByStatus[st]++
			sum.Total++
			if st == string(domain.ConsentStatusWithdrawn) {
				state := domain.ComputePropagationState(pTotal, pAcked, pFailed)
				sum.WithdrawnByPropagation[state]++
				if state != domain.PropagationConfirmed {
					sum.WithdrawnNoPropagationEvidence++
				}
			}
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg SummariseLedger failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return sum, nil
}

// EncodeLedgerCursor / DecodeLedgerCursor make the keyset cursor opaque. It carries a
// timestamp and a receipt id only.
func EncodeLedgerCursor(at time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(at.UTC().Format(time.RFC3339Nano) + "|" + id))
}

func DecodeLedgerCursor(c string) (time.Time, string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, "", err
	}
	ts, id, ok := strings.Cut(string(raw), "|")
	if !ok {
		return time.Time{}, "", errors.New("malformed cursor")
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return time.Time{}, "", err
	}
	if _, err := uuid.Parse(id); err != nil {
		return time.Time{}, "", err
	}
	return t, id, nil
}

// ListNoticeVersions returns one page of the tenant's notice versions, newest first.
// Scoping comes from RLS on notices/notice_versions through withTenant. Content hashes
// are returned as stored; the notice text itself is not held here.
func (s *PgStore) ListNoticeVersions(ctx context.Context, f domain.NoticeVersionFilter) (*domain.NoticeVersionPage, error) {
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var after, afterID any
	if f.AfterCreatedAt != nil {
		after = *f.AfterCreatedAt
		afterID = f.AfterVersionID
	}
	page := &domain.NoticeVersionPage{Data: []domain.NoticeVersion{}}
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+noticeVersionColumnsJoined+`
			FROM notice_versions nv
			WHERE ($1 = '' OR nv.version_status = $1)
			  AND ($2 = '' OR nv.locale = $2)
			  AND ($3 = '' OR nv.audience = $3)
			  AND ($4::timestamptz IS NULL OR (nv.created_at, nv.notice_version_id) < ($4, $5::uuid))
			ORDER BY nv.created_at DESC, nv.notice_version_id DESC
			LIMIT $6`,
			string(f.Status), f.Locale, f.Audience, after, afterID, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			v, err := scanNoticeVersion(rows)
			if err != nil {
				return err
			}
			page.Data = append(page.Data, *v)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg ListNoticeVersions failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if len(page.Data) > limit {
		page.Data = page.Data[:limit]
		last := page.Data[limit-1]
		page.NextCursor = EncodeLedgerCursor(last.CreatedAt, last.NoticeVersionID)
	}
	return page, nil
}
