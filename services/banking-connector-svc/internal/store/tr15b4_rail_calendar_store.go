package store

// Rail calendar profiles (migration 016; tracker TR-15b4a; SPEC_DEVIATIONS B19). Proposed by one principal, approved by
// another; terms immutable; at most one ACTIVE profile of a bank and currency per date. Every query names the tenant as
// well as running under its row-level security.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/banking-connector-svc/internal/domain"
)

// RailCalendarStore is the rail calendar register.
type RailCalendarStore interface {
	// ProposeRailCalendarProfile records a PENDING_APPROVAL profile with its REF-10 snapshot. A retry with the same
	// request key and the same terms returns the first proposal (created=false); different terms are refused.
	ProposeRailCalendarProfile(ctx context.Context, p domain.ProposeRailCalendarParams, snap *domain.HolidayCalendarSnapshot) (*domain.RailCalendarProfile, bool, error)
	GetRailCalendarProfile(ctx context.Context, tenantID, profileID string) (*domain.RailCalendarProfile, error)
	// ListRailCalendarProfiles lists a tenant's profiles, newest first; empty filters match everything.
	ListRailCalendarProfiles(ctx context.Context, tenantID, bankIdentifier, currencyCode, status string) ([]domain.RailCalendarProfile, error)
	ApproveRailCalendarProfile(ctx context.Context, tenantID, profileID, approverID, note string) (*domain.RailCalendarProfile, error)
	RejectRailCalendarProfile(ctx context.Context, tenantID, profileID, approverID, note string) (*domain.RailCalendarProfile, error)
	RevokeRailCalendarProfile(ctx context.Context, tenantID, profileID, actorID, reason string) (*domain.RailCalendarProfile, error)
	// RailCalendarProfilesFor returns the ACTIVE profiles of a bank and currency covering date, and whether any ACTIVE
	// profile of the bank and currency exists at all (to tell an unknown calendar from a stale one).
	RailCalendarProfilesFor(ctx context.Context, tenantID, bankIdentifier, currencyCode, date string) ([]domain.RailCalendarProfile, bool, error)
}

const railProfileColumns = `profile_id, tenant_id, bank_identifier, currency_code, rail_code, availability, timezone, COALESCE(cutoff_time, ''),
	value_date_guaranteed, holiday_snapshot, to_json(closure_dates)::text, to_char(effective_from, 'YYYY-MM-DD'), to_char(effective_to, 'YYYY-MM-DD'),
	COALESCE(supersedes_profile_id, ''), evidence_ref, reason, content_digest, status, proposed_by, decided_by, decided_at, decision_note,
	revoked_by, revoked_at, revoke_reason, superseded_by_profile_id, superseded_at, created_at`

func scanRailProfile(row pgx.Row) (*domain.RailCalendarProfile, error) {
	var p domain.RailCalendarProfile
	var snap []byte
	var closures string
	err := row.Scan(&p.ProfileID, &p.TenantID, &p.BankIdentifier, &p.CurrencyCode, &p.RailCode, &p.Availability, &p.Timezone, &p.CutoffTime,
		&p.ValueDateGuaranteed, &snap, &closures, &p.EffectiveFrom, &p.EffectiveTo, &p.SupersedesProfileID, &p.EvidenceRef, &p.Reason,
		&p.ContentDigest, &p.Status, &p.ProposedBy, &p.DecidedBy, &p.DecidedAt, &p.DecisionNote, &p.RevokedBy, &p.RevokedAt, &p.RevokeReason,
		&p.SupersededBy, &p.SupersededAt, &p.CreatedAt)
	if err != nil {
		return nil, err
	}
	if len(snap) > 0 {
		var s domain.HolidayCalendarSnapshot
		if err := json.Unmarshal(snap, &s); err != nil {
			return nil, fmt.Errorf("decode holiday snapshot of profile %s: %w", p.ProfileID, err)
		}
		p.HolidayCalendar = &s
	}
	if err := json.Unmarshal([]byte(closures), &p.ClosureDates); err != nil {
		return nil, fmt.Errorf("decode closure dates of profile %s: %w", p.ProfileID, err)
	}
	if p.ClosureDates == nil {
		p.ClosureDates = []string{}
	}
	return &p, nil
}

