package store

// LEG-12 register feed persistence (migration 000019). Every method takes the tenant explicitly: the intake worker acts
// outside any request, and the console handlers pass the caller's tenant. The row-level security policy still decides
// what a transaction sees.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/obligations-svc/internal/domain"
)

// ErrFeedRuleNotFound is returned for a rule id that is not in the caller's tenant.
var ErrFeedRuleNotFound = errors.New("register feed rule not found")

// ErrFeedIntakeNotFound is returned for an intake id that is not in the caller's tenant.
var ErrFeedIntakeNotFound = errors.New("register feed intake not found")

// ErrFeedRuleRetired is returned when retiring a rule that is already retired.
var ErrFeedRuleRetired = errors.New("register feed rule already retired")

const feedRuleColumns = `rule_id, tenant_id, source_service, event_type, jurisdiction_code, COALESCE(jurisdiction_path,''), anchor_path,
	anchor_kind, rule_obligation_code, obligation_definition_id, clock_class, due_soon_days, reason, created_by, created_at,
	retired_at, COALESCE(retired_by,''), COALESCE(retire_reason,'')`

func scanFeedRule(row pgx.Row) (*domain.FeedRule, error) {
	var r domain.FeedRule
	if err := row.Scan(&r.RuleID, &r.TenantID, &r.SourceService, &r.EventType, &r.JurisdictionCode, &r.JurisdictionPath, &r.AnchorPath,
		&r.AnchorKind, &r.RuleObligationCode, &r.ObligationDefinitionID, &r.ClockClass, &r.DueSoonDays, &r.Reason, &r.CreatedBy, &r.CreatedAt,
		&r.RetiredAt, &r.RetiredBy, &r.RetireReason); err != nil {
		return nil, err
	}
	return &r, nil
}

// CreateFeedRule adds a rule. Rules are never edited: a change is a new rule and the retirement of the old.
func (s *PgStore) CreateFeedRule(ctx context.Context, tenantID string, req domain.CreateFeedRuleRequest, actor string) (*domain.FeedRule, error) {
	var out *domain.FeedRule
	err := s.withTenantIDTx(ctx, tenantID, func(tx pgx.Tx) error {
		r, err := scanFeedRule(tx.QueryRow(ctx, `INSERT INTO register_feed_rules
			(tenant_id, source_service, event_type, jurisdiction_code, jurisdiction_path, anchor_path, anchor_kind, rule_obligation_code,
			 obligation_definition_id, clock_class, due_soon_days, reason, created_by)
			VALUES ($1,$2,$3,$4,NULLIF($5,''),$6,$7,$8,$9,$10,$11,$12,$13) RETURNING `+feedRuleColumns,
			tenantID, req.SourceService, req.EventType, req.JurisdictionCode, req.JurisdictionPath, req.AnchorPath, req.AnchorKind,
			req.RuleObligationCode, req.ObligationDefinitionID, req.ClockClass, req.DueSoonDays, req.Reason, actor))
		if err != nil {
			return feedErr(err)
		}
		out = r
		return nil
	})
	return out, err
}

// ListFeedRules lists the tenant's rules, active ones unless includeRetired.
func (s *PgStore) ListFeedRules(ctx context.Context, tenantID, eventType string, includeRetired bool) ([]*domain.FeedRule, error) {
	out := []*domain.FeedRule{}
	err := s.withTenantIDTx(ctx, tenantID, func(tx pgx.Tx) error {
		q := `SELECT ` + feedRuleColumns + ` FROM register_feed_rules WHERE ($1 = '' OR event_type = $1)`
		if !includeRetired {
			q += ` AND retired_at IS NULL`
		}
		rows, err := tx.Query(ctx, q+` ORDER BY created_at DESC, rule_id LIMIT 500`, eventType)
		if err != nil {
			return feedErr(err)
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanFeedRule(rows)
			if err != nil {
				return feedErr(err)
			}
			out = append(out, r)
		}
		return feedErr(rows.Err())
	})
	return out, err
}

