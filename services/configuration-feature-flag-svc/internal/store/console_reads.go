package store

// Console reads (CFG-FE-1, 29 Dec 2026). The governed surface had commands and
// single-record GETs but no way to list what exists, so no console could show
// definitions, change sets awaiting approval, live emergency changes, kill
// switches or drift. These reads are additive and never write.
//
// Visibility: every list returns the caller's own tenant rows plus the
// environment-wide (tenant_id IS NULL) rows, never another tenant's. They run
// with the ops visibility (withOps) and filter on the caller's tenant
// explicitly, because several tables' policies read all rows (release plans,
// attestations, drift, retirements) and the bare pool would otherwise hide
// tenant rows on the FORCE-RLS tables.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/configuration-feature-flag-svc/internal/domain"
)

// ConsoleFilter narrows a console list. Zero values mean "no filter".
type ConsoleFilter struct {
	CallerTenantID string
	// IncludeTenant / IncludeGlobal choose which halves of the caller's view
	// are returned (the handler sets them from the caller's grants on the
	// governed lists; the open lists set both).
	IncludeTenant bool
	IncludeGlobal bool
	Status        string
	Environment   string
	Key           string
	Query         string
	ActiveOnly    bool
	Limit         int
}

// DefinitionListItem is a working declaration plus its latest published
// version, so a register can show "v3 · published 2 Dec" without N reads.
type DefinitionListItem struct {
	domain.ConfigDefinition
	LatestVersion           *int       `json:"latest_version,omitempty"`
	LatestPublishedAt       *time.Time `json:"latest_published_at,omitempty"`
	LatestApprovalReference *string    `json:"latest_approval_reference,omitempty"`
}

// LayerOverride is one current INV-07 override row.
type LayerOverride struct {
	OverrideID           string          `json:"override_id"`
	Key                  string          `json:"key"`
	Environment          string          `json:"environment"`
	TenantID             *string         `json:"tenant_id,omitempty"`
	Layer                string          `json:"layer"`
	ScopeID              *string         `json:"scope_id,omitempty"`
	Value                json.RawMessage `json:"value"`
	EffectiveFrom        time.Time       `json:"effective_from"`
	CreatedByPrincipalID string          `json:"created_by_principal_id"`
}

// ConsoleSummary is the KPI read behind the console header.
type ConsoleSummary struct {
	DefinitionsPublished   int            `json:"definitions_published"`
	DefinitionsDraft       int            `json:"definitions_draft"`
	DefinitionsRetired     int            `json:"definitions_retired"`
	ChangesByStatus        map[string]int `json:"changes_by_status"`
	EmergencyByStatus      map[string]int `json:"emergency_by_status"`
	RetrospectivesOverdue  int            `json:"retrospectives_overdue"`
	KillSwitchesActive     int            `json:"kill_switches_active"`
	DriftOpen              int            `json:"drift_open"`
	OverridesByLayer       map[string]int `json:"overrides_by_layer"`
	FlagsCurrent           int            `json:"flags_current"`
	ConfigEntriesCurrent   int            `json:"config_entries_current"`
	FlagsRetired           int            `json:"flags_retired"`
	SnapshotsByEnvironment map[string]int `json:"snapshots_by_environment"`
	Environments           []string       `json:"environments"`
	GeneratedAt            time.Time      `json:"generated_at"`
}

func clampLimit(n int) int {
	if n <= 0 {
		return 200
	}
	if n > 500 {
		return 500
	}
	return n
}

// scopeClause builds "(tenant_id = $n OR tenant_id IS NULL)" for the halves the
// filter includes, appending the tenant argument when needed. With neither half
// it matches nothing.
func scopeClause(f ConsoleFilter, args *[]any) string {
	switch {
	case f.IncludeTenant && f.IncludeGlobal:
		*args = append(*args, f.CallerTenantID)
		return fmt.Sprintf("(tenant_id = $%d OR tenant_id IS NULL)", len(*args))
	case f.IncludeTenant:
		*args = append(*args, f.CallerTenantID)
		return fmt.Sprintf("tenant_id = $%d", len(*args))
	case f.IncludeGlobal:
		return "tenant_id IS NULL"
	default:
		return "FALSE"
	}
}

