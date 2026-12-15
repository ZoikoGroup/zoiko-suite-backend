package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/tolerance"
)

// BR-04a: rule sets, their versions, and the pin a run holds (migration
// 000025). Governance only: nothing here decides that two records match.
//
// Pattern (DATA-07): versions are append-only; a draft is approved once, by a
// principal other than its creator, then is immutable; the version in effect
// is the latest approved one whose effective date has arrived; the rules'
// SHA-256 is re-verified every time a version is loaded, and a document that
// no longer hashes to its seal is an integrity failure, never silently used.

const (
	maxRuleSetName = 64
	maxReasonLen   = 500
)

const ruleVersionColumns = `rule_version_id::text, tenant_id::text, rule_set_id::text, legal_entity_id::text, version,
	rules, rules_sha256, effective_from::text, reason, created_by, created_at, approved_by, approved_at`

// scanRuleVersion reads a version and verifies it: the stored rules must parse
// and hash to the sealed digest.
func scanRuleVersion(row pgx.Row) (*domain.MatchingRuleVersion, error) {
	var v domain.MatchingRuleVersion
	var raw []byte
	if err := row.Scan(&v.RuleVersionID, &v.TenantID, &v.RuleSetID, &v.LegalEntityID, &v.Version, &raw, &v.RulesSHA256,
		&v.EffectiveFrom, &v.Reason, &v.CreatedBy, &v.CreatedAt, &v.ApprovedBy, &v.ApprovedAt); err != nil {
		return nil, err
	}
	rules, err := domain.ParseStoredMatchingRules(raw)
	if err != nil {
		return nil, fmt.Errorf("%w (version %s: %v)", domain.ErrMatchingRulesIntegrity, v.RuleVersionID, err)
	}
	digest, err := rules.StoredDigest()
	if err != nil || digest != strings.TrimSpace(v.RulesSHA256) {
		return nil, fmt.Errorf("%w (version %s)", domain.ErrMatchingRulesIntegrity, v.RuleVersionID)
	}
	v.Rules, v.RulesSHA256 = rules, digest
	v.Status = "DRAFT"
	if v.ApprovedBy != nil {
		v.Status = "APPROVED"
	}
	return &v, nil
}

func validateRuleRequest(rules domain.MatchingRules, effectiveFrom, reason string) (digest string, err error) {
	digest, err = rules.Digest()
	if err != nil {
		return "", err
	}
	if n := len(strings.TrimSpace(reason)); n < 1 || len(reason) > maxReasonLen {
		return "", fmt.Errorf("%w: reason is required (at most %d characters)", domain.ErrInvalidMatchingRules, maxReasonLen)
	}
	if effectiveFrom != "" {
		if d, perr := time.Parse("2006-01-02", effectiveFrom); perr != nil || d.Format("2006-01-02") != effectiveFrom {
			return "", fmt.Errorf("%w: effective_from must be a YYYY-MM-DD date", domain.ErrInvalidMatchingRules)
		}
	}
	return digest, nil
}

func (s *PgStore) enqueueRuleEvent(ctx context.Context, tx pgx.Tx, fact, tenantID, entityID, aggregateID, actor, corr string, data map[string]any) error {
	return s.enqueueReconciliationEvent(ctx, tx, "matching-rules."+fact, "reconciliation.matching-rules."+fact,
		tenantID, entityID, aggregateID, actor, corr, data)
}

func ruleVersionEvent(v *domain.MatchingRuleVersion) map[string]any {
	return map[string]any{
		"rule_set_id": v.RuleSetID, "rule_version_id": v.RuleVersionID, "tenant_id": v.TenantID,
		"legal_entity_id": v.LegalEntityID, "version": v.Version, "rules_sha256": v.RulesSHA256,
		"effective_from": v.EffectiveFrom, "uses_tolerance": v.Rules.UsesTolerance(),
	}
}

func insertRuleVersion(ctx context.Context, tx pgx.Tx, tenantID, entityID, setID string, version int64, rules domain.MatchingRules,
	digest, effectiveFrom, reason, principal string) (*domain.MatchingRuleVersion, error) {
	doc, err := json.Marshal(rules)
	if err != nil {
		return nil, err
	}
	return scanRuleVersion(tx.QueryRow(ctx, `
		INSERT INTO matching_rule_versions (tenant_id, legal_entity_id, rule_set_id, version, rules, rules_sha256,
			effective_from, reason, created_by)
		VALUES ($1, $2::uuid, $3::uuid, $4, $5::jsonb, $6, COALESCE(NULLIF($7, '')::date, CURRENT_DATE), $8, $9)
		RETURNING `+ruleVersionColumns, tenantID, entityID, setID, version, string(doc), digest, effectiveFrom, reason, principal))
}