// RetireFeedRule retires a rule; the rows it already produced stay as they are.
func (s *PgStore) RetireFeedRule(ctx context.Context, tenantID, ruleID, actor, reason string) (*domain.FeedRule, error) {
	var out *domain.FeedRule
	err := s.withTenantIDTx(ctx, tenantID, func(tx pgx.Tx) error {
		r, err := scanFeedRule(tx.QueryRow(ctx, `UPDATE register_feed_rules SET retired_at = now(), retired_by = $3, retire_reason = $4
			WHERE rule_id = $1 AND tenant_id = $2 AND retired_at IS NULL RETURNING `+feedRuleColumns, ruleID, tenantID, actor, reason))
		if errors.Is(err, pgx.ErrNoRows) {
			if _, gerr := scanFeedRule(tx.QueryRow(ctx, `SELECT `+feedRuleColumns+` FROM register_feed_rules WHERE rule_id = $1 AND tenant_id = $2`, ruleID, tenantID)); gerr == nil {
				return ErrFeedRuleRetired
			}
			return ErrFeedRuleNotFound
		}
		if err != nil {
			return feedErr(err)
		}
		out = r
		return nil
	})
	return out, err
}

// FeedRulesForEvent returns the active rules that name an event type for a source service.
func (s *PgStore) FeedRulesForEvent(ctx context.Context, tenantID, sourceService, eventType string) ([]*domain.FeedRule, error) {
	out := []*domain.FeedRule{}
	err := s.withTenantIDTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+feedRuleColumns+` FROM register_feed_rules
			WHERE event_type = $1 AND (source_service = $2 OR $2 = '') AND retired_at IS NULL ORDER BY created_at, rule_id`, eventType, sourceService)
		if err != nil {
			return feedErr(err)
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanFeedRule(rows)
			if err != nil {
				return feedErr(err)
			}
			out = append(out, r)
		}
		return feedErr(rows.Err())
	})
	return out, err
}