func (s *PgStore) consoleQuery(ctx context.Context, q string, args []any, each func(pgx.Rows) error) error {
	err := s.withOps(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if err := each(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	})
	if err != nil {
		return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return nil
}

// ListDefinitions lists working declarations with their latest published
// version. Declarations are platform-wide (no tenant column).
func (s *PgStore) ListDefinitions(ctx context.Context, f ConsoleFilter) ([]*DefinitionListItem, error) {
	args := []any{}
	where := []string{"TRUE"}
	if f.Query != "" {
		args = append(args, "%"+strings.ToLower(f.Query)+"%")
		where = append(where, fmt.Sprintf("(lower(d.key) LIKE $%d OR lower(d.owner) LIKE $%d)", len(args), len(args)))
	}
	if f.Status != "" {
		args = append(args, strings.ToUpper(f.Status))
		where = append(where, fmt.Sprintf("d.lifecycle = $%d", len(args)))
	}
	args = append(args, clampLimit(f.Limit))
	cols := strings.ReplaceAll(definitionColumns, "\n\t", "\n\td.")
	q := `SELECT ` + cols + `, v.version, v.published_at, v.approval_reference
		FROM config_definitions d
		LEFT JOIN LATERAL (
			SELECT version, published_at, approval_reference FROM config_definition_versions
			WHERE definition_id = d.definition_id ORDER BY version DESC LIMIT 1) v ON TRUE
		WHERE ` + strings.Join(where, " AND ") + fmt.Sprintf(` ORDER BY d.updated_at DESC, d.key LIMIT $%d`, len(args))
	out := []*DefinitionListItem{}
	err := s.consoleQuery(ctx, q, args, func(rows pgx.Rows) error {
		it := &DefinitionListItem{}
		d := &it.ConfigDefinition
		var allowed, defaultValue, validation, deprecation, regions []byte
		if err := rows.Scan(
			&d.DefinitionID, &d.Key, &d.Owner, &d.ValueType, &d.SafetyClass,
			&allowed, &defaultValue, &d.FallbackPolicy, &d.Sensitivity,
			&validation, &d.EffectiveModel, &d.Lifecycle, &deprecation,
			&d.FlagClass, &d.RetirementDeadline,
			&d.CreatedByPrincipalID, &d.UpdatedByPrincipalID, &d.CreatedAt, &d.UpdatedAt,
			&regions, &d.RecordVersion,
			&it.LatestVersion, &it.LatestPublishedAt, &it.LatestApprovalReference,
		); err != nil {
			return err
		}
		if len(regions) > 0 {
			_ = json.Unmarshal(regions, &d.AllowedRegions)
		}
		if len(allowed) > 0 {
			_ = json.Unmarshal(allowed, &d.AllowedScopes)
		}
		d.DefaultValue = clampJSON(defaultValue)
		d.Validation = clampJSON(validation)
		d.Deprecation = clampJSON(deprecation)
		out = append(out, it)
		return nil
	})
	return out, err
}

// ListChanges lists governed change sets, newest first.
func (s *PgStore) ListChanges(ctx context.Context, f ConsoleFilter) ([]*domain.ConfigChange, error) {
	args := []any{}
	where := []string{scopeClause(f, &args)}
	if f.Status != "" {
		args = append(args, strings.ToUpper(f.Status))
		where = append(where, fmt.Sprintf("status = $%d", len(args)))
	}
	if f.Environment != "" {
		args = append(args, f.Environment)
		where = append(where, fmt.Sprintf("environment = $%d", len(args)))
	}
	args = append(args, clampLimit(f.Limit))
	q := `SELECT ` + changeColumns + ` FROM config_changes WHERE ` + strings.Join(where, " AND ") +
		fmt.Sprintf(` ORDER BY created_at DESC LIMIT $%d`, len(args))
	out := []*domain.ConfigChange{}
	err := s.consoleQuery(ctx, q, args, func(rows pgx.Rows) error {
		c, err := scanChange(rows)
		if err != nil {
			return err
		}
		out = append(out, c)
		return nil
	})
	return out, err
}

// ListEmergencyChanges lists break-glass changes, newest first.
func (s *PgStore) ListEmergencyChanges(ctx context.Context, f ConsoleFilter) ([]*domain.EmergencyChange, error) {
	args := []any{}
	where := []string{scopeClause(f, &args)}
	if f.Status != "" {
		args = append(args, strings.ToUpper(f.Status))
		where = append(where, fmt.Sprintf("status = $%d", len(args)))
	}
	args = append(args, clampLimit(f.Limit))
	q := `SELECT emergency_change_id, key, new_value, environment, tenant_id, reason, incident_id,
		       actor_principal_id, expires_at, activated_config_entry_id, prior_config_entry_id,
		       COALESCE(reverted_to_prior, false), status, retrospective_due_at, retrospective_closed_at,
		       created_at, COALESCE(kind, ''), activated_at, COALESCE(had_prior, false),
		       retrospective_reference, record_version
		FROM emergency_changes WHERE ` + strings.Join(where, " AND ") +
		fmt.Sprintf(` ORDER BY created_at DESC LIMIT $%d`, len(args))
	out := []*domain.EmergencyChange{}
	err := s.consoleQuery(ctx, q, args, func(rows pgx.Rows) error {
		e := &domain.EmergencyChange{}
		if err := rows.Scan(&e.EmergencyChangeID, &e.Key, &e.NewValue, &e.Environment, &e.TenantID,
			&e.Reason, &e.IncidentID, &e.ActorPrincipalID, &e.ExpiresAt, &e.ActivatedConfigEntryID,
			&e.PriorConfigEntryID, &e.RevertedToPrior, &e.Status, &e.RetrospectiveDueAt,
			&e.RetrospectiveClosedAt, &e.CreatedAt, &e.Kind, &e.ActivatedAt, &e.HadPrior,
			&e.RetrospectiveReference, &e.RecordVersion); err != nil {
			return err
		}
		out = append(out, e)
		return nil
	})
	return out, err
}

// ListKillSwitches lists kill switches, newest first; ActiveOnly keeps those
// not yet lifted and not past expiry.
func (s *PgStore) ListKillSwitches(ctx context.Context, f ConsoleFilter) ([]*domain.KillSwitch, error) {
	args := []any{}
	where := []string{scopeClause(f, &args)}
	if f.ActiveOnly {
		where = append(where, "expired_at IS NULL AND expires_at > now()")
	}
	if f.Key != "" {
		args = append(args, f.Key)
		where = append(where, fmt.Sprintf("flag_key = $%d", len(args)))
	}
	args = append(args, clampLimit(f.Limit))
	q := `SELECT kill_switch_id, flag_key, environment, tenant_id, reason, COALESCE(incident_id, ''),
		       safe_behavior, expires_at, expired_at, created_by_principal_id, created_at, record_version
		FROM kill_switches WHERE ` + strings.Join(where, " AND ") + fmt.Sprintf(` ORDER BY created_at DESC LIMIT $%d`, len(args))
	out := []*domain.KillSwitch{}
	err := s.consoleQuery(ctx, q, args, func(rows pgx.Rows) error {
		k := &domain.KillSwitch{}
		if err := rows.Scan(&k.KillSwitchID, &k.FlagKey, &k.Environment, &k.TenantID, &k.Reason, &k.IncidentID,
			&k.SafeBehavior, &k.ExpiresAt, &k.ExpiredAt, &k.CreatedByPrincipalID, &k.CreatedAt, &k.RecordVersion); err != nil {
			return err
		}
		out = append(out, k)
		return nil
	})
	return out, err
}

// ListReleasePlans lists published rollout plans, newest first.
func (s *PgStore) ListReleasePlans(ctx context.Context, f ConsoleFilter) ([]*domain.ReleasePlan, error) {
	args := []any{}
	where := []string{scopeClause(f, &args)}
	if f.Key != "" {
		args = append(args, f.Key)
		where = append(where, fmt.Sprintf("flag_key = $%d", len(args)))
	}
	args = append(args, clampLimit(f.Limit))
	q := `SELECT release_plan_id, flag_key, environment, tenant_id, strategy, salt, bucket_count,
		       targeting_hash, targeting_rules, version, published_at, published_by_principal_id, record_version
		FROM release_plans WHERE ` + strings.Join(where, " AND ") + fmt.Sprintf(` ORDER BY published_at DESC LIMIT $%d`, len(args))
	out := []*domain.ReleasePlan{}
	err := s.consoleQuery(ctx, q, args, func(rows pgx.Rows) error {
		p := &domain.ReleasePlan{}
		if err := rows.Scan(&p.ReleasePlanID, &p.FlagKey, &p.Environment, &p.TenantID, &p.Strategy, &p.Salt,
			&p.BucketCount, &p.TargetingHash, &p.TargetingRules, &p.Version, &p.PublishedAt,
			&p.PublishedByPrincipalID, &p.RecordVersion); err != nil {
			return err
		}
		out = append(out, p)
		return nil
	})
	return out, err
}

// ListFlagRetirements lists retired (and removed) flag keys, newest first.
func (s *PgStore) ListFlagRetirements(ctx context.Context, f ConsoleFilter) ([]*domain.FlagRetirement, error) {
	args := []any{}
	where := []string{scopeClause(f, &args)}
	args = append(args, clampLimit(f.Limit))
	q := `SELECT retirement_id, key, environment, tenant_id, final_enabled, final_rollout, reusable,
		       consumer_scan_evidence, retired_by_principal_id, retired_at, removed_at, record_version
		FROM flag_retirements WHERE ` + strings.Join(where, " AND ") + fmt.Sprintf(` ORDER BY retired_at DESC LIMIT $%d`, len(args))
	out := []*domain.FlagRetirement{}
	err := s.consoleQuery(ctx, q, args, func(rows pgx.Rows) error {
		r := &domain.FlagRetirement{}
		var ev []byte
		if err := rows.Scan(&r.RetirementID, &r.Key, &r.Environment, &r.TenantID, &r.FinalEnabled, &r.FinalRollout,
			&r.Reusable, &ev, &r.RetiredByPrincipalID, &r.RetiredAt, &r.RemovedAt, &r.RecordVersion); err != nil {
			return err
		}
		r.ConsumerScanEvidence = clampJSON(ev)
		out = append(out, r)
		return nil
	})
	return out, err
}

// ListLayerOverrides lists the current (not end-dated) INV-07 override rows.
func (s *PgStore) ListLayerOverrides(ctx context.Context, f ConsoleFilter) ([]*LayerOverride, error) {
	args := []any{}
	where := []string{scopeClause(f, &args), "effective_to IS NULL"}
	if f.Key != "" {
		args = append(args, f.Key)
		where = append(where, fmt.Sprintf("key = $%d", len(args)))
	}
	if f.Environment != "" {
		args = append(args, f.Environment)
		where = append(where, fmt.Sprintf("environment = $%d", len(args)))
	}
	args = append(args, clampLimit(f.Limit))
	q := `SELECT override_id, key, environment, tenant_id, layer, scope_id, value, effective_from, created_by_principal_id
		FROM config_layer_overrides WHERE ` + strings.Join(where, " AND ") + fmt.Sprintf(` ORDER BY effective_from DESC LIMIT $%d`, len(args))
	out := []*LayerOverride{}
	err := s.consoleQuery(ctx, q, args, func(rows pgx.Rows) error {
		o := &LayerOverride{}
		if err := rows.Scan(&o.OverrideID, &o.Key, &o.Environment, &o.TenantID, &o.Layer, &o.ScopeID, &o.Value,
			&o.EffectiveFrom, &o.CreatedByPrincipalID); err != nil {
			return err
		}
		out = append(out, o)
		return nil
	})
	return out, err
}

// ListAttestations lists runtime snapshot claims, newest first.
func (s *PgStore) ListAttestations(ctx context.Context, f ConsoleFilter) ([]*domain.RuntimeAttestation, error) {
	args := []any{}
	where := []string{scopeClause(f, &args)}
	args = append(args, clampLimit(f.Limit))
	q := `SELECT attestation_id, runtime_id, attest_key, environment, tenant_id, observed_snapshot_id,
		       observed_epoch, observed_digest, observed_versions, reported_at, freshness_deadline
		FROM runtime_attestations WHERE ` + strings.Join(where, " AND ") + fmt.Sprintf(` ORDER BY reported_at DESC LIMIT $%d`, len(args))
	out := []*domain.RuntimeAttestation{}
	err := s.consoleQuery(ctx, q, args, func(rows pgx.Rows) error {
		a := &domain.RuntimeAttestation{}
		var ov []byte
		if err := rows.Scan(&a.AttestationID, &a.RuntimeID, &a.AttestKey, &a.Environment, &a.TenantID,
			&a.ObservedSnapshotID, &a.ObservedEpoch, &a.ObservedDigest, &ov, &a.ReportedAt, &a.FreshnessDeadline); err != nil {
			return err
		}
		a.ObservedVersions = clampJSON(ov)
		out = append(out, a)
		return nil
	})
	return out, err
}

// ListDrift lists drift findings, newest first; Status filters remediation.
func (s *PgStore) ListDrift(ctx context.Context, f ConsoleFilter) ([]*domain.DriftEvent, error) {
	args := []any{}
	where := []string{scopeClause(f, &args)}
	if f.Status != "" {
		args = append(args, strings.ToUpper(f.Status))
		where = append(where, fmt.Sprintf("remediation_status = $%d", len(args)))
	}
	args = append(args, clampLimit(f.Limit))
	q := `SELECT drift_id, runtime_id, environment, tenant_id, desired_snapshot_id, desired_epoch, desired_digest,
		       observed_snapshot_id, observed_epoch, observed_digest, drift_class, severity, detected_at,
		       remediated_at, remediation_status
		FROM drift_events WHERE ` + strings.Join(where, " AND ") + fmt.Sprintf(` ORDER BY detected_at DESC LIMIT $%d`, len(args))
	out := []*domain.DriftEvent{}
	err := s.consoleQuery(ctx, q, args, func(rows pgx.Rows) error {
		d := &domain.DriftEvent{}
		if err := rows.Scan(&d.DriftID, &d.RuntimeID, &d.Environment, &d.TenantID, &d.DesiredSnapshotID,
			&d.DesiredEpoch, &d.DesiredDigest, &d.ObservedSnapshotID, &d.ObservedEpoch, &d.ObservedDigest,
			&d.DriftClass, &d.Severity, &d.DetectedAt, &d.RemediatedAt, &d.RemediationStatus); err != nil {
			return err
		}
		out = append(out, d)
		return nil
	})
	return out, err
}

// Summary counts what the console header shows, over the caller's view
// (own tenant + environment-wide rows).
func (s *PgStore) Summary(ctx context.Context, callerTenantID string) (*ConsoleSummary, error) {
	out := &ConsoleSummary{
		ChangesByStatus: map[string]int{}, EmergencyByStatus: map[string]int{},
		OverridesByLayer: map[string]int{}, SnapshotsByEnvironment: map[string]int{},
		Environments: []string{}, GeneratedAt: time.Now().UTC(),
	}
	scope := "(tenant_id = $1 OR tenant_id IS NULL)"
	err := s.withOps(ctx, func(tx pgx.Tx) error {
		counts := func(q string, args []any, into map[string]int) error {
			rows, err := tx.Query(ctx, q, args...)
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
				into[k] = n
			}
			return rows.Err()
		}
		lifecycle := map[string]int{}
		if err := counts(`SELECT lifecycle, count(*) FROM config_definitions GROUP BY 1`, nil, lifecycle); err != nil {
			return err
		}
		out.DefinitionsPublished = lifecycle[domain.LifecyclePublished] + lifecycle[domain.LifecycleDeprecated]
		out.DefinitionsDraft = lifecycle["DRAFT"] + lifecycle["REVIEW"]
		out.DefinitionsRetired = lifecycle[domain.LifecycleRetired]
		t := []any{callerTenantID}
		if err := counts(`SELECT status, count(*) FROM config_changes WHERE `+scope+` GROUP BY 1`, t, out.ChangesByStatus); err != nil {
			return err
		}
		if err := counts(`SELECT status, count(*) FROM emergency_changes WHERE `+scope+` GROUP BY 1`, t, out.EmergencyByStatus); err != nil {
			return err
		}
		if err := counts(`SELECT layer, count(*) FROM config_layer_overrides WHERE `+scope+` AND effective_to IS NULL GROUP BY 1`, t, out.OverridesByLayer); err != nil {
			return err
		}
		if err := counts(`SELECT environment, count(*) FROM config_snapshots GROUP BY 1`, nil, out.SnapshotsByEnvironment); err != nil {
			return err
		}
		single := []struct {
			q    string
			args []any
			into *int
		}{
			{`SELECT count(*) FROM emergency_changes WHERE ` + scope + ` AND retrospective_closed_at IS NULL AND retrospective_due_at < now()`, t, &out.RetrospectivesOverdue},
			{`SELECT count(*) FROM kill_switches WHERE ` + scope + ` AND expired_at IS NULL AND expires_at > now()`, t, &out.KillSwitchesActive},
			{`SELECT count(*) FROM drift_events WHERE ` + scope + ` AND remediation_status = 'OPEN'`, t, &out.DriftOpen},
			{`SELECT count(*) FROM feature_flags WHERE ` + scope + ` AND effective_to IS NULL`, t, &out.FlagsCurrent},
			{`SELECT count(*) FROM config_entries WHERE ` + scope + ` AND effective_to IS NULL`, t, &out.ConfigEntriesCurrent},
			{`SELECT count(*) FROM flag_retirements WHERE ` + scope + ` AND NOT reusable`, t, &out.FlagsRetired},
		}
		for _, q := range single {
			if err := tx.QueryRow(ctx, q.q, q.args...).Scan(q.into); err != nil {
				return err
			}
		}
		rows, err := tx.Query(ctx, `SELECT DISTINCT environment FROM (
			SELECT environment FROM config_snapshots
			UNION SELECT environment FROM feature_flags WHERE `+scope+`
			UNION SELECT environment FROM config_entries WHERE `+scope+`) e ORDER BY 1`, callerTenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e string
			if err := rows.Scan(&e); err != nil {
				return err
			}
			out.Environments = append(out.Environments, e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return out, nil
}