// CreateMatchingRuleSet publishes a rule set with its first version, a draft.
func (s *PgStore) CreateMatchingRuleSet(ctx context.Context, tenantID, principal, correlationID string, req domain.CreateMatchingRuleSetRequest) (*domain.MatchingRuleSet, *domain.MatchingRuleVersion, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > maxRuleSetName || strings.TrimSpace(req.LegalEntityID) == "" || strings.TrimSpace(principal) == "" {
		return nil, nil, fmt.Errorf("%w: name (at most %d characters), legal_entity_id and an authenticated principal are required",
			domain.ErrInvalidMatchingRules, maxRuleSetName)
	}
	digest, err := validateRuleRequest(req.Rules, req.EffectiveFrom, req.Reason)
	if err != nil {
		return nil, nil, err
	}
	var set domain.MatchingRuleSet
	var version *domain.MatchingRuleVersion
	err = s.withRLSResult(ctx, tenantID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			INSERT INTO matching_rule_sets (tenant_id, legal_entity_id, name, created_by)
			VALUES ($1, $2::uuid, $3, $4)
			RETURNING rule_set_id::text, tenant_id::text, legal_entity_id::text, name, created_by, created_at`,
			tenantID, req.LegalEntityID, name, principal).
			Scan(&set.RuleSetID, &set.TenantID, &set.LegalEntityID, &set.Name, &set.CreatedBy, &set.CreatedAt); err != nil {
			return err
		}
		v, err := insertRuleVersion(ctx, tx, tenantID, set.LegalEntityID, set.RuleSetID, 1, req.Rules, digest, req.EffectiveFrom, req.Reason, principal)
		if err != nil {
			return err
		}
		version, set.LatestVersion = v, 1
		return s.enqueueRuleEvent(ctx, tx, "published", tenantID, set.LegalEntityID, v.RuleVersionID, principal, correlationID, ruleVersionEvent(v))
	}, func() (int, any) { return 201, map[string]any{"rule_set": set, "version": version} })
	if err != nil {
		return nil, nil, mapPgError(err)
	}
	return &set, version, nil
}

// lockRuleSet takes the set's row lock (serialising version creation and
// approval for the set) and returns its entity and latest version number.
func lockRuleSet(ctx context.Context, tx pgx.Tx, tenantID, setID string) (entityID string, latest int64, err error) {
	err = tx.QueryRow(ctx, `
		SELECT legal_entity_id::text FROM matching_rule_sets WHERE rule_set_id = $1::uuid AND tenant_id = $2 FOR UPDATE`,
		setID, tenantID).Scan(&entityID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, domain.ErrMatchingRuleSetNotFound
	}
	if err != nil {
		return "", 0, err
	}
	err = tx.QueryRow(ctx, `SELECT COALESCE(MAX(version), 0) FROM matching_rule_versions WHERE rule_set_id = $1::uuid AND tenant_id = $2`,
		setID, tenantID).Scan(&latest)
	return entityID, latest, err
}

// CreateMatchingRuleVersion publishes a new draft version of a set. The
// request names the latest version its author read; if another was published
// since, it is refused and the author must re-read.
func (s *PgStore) CreateMatchingRuleVersion(ctx context.Context, tenantID, ruleSetID, principal, correlationID string, req domain.CreateMatchingRuleVersionRequest) (*domain.MatchingRuleVersion, error) {
	if strings.TrimSpace(principal) == "" {
		return nil, fmt.Errorf("%w: an authenticated principal is required", domain.ErrInvalidMatchingRules)
	}
	digest, err := validateRuleRequest(req.Rules, req.EffectiveFrom, req.Reason)
	if err != nil {
		return nil, err
	}
	var out *domain.MatchingRuleVersion
	err = s.withRLSResult(ctx, tenantID, func(tx pgx.Tx) error {
		entityID, latest, err := lockRuleSet(ctx, tx, tenantID, ruleSetID)
		if err != nil {
			return err
		}
		if req.BasedOnVersion == nil || *req.BasedOnVersion != latest {
			return domain.ErrMatchingRuleVersionConflict
		}
		v, err := insertRuleVersion(ctx, tx, tenantID, entityID, ruleSetID, latest+1, req.Rules, digest, req.EffectiveFrom, req.Reason, principal)
		if err != nil {
			return err
		}
		out = v
		return s.enqueueRuleEvent(ctx, tx, "published", tenantID, entityID, v.RuleVersionID, principal, correlationID, ruleVersionEvent(v))
	}, func() (int, any) { return 201, out })
	if err != nil {
		return nil, mapPgError(err)
	}
	return out, nil
}

// ApproveMatchingRuleVersion approves a draft: by a principal other than its
// creator, once. The stored rules are re-verified against their digest first,
// so a document altered since it was written is never approved.
func (s *PgStore) ApproveMatchingRuleVersion(ctx context.Context, tenantID, ruleSetID string, version int64, principal, correlationID string) (*domain.MatchingRuleVersion, error) {
	if strings.TrimSpace(principal) == "" {
		return nil, fmt.Errorf("%w: an authenticated principal is required", domain.ErrInvalidMatchingRules)
	}
	var out *domain.MatchingRuleVersion
	err := s.withRLSResult(ctx, tenantID, func(tx pgx.Tx) error {
		entityID, _, err := lockRuleSet(ctx, tx, tenantID, ruleSetID)
		if err != nil {
			return err
		}
		v, err := scanRuleVersion(tx.QueryRow(ctx, `SELECT `+ruleVersionColumns+` FROM matching_rule_versions
			WHERE rule_set_id = $1::uuid AND tenant_id = $2 AND version = $3 FOR UPDATE`, ruleSetID, tenantID, version))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrMatchingRuleVersionNotFound
		}
		if err != nil {
			return err
		}
		if v.ApprovedBy != nil {
			return domain.ErrMatchingRuleVersionApproved
		}
		if v.CreatedBy == principal {
			return domain.ErrMatchingRuleSelfApproval
		}
		// A draft written under an older validator is held to the current
		// rules before it can become approved (and then immutable).
		if err := v.Rules.Validate(); err != nil {
			return err
		}
		approved, err := scanRuleVersion(tx.QueryRow(ctx, `
			UPDATE matching_rule_versions SET approved_by = $3, approved_at = now()
			WHERE rule_set_id = $1::uuid AND tenant_id = $2 AND version = $4 AND approved_by IS NULL
			RETURNING `+ruleVersionColumns, ruleSetID, tenantID, principal, version))
		if err != nil {
			return err
		}
		out = approved
		data := ruleVersionEvent(approved)
		data["approved_by"] = principal
		data["created_by"] = approved.CreatedBy
		return s.enqueueRuleEvent(ctx, tx, "approved", tenantID, entityID, approved.RuleVersionID, principal, correlationID, data)
	}, func() (int, any) { return 200, out })
	if err != nil {
		return nil, mapPgError(err)
	}
	return out, nil
}

// GetMatchingRuleSet returns a set and all its versions (every one verified
// against its digest).
func (s *PgStore) GetMatchingRuleSet(ctx context.Context, tenantID, ruleSetID string) (*domain.MatchingRuleSet, []domain.MatchingRuleVersion, error) {
	var set domain.MatchingRuleSet
	var versions []domain.MatchingRuleVersion
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT rule_set_id::text, tenant_id::text, legal_entity_id::text, name, created_by, created_at
			FROM matching_rule_sets WHERE rule_set_id = $1::uuid AND tenant_id = $2`, ruleSetID, tenantID).
			Scan(&set.RuleSetID, &set.TenantID, &set.LegalEntityID, &set.Name, &set.CreatedBy, &set.CreatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrMatchingRuleSetNotFound
		}
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+ruleVersionColumns+` FROM matching_rule_versions
			WHERE rule_set_id = $1::uuid AND tenant_id = $2 ORDER BY version`, ruleSetID, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			v, err := scanRuleVersion(rows)
			if err != nil {
				return err
			}
			versions = append(versions, *v)
			set.LatestVersion = v.Version
		}
		return rows.Err()
	})
	if err != nil {
		return nil, nil, mapPgError(err)
	}
	return &set, versions, nil
}