// GetFeedRule reads one rule, retired or not.
func (s *PgStore) GetFeedRule(ctx context.Context, tenantID, ruleID string) (*domain.FeedRule, error) {
	var out *domain.FeedRule
	err := s.withTenantIDTx(ctx, tenantID, func(tx pgx.Tx) error {
		r, err := scanFeedRule(tx.QueryRow(ctx, `SELECT `+feedRuleColumns+` FROM register_feed_rules WHERE rule_id = $1 AND tenant_id = $2`, ruleID, tenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrFeedRuleNotFound
		}
		if err != nil {
			return feedErr(err)
		}
		out = r
		return nil
	})
	return out, err
}

const feedIntakeColumns = `intake_id, tenant_id, source_event_id, source_service, event_type, source_object_type, source_object_id,
	COALESCE(legal_entity_id::text,''), COALESCE(jurisdiction_code,''), COALESCE(rule_id::text,''), COALESCE(to_char(anchor_date,'YYYY-MM-DD'),''),
	COALESCE(event_basis,''), outcome, detail, COALESCE(calculation_outcome,''), COALESCE(decision_id,''), COALESCE(obligation_id::text,''),
	COALESCE(clock_id::text,''), attempts, first_seen_at, evaluated_at, event, event_time`

func scanFeedIntake(row pgx.Row) (*domain.FeedIntake, error) {
	var i domain.FeedIntake
	var detail []byte
	if err := row.Scan(&i.IntakeID, &i.TenantID, &i.SourceEventID, &i.SourceService, &i.EventType, &i.SourceObjectType, &i.SourceObjectID,
		&i.LegalEntityID, &i.JurisdictionCode, &i.RuleID, &i.AnchorDate, &i.EventBasis, &i.Outcome, &detail, &i.CalculationOutcome,
		&i.DecisionID, &i.ObligationID, &i.ClockID, &i.Attempts, &i.FirstSeenAt, &i.EvaluatedAt, &i.Event, &i.EventTime); err != nil {
		return nil, err
	}
	i.Detail = map[string]any{}
	_ = json.Unmarshal(detail, &i.Detail)
	return &i, nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// InsertFeedIntake records the first outcome for an (event, rule). created is false when the event was already
// recorded for that rule (a redelivery): the existing row is returned and nothing changes.
func (s *PgStore) InsertFeedIntake(ctx context.Context, in domain.FeedIntake, actor string) (*domain.FeedIntake, bool, error) {
	detail, _ := json.Marshal(in.Detail)
	var out *domain.FeedIntake
	created := false
	err := s.withTenantIDTx(ctx, in.TenantID, func(tx pgx.Tx) error {
		row, err := scanFeedIntake(tx.QueryRow(ctx, `INSERT INTO register_feed_intake
			(tenant_id, source_event_id, source_service, event_type, source_object_type, source_object_id, legal_entity_id, jurisdiction_code,
			 rule_id, anchor_date, event_basis, outcome, detail, event, event_time, calculation_outcome, decision_id, obligation_id, clock_id)
			VALUES ($1,$2,$3,$4,$5,$6,NULLIF($7,'')::uuid,NULLIF($8,''),NULLIF($9,'')::uuid,NULLIF($10,'')::date,NULLIF($11,''),$12,$13,$14,$15,
			        NULLIF($16,''),NULLIF($17,''),NULLIF($18,'')::uuid,NULLIF($19,'')::uuid)
			ON CONFLICT (tenant_id, source_event_id, (COALESCE(rule_id, '00000000-0000-0000-0000-000000000000'::uuid))) DO NOTHING
			RETURNING `+feedIntakeColumns,
			in.TenantID, in.SourceEventID, in.SourceService, in.EventType, in.SourceObjectType, in.SourceObjectID, in.LegalEntityID, in.JurisdictionCode,
			in.RuleID, in.AnchorDate, in.EventBasis, in.Outcome, detail, []byte(in.Event), in.EventTime, in.CalculationOutcome, in.DecisionID,
			in.ObligationID, in.ClockID))
		switch {
		case err == nil:
			created = true
			out = row
			_, aerr := tx.Exec(ctx, `INSERT INTO register_feed_attempts (tenant_id, intake_id, outcome, calculation_outcome, detail, actor)
				VALUES ($1,$2,$3,NULLIF($4,''),$5,$6)`, in.TenantID, row.IntakeID, row.Outcome, row.CalculationOutcome, detail, actor)
			return feedErr(aerr)
		case errors.Is(err, pgx.ErrNoRows):
			existing, gerr := scanFeedIntake(tx.QueryRow(ctx, `SELECT `+feedIntakeColumns+` FROM register_feed_intake
				WHERE tenant_id = $1 AND source_event_id = $2 AND COALESCE(rule_id, '00000000-0000-0000-0000-000000000000'::uuid) = COALESCE(NULLIF($3,'')::uuid, '00000000-0000-0000-0000-000000000000'::uuid)`,
				in.TenantID, in.SourceEventID, in.RuleID))
			if gerr != nil {
				return feedErr(gerr)
			}
			out = existing
			return nil
		default:
			return feedErr(err)
		}
	})
	return out, created, err
}

// UpdateFeedIntake records a re-evaluation: the new outcome replaces the old on the row, attempts counts it, and the
// attempt is appended. A started or superseded row is final.
func (s *PgStore) UpdateFeedIntake(ctx context.Context, tenantID, intakeID string, in domain.FeedIntake, actor string) (*domain.FeedIntake, error) {
	detail, _ := json.Marshal(in.Detail)
	var out *domain.FeedIntake
	err := s.withTenantIDTx(ctx, tenantID, func(tx pgx.Tx) error {
		row, err := scanFeedIntake(tx.QueryRow(ctx, `UPDATE register_feed_intake SET outcome = $3, detail = $4, calculation_outcome = NULLIF($5,''),
			decision_id = NULLIF($6,''), obligation_id = NULLIF($7,'')::uuid, clock_id = NULLIF($8,'')::uuid, anchor_date = NULLIF($9,'')::date,
			jurisdiction_code = NULLIF($10,''), attempts = attempts + 1, evaluated_at = now()
			WHERE intake_id = $1 AND tenant_id = $2 RETURNING `+feedIntakeColumns,
			intakeID, tenantID, in.Outcome, detail, in.CalculationOutcome, in.DecisionID, in.ObligationID, in.ClockID, in.AnchorDate, in.JurisdictionCode))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrFeedIntakeNotFound
		}
		if err != nil {
			return feedErr(err)
		}
		out = row
		_, aerr := tx.Exec(ctx, `INSERT INTO register_feed_attempts (tenant_id, intake_id, outcome, calculation_outcome, detail, actor)
			VALUES ($1,$2,$3,NULLIF($4,''),$5,$6)`, tenantID, intakeID, in.Outcome, in.CalculationOutcome, detail, actor)
		return feedErr(aerr)
	})
	return out, err
}

// GetFeedIntake reads one intake row with its stored event.
func (s *PgStore) GetFeedIntake(ctx context.Context, tenantID, intakeID string) (*domain.FeedIntake, error) {
	var out *domain.FeedIntake
	err := s.withTenantIDTx(ctx, tenantID, func(tx pgx.Tx) error {
		row, err := scanFeedIntake(tx.QueryRow(ctx, `SELECT `+feedIntakeColumns+` FROM register_feed_intake WHERE intake_id = $1 AND tenant_id = $2`, intakeID, tenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrFeedIntakeNotFound
		}
		if err != nil {
			return feedErr(err)
		}
		out = row
		return nil
	})
	return out, err
}

// ListFeedIntake lists intake rows, newest evaluation first. GapsOnly leaves out started clocks and superseded rows.
func (s *PgStore) ListFeedIntake(ctx context.Context, tenantID string, f domain.FeedIntakeFilter) ([]*domain.FeedIntake, error) {
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 100
	}
	out := []*domain.FeedIntake{}
	err := s.withTenantIDTx(ctx, tenantID, func(tx pgx.Tx) error {
		q := `SELECT ` + feedIntakeColumns + ` FROM register_feed_intake WHERE tenant_id = $1`
		args := []any{tenantID}
		add := func(cond string, v any) {
			args = append(args, v)
			q += fmt.Sprintf(" AND "+cond, len(args))
		}
		if f.LegalEntityID != "" {
			add("legal_entity_id = $%d::uuid", f.LegalEntityID)
		}
		if f.Outcome != "" {
			add("outcome = $%d", f.Outcome)
		}
		if f.GapsOnly {
			q += ` AND outcome NOT IN ('CLOCK_STARTED','SUPERSEDED')`
		}
		args = append(args, f.Limit)
		rows, err := tx.Query(ctx, q+fmt.Sprintf(` ORDER BY evaluated_at DESC, intake_id LIMIT $%d`, len(args)), args...)
		if err != nil {
			return feedErr(err)
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanFeedIntake(rows)
			if err != nil {
				return feedErr(err)
			}
			out = append(out, r)
		}
		return feedErr(rows.Err())
	})
	return out, err
}

// FeedIntakeCounts returns the number of rows per outcome for one legal entity.
func (s *PgStore) FeedIntakeCounts(ctx context.Context, tenantID, legalEntityID string) (map[string]int, error) {
	out := map[string]int{}
	err := s.withTenantIDTx(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT outcome, count(*) FROM register_feed_intake WHERE tenant_id = $1 AND legal_entity_id = $2::uuid GROUP BY outcome`, tenantID, legalEntityID)
		if err != nil {
			return feedErr(err)
		}
		defer rows.Close()
		for rows.Next() {
			var o string
			var n int
			if err := rows.Scan(&o, &n); err != nil {
				return feedErr(err)
			}
			out[o] = n
		}
		return feedErr(rows.Err())
	})
	return out, err
}

// FeedRuleRefusal reports whether err is a database refusal of a feed rule or intake write (a guard trigger or check).
func FeedRuleRefusal(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "23514" || pgErr.Code == "23505")
}

// feedErr is storeErr for the register feed: a check or guard-trigger refusal is a refusal of the feed row, not of a
// clock command.
func feedErr(err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23514" {
		return fmt.Errorf("%w: %s", domain.ErrFeedRuleInvalid, pgErr.Message)
	}
	return storeErr(err)
}
