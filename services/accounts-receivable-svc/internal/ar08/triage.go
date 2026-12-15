package ar08

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/accounts-receivable-svc/internal/kit"
)

// Unidentified-cash triage (CTO directive ZS-BNK05-CTO-001 D5.3). Banking confirmed a customer credit but could not say whose it is;
// the inbound consumer opened a case. Treasury triages (assigns an AR investigator, escalates an aging case), AR investigates and
// identifies the customer (or hands an unknown credit type back to Treasury). A customer is only ever set by a person, with
// evidence, after the customer's AR profile is verified; nothing is posted to the GL (the accounting treatment of unidentified cash
// needs Accounting approval). The states, commands and permission names are engineering's proposal: the specifications define none.
const (
	ActionUnidentifiedTriage      = "AR08_UNIDENTIFIED_TRIAGE"      // Treasury: assign an investigator, escalate
	ActionUnidentifiedInvestigate = "AR08_UNIDENTIFIED_INVESTIGATE" // AR: record findings
	ActionUnidentifiedResolve     = "AR08_UNIDENTIFIED_RESOLVE"     // AR: identify the customer, or refer back to Treasury

	ResolutionCustomerIdentified = "CUSTOMER_IDENTIFIED"
	ResolutionReferToTreasury    = "REFERRED_TO_TREASURY"
)

// Triage is the unidentified-cash module. profiles verifies a customer before it is set on a receipt; nil fails closed (503).
type Triage struct {
	deps     kit.Deps
	profiles kit.ProfileResolver
}

func NewTriage(deps kit.Deps, profiles kit.ProfileResolver) *Triage {
	return &Triage{deps: deps, profiles: profiles}
}

func (t *Triage) Register(r chi.Router) {
	q := t.deps.Query(t.list)
	r.Get("/internal/v1/ar08/getUnidentifiedCash", q)
	r.Post("/internal/v1/ar08/getUnidentifiedCash", q)
	for _, c := range []struct {
		path string
		h    http.HandlerFunc
	}{
		{"assignUnidentifiedCash", t.assign},
		{"recordUnidentifiedCashFinding", t.finding},
		{"escalateUnidentifiedCash", t.escalate},
		{"resolveUnidentifiedCash", t.resolve},
	} {
		r.Post("/internal/v1/ar08/commands/"+c.path, t.deps.Cmd("AR08."+c.path, c.h))
	}
}

// UnidentifiedCase is one triage case as returned by the commands and the query.
type UnidentifiedCase struct {
	ReceiptID          string     `json:"receipt_id"`
	LegalEntityID      string     `json:"legal_entity_id"`
	SettlementID       string     `json:"settlement_id"`
	Status             string     `json:"status"`
	Amount             kit.Amount `json:"amount"`
	Currency           string     `json:"currency"`
	TriageOwner        string     `json:"triage_owner,omitempty"`
	Investigator       string     `json:"investigator,omitempty"`
	OpenedAt           time.Time  `json:"opened_at"`
	AgeDays            int        `json:"age_days"`
	Escalated          bool       `json:"escalated"`
	EscalatedAt        *time.Time `json:"escalated_at,omitempty"`
	EscalationReason   string     `json:"escalation_reason,omitempty"`
	Resolution         string     `json:"resolution,omitempty"`
	ResolvedCustomerID string     `json:"resolved_customer_id,omitempty"`
	ResolutionReason   string     `json:"resolution_reason,omitempty"`
	ResolvedBy         string     `json:"resolved_by,omitempty"`
	Version            int        `json:"version"`
}

const caseCols = `u.receipt_id::text, u.legal_entity_id::text, u.settlement_id::text, u.status, r.amount, r.currency, COALESCE(u.triage_owner,''), COALESCE(u.investigator,''),
	u.opened_at, u.escalated_at, COALESCE(u.escalation_reason,''), COALESCE(u.resolution,''), COALESCE(u.resolved_customer_id::text,''),
	COALESCE(u.resolution_reason,''), COALESCE(u.resolved_by,''), u.version`