// ── pinning ──────────────────────────────────────────────────────────────────

const pinColumns = `run_id::text, tenant_id::text, legal_entity_id::text, rule_set_id::text, rule_version_id::text, rule_version,
	rules_sha256, resolution_date::text, pinned_by, pinned_at,
	tol_policy_id::text, tol_policy_version, tol_metric, tol_context, tol_absolute, tol_percentage, tol_date_days, tol_date_basis,
	tol_currency, tol_permitted_contexts, tol_effective_from::text, tol_approved_by, tol_approved_at, tol_resolved_as_of::text, tol_digest`

func scanPin(row pgx.Row) (*domain.RunMatchingPin, error) {
	var p domain.RunMatchingPin
	var (
		policyID, metric, ctxName, absolute, percentage, basis, currency, effective, approver, asOf, digest *string
		policyVersion, days                                                                                 *int
		permitted                                                                                           []string
		approvedAt                                                                                          *time.Time
	)
	if err := row.Scan(&p.RunID, &p.TenantID, &p.LegalEntityID, &p.RuleSetID, &p.RuleVersionID, &p.RuleVersion,
		&p.RulesSHA256, &p.ResolutionDate, &p.PinnedBy, &p.PinnedAt,
		&policyID, &policyVersion, &metric, &ctxName, &absolute, &percentage, &days, &basis,
		&currency, &permitted, &effective, &approver, &approvedAt, &asOf, &digest); err != nil {
		return nil, err
	}
	p.RulesSHA256 = strings.TrimSpace(p.RulesSHA256)
	if policyID != nil {
		p.Tolerance = &domain.PinnedToleranceView{
			PolicyID: *policyID, PolicyVersion: *policyVersion, Metric: *metric, Context: *ctxName,
			DateToleranceDays: *days, DateBasis: *basis, AbsoluteTolerance: *absolute, PercentageTolerance: *percentage,
			Currency: *currency, PermittedContexts: permitted, EffectiveFrom: *effective, ResolvedAsOf: *asOf,
			ApprovedBy: *approver, ApprovedAt: *approvedAt, PolicyDigest: strings.TrimSpace(*digest),
		}
	}
	return &p, nil
}

