package store

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"zoiko.io/privacy-rights-svc/internal/domain"
)

// ListRegister returns one page of the tenant's cases, newest first, with each case's
// manifest count. The tenant comes from the verified context via withTenant, so RLS
// scopes the rows; there is no tenant argument to get wrong.
func (s *PgStore) ListRegister(ctx context.Context, f domain.RegisterFilter) (*domain.RegisterPage, error) {
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	page := &domain.RegisterPage{Data: []domain.RegisterEntry{}}
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+prefixed("r", requestColumns)+`,
			       (SELECT count(*) FROM discovery_manifests m WHERE m.request_id = r.request_id)
			FROM rights_requests r
			WHERE ($1 = '' OR r.status = $1)
			  AND ($2 = '' OR r.right_family = $2)
			  AND ($3 = '' OR r.jurisdiction = $3)
			  AND ($4 = '' OR ($4 = 'VERIFIED') = r.identity_verified)
			  AND (NOT $5 OR r.status <> 'CLOSED')
			  AND ($6::timestamptz IS NULL OR (r.created_at, r.request_id) < ($6, $7::uuid))
			ORDER BY r.created_at DESC, r.request_id DESC
			LIMIT $8`,
			string(f.Status), string(f.RightFamily), f.Jurisdiction, f.IdentityState, f.OpenOnly,
			f.AfterCreatedAt, nilIfEmpty(f.AfterRequestID), limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		now := time.Now().UTC()
		for rows.Next() {
			var e domain.RegisterEntry
			r, err := scanRequestWith(rows, &e.DiscoveryManifestCount)
			if err != nil {
				return err
			}
			e.RightsRequest = *r.WithCanonicalResponseFields()
			e.DeadlineState = domain.DeadlineNotConfigured
			if e.Status != domain.StatusClosed {
				d := int(now.Sub(e.CreatedAt).Hours() / 24)
				e.OpenAgeDays = &d
			}
			page.Data = append(page.Data, e)
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg ListRegister failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	if len(page.Data) > limit {
		page.Data = page.Data[:limit]
		last := page.Data[limit-1]
		page.NextCursor = EncodeRegisterCursor(last.CreatedAt, last.RequestID)
	}
	return page, nil
}

// SummariseRegister counts the tenant's cases.
func (s *PgStore) SummariseRegister(ctx context.Context, now time.Time) (*domain.RegisterSummary, error) {
	sum := &domain.RegisterSummary{
		AsOf: now, ByRightFamily: map[string]int{}, ClosedByOutcome: map[string]int{},
		DeadlineState:       domain.DeadlineNotConfigured,
		DeadlineStateReason: "deadlines are owned by workflow-svc (ZS-SVC-W-001 §14.1); no overdue or due-soon count can be derived here",
	}
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT count(*),
			       count(*) FILTER (WHERE status <> 'CLOSED'),
			       count(*) FILTER (WHERE status = 'CLOSED'),
			       count(*) FILTER (WHERE status <> 'CLOSED' AND NOT identity_verified),
			       count(*) FILTER (WHERE status <> 'CLOSED' AND NOT EXISTS (SELECT 1 FROM discovery_manifests m WHERE m.request_id = rights_requests.request_id))
			FROM rights_requests`).Scan(&sum.Total, &sum.Open, &sum.Closed, &sum.OpenUnverified, &sum.OpenNoManifest); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT right_family, count(*) FROM rights_requests WHERE status <> 'CLOSED' GROUP BY right_family`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var k string
			var n int
			if err := rows.Scan(&k, &n); err != nil {
				rows.Close()
				return err
			}
			sum.ByRightFamily[k] = n
		}
		rows.Close()
		rows, err = tx.Query(ctx, `SELECT COALESCE(outcome, 'UNRECORDED'), count(*) FROM rights_requests WHERE status = 'CLOSED' GROUP BY 1`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k string
			var n int
			if err := rows.Scan(&k, &n); err != nil {
				return err
			}
			sum.ClosedByOutcome[k] = n
		}
		return rows.Err()
	})
	if err != nil {
		s.log.Error("pg SummariseRegister failed", zap.Error(err))
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return sum, nil
}

// prefixed qualifies a comma-separated column list with a table alias.
func prefixed(alias, cols string) string {
	parts := strings.Split(cols, ",")
	for i, p := range parts {
		parts[i] = alias + "." + strings.TrimSpace(p)
	}
	return strings.Join(parts, ", ")
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// EncodeRegisterCursor / DecodeRegisterCursor make the keyset cursor opaque. It carries
// a timestamp and a case id only, never anything about the subject.
func EncodeRegisterCursor(createdAt time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(createdAt.UTC().Format(time.RFC3339Nano) + "|" + id))
}

func DecodeRegisterCursor(c string) (time.Time, string, error) {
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