func scanCase(row pgx.Row, now time.Time) (*UnidentifiedCase, error) {
	var c UnidentifiedCase
	if err := row.Scan(&c.ReceiptID, &c.LegalEntityID, &c.SettlementID, &c.Status, &c.Amount, &c.Currency, &c.TriageOwner, &c.Investigator,
		&c.OpenedAt, &c.EscalatedAt, &c.EscalationReason, &c.Resolution, &c.ResolvedCustomerID, &c.ResolutionReason, &c.ResolvedBy, &c.Version); err != nil {
		return nil, err
	}
	c.Escalated = c.EscalatedAt != nil
	if d := now.Sub(c.OpenedAt); d > 0 {
		c.AgeDays = int(d.Hours() / 24)
	}
	return &c, nil
}

func lockCase(ctx context.Context, tx pgx.Tx, tenant, receiptID string, now time.Time) (*UnidentifiedCase, error) {
	if err := mustUUID("receipt_id", receiptID); err != nil {
		return nil, err
	}
	c, err := scanCase(tx.QueryRow(ctx, `SELECT `+caseCols+` FROM ar08_unidentified_cash u JOIN ar08_receipts r ON r.receipt_id = u.receipt_id AND r.tenant_id = u.tenant_id
		WHERE u.tenant_id = $1 AND u.receipt_id = $2 FOR UPDATE OF u`, tenant, receiptID), now)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, kit.NotFound("unidentified-cash case not found")
	}
	return c, err
}

func invalidTransition(c *UnidentifiedCase, to string) *kit.Problem {
	return kit.Conflict(kit.CodeInvalidTransition, "the case is "+c.Status+"; it cannot "+to)
}