func loadPin(ctx context.Context, tx pgx.Tx, tenantID, runID string) (*domain.RunMatchingPin, error) {
	p, err := scanPin(tx.QueryRow(ctx, `SELECT `+pinColumns+` FROM reconciliation_run_matching_pins
		WHERE run_id = $1::uuid AND tenant_id = $2`, runID, tenantID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrRunMatchingRulesNotPinned
	}
	return p, err
}

// GetRunMatchingPin returns the matching configuration a run is pinned to.
func (s *PgStore) GetRunMatchingPin(ctx context.Context, tenantID, runID string) (*domain.RunMatchingPin, error) {
	var pin *domain.RunMatchingPin
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		p, err := loadPin(ctx, tx, tenantID, runID)
		pin = p
		return err
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return pin, nil
}

// effectiveRuleVersion is the approved version of the set whose effective
// date has arrived on date: the latest effective date, then the latest
// version (a later-numbered version dated earlier does not displace the one
// in effect).
func effectiveRuleVersion(ctx context.Context, tx pgx.Tx, tenantID, setID, date string) (*domain.MatchingRuleVersion, error) {
	v, err := scanRuleVersion(tx.QueryRow(ctx, `SELECT `+ruleVersionColumns+` FROM matching_rule_versions
		WHERE rule_set_id = $1::uuid AND tenant_id = $2 AND approved_by IS NOT NULL AND effective_from <= $3::date
		ORDER BY effective_from DESC, version DESC LIMIT 1`, setID, tenantID, date))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrNoEffectiveMatchingRules
	}
	return v, err
}

type runScope struct {
	entity, status string
	superseded     bool
}

func lockRun(ctx context.Context, tx pgx.Tx, tenantID, runID string, forUpdate bool) (runScope, error) {
	q := `SELECT legal_entity_id::text, status, superseded_by_run_id IS NOT NULL FROM reconciliation_runs
		WHERE run_id = $1::uuid AND tenant_id = $2`
	if forUpdate {
		q += ` FOR UPDATE`
	}
	var r runScope
	err := tx.QueryRow(ctx, q, runID, tenantID).Scan(&r.entity, &r.status, &r.superseded)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, domain.ErrRunNotFound
	}
	return r, err
}

// existingPinFor returns (pin, true) when the run already holds a pin for the
// same set, ErrRunMatchingRulesPinned when it holds one for another, and
// (nil, false) when it holds none.
func existingPinFor(ctx context.Context, tx pgx.Tx, tenantID, runID, setID string) (*domain.RunMatchingPin, bool, error) {
	p, err := loadPin(ctx, tx, tenantID, runID)
	if errors.Is(err, domain.ErrRunMatchingRulesNotPinned) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if p.RuleSetID != setID {
		return nil, false, domain.ErrRunMatchingRulesPinned
	}
	return p, true, nil
}

