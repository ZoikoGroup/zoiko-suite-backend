package store

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
)

// MatterWorkStore holds the parties, workstreams and spend links of LEG-09. It is a separate interface from
// MatterStore so the matter handlers' existing doubles are untouched.
//
// The history and outbox events written here carry ids, kinds and statuses only: never a workstream's title,
// strategy, notes or reasons, which only the matter's access list may read.
type MatterWorkStore interface {
	AddMatterParty(ctx context.Context, matterID string, req domain.AddMatterPartyRequest, a Audit) (*domain.MatterParty, error)
	EndMatterParty(ctx context.Context, matterID, partyID string, req domain.EndMatterPartyRequest, a Audit) (*domain.MatterParty, error)
	ListMatterParties(ctx context.Context, matterID string) ([]domain.MatterParty, error)
	AddWorkstream(ctx context.Context, matterID string, req domain.AddWorkstreamRequest, a Audit) (*domain.Workstream, error)
	ChangeWorkstreamStatus(ctx context.Context, matterID, workstreamID string, req domain.WorkstreamStatusRequest, a Audit) (*domain.Workstream, error)
	AddWorkstreamNote(ctx context.Context, matterID, workstreamID string, req domain.WorkstreamNoteRequest, a Audit) (*domain.Workstream, error)
	ListWorkstreams(ctx context.Context, matterID string) ([]domain.Workstream, error)
	AddSpendLink(ctx context.Context, matterID string, req domain.AddSpendLinkRequest, a Audit) (*domain.SpendLink, error)
	EndSpendLink(ctx context.Context, matterID, linkID string, req domain.ReasonRequest, a Audit) (*domain.SpendLink, error)
	ListSpendLinks(ctx context.Context, matterID string) ([]domain.SpendLink, error)
}

var _ MatterWorkStore = (*PgStore)(nil)

type closeBlockersKey struct{}

// WithCloseBlockers carries the configured closure rules down to CloseMatter, which applies them under the matter
// lock. A context without it keeps the default: open deadlines block.
func WithCloseBlockers(ctx context.Context, b domain.CloseBlockers) context.Context {
	return context.WithValue(ctx, closeBlockersKey{}, b)
}

func closeBlockers(ctx context.Context) domain.CloseBlockers {
	if b, ok := ctx.Value(closeBlockersKey{}).(domain.CloseBlockers); ok {
		return b
	}
	return domain.DefaultCloseBlockers()
}

// openMatterTx locks the matter for a change to one of its children. A closed or archived matter takes none.
func (s *PgStore) openMatterTx(ctx context.Context, matterID string) (pgx.Tx, *domain.Matter, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, nil, err
	}
	m, err := lockMatter(ctx, tx, matterID)
	if err == nil && m.Status.Closed() {
		err = domain.ErrMatterWrongStatus
	}
	if err != nil {
		_ = tx.Rollback(ctx)
		return nil, nil, err
	}
	return tx, m, nil
}

const matterPartyColumns = `party_id, matter_id, party_type, role, display_name, COALESCE(party_ref,''), identity_verification,
	added_by, added_at, COALESCE(TO_CHAR(ended_on,'YYYY-MM-DD'),''), COALESCE(ended_by,''), ended_at, COALESCE(end_reason,'')`

func scanMatterParty(r pgx.Row) (*domain.MatterParty, error) {
	var p domain.MatterParty
	err := r.Scan(&p.PartyID, &p.MatterID, &p.PartyType, &p.Role, &p.DisplayName, &p.PartyRef, &p.IdentityVerification,
		&p.AddedBy, &p.AddedAt, &p.EndedOn, &p.EndedBy, &p.EndedAt, &p.EndReason)
	return &p, err
}

