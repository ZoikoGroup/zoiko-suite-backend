package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/clause-template-svc/internal/domain"
)

// LibraryExtStore is the persistence for the LEG-06 completion (migration 000006). It is separate from Store so the
// existing handlers and their doubles are untouched. Writes take their attribution from the context (WithAudit).
type LibraryExtStore interface {
	// FindApprovedClauses lists the clauses in force for a category and jurisdiction on a date.
	FindApprovedClauses(ctx context.Context, f FindClauseFilter) ([]domain.ClauseSummary, error)
	GetClauseAsOf(ctx context.Context, clauseID, date string) (*domain.ClauseAsOf, error)
	CompareClauseVersions(ctx context.Context, clauseID string, from, to int) (*domain.ClauseComparison, error)
	GetClauseEvidence(ctx context.Context, clauseID string) (*domain.ClauseEvidence, error)
	// NewClauseVersion makes a DRAFT from an APPROVED or ACTIVE clause. Approved text is never edited in place.
	NewClauseVersion(ctx context.Context, clauseID string) (*domain.Clause, error)
	UpdateClauseMetadata(ctx context.Context, clauseID string, m domain.ClauseMetadata) (*domain.ClauseSummary, error)
	GetPlaybook(ctx context.Context, jurisdictionID, legalEntityID, date string) (*domain.Playbook, error)
	RejectDeviationRule(ctx context.Context, id, note string) (*domain.DeviationRule, error)
	RetireDeviationRule(ctx context.Context, id, note string) (*domain.DeviationRule, error)
	ArchiveTemplate(ctx context.Context, id string) (*domain.ContractTemplate, error)
	// TemplateClauseProblems lists the clauses a template names that are not in force today.
	TemplateClauseProblems(ctx context.Context, templateID, today string) ([]domain.TemplateClauseProblem, error)
}

type FindClauseFilter struct {
	Category       string
	JurisdictionID string
	LegalEntityID  string
	ContractType   string
	AsOf           string
}

var _ LibraryExtStore = (*PgStore)(nil)

func (s *PgStore) begin(ctx context.Context) (pgx.Tx, string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, "", err
	}
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		_ = tx.Rollback(ctx)
		return nil, "", err
	}
	return tx, tenantID, nil
}

const summaryColumns = `clause_id, legal_entity_id, title, category, jurisdiction_id, version, status,
	COALESCE(body_hash, encode(sha256(convert_to(body,'UTF8')),'hex')), ` + effectiveDateColumns + `,
	language, risk_classification, policy_tags, contract_types, approval_owner, authored_by_ai, created_by, submitted_by,
	approved_by, approved_at, activated_at, retired_at,
	COALESCE(superseded_at, CASE WHEN status = 'SUPERSEDED' THEN updated_at END), superseded_by,
	COALESCE(family_id, clause_id), supersedes_clause_id, human_review_confirmed_by, row_version`

func scanSummary(row pgx.Row) (*domain.ClauseSummary, error) {
	var c domain.ClauseSummary
	if err := row.Scan(&c.ClauseID, &c.LegalEntityID, &c.Title, &c.Category, &c.JurisdictionID, &c.Version, &c.Status,
		&c.BodyHash, &c.EffectiveFrom, &c.EffectiveTo, &c.Language, &c.Risk, &c.PolicyTags, &c.ContractTypes, &c.ApprovalOwner,
		&c.AuthoredByAI, &c.CreatedBy, &c.SubmittedBy, &c.ApprovedBy, &c.ApprovedAt, &c.ActivatedAt, &c.RetiredAt,
		&c.SupersededAt, &c.SupersededBy, &c.FamilyID, &c.SupersedesClauseID, &c.HumanReviewConfirmedBy, &c.RowVersion); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrClauseNotFound
		}
		return nil, err
	}
	if c.PolicyTags == nil {
		c.PolicyTags = []string{}
	}
	if c.ContractTypes == nil {
		c.ContractTypes = []string{}
	}
	return &c, nil
}