func isExclusionViolation(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23P01" && pgErr.ConstraintName == constraint
}

func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (p *PgStore) ProposeRailCalendarProfile(ctx context.Context, params domain.ProposeRailCalendarParams, snap *domain.HolidayCalendarSnapshot) (*domain.RailCalendarProfile, bool, error) {
	params.Normalize()
	if err := params.Validate(); err != nil {
		return nil, false, err
	}
	if err := params.ValidateSnapshot(snap); err != nil {
		return nil, false, err
	}
	digest := domain.RailContentDigest(params, snap)
	var snapJSON []byte
	if snap != nil {
		b, err := json.Marshal(snap)
		if err != nil {
			return nil, false, err
		}
		snapJSON = b
	}
	var out *domain.RailCalendarProfile
	created := false
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		// A retry of the same request: the first proposal, if its terms are these.
		existing, err := scanRailProfile(tx.QueryRow(ctx, `SELECT `+railProfileColumns+` FROM bank_rail_calendar_profiles
			WHERE tenant_id = $1 AND request_key = $2`, params.TenantID, params.RequestKey))
		switch {
		case err == nil:
			if existing.ContentDigest != digest || existing.ProposedBy != params.ProposedBy {
				return domain.ErrRailProfileRequestReused
			}
			out = existing
			return nil
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		if params.SupersedesProfileID != "" {
			var bank, ccy, status string
			err := tx.QueryRow(ctx, `SELECT bank_identifier, currency_code, status FROM bank_rail_calendar_profiles
				WHERE tenant_id = $1 AND profile_id = $2`, params.TenantID, params.SupersedesProfileID).Scan(&bank, &ccy, &status)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && (bank != params.BankIdentifier || ccy != params.CurrencyCode || status != domain.RailProfileActive)) {
				return domain.ErrRailProfileSupersede
			}
			if err != nil {
				return err
			}
		}
		var code, digestRef *string
		var version *int
		if snap != nil {
			code, digestRef, version = &params.HolidayCalendarCode, &params.HolidayCalendarDigest, &params.HolidayCalendarVersion
		}
		out, err = scanRailProfile(tx.QueryRow(ctx, `
			INSERT INTO bank_rail_calendar_profiles (tenant_id, bank_identifier, currency_code, rail_code, availability, timezone, cutoff_time,
				value_date_guaranteed, holiday_calendar_code, holiday_calendar_version, holiday_calendar_digest, holiday_snapshot, closure_dates,
				effective_from, effective_to, supersedes_profile_id, evidence_ref, reason, content_digest, request_key, proposed_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13::date[], $14::date, $15::date, $16, $17, $18, $19, $20, $21)
			RETURNING `+railProfileColumns,
			params.TenantID, params.BankIdentifier, params.CurrencyCode, params.RailCode, params.Availability, params.Timezone,
			nullIfEmpty(params.CutoffTime), params.ValueDateGuaranteed, code, version, digestRef, snapJSON, params.ClosureDates,
			params.EffectiveFrom, params.EffectiveTo, nullIfEmpty(params.SupersedesProfileID), params.EvidenceRef, params.Reason, digest,
			params.RequestKey, params.ProposedBy))
		if err != nil {
			return err
		}
		created = true
		return nil
	})
	if err != nil && isUniqueViolation(err, "rail_profile_request_key_unique") {
		// A concurrent retry won the insert: answer as a retry does.
		existing, gerr := p.railProfileByRequestKey(ctx, params.TenantID, params.RequestKey)
		if gerr != nil {
			return nil, false, gerr
		}
		if existing.ContentDigest != digest || existing.ProposedBy != params.ProposedBy {
			return nil, false, domain.ErrRailProfileRequestReused
		}
		return existing, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return out, created, nil
}