func (s *PgStore) AddMatterParty(ctx context.Context, matterID string, req domain.AddMatterPartyRequest, a Audit) (*domain.MatterParty, error) {
	tx, m, err := s.openMatterTx(ctx, matterID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := scanMatterParty(tx.QueryRow(ctx, `INSERT INTO legal_matter_parties (party_id, tenant_id, matter_id, party_type, role,
		display_name, party_ref, added_by) VALUES ($1,$2,$3,$4,$5,$6,NULLIF($7,''),$8) RETURNING `+matterPartyColumns,
		"mpy-"+uuid.NewString(), m.TenantID, matterID, req.PartyType, req.Role, req.DisplayName, req.PartyRef, a.ActorID))
	if err != nil {
		return nil, err
	}
	if err := matterEmit(ctx, tx, m, "matter.party_added", a, map[string]interface{}{
		"party_id": p.PartyID, "party_type": p.PartyType, "role": p.Role}); err != nil {
		return nil, err
	}
	return p, tx.Commit(ctx)
}

func (s *PgStore) EndMatterParty(ctx context.Context, matterID, partyID string, req domain.EndMatterPartyRequest, a Audit) (*domain.MatterParty, error) {
	tx, m, err := s.openMatterTx(ctx, matterID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	cur, err := scanMatterParty(tx.QueryRow(ctx, `SELECT `+matterPartyColumns+` FROM legal_matter_parties
		WHERE party_id = $1 AND matter_id = $2 AND tenant_id = $3 FOR UPDATE`, partyID, matterID, m.TenantID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrMatterPartyNotFound
	}
	if err != nil {
		return nil, err
	}
	if cur.EndedAt != nil {
		return nil, domain.ErrMatterPartyEnded
	}
	p, err := scanMatterParty(tx.QueryRow(ctx, `UPDATE legal_matter_parties SET ended_on = $4::date, ended_by = $5, ended_at = now(),
		end_reason = $6 WHERE party_id = $1 AND matter_id = $2 AND tenant_id = $3 RETURNING `+matterPartyColumns,
		partyID, matterID, m.TenantID, req.EndedOn, a.ActorID, req.Reason))
	if err != nil {
		return nil, err
	}
	if err := matterEmit(ctx, tx, m, "matter.party_ended", a, map[string]interface{}{
		"party_id": p.PartyID, "role": p.Role, "ended_on": p.EndedOn}); err != nil {
		return nil, err
	}
	return p, tx.Commit(ctx)
}

func (s *PgStore) ListMatterParties(ctx context.Context, matterID string) ([]domain.MatterParty, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+matterPartyColumns+` FROM legal_matter_parties WHERE matter_id = $1 AND tenant_id = $2
		ORDER BY added_at, party_id`, matterID, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.MatterParty{}
	for rows.Next() {
		p, err := scanMatterParty(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// loadWorkstreams reads a matter's workstreams with their notes and status history; one id narrows to it.
func loadWorkstreams(ctx context.Context, tx pgx.Tx, tenantID, matterID, workstreamID string) ([]domain.Workstream, error) {
	rows, err := tx.Query(ctx, `SELECT workstream_id, matter_id, title, strategy, owner_principal_id, status, created_by, created_at, updated_at
		FROM legal_matter_workstreams WHERE matter_id = $1 AND tenant_id = $2 AND ($3 = '' OR workstream_id = $3)
		ORDER BY created_at, workstream_id`, matterID, tenantID, workstreamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.Workstream{}
	at := map[string]int{}
	for rows.Next() {
		w := domain.Workstream{Notes: []domain.WorkstreamNote{}, History: []domain.WorkstreamChange{}}
		var status string
		if err := rows.Scan(&w.WorkstreamID, &w.MatterID, &w.Title, &w.Strategy, &w.OwnerPrincipalID, &status, &w.CreatedBy,
			&w.CreatedAt, &w.UpdatedAt); err != nil {
			return nil, err
		}
		w.Status = domain.WorkstreamStatus(status)
		at[w.WorkstreamID] = len(out)
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()

	notes, err := tx.Query(ctx, `SELECT workstream_id, note_id, body, added_by, added_at FROM legal_matter_workstream_notes
		WHERE matter_id = $1 AND tenant_id = $2 ORDER BY added_at, note_id`, matterID, tenantID)
	if err != nil {
		return nil, err
	}
	defer notes.Close()
	for notes.Next() {
		var id string
		var n domain.WorkstreamNote
		if err := notes.Scan(&id, &n.NoteID, &n.Body, &n.AddedBy, &n.AddedAt); err != nil {
			return nil, err
		}
		if i, ok := at[id]; ok {
			out[i].Notes = append(out[i].Notes, n)
		}
	}
	if err := notes.Err(); err != nil {
		return nil, err
	}
	notes.Close()

	changes, err := tx.Query(ctx, `SELECT workstream_id, COALESCE(from_status,''), to_status, reason, changed_by, changed_at
		FROM legal_matter_workstream_history WHERE matter_id = $1 AND tenant_id = $2 ORDER BY changed_at, change_id`, matterID, tenantID)
	if err != nil {
		return nil, err
	}
	defer changes.Close()
	for changes.Next() {
		var id, from, to string
		var c domain.WorkstreamChange
		if err := changes.Scan(&id, &from, &to, &c.Reason, &c.ChangedBy, &c.ChangedAt); err != nil {
			return nil, err
		}
		c.FromStatus, c.ToStatus = domain.WorkstreamStatus(from), domain.WorkstreamStatus(to)
		if i, ok := at[id]; ok {
			out[i].History = append(out[i].History, c)
		}
	}
	return out, changes.Err()
}

func oneWorkstream(ctx context.Context, tx pgx.Tx, tenantID, matterID, id string) (*domain.Workstream, error) {
	list, err := loadWorkstreams(ctx, tx, tenantID, matterID, id)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, domain.ErrWorkstreamNotFound
	}
	return &list[0], nil
}

func workstreamChange(ctx context.Context, tx pgx.Tx, m *domain.Matter, id string, from, to domain.WorkstreamStatus, reason, actor string) error {
	_, err := tx.Exec(ctx, `INSERT INTO legal_matter_workstream_history (change_id, tenant_id, matter_id, workstream_id,
		from_status, to_status, reason, changed_by) VALUES ($1,$2,$3,$4,NULLIF($5,''),$6,$7,$8)`,
		"wsh-"+uuid.NewString(), m.TenantID, m.MatterID, id, string(from), string(to), reason, actor)
	return err
}

func (s *PgStore) AddWorkstream(ctx context.Context, matterID string, req domain.AddWorkstreamRequest, a Audit) (*domain.Workstream, error) {
	tx, m, err := s.openMatterTx(ctx, matterID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	id := "wst-" + uuid.NewString()
	if _, err := tx.Exec(ctx, `INSERT INTO legal_matter_workstreams (workstream_id, tenant_id, matter_id, title, strategy,
		owner_principal_id, created_by) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		id, m.TenantID, matterID, req.Title, req.Strategy, req.OwnerPrincipalID, a.ActorID); err != nil {
		return nil, err
	}
	if err := workstreamChange(ctx, tx, m, id, "", domain.WorkstreamPlanned, "", a.ActorID); err != nil {
		return nil, err
	}
	if err := matterEmit(ctx, tx, m, "matter.workstream_added", a, map[string]interface{}{"workstream_id": id}); err != nil {
		return nil, err
	}
	w, err := oneWorkstream(ctx, tx, m.TenantID, matterID, id)
	if err != nil {
		return nil, err
	}
	return w, tx.Commit(ctx)
}

func (s *PgStore) ChangeWorkstreamStatus(ctx context.Context, matterID, workstreamID string, req domain.WorkstreamStatusRequest, a Audit) (*domain.Workstream, error) {
	tx, m, err := s.openMatterTx(ctx, matterID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	cur, err := oneWorkstream(ctx, tx, m.TenantID, matterID, workstreamID)
	if err != nil {
		return nil, err
	}
	if !cur.Status.CanMoveTo(req.Status) {
		return nil, domain.ErrWorkstreamStep
	}
	if _, err := tx.Exec(ctx, `UPDATE legal_matter_workstreams SET status = $4, updated_at = now()
		WHERE workstream_id = $1 AND matter_id = $2 AND tenant_id = $3`, workstreamID, matterID, m.TenantID, string(req.Status)); err != nil {
		return nil, err
	}
	if err := workstreamChange(ctx, tx, m, workstreamID, cur.Status, req.Status, req.Reason, a.ActorID); err != nil {
		return nil, err
	}
	if err := matterEmit(ctx, tx, m, "matter.workstream_status_changed", a, map[string]interface{}{
		"workstream_id": workstreamID, "from": cur.Status, "to": req.Status}); err != nil {
		return nil, err
	}
	w, err := oneWorkstream(ctx, tx, m.TenantID, matterID, workstreamID)
	if err != nil {
		return nil, err
	}
	return w, tx.Commit(ctx)
}

func (s *PgStore) AddWorkstreamNote(ctx context.Context, matterID, workstreamID string, req domain.WorkstreamNoteRequest, a Audit) (*domain.Workstream, error) {
	tx, m, err := s.openMatterTx(ctx, matterID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := oneWorkstream(ctx, tx, m.TenantID, matterID, workstreamID); err != nil {
		return nil, err
	}
	noteID := "wsn-" + uuid.NewString()
	if _, err := tx.Exec(ctx, `INSERT INTO legal_matter_workstream_notes (note_id, tenant_id, matter_id, workstream_id, body, added_by)
		VALUES ($1,$2,$3,$4,$5,$6)`, noteID, m.TenantID, matterID, workstreamID, req.Body, a.ActorID); err != nil {
		return nil, err
	}
	if err := matterEmit(ctx, tx, m, "matter.workstream_note_added", a, map[string]interface{}{
		"workstream_id": workstreamID, "note_id": noteID}); err != nil {
		return nil, err
	}
	w, err := oneWorkstream(ctx, tx, m.TenantID, matterID, workstreamID)
	if err != nil {
		return nil, err
	}
	return w, tx.Commit(ctx)
}

func (s *PgStore) ListWorkstreams(ctx context.Context, matterID string) ([]domain.Workstream, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return loadWorkstreams(ctx, tx, middleware.GetTenantID(ctx), matterID, "")
}

const spendColumns = `link_id, matter_id, kind, reference, amount::numeric(20,2)::text, currency, description, verification,
	added_by, added_at, COALESCE(ended_by,''), ended_at, COALESCE(end_reason,'')`

func scanSpend(r pgx.Row) (*domain.SpendLink, error) {
	var l domain.SpendLink
	err := r.Scan(&l.LinkID, &l.MatterID, &l.Kind, &l.Reference, &l.Amount, &l.Currency, &l.Description, &l.Verification,
		&l.AddedBy, &l.AddedAt, &l.EndedBy, &l.EndedAt, &l.EndReason)
	return &l, err
}

func (s *PgStore) AddSpendLink(ctx context.Context, matterID string, req domain.AddSpendLinkRequest, a Audit) (*domain.SpendLink, error) {
	tx, m, err := s.openMatterTx(ctx, matterID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	l, err := scanSpend(tx.QueryRow(ctx, `INSERT INTO legal_matter_spend_links (link_id, tenant_id, matter_id, kind, reference,
		amount, currency, description, added_by) VALUES ($1,$2,$3,$4,$5,$6::numeric,$7,$8,$9) RETURNING `+spendColumns,
		"spl-"+uuid.NewString(), m.TenantID, matterID, req.Kind, req.Reference, req.Amount, req.Currency, req.Description, a.ActorID))
	if err != nil {
		return nil, err
	}
	if err := matterEmit(ctx, tx, m, "matter.spend_linked", a, map[string]interface{}{"link_id": l.LinkID, "kind": l.Kind,
		"reference": l.Reference, "amount": l.Amount, "currency": l.Currency, "verification": l.Verification}); err != nil {
		return nil, err
	}
	return l, tx.Commit(ctx)
}

func (s *PgStore) EndSpendLink(ctx context.Context, matterID, linkID string, req domain.ReasonRequest, a Audit) (*domain.SpendLink, error) {
	tx, m, err := s.openMatterTx(ctx, matterID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	cur, err := scanSpend(tx.QueryRow(ctx, `SELECT `+spendColumns+` FROM legal_matter_spend_links
		WHERE link_id = $1 AND matter_id = $2 AND tenant_id = $3 FOR UPDATE`, linkID, matterID, m.TenantID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrSpendLinkNotFound
	}
	if err != nil {
		return nil, err
	}
	if cur.EndedAt != nil {
		return nil, domain.ErrSpendLinkEnded
	}
	l, err := scanSpend(tx.QueryRow(ctx, `UPDATE legal_matter_spend_links SET ended_by = $4, ended_at = now(), end_reason = $5
		WHERE link_id = $1 AND matter_id = $2 AND tenant_id = $3 RETURNING `+spendColumns, linkID, matterID, m.TenantID, a.ActorID, req.Reason))
	if err != nil {
		return nil, err
	}
	if err := matterEmit(ctx, tx, m, "matter.spend_link_ended", a, map[string]interface{}{
		"link_id": l.LinkID, "kind": l.Kind, "reference": l.Reference}); err != nil {
		return nil, err
	}
	return l, tx.Commit(ctx)
}

func (s *PgStore) ListSpendLinks(ctx context.Context, matterID string) ([]domain.SpendLink, error) {
	tx, err := s.beginTenant(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	rows, err := tx.Query(ctx, `SELECT `+spendColumns+` FROM legal_matter_spend_links WHERE matter_id = $1 AND tenant_id = $2
		ORDER BY added_at, link_id`, matterID, middleware.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.SpendLink{}
	for rows.Next() {
		l, err := scanSpend(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}