func querySummaries(ctx context.Context, tx pgx.Tx, where string, args ...any) ([]domain.ClauseSummary, error) {
	rows, err := tx.Query(ctx, `SELECT `+summaryColumns+` FROM clauses WHERE `+where+` ORDER BY created_at, clause_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.ClauseSummary{}
	for rows.Next() {
		c, err := scanSummary(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

func validDate(d string) error {
	if _, err := time.Parse("2006-01-02", d); err != nil {
		return domain.InvalidFact("date must be YYYY-MM-DD")
	}
	return nil
}

func (s *PgStore) FindApprovedClauses(ctx context.Context, f FindClauseFilter) ([]domain.ClauseSummary, error) {
	if err := validDate(f.AsOf); err != nil {
		return nil, err
	}
	tx, tenantID, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	cands, err := querySummaries(ctx, tx, `tenant_id = $1 AND category = $2 AND jurisdiction_id = $3
		AND ($4 = '' OR legal_entity_id = $4) AND ($5 = '' OR cardinality(contract_types) = 0 OR $5 = ANY(contract_types))
		AND status IN ('ACTIVE','RETIRED','SUPERSEDED')`,
		tenantID, f.Category, f.JurisdictionID, f.LegalEntityID, f.ContractType)
	if err != nil {
		return nil, err
	}
	out := []domain.ClauseSummary{}
	for _, c := range cands {
		if c.StandingOn(f.AsOf) == domain.StandingInForce {
			out = append(out, c)
		}
	}
	return out, nil
}

func (s *PgStore) GetClauseAsOf(ctx context.Context, clauseID, date string) (*domain.ClauseAsOf, error) {
	if err := validDate(date); err != nil {
		return nil, err
	}
	tx, tenantID, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := scanSummary(tx.QueryRow(ctx, `SELECT `+summaryColumns+` FROM clauses WHERE clause_id=$1 AND tenant_id=$2`, clauseID, tenantID))
	if err != nil {
		return nil, err
	}
	out := &domain.ClauseAsOf{ClauseID: clauseID, Date: date, Standing: c.StandingOn(date), Clause: *c}
	family, err := querySummaries(ctx, tx, `tenant_id = $1 AND COALESCE(family_id, clause_id) = $2`, tenantID, c.FamilyID)
	if err != nil {
		return nil, err
	}
	for i := range family {
		if family[i].StandingOn(date) == domain.StandingInForce {
			out.InForce = &family[i]
			break
		}
	}
	return out, nil
}

func (s *PgStore) loadVersion(ctx context.Context, tx pgx.Tx, tenantID, clauseID string, n int) (*domain.ClauseVersion, string, error) {
	var v domain.ClauseVersion
	var status, hash string
	err := tx.QueryRow(ctx, `
		SELECT version_id, clause_id, tenant_id, version_number, status, title, body, jurisdiction_id, `+effectiveDateColumns+`,
		       change_summary, created_by, created_at, COALESCE(body_hash, encode(sha256(convert_to(body,'UTF8')),'hex'))
		  FROM clause_versions WHERE clause_id=$1 AND tenant_id=$2 AND version_number=$3
		 ORDER BY created_at DESC LIMIT 1`, clauseID, tenantID, n).
		Scan(&v.VersionID, &v.ClauseID, &v.TenantID, &v.VersionNumber, &status, &v.Title, &v.Body, &v.JurisdictionID,
			&v.EffectiveFrom, &v.EffectiveTo, &v.ChangeSummary, &v.CreatedBy, &v.CreatedAt, &hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", domain.ErrClauseVersionMissing
	}
	v.Status = domain.Status(status)
	return &v, hash, err
}

func lines(s string) []string {
	var out []string
	for _, l := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

func lineDiff(a, b []string) (added, removed []string) {
	count := map[string]int{}
	for _, l := range a {
		count[l]++
	}
	for _, l := range b {
		if count[l] > 0 {
			count[l]--
		} else {
			added = append(added, l)
		}
	}
	for _, l := range a {
		if count[l] > 0 {
			count[l]--
			removed = append(removed, l)
		}
	}
	if added == nil {
		added = []string{}
	}
	if removed == nil {
		removed = []string{}
	}
	return
}

func (s *PgStore) CompareClauseVersions(ctx context.Context, clauseID string, from, to int) (*domain.ClauseComparison, error) {
	tx, tenantID, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var exists int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM clauses WHERE clause_id=$1 AND tenant_id=$2`, clauseID, tenantID).Scan(&exists); err != nil {
		return nil, err
	}
	if exists == 0 {
		return nil, domain.ErrClauseNotFound
	}
	a, ah, err := s.loadVersion(ctx, tx, tenantID, clauseID, from)
	if err != nil {
		return nil, err
	}
	b, bh, err := s.loadVersion(ctx, tx, tenantID, clauseID, to)
	if err != nil {
		return nil, err
	}
	out := &domain.ClauseComparison{ClauseID: clauseID, FromVersion: from, ToVersion: to, FromHash: ah, ToHash: bh,
		Changes: []domain.VersionFieldChange{}}
	add := func(field string, x, y any) {
		if fmt.Sprint(x) != fmt.Sprint(y) {
			out.Changes = append(out.Changes, domain.VersionFieldChange{Field: field, From: x, To: y})
		}
	}
	deref := func(p *string) any {
		if p == nil {
			return nil
		}
		return *p
	}
	add("status", string(a.Status), string(b.Status))
	add("title", a.Title, b.Title)
	add("jurisdiction_id", a.JurisdictionID, b.JurisdictionID)
	add("effective_from", a.EffectiveFrom, b.EffectiveFrom)
	add("effective_to", deref(a.EffectiveTo), deref(b.EffectiveTo))
	add("body_hash", ah, bh)
	out.LinesAdded, out.LinesRemoved = lineDiff(lines(a.Body), lines(b.Body))
	out.Identical = len(out.Changes) == 0
	return out, nil
}