func (p *PgStore) railProfileByRequestKey(ctx context.Context, tenantID, key string) (*domain.RailCalendarProfile, error) {
	var out *domain.RailCalendarProfile
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		out, err = scanRailProfile(tx.QueryRow(ctx, `SELECT `+railProfileColumns+` FROM bank_rail_calendar_profiles
			WHERE tenant_id = $1 AND request_key = $2`, tenantID, key))
		return err
	})
	return out, err
}

func (p *PgStore) GetRailCalendarProfile(ctx context.Context, tenantID, profileID string) (*domain.RailCalendarProfile, error) {
	var out *domain.RailCalendarProfile
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		out, err = scanRailProfile(tx.QueryRow(ctx, `SELECT `+railProfileColumns+` FROM bank_rail_calendar_profiles
			WHERE tenant_id = $1 AND profile_id = $2`, tenantID, profileID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrRailProfileNotFound
		}
		return err
	})
	return out, err
}

func (p *PgStore) ListRailCalendarProfiles(ctx context.Context, tenantID, bankIdentifier, currencyCode, status string) ([]domain.RailCalendarProfile, error) {
	out := []domain.RailCalendarProfile{}
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+railProfileColumns+` FROM bank_rail_calendar_profiles
			WHERE tenant_id = $1 AND ($2 = '' OR bank_identifier = $2) AND ($3 = '' OR currency_code = $3) AND ($4 = '' OR status = $4)
			ORDER BY created_at DESC, profile_id LIMIT 500`, tenantID, bankIdentifier, currencyCode, status)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			pr, err := scanRailProfile(rows)
			if err != nil {
				return err
			}
			out = append(out, *pr)
		}
		return rows.Err()
	})
	return out, err
}