// BindMatchingRules pins the version of a rule set in effect today, and (when
// the rules reference one) the governed tolerance resolved for today, to a
// DRAFT run, once. Repeating the bind returns the sealed pin untouched. The
// pin date is the pin date, not the statement date: what governs a run is what
// was in force when it was pinned.
func (s *PgStore) BindMatchingRules(ctx context.Context, tenantID, runID, principal, correlationID string, req domain.BindMatchingRulesRequest) (*domain.RunMatchingPin, bool, error) {
	setID := strings.TrimSpace(req.RuleSetID)
	if setID == "" || strings.TrimSpace(principal) == "" {
		return nil, false, domain.ErrInvalidIdentifier
	}

	// Phase 1 — read: the run, any existing pin, the set, the version in effect today.
	var (
		entity, today string
		version       *domain.MatchingRuleVersion
		existing      *domain.RunMatchingPin
	)
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		run, err := lockRun(ctx, tx, tenantID, runID, false)
		if err != nil {
			return err
		}
		entity = run.entity
		if p, ok, err := existingPinFor(ctx, tx, tenantID, runID, setID); err != nil || ok {
			existing = p
			return err
		}
		var setEntity string
		if err := tx.QueryRow(ctx, `SELECT legal_entity_id::text FROM matching_rule_sets WHERE rule_set_id = $1::uuid AND tenant_id = $2`,
			setID, tenantID).Scan(&setEntity); errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrMatchingRuleSetNotFound
		} else if err != nil {
			return err
		}
		if setEntity != run.entity {
			return domain.ErrMatchingRulesEntityMismatch
		}
		if run.status != "DRAFT" || run.superseded {
			return domain.ErrRunNotPinnable
		}
		if err := tx.QueryRow(ctx, `SELECT CURRENT_DATE::text`).Scan(&today); err != nil {
			return err
		}
		version, err = effectiveRuleVersion(ctx, tx, tenantID, setID, today)
		return err
	})
	if err != nil {
		return nil, false, mapPgError(err)
	}
	if existing != nil {
		return existing, false, nil
	}

	// Phase 2 — the governed tolerance, outside any transaction (a network call).
	var tol *domain.PinnedTolerance
	if version.Rules.UsesTolerance() {
		tol, err = s.resolveTolerance(ctx, tenantID, principal, correlationID, entity, today, version.Rules)
		if err != nil {
			return nil, false, err
		}
	}

	// Phase 3 — seal: re-check under the run's lock, then pin.
	var pin *domain.RunMatchingPin
	created := false
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		run, err := lockRun(ctx, tx, tenantID, runID, true)
		if err != nil {
			return err
		}
		if p, ok, err := existingPinFor(ctx, tx, tenantID, runID, setID); err != nil || ok {
			pin = p // a concurrent bind of the same set won
			return err
		}
		if run.status != "DRAFT" || run.superseded {
			return domain.ErrRunNotPinnable
		}
		var nowDate string
		if err := tx.QueryRow(ctx, `SELECT CURRENT_DATE::text`).Scan(&nowDate); err != nil {
			return err
		}
		current, err := effectiveRuleVersion(ctx, tx, tenantID, setID, today)
		if err != nil {
			return err
		}
		if nowDate != today || current.RuleVersionID != version.RuleVersionID || current.RulesSHA256 != version.RulesSHA256 {
			return domain.ErrRuleResolutionChanged
		}
		if err := insertPin(ctx, tx, tenantID, runID, run.entity, setID, version, today, principal, correlationID, tol); err != nil {
			return err
		}
		p, err := loadPin(ctx, tx, tenantID, runID)
		if err != nil {
			return err
		}
		pin, created = p, true
		return s.enqueueRuleEvent(ctx, tx, "pinned", tenantID, run.entity, runID, principal, correlationID, pinEvent(p))
	})
	if err != nil {
		return nil, false, mapPgError(err)
	}
	return pin, created, nil
}