func (s *PgStore) GetClauseEvidence(ctx context.Context, clauseID string) (*domain.ClauseEvidence, error) {
	tx, tenantID, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := scanSummary(tx.QueryRow(ctx, `SELECT `+summaryColumns+` FROM clauses WHERE clause_id=$1 AND tenant_id=$2`, clauseID, tenantID))
	if err != nil {
		return nil, err
	}
	out := &domain.ClauseEvidence{Clause: *c, History: []domain.ClauseEvidenceEntry{}, Approval: []string{}}
	rows, err := tx.Query(ctx, `
		SELECT version_number, status, COALESCE(body_hash, encode(sha256(convert_to(body,'UTF8')),'hex')), change_summary, actor_id, created_at
		  FROM clause_versions WHERE clause_id=$1 AND tenant_id=$2 ORDER BY created_at, version_number`, clauseID, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var e domain.ClauseEvidenceEntry
		if err := rows.Scan(&e.VersionNumber, &e.Status, &e.BodyHash, &e.ChangeSummary, &e.ActorID, &e.CreatedAt); err != nil {
			return nil, err
		}
		out.History = append(out.History, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	str := func(p *string) string {
		if p == nil {
			return "not recorded"
		}
		return *p
	}
	out.Approval = append(out.Approval,
		"author: "+c.CreatedBy, "submitted for legal review by: "+str(c.SubmittedBy), "approved by: "+str(c.ApprovedBy))
	if c.AuthoredByAI {
		out.Approval = append(out.Approval, "AI-authored; human legal review confirmed by: "+str(c.HumanReviewConfirmedBy))
	}
	return out, nil
}

// NewClauseVersion makes a DRAFT copy of an APPROVED or ACTIVE clause. The new row joins the clause's family and
// records which clause it supersedes; when it is activated, the earlier version stops being in force.
func (s *PgStore) NewClauseVersion(ctx context.Context, clauseID string) (*domain.Clause, error) {
	tx, tenantID, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	src, err := s.lockClauseChecked(ctx, tx, clauseID, tenantID)
	if err != nil {
		return nil, err
	}
	if src.Status != domain.StatusApproved && src.Status != domain.StatusActive {
		return nil, domain.ErrNewVersionStatus
	}
	a, _ := AuditFrom(ctx)
	newID := "cls-" + uuid.New().String()
	now := time.Now().UTC()
	if _, err := tx.Exec(ctx, `
		INSERT INTO clauses (clause_id, tenant_id, legal_entity_id, title, category, body, status, version, jurisdiction_id,
		       effective_from, authored_by_ai, created_by, created_at, updated_at, family_id, supersedes_clause_id,
		       language, risk_classification, policy_tags, contract_types, approval_owner)
		SELECT $3, tenant_id, legal_entity_id, title, category, body, 'DRAFT', 1, jurisdiction_id,
		       CURRENT_DATE, authored_by_ai, $4, $5, $5, COALESCE(family_id, clause_id), clause_id,
		       language, risk_classification, policy_tags, contract_types, approval_owner
		  FROM clauses WHERE clause_id = $1 AND tenant_id = $2`,
		clauseID, tenantID, newID, a.ActorID, now); err != nil {
		return nil, fmt.Errorf("insert clause version: %w", err)
	}
	// An AI-authored source stays AI-authored: its human review has to be confirmed again for the new text.
	nc, err := s.lockClause(ctx, tx, newID, tenantID)
	if err != nil {
		return nil, err
	}
	nc.CreatedBy = a.ActorID
	if err := s.snapshotClauseVersion(ctx, tx, nc, "New version of "+clauseID); err != nil {
		return nil, err
	}
	if err := s.emit(ctx, tx, tenantID, "clause.version_created", nc.ClauseID, nc.LegalEntityID, nc.JurisdictionID, nc); err != nil {
		return nil, err
	}
	return nc, tx.Commit(ctx)
}

// supersedePredecessor retires the clause a newly activated clause was made from, in the same transaction.
func (s *PgStore) supersedePredecessor(ctx context.Context, tx pgx.Tx, tenantID string, c *domain.Clause, now time.Time) error {
	var prevID *string
	if err := tx.QueryRow(ctx, `SELECT supersedes_clause_id FROM clauses WHERE clause_id=$1 AND tenant_id=$2`, c.ClauseID, tenantID).Scan(&prevID); err != nil {
		return err
	}
	if prevID == nil {
		return nil
	}
	prev, err := s.lockClause(ctx, tx, *prevID, tenantID)
	if err != nil {
		if errors.Is(err, domain.ErrClauseNotFound) {
			return nil
		}
		return err
	}
	if prev.Status != domain.StatusActive {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE clauses SET status='SUPERSEDED', superseded_by=$1, updated_at=$2, superseded_at=$2
		WHERE clause_id=$3 AND tenant_id=$4`, c.ClauseID, now, prev.ClauseID, tenantID); err != nil {
		return err
	}
	prev.Status, prev.SupersededBy = domain.StatusSuperseded, &c.ClauseID
	return s.emit(ctx, tx, tenantID, "clause.superseded", prev.ClauseID, prev.LegalEntityID, prev.JurisdictionID, prev)
}

func (s *PgStore) UpdateClauseMetadata(ctx context.Context, clauseID string, m domain.ClauseMetadata) (*domain.ClauseSummary, error) {
	tx, tenantID, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	c, err := s.lockClauseChecked(ctx, tx, clauseID, tenantID)
	if err != nil {
		return nil, err
	}
	if c.Status != domain.StatusDraft && c.Status != domain.StatusLegalReview {
		return nil, domain.ErrWrongStatus
	}
	if _, err := tx.Exec(ctx, `
		UPDATE clauses SET language = COALESCE($3, language), risk_classification = COALESCE($4, risk_classification),
		       policy_tags = COALESCE($5, policy_tags), contract_types = COALESCE($6, contract_types),
		       approval_owner = COALESCE($7, approval_owner), updated_at = now()
		 WHERE clause_id = $1 AND tenant_id = $2`,
		clauseID, tenantID, m.Language, m.Risk, m.PolicyTags, m.ContractTypes, m.ApprovalOwner); err != nil {
		return nil, err
	}
	sum, err := scanSummary(tx.QueryRow(ctx, `SELECT `+summaryColumns+` FROM clauses WHERE clause_id=$1 AND tenant_id=$2`, clauseID, tenantID))
	if err != nil {
		return nil, err
	}
	if err := s.emit(ctx, tx, tenantID, "clause.metadata_updated", c.ClauseID, c.LegalEntityID, c.JurisdictionID, sum); err != nil {
		return nil, err
	}
	return sum, tx.Commit(ctx)
}

func (s *PgStore) GetPlaybook(ctx context.Context, jurisdictionID, legalEntityID, date string) (*domain.Playbook, error) {
	if err := validDate(date); err != nil {
		return nil, err
	}
	tx, tenantID, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	cands, err := querySummaries(ctx, tx, `tenant_id = $1 AND jurisdiction_id = $2 AND ($3 = '' OR legal_entity_id = $3)
		AND status IN ('ACTIVE','RETIRED','SUPERSEDED')`, tenantID, jurisdictionID, legalEntityID)
	if err != nil {
		return nil, err
	}
	rules, err := s.listApprovedRules(ctx, tx, tenantID, jurisdictionID, legalEntityID)
	if err != nil {
		return nil, err
	}
	pb := &domain.Playbook{JurisdictionID: jurisdictionID, LegalEntityID: legalEntityID, AsOf: date,
		Entries: []domain.PlaybookEntry{}, GeneralDeviationRules: []domain.DeviationRule{}, Conflicts: []string{}}
	perCategory := map[string]int{}
	for _, c := range cands {
		if c.StandingOn(date) != domain.StandingInForce {
			continue
		}
		perCategory[c.Category]++
		e := domain.PlaybookEntry{Clause: c, DeviationRules: []domain.DeviationRule{}}
		for _, r := range rules {
			if r.ClauseID != nil && *r.ClauseID == c.ClauseID {
				e.DeviationRules = append(e.DeviationRules, r)
			}
		}
		pb.Entries = append(pb.Entries, e)
	}
	for _, r := range rules {
		if r.ClauseID == nil {
			pb.GeneralDeviationRules = append(pb.GeneralDeviationRules, r)
		}
	}
	for cat, n := range perCategory {
		if n > 1 {
			pb.Conflicts = append(pb.Conflicts, cat)
		}
	}
	sort.Strings(pb.Conflicts)
	return pb, nil
}

func (s *PgStore) listApprovedRules(ctx context.Context, tx pgx.Tx, tenantID, jurisdictionID, legalEntityID string) ([]domain.DeviationRule, error) {
	rows, err := tx.Query(ctx, `SELECT `+deviationColumns+` FROM clause_deviation_rules
		WHERE tenant_id = $1 AND jurisdiction_id = $2 AND status = 'APPROVED' AND ($3 = '' OR legal_entity_id = $3)
		ORDER BY proposed_at, deviation_id`, tenantID, jurisdictionID, legalEntityID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.DeviationRule
	for rows.Next() {
		d, err := scanDeviation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

// decideRule moves a deviation rule out of from, recording who decided and why.
func (s *PgStore) decideRule(ctx context.Context, id string, from, to domain.DeviationStatus, note string) (*domain.DeviationRule, error) {
	tx, tenantID, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	d, err := scanDeviation(tx.QueryRow(ctx,
		`SELECT `+deviationColumns+` FROM clause_deviation_rules WHERE deviation_id=$1 AND tenant_id=$2 FOR UPDATE`, id, tenantID))
	if err != nil {
		return nil, err
	}
	if err := checkExpected(ctx, d.RowVersion); err != nil {
		return nil, err
	}
	if d.Status != from {
		return nil, domain.ErrWrongStatus
	}
	a, ok := AuditFrom(ctx)
	if !ok {
		return nil, ErrAuditMissing
	}
	if to == domain.DeviationStatusRejected && d.ProposedBy == a.ActorID {
		return nil, domain.ErrSelfApprovalNotAllowed
	}
	now := time.Now().UTC()
	if to == domain.DeviationStatusRetired {
		_, err = tx.Exec(ctx, `UPDATE clause_deviation_rules SET status=$1, retired_by=$2, retired_at=$3, decision_note=$4
			WHERE deviation_id=$5 AND tenant_id=$6`, string(to), a.ActorID, now, note, id, tenantID)
		d.RetiredBy, d.RetiredAt = &a.ActorID, &now
	} else {
		_, err = tx.Exec(ctx, `UPDATE clause_deviation_rules SET status=$1, decided_by=$2, decided_at=$3, decision_note=$4
			WHERE deviation_id=$5 AND tenant_id=$6`, string(to), a.ActorID, now, note, id, tenantID)
		d.DecidedBy, d.DecidedAt = &a.ActorID, &now
	}
	if err != nil {
		return nil, err
	}
	d.Status, d.DecisionNote = to, &note
	if d.RowVersion, err = currentRowVersion(ctx, tx, "clause_deviation_rules", "deviation_id", id, tenantID); err != nil {
		return nil, err
	}
	if err := s.emit(ctx, tx, tenantID, "deviation_rule.changed", d.DeviationID, d.LegalEntityID, d.JurisdictionID, d); err != nil {
		return nil, err
	}
	return d, tx.Commit(ctx)
}

func (s *PgStore) RejectDeviationRule(ctx context.Context, id, note string) (*domain.DeviationRule, error) {
	return s.decideRule(ctx, id, domain.DeviationStatusProposed, domain.DeviationStatusRejected, note)
}

func (s *PgStore) RetireDeviationRule(ctx context.Context, id, note string) (*domain.DeviationRule, error) {
	return s.decideRule(ctx, id, domain.DeviationStatusApproved, domain.DeviationStatusRetired, note)
}

func (s *PgStore) ArchiveTemplate(ctx context.Context, id string) (*domain.ContractTemplate, error) {
	tx, tenantID, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	t, err := scanTemplate(tx.QueryRow(ctx,
		`SELECT `+templateColumns+` FROM contract_templates WHERE template_id=$1 AND tenant_id=$2 FOR UPDATE`, id, tenantID))
	if err != nil {
		return nil, err
	}
	if err := checkExpected(ctx, t.RowVersion); err != nil {
		return nil, err
	}
	if t.Status != domain.StatusActive {
		return nil, domain.ErrWrongStatus
	}
	a, ok := AuditFrom(ctx)
	if !ok {
		return nil, ErrAuditMissing
	}
	now := time.Now().UTC()
	t.Status, t.UpdatedAt = domain.StatusArchived, now
	if _, err := tx.Exec(ctx, `UPDATE contract_templates SET status='ARCHIVED', archived_by=$1, archived_at=$2, updated_at=$2
		WHERE template_id=$3 AND tenant_id=$4`, a.ActorID, now, id, tenantID); err != nil {
		return nil, err
	}
	if t.RowVersion, err = currentRowVersion(ctx, tx, "contract_templates", "template_id", id, tenantID); err != nil {
		return nil, err
	}
	if err := s.emit(ctx, tx, tenantID, "template.archived", t.TemplateID, t.LegalEntityID, t.JurisdictionID, t); err != nil {
		return nil, err
	}
	return t, tx.Commit(ctx)
}

func (s *PgStore) TemplateClauseProblems(ctx context.Context, templateID, today string) ([]domain.TemplateClauseProblem, error) {
	tx, tenantID, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	t, err := scanTemplate(tx.QueryRow(ctx, `SELECT `+templateColumns+` FROM contract_templates WHERE template_id=$1 AND tenant_id=$2`, templateID, tenantID))
	if err != nil {
		return nil, err
	}
	out := []domain.TemplateClauseProblem{}
	for _, id := range t.ClauseIDs {
		c, err := scanSummary(tx.QueryRow(ctx, `SELECT `+summaryColumns+` FROM clauses WHERE clause_id=$1 AND tenant_id=$2`, id, tenantID))
		if errors.Is(err, domain.ErrClauseNotFound) {
			out = append(out, domain.TemplateClauseProblem{ClauseID: id, Problem: "NOT_FOUND"})
			continue
		}
		if err != nil {
			return nil, err
		}
		if st := c.StandingOn(today); st != domain.StandingInForce {
			out = append(out, domain.TemplateClauseProblem{ClauseID: id, Problem: string(st)})
		}
	}
	return out, nil
}