// lockRailKey serializes every decision on one bank and currency of a tenant.
func lockRailKey(ctx context.Context, tx pgx.Tx, tenantID, bank, currency string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('rail-calendar:' || $1::text || ':' || $2::text || ':' || $3::text))`, tenantID, bank, currency)
	return err
}

// pendingForDecision loads and locks a profile for a decision, after taking its key's lock.
func pendingForDecision(ctx context.Context, tx pgx.Tx, tenantID, profileID string) (*domain.RailCalendarProfile, error) {
	var bank, ccy string
	err := tx.QueryRow(ctx, `SELECT bank_identifier, currency_code FROM bank_rail_calendar_profiles WHERE tenant_id = $1 AND profile_id = $2`,
		tenantID, profileID).Scan(&bank, &ccy)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrRailProfileNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := lockRailKey(ctx, tx, tenantID, bank, ccy); err != nil {
		return nil, err
	}
	return scanRailProfile(tx.QueryRow(ctx, `SELECT `+railProfileColumns+` FROM bank_rail_calendar_profiles
		WHERE tenant_id = $1 AND profile_id = $2 FOR UPDATE`, tenantID, profileID))
}

func (p *PgStore) ApproveRailCalendarProfile(ctx context.Context, tenantID, profileID, approverID, note string) (*domain.RailCalendarProfile, error) {
	var out *domain.RailCalendarProfile
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		pr, err := pendingForDecision(ctx, tx, tenantID, profileID)
		if err != nil {
			return err
		}
		if pr.Status != domain.RailProfilePending {
			return domain.ErrRailProfileNotPending
		}
		if pr.ProposedBy == approverID {
			return domain.ErrRailProfileSelfApproval
		}
		now := time.Now().UTC()
		if pr.SupersedesProfileID != "" {
			tag, err := tx.Exec(ctx, `UPDATE bank_rail_calendar_profiles SET status = 'SUPERSEDED', superseded_by_profile_id = $3, superseded_at = $4
				WHERE tenant_id = $1 AND profile_id = $2 AND status = 'ACTIVE' AND bank_identifier = $5 AND currency_code = $6`,
				tenantID, pr.SupersedesProfileID, pr.ProfileID, now, pr.BankIdentifier, pr.CurrencyCode)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return domain.ErrRailProfileSupersede
			}
		}
		var overlapping string
		err = tx.QueryRow(ctx, `SELECT profile_id FROM bank_rail_calendar_profiles
			WHERE tenant_id = $1 AND bank_identifier = $2 AND currency_code = $3 AND status = 'ACTIVE' AND profile_id <> $4
			  AND effective_from <= $6::date AND effective_to >= $5::date LIMIT 1`,
			tenantID, pr.BankIdentifier, pr.CurrencyCode, pr.ProfileID, pr.EffectiveFrom, pr.EffectiveTo).Scan(&overlapping)
		if err == nil {
			return fmt.Errorf("%w (profile %s)", domain.ErrRailProfileOverlap, overlapping)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		out, err = scanRailProfile(tx.QueryRow(ctx, `UPDATE bank_rail_calendar_profiles SET status = 'ACTIVE', decided_by = $3, decided_at = $4, decision_note = $5
			WHERE tenant_id = $1 AND profile_id = $2 RETURNING `+railProfileColumns, tenantID, profileID, approverID, now, note))
		return err
	})
	if isExclusionViolation(err, "rail_profile_no_active_overlap") {
		return nil, domain.ErrRailProfileOverlap
	}
	return out, err
}

func (p *PgStore) RejectRailCalendarProfile(ctx context.Context, tenantID, profileID, approverID, note string) (*domain.RailCalendarProfile, error) {
	var out *domain.RailCalendarProfile
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		pr, err := pendingForDecision(ctx, tx, tenantID, profileID)
		if err != nil {
			return err
		}
		if pr.Status != domain.RailProfilePending {
			return domain.ErrRailProfileNotPending
		}
		if pr.ProposedBy == approverID {
			return domain.ErrRailProfileSelfApproval
		}
		out, err = scanRailProfile(tx.QueryRow(ctx, `UPDATE bank_rail_calendar_profiles SET status = 'REJECTED', decided_by = $3, decided_at = now(), decision_note = $4
			WHERE tenant_id = $1 AND profile_id = $2 RETURNING `+railProfileColumns, tenantID, profileID, approverID, note))
		return err
	})
	return out, err
}

func (p *PgStore) RevokeRailCalendarProfile(ctx context.Context, tenantID, profileID, actorID, reason string) (*domain.RailCalendarProfile, error) {
	var out *domain.RailCalendarProfile
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		pr, err := pendingForDecision(ctx, tx, tenantID, profileID)
		if err != nil {
			return err
		}
		if pr.Status != domain.RailProfileActive {
			return domain.ErrRailProfileNotRevocable
		}
		out, err = scanRailProfile(tx.QueryRow(ctx, `UPDATE bank_rail_calendar_profiles SET status = 'REVOKED', revoked_by = $3, revoked_at = now(), revoke_reason = $4
			WHERE tenant_id = $1 AND profile_id = $2 RETURNING `+railProfileColumns, tenantID, profileID, actorID, reason))
		return err
	})
	return out, err
}

func (p *PgStore) RailCalendarProfilesFor(ctx context.Context, tenantID, bankIdentifier, currencyCode, date string) ([]domain.RailCalendarProfile, bool, error) {
	var out []domain.RailCalendarProfile
	anyActive := false
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+railProfileColumns+` FROM bank_rail_calendar_profiles
			WHERE tenant_id = $1 AND bank_identifier = $2 AND currency_code = $3 AND status = 'ACTIVE'
			  AND effective_from <= $4::date AND effective_to >= $4::date
			ORDER BY profile_id`, tenantID, bankIdentifier, currencyCode, date)
		if err != nil {
			return err
		}
		for rows.Next() {
			pr, err := scanRailProfile(rows)
			if err != nil {
				rows.Close()
				return err
			}
			out = append(out, *pr)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(out) > 0 {
			anyActive = true
			return nil
		}
		return tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bank_rail_calendar_profiles
			WHERE tenant_id = $1 AND bank_identifier = $2 AND currency_code = $3 AND status = 'ACTIVE')`,
			tenantID, bankIdentifier, currencyCode).Scan(&anyActive)
	})
	return out, anyActive, err
}