func addCaseEvent(ctx context.Context, tx pgx.Tx, tenant, receiptID, kind, actor, note, evidence string) error {
	_, err := tx.Exec(ctx, `INSERT INTO ar08_unidentified_cash_events (event_id, tenant_id, receipt_id, kind, actor, note, evidence_id) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		uuid.NewString(), tenant, receiptID, kind, actor, clip(note, 1000), clip(evidence, 255))
	return err
}

func (t *Triage) fail(w http.ResponseWriter, err error) { kit.WriteErr(w, kit.MapPgErr(err)) }

func (t *Triage) reload(ctx context.Context, tx pgx.Tx, tenant, receiptID string, now time.Time) (*UnidentifiedCase, error) {
	return scanCase(tx.QueryRow(ctx, `SELECT `+caseCols+` FROM ar08_unidentified_cash u JOIN ar08_receipts r ON r.receipt_id = u.receipt_id AND r.tenant_id = u.tenant_id
		WHERE u.tenant_id = $1 AND u.receipt_id = $2`, tenant, receiptID), now)
}

// run is the shared shape of a case command: guard, lock the case, check it belongs to the legal entity, apply, audit, reload.
func (t *Triage) run(w http.ResponseWriter, r *http.Request, legalEntityID, receiptID, action, command string,
	apply func(ctx context.Context, tx pgx.Tx, c kit.Caller, cur *UnidentifiedCase, now time.Time) (changed bool, err error)) {
	cl, ok := t.deps.Guard(w, r, legalEntityID, action)
	if !ok {
		return
	}
	ctx, now := r.Context(), t.deps.Now()
	var out *UnidentifiedCase
	err := t.deps.DB.WithTx(ctx, cl.TenantID, func(tx pgx.Tx) error {
		cur, err := lockCase(ctx, tx, cl.TenantID, receiptID, now)
		if err != nil {
			return err
		}
		if !strings.EqualFold(cur.LegalEntityID, legalEntityID) {
			return kit.NotFound("unidentified-cash case not found") // another entity's case reads as absent
		}
		before := *cur
		changed, err := apply(ctx, tx, cl, cur, now)
		if err != nil {
			return err
		}
		if out, err = t.reload(ctx, tx, cl.TenantID, receiptID, now); err != nil {
			return err
		}
		if !changed {
			return nil
		}
		return audit(ctx, tx, cl, AggregateReceipt, receiptID, command, "", "", map[string]any{"status": before.Status, "investigator": before.Investigator},
			map[string]any{"status": out.Status, "investigator": out.Investigator, "escalated": out.Escalated, "resolution": out.Resolution}, nil)
	})
	if err != nil {
		t.fail(w, err)
		return
	}
	kit.WriteJSON(w, http.StatusOK, out)
}

func bump(ctx context.Context, tx pgx.Tx, set string, tenant, receiptID string, now time.Time, args ...any) error {
	a := append([]any{tenant, receiptID, now}, args...)
	_, err := tx.Exec(ctx, `UPDATE ar08_unidentified_cash SET `+set+`, version = version + 1, updated_at = $3 WHERE tenant_id = $1 AND receipt_id = $2`, a...)
	return err
}

// ── assign (Treasury) ────────────────────────────────────────────────────────

type assignReq struct {
	LegalEntityID string `json:"legal_entity_id"`
	ReceiptID     string `json:"receipt_id"`
	Investigator  string `json:"investigator"`
	Note          string `json:"note,omitempty"`
}

func (t *Triage) assign(w http.ResponseWriter, r *http.Request) {
	var req assignReq
	if !kit.Decode(w, r, &req) {
		return
	}
	req.Investigator = strings.TrimSpace(req.Investigator)
	if req.Investigator == "" {
		kit.WriteErr(w, kit.Invalid("investigator is required"))
		return
	}
	t.run(w, r, req.LegalEntityID, req.ReceiptID, ActionUnidentifiedTriage, "assignUnidentifiedCash",
		func(ctx context.Context, tx pgx.Tx, c kit.Caller, cur *UnidentifiedCase, now time.Time) (bool, error) {
			if req.Investigator == c.PrincipalID {
				return false, kit.Err(http.StatusForbidden, kit.CodeSegregationOfDuties, "Treasury triage and AR investigation are separate: assign someone else")
			}
			switch cur.Status {
			case "OPEN":
			case "INVESTIGATING":
				if cur.Investigator == req.Investigator {
					return false, nil // already assigned to them
				}
			default:
				return false, invalidTransition(cur, "be assigned")
			}
			if err := bump(ctx, tx, `status = 'INVESTIGATING', triage_owner = $4, investigator = $5, assigned_by = $4, assigned_at = $3`, c.TenantID, cur.ReceiptID, now, c.PrincipalID, req.Investigator); err != nil {
				return false, err
			}
			return true, addCaseEvent(ctx, tx, c.TenantID, cur.ReceiptID, "ASSIGN", c.PrincipalID, "assigned to "+req.Investigator+". "+req.Note, "")
		})
}

// ── finding (AR investigator) ────────────────────────────────────────────────

type findingReq struct {
	LegalEntityID string `json:"legal_entity_id"`
	ReceiptID     string `json:"receipt_id"`
	Note          string `json:"note"`
	EvidenceID    string `json:"evidence_id,omitempty"`
}

func (t *Triage) finding(w http.ResponseWriter, r *http.Request) {
	var req findingReq
	if !kit.Decode(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Note) == "" {
		kit.WriteErr(w, kit.Invalid("note is required"))
		return
	}
	t.run(w, r, req.LegalEntityID, req.ReceiptID, ActionUnidentifiedInvestigate, "recordUnidentifiedCashFinding",
		func(ctx context.Context, tx pgx.Tx, c kit.Caller, cur *UnidentifiedCase, now time.Time) (bool, error) {
			if cur.Status != "INVESTIGATING" {
				return false, invalidTransition(cur, "take a finding")
			}
			if cur.Investigator != c.PrincipalID {
				return false, kit.Forbidden(kit.CodeForbidden, "only the assigned investigator records findings")
			}
			if err := bump(ctx, tx, `status = status`, c.TenantID, cur.ReceiptID, now); err != nil {
				return false, err
			}
			return true, addCaseEvent(ctx, tx, c.TenantID, cur.ReceiptID, "FINDING", c.PrincipalID, req.Note, req.EvidenceID)
		})
}

// ── escalate (Treasury) ──────────────────────────────────────────────────────

type escalateReq struct {
	LegalEntityID string `json:"legal_entity_id"`
	ReceiptID     string `json:"receipt_id"`
	Reason        string `json:"reason"`
}

func (t *Triage) escalate(w http.ResponseWriter, r *http.Request) {
	var req escalateReq
	if !kit.Decode(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		kit.WriteErr(w, kit.Invalid("reason is required"))
		return
	}
	t.run(w, r, req.LegalEntityID, req.ReceiptID, ActionUnidentifiedTriage, "escalateUnidentifiedCash",
		func(ctx context.Context, tx pgx.Tx, c kit.Caller, cur *UnidentifiedCase, now time.Time) (bool, error) {
			if cur.Status != "OPEN" && cur.Status != "INVESTIGATING" {
				return false, invalidTransition(cur, "be escalated")
			}
			if cur.Escalated {
				return false, nil // already escalated; the first reason stands
			}
			if err := bump(ctx, tx, `escalated_at = $3, escalated_by = $4, escalation_reason = $5`, c.TenantID, cur.ReceiptID, now, c.PrincipalID, clip(req.Reason, 500)); err != nil {
				return false, err
			}
			return true, addCaseEvent(ctx, tx, c.TenantID, cur.ReceiptID, "ESCALATE", c.PrincipalID, req.Reason, "")
		})
}

// ── resolve (AR investigator) ────────────────────────────────────────────────

type resolveReq struct {
	LegalEntityID   string `json:"legal_entity_id"`
	ReceiptID       string `json:"receipt_id"`
	Resolution      string `json:"resolution"`
	CustomerPartyID string `json:"customer_party_id,omitempty"`
	Reason          string `json:"reason"`
	EvidenceID      string `json:"evidence_id,omitempty"`
}

func (t *Triage) resolve(w http.ResponseWriter, r *http.Request) {
	var req resolveReq
	if !kit.Decode(w, r, &req) {
		return
	}
	req.CustomerPartyID = strings.ToLower(strings.TrimSpace(req.CustomerPartyID))
	switch req.Resolution {
	case ResolutionCustomerIdentified:
		if err := mustUUID("customer_party_id", req.CustomerPartyID); err != nil {
			kit.WriteErr(w, err)
			return
		}
		if strings.TrimSpace(req.EvidenceID) == "" || strings.TrimSpace(req.Reason) == "" {
			kit.WriteErr(w, kit.Invalid("identifying a customer needs a reason and evidence_id"))
			return
		}
	case ResolutionReferToTreasury:
		if req.CustomerPartyID != "" {
			kit.WriteErr(w, kit.Invalid("a referral to Treasury names no customer"))
			return
		}
		if strings.TrimSpace(req.Reason) == "" {
			kit.WriteErr(w, kit.Invalid("a referral needs a reason"))
			return
		}
	default:
		kit.WriteErr(w, kit.Invalid("resolution must be CUSTOMER_IDENTIFIED or REFERRED_TO_TREASURY"))
		return
	}
	t.run(w, r, req.LegalEntityID, req.ReceiptID, ActionUnidentifiedResolve, "resolveUnidentifiedCash",
		func(ctx context.Context, tx pgx.Tx, c kit.Caller, cur *UnidentifiedCase, now time.Time) (bool, error) {
			if cur.Status == "RESOLVED" || cur.Status == "REFERRED_TO_TREASURY" {
				// A retry of the same decision by the same person is not an error; anything else is.
				if cur.Resolution == req.Resolution && cur.ResolvedBy == c.PrincipalID && cur.ResolvedCustomerID == req.CustomerPartyID {
					return false, nil
				}
				return false, invalidTransition(cur, "be resolved again")
			}
			if cur.Status != "INVESTIGATING" {
				return false, invalidTransition(cur, "be resolved")
			}
			if cur.Investigator != c.PrincipalID {
				return false, kit.Forbidden(kit.CodeForbidden, "only the assigned investigator resolves the case")
			}
			if cur.TriageOwner == c.PrincipalID {
				return false, kit.Err(http.StatusForbidden, kit.CodeSegregationOfDuties, "the person who triaged the case cannot resolve it")
			}
			if req.Resolution == ResolutionReferToTreasury {
				if err := bump(ctx, tx, `status = 'REFERRED_TO_TREASURY', resolution = $4, resolution_reason = $5, resolved_by = $6, resolved_at = $3`,
					c.TenantID, cur.ReceiptID, now, ResolutionReferToTreasury, clip(req.Reason, 500), c.PrincipalID); err != nil {
					return false, err
				}
				return true, addCaseEvent(ctx, tx, c.TenantID, cur.ReceiptID, "REFER", c.PrincipalID, req.Reason, req.EvidenceID)
			}
			// Identify the customer: fail closed unless AR's own profile for them is ACTIVE.
			if t.profiles == nil {
				return false, kit.Unavailable("customer verification is not configured; nothing was changed")
			}
			if _, err := t.profiles.ActiveAt(ctx, c.TenantID, cur.LegalEntityID, req.CustomerPartyID, now); err != nil {
				var p *kit.Problem
				if errors.As(err, &p) {
					return false, err
				}
				return false, kit.Unavailable("customer verification is unavailable; nothing was changed")
			}
			rc, err := getReceipt(ctx, tx, c.TenantID, cur.ReceiptID, true)
			if err != nil {
				return false, err
			}
			if rc.Blocked {
				return false, errNotConfirmed("the receipt is blocked by a settlement control exception: " + rc.ControlException)
			}
			tag, err := tx.Exec(ctx, `UPDATE ar08_receipts SET customer_party_id = $3::uuid, version = version + 1, updated_at = $4
				WHERE tenant_id = $1 AND receipt_id = $2 AND customer_party_id IS NULL`, c.TenantID, cur.ReceiptID, req.CustomerPartyID, now)
			if err != nil {
				return false, err
			}
			if tag.RowsAffected() != 1 {
				return false, kit.Conflict(kit.CodeInvalidTransition, "the receipt already has a customer")
			}
			if err := bump(ctx, tx, `status = 'RESOLVED', resolution = $4, resolved_customer_id = $5::uuid, resolution_reason = $6, resolution_evidence_id = $7, resolved_by = $8, resolved_at = $3`,
				c.TenantID, cur.ReceiptID, now, ResolutionCustomerIdentified, req.CustomerPartyID, clip(req.Reason, 500), clip(req.EvidenceID, 255), c.PrincipalID); err != nil {
				return false, err
			}
			return true, addCaseEvent(ctx, tx, c.TenantID, cur.ReceiptID, "RESOLVE", c.PrincipalID, "customer "+req.CustomerPartyID+": "+req.Reason, req.EvidenceID)
		})
}

// ── query ────────────────────────────────────────────────────────────────────

// list returns cases for the caller's tenant, oldest first. status defaults to the open ones (OPEN, INVESTIGATING). Aging is the age in
// days since the case opened; no threshold is applied here (Finance Controls sets those).
func (t *Triage) list(w http.ResponseWriter, r *http.Request) {
	c, ok := t.deps.Identify(w, r)
	if !ok {
		return
	}
	p := params(r)
	limit, offset := pageOf(p)
	ctx, now := r.Context(), t.deps.Now()
	status, escalatedOnly := p["status"], p["escalated"] == "true"
	out := []*UnidentifiedCase{}
	err := t.deps.DB.WithTx(ctx, c.TenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+caseCols+` FROM ar08_unidentified_cash u JOIN ar08_receipts r ON r.receipt_id = u.receipt_id AND r.tenant_id = u.tenant_id
			WHERE u.tenant_id = $1 AND ($2 = '' OR u.legal_entity_id::text = $2)
			  AND (($3 = '' AND u.status IN ('OPEN','INVESTIGATING')) OR u.status = $3)
			  AND (NOT $4 OR u.escalated_at IS NOT NULL)
			ORDER BY u.opened_at, u.receipt_id LIMIT $5 OFFSET $6`, c.TenantID, p["legal_entity_id"], status, escalatedOnly, limit, offset)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			uc, err := scanCase(rows, now)
			if err != nil {
				return err
			}
			out = append(out, uc)
		}
		return rows.Err()
	})
	if err != nil {
		t.fail(w, err)
		return
	}
	kit.WriteJSON(w, http.StatusOK, map[string]any{"cases": out, "limit": limit, "offset": offset})
}