// resolveTolerance asks the single authority for the tolerance the rules
// reference, and refuses any answer that is not exactly the approved,
// effective policy asked for (the client checks too; the pin does not rely on
// it).
func (s *PgStore) resolveTolerance(ctx context.Context, tenantID, principal, correlationID, entity, asOf string, rules domain.MatchingRules) (*domain.PinnedTolerance, error) {
	if s.toleranceResolver == nil {
		return nil, domain.ErrToleranceUnavailable
	}
	pass, ok := rules.TolerancePass()
	if !ok || pass.Tolerance == nil {
		return nil, domain.ErrMatchingPinInvalid
	}
	q := tolerance.Query{TenantID: tenantID, PrincipalID: principal, LegalEntityID: entity,
		Metric: pass.Tolerance.Metric, Context: pass.Tolerance.Context, AsOf: asOf, CorrelationID: correlationID}
	t, err := s.toleranceResolver.Resolve(ctx, q)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, domain.ErrToleranceUnavailable
	}
	if t.TenantID != tenantID || t.LegalEntityID != entity || t.Metric != q.Metric || t.Context != q.Context || t.AsOf != asOf {
		return nil, domain.ErrMatchingPinInvalid
	}
	if t.PolicyDigest == "" || t.ComputeDigest() != t.PolicyDigest || t.ApprovedBy == "" {
		return nil, domain.ErrToleranceIntegrity
	}
	if t.DateBasis != "CALENDAR" {
		if t.DateBasis == "BUSINESS" {
			return nil, domain.ErrToleranceUnsupportedBasis
		}
		return nil, domain.ErrToleranceIntegrity
	}
	return t, nil
}

func insertPin(ctx context.Context, tx pgx.Tx, tenantID, runID, entity, setID string, v *domain.MatchingRuleVersion,
	today, principal, correlationID string, t *domain.PinnedTolerance) error {
	var (
		policyID                                                                          any
		policyVersion, days                                                               any
		metric, ctxName, absolute, percentage, base, basis, currency, effective, approver any
		permitted, approvedAt, asOf, digest                                               any
	)
	if t != nil {
		policyID, policyVersion, days = t.PolicyID, t.PolicyVersion, t.DateToleranceDays
		metric, ctxName, absolute, percentage, base = t.Metric, t.Context, t.AbsoluteTolerance, t.PercentageTolerance, t.PercentageBase
		basis, currency, effective, approver = t.DateBasis, t.Currency, t.EffectiveFrom, t.ApprovedBy
		permitted, approvedAt, asOf, digest = t.PermittedContexts, t.ApprovedAt, t.AsOf, t.PolicyDigest
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO reconciliation_run_matching_pins (run_id, tenant_id, legal_entity_id, rule_set_id, rule_version_id, rule_version,
			rules_sha256, resolution_date, pinned_by, correlation_id,
			tol_policy_id, tol_policy_version, tol_metric, tol_context, tol_absolute, tol_percentage, tol_percentage_base, tol_date_days,
			tol_date_basis, tol_currency, tol_permitted_contexts, tol_effective_from, tol_approved_by, tol_approved_at,
			tol_resolved_as_of, tol_digest)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6, $7, $8::date, $9, NULLIF($10, ''),
			$11::uuid, $12::int, $13, $14, $15, $16, $17, $18::int, $19, $20, $21::text[], $22::date, $23, $24::timestamptz, $25::date, $26)`,
		runID, tenantID, entity, setID, v.RuleVersionID, v.Version, v.RulesSHA256, today, principal, correlationID,
		policyID, policyVersion, metric, ctxName, absolute, percentage, base, days,
		basis, currency, permitted, effective, approver, approvedAt, asOf, digest)
	return err
}

func pinEvent(p *domain.RunMatchingPin) map[string]any {
	d := map[string]any{
		"run_id": p.RunID, "tenant_id": p.TenantID, "legal_entity_id": p.LegalEntityID, "rule_set_id": p.RuleSetID,
		"rule_version_id": p.RuleVersionID, "rule_version": p.RuleVersion, "rules_sha256": p.RulesSHA256,
		"resolution_date": p.ResolutionDate, "pinned_by": p.PinnedBy,
	}
	if t := p.Tolerance; t != nil {
		d["tolerance"] = map[string]any{
			"policy_id": t.PolicyID, "policy_version": t.PolicyVersion, "metric": t.Metric, "context": t.Context,
			"date_tolerance_days": t.DateToleranceDays, "date_basis": t.DateBasis, "policy_digest": t.PolicyDigest,
			"approved_by": t.ApprovedBy, "effective_from": t.EffectiveFrom,
		}
	}
	return d
}
