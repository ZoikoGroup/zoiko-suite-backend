package domain

import (
	"errors"
	"strings"
	"time"
)

// LEG-09 explicit access list. A restricted matter is visible to its opener, to counsel inside their window, and to
// principals granted access here. A grant carries a role and an optional end date and is never edited: revoking it
// records who and why, and the grant stays in the history.

var (
	ErrMatterAccessNotFound = errors.New("matter access grant not found")
	ErrMatterAccessRevoked  = errors.New("matter access grant is already revoked")
	// ErrMatterViewOnly means the principal may see the matter but was granted VIEW, not EDIT.
	ErrMatterViewOnly = errors.New("view-only access to this matter: it allows reading, not changes")
)

type AccessRole string

const (
	AccessView AccessRole = "VIEW"
	AccessEdit AccessRole = "EDIT"
)

type AccessGrant struct {
	AccessID     string     `json:"access_id"`
	MatterID     string     `json:"matter_id"`
	PrincipalID  string     `json:"principal_id"`
	Role         AccessRole `json:"role"`
	AccessFrom   string     `json:"access_from"`
	AccessUntil  string     `json:"access_until,omitempty"`
	Reason       string     `json:"reason"`
	GrantedBy    string     `json:"granted_by"`
	GrantedAt    time.Time  `json:"granted_at"`
	RevokedBy    string     `json:"revoked_by,omitempty"`
	RevokedAt    *time.Time `json:"revoked_at,omitempty"`
	RevokeReason string     `json:"revoke_reason,omitempty"`
	// EffectiveStatus is ACTIVE, SCHEDULED, EXPIRED or REVOKED, derived from the dates.
	EffectiveStatus string `json:"effective_status"`
}

// ActiveOn reports whether the grant lets its principal in on a date: not revoked, started, and not yet ended.
func (g AccessGrant) ActiveOn(date string) bool {
	return g.RevokedAt == nil && date >= g.AccessFrom && (g.AccessUntil == "" || date <= g.AccessUntil)
}

func (g *AccessGrant) Derive(today string) {
	switch {
	case g.RevokedAt != nil:
		g.EffectiveStatus = "REVOKED"
	case today < g.AccessFrom:
		g.EffectiveStatus = "SCHEDULED"
	case g.AccessUntil != "" && today > g.AccessUntil:
		g.EffectiveStatus = "EXPIRED"
	default:
		g.EffectiveStatus = "ACTIVE"
	}
}

// CanEdit reports whether a principal on the list may change the matter. The opener and counsel in their window
// always may; a granted principal only with the EDIT role. A principal with only a VIEW grant may read the matter
// and nothing more.
func (m Matter) CanEdit(principalID string, counsel []Counsel, date string, grants ...AccessGrant) bool {
	if principalID == "" {
		return false
	}
	if principalID == m.OpenedBy {
		return true
	}
	for _, c := range counsel {
		if c.PrincipalID == principalID && c.ActiveOn(date) {
			return true
		}
	}
	for _, g := range grants {
		if g.PrincipalID == principalID && g.ActiveOn(date) && g.Role == AccessEdit {
			return true
		}
	}
	return false
}

// ReasonRequest carries the one thing a pause, resume, archive or unarchive needs: why.
type ReasonRequest struct {
	Reason string `json:"reason"`
}

func (r *ReasonRequest) Validate() error {
	r.Reason = strings.TrimSpace(r.Reason)
	if r.Reason == "" {
		return errors.New("reason is required")
	}
	return nil
}

type GrantAccessRequest struct {
	PrincipalID string     `json:"principal_id"`
	Role        AccessRole `json:"role"`
	AccessFrom  string     `json:"access_from,omitempty"`
	AccessUntil string     `json:"access_until,omitempty"`
	Reason      string     `json:"reason"`
}

func (r *GrantAccessRequest) Validate(today string) error {
	r.PrincipalID, r.Reason = strings.TrimSpace(r.PrincipalID), strings.TrimSpace(r.Reason)
	if r.PrincipalID == "" || r.Reason == "" {
		return errors.New("principal_id and reason are required: an access grant names who and why")
	}
	if r.Role != AccessView && r.Role != AccessEdit {
		return errors.New("role must be VIEW or EDIT")
	}
	if r.AccessFrom == "" {
		r.AccessFrom = today
	}
	if !isDate(r.AccessFrom) || (r.AccessUntil != "" && !isDate(r.AccessUntil)) {
		return errors.New("access_from and access_until must be dates (YYYY-MM-DD)")
	}
	if r.AccessUntil != "" && r.AccessUntil < r.AccessFrom {
		return errors.New("access_until cannot be before access_from")
	}
	return nil
}
