package domain

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// LEG-03 beneficial-owner declarations. A declaration is a recorded claim; the register does not decide who a
// beneficial owner is. It records declarations, requires evidence and a second person to confirm one, and
// compares the declarations with the cap table so a gap is visible rather than assumed away.

var (
	ErrBeneficialOwnerNotFound = errors.New("beneficial owner declaration not found")
	ErrBeneficialOwnerStatus   = errors.New("beneficial owner declaration is not in a status that allows this step")
	ErrBeneficialOwnerEvidence = errors.New("confirming a beneficial owner requires an evidence reference")
)

type OwnerType string

const (
	OwnerPerson OwnerType = "PERSON"
	OwnerEntity OwnerType = "ENTITY"
)

type ControlType string

const (
	ControlShares       ControlType = "SHARES"
	ControlVoting       ControlType = "VOTING_RIGHTS"
	ControlBoard        ControlType = "BOARD_APPOINTMENT"
	ControlOtherControl ControlType = "OTHER_CONTROL"
)

type BeneficialOwnerStatus string

const (
	BODeclared  BeneficialOwnerStatus = "DECLARED"
	BOConfirmed BeneficialOwnerStatus = "CONFIRMED"
	BOCeased    BeneficialOwnerStatus = "CEASED"
)

type BeneficialOwner struct {
	UboID               string                `json:"ubo_id"`
	TenantID            string                `json:"tenant_id"`
	LegalEntityID       string                `json:"legal_entity_id"`
	OwnerType           OwnerType             `json:"owner_type"`
	OwnerName           string                `json:"owner_name"`
	SourceHolderID      string                `json:"source_holder_id,omitempty"`
	OwnershipPercentage *float64              `json:"ownership_percentage,omitempty"`
	ControlType         ControlType           `json:"control_type"`
	Basis               string                `json:"basis,omitempty"`
	Status              BeneficialOwnerStatus `json:"status"`
	EvidenceRef         string                `json:"evidence_ref,omitempty"`
	// SanctionsScreeningStatus is always NOT_CONNECTED: no screening service is integrated, and the database
	// refuses any other value.
	SanctionsScreeningStatus string     `json:"sanctions_screening_status"`
	DeclaredBy               string     `json:"declared_by"`
	DeclaredAt               time.Time  `json:"declared_at"`
	ConfirmedBy              string     `json:"confirmed_by,omitempty"`
	ConfirmedAt              *time.Time `json:"confirmed_at,omitempty"`
	CeasedBy                 string     `json:"ceased_by,omitempty"`
	CeasedAt                 *time.Time `json:"ceased_at,omitempty"`
	CeasedOn                 string     `json:"ceased_on,omitempty"`
	CeaseReason              string     `json:"cease_reason,omitempty"`
	// RowVersion counts the changes the declaration has been through; send it back as expected_version.
	RowVersion int64 `json:"row_version"`
}

type DeclareBeneficialOwnerRequest struct {
	LegalEntityID       string      `json:"legal_entity_id"`
	OwnerType           OwnerType   `json:"owner_type"`
	OwnerName           string      `json:"owner_name"`
	SourceHolderID      string      `json:"source_holder_id"`
	OwnershipPercentage *float64    `json:"ownership_percentage"`
	ControlType         ControlType `json:"control_type"`
	Basis               string      `json:"basis"`
}

func (r *DeclareBeneficialOwnerRequest) Validate() error {
	if strings.TrimSpace(r.LegalEntityID) == "" || strings.TrimSpace(r.OwnerName) == "" {
		return errors.New("legal_entity_id and owner_name are required")
	}
	if r.OwnerType != OwnerPerson && r.OwnerType != OwnerEntity {
		return errors.New("owner_type must be PERSON or ENTITY")
	}
	switch r.ControlType {
	case ControlShares, ControlVoting, ControlBoard, ControlOtherControl:
	default:
		return errors.New("control_type must be SHARES, VOTING_RIGHTS, BOARD_APPOINTMENT or OTHER_CONTROL")
	}
	if r.OwnershipPercentage != nil && (*r.OwnershipPercentage < 0 || *r.OwnershipPercentage > 100) {
		return errors.New("ownership_percentage must be between 0 and 100")
	}
	if r.ControlType == ControlShares && r.OwnershipPercentage == nil {
		return errors.New("a SHARES declaration must state ownership_percentage")
	}
	return nil
}

// Review finding codes.
const (
	FindingUndeclaredOverThreshold = "UNDECLARED_OVER_THRESHOLD"
	FindingPercentageMismatch      = "PERCENTAGE_MISMATCH"
	FindingUnconfirmed             = "DECLARATION_UNCONFIRMED"
)

type ReviewFinding struct {
	Code     string   `json:"code"`
	HolderID string   `json:"holder_id,omitempty"`
	UboID    string   `json:"ubo_id,omitempty"`
	Register *float64 `json:"register_percent,omitempty"`
	Declared *float64 `json:"declared_percent,omitempty"`
	Detail   string   `json:"detail"`
}

type BeneficialOwnerReview struct {
	LegalEntityID string          `json:"legal_entity_id"`
	AsOf          string          `json:"as_of"`
	ThresholdPct  float64         `json:"threshold_percent"`
	Findings      []ReviewFinding `json:"findings"`
	// ChainTracing is NOT_PERFORMED: a holder that is itself an entity is not looked through to the people behind
	// it, so an indirect beneficial owner is not found by this review.
	ChainTracing string `json:"chain_tracing"`
	// SanctionsScreening is NOT_CONNECTED for every declaration.
	SanctionsScreening string `json:"sanctions_screening"`
}

// HolderVotingPercent combines a holder's position across the voting classes of a cap table: their voting shares
// over all voting shares issued. Non-voting classes do not count towards control.
func HolderVotingPercent(ct CapTable) map[string]float64 {
	var total int64
	held := map[string]int64{}
	for _, c := range ct.Classes {
		if !c.VotingRights {
			continue
		}
		total += c.IssuedQuantity
		for _, h := range c.Holders {
			held[h.HolderID] += h.Quantity
		}
	}
	out := map[string]float64{}
	if total == 0 {
		return out
	}
	for h, q := range held {
		out[h] = float64(int64(float64(q)*100/float64(total)*10000+0.5)) / 10000
	}
	return out
}

// ReviewBeneficialOwners compares the declarations with the cap table. It reports, and never decides:
//   - a holder at or over the threshold with no active declaration naming them;
//   - a declaration naming a holder whose stated percentage differs from the register by more than the tolerance;
//   - a declaration still not confirmed.
func ReviewBeneficialOwners(ct CapTable, decls []BeneficialOwner, thresholdPct float64) BeneficialOwnerReview {
	const tolerance = 0.5
	rev := BeneficialOwnerReview{LegalEntityID: ct.LegalEntityID, AsOf: ct.AsOf, ThresholdPct: thresholdPct,
		Findings: []ReviewFinding{}, ChainTracing: "NOT_PERFORMED", SanctionsScreening: "NOT_CONNECTED"}
	pct := HolderVotingPercent(ct)
	declared := map[string]bool{}
	for _, d := range decls {
		if d.Status == BOCeased {
			continue
		}
		if d.SourceHolderID != "" {
			declared[d.SourceHolderID] = true
		}
		if d.Status == BODeclared {
			rev.Findings = append(rev.Findings, ReviewFinding{Code: FindingUnconfirmed, UboID: d.UboID, HolderID: d.SourceHolderID,
				Detail: fmt.Sprintf("%s is declared but not confirmed with evidence", d.OwnerName)})
		}
		if d.SourceHolderID != "" && d.OwnershipPercentage != nil && d.ControlType == ControlShares {
			reg, ok := pct[d.SourceHolderID]
			if !ok {
				reg = 0
			}
			diff := reg - *d.OwnershipPercentage
			if diff < 0 {
				diff = -diff
			}
			if diff > tolerance {
				r, dp := reg, *d.OwnershipPercentage
				rev.Findings = append(rev.Findings, ReviewFinding{Code: FindingPercentageMismatch, UboID: d.UboID,
					HolderID: d.SourceHolderID, Register: &r, Declared: &dp,
					Detail: fmt.Sprintf("%s is declared at %.4f%% but the register shows %.4f%% of voting shares", d.OwnerName, dp, r)})
			}
		}
	}
	holders := make([]string, 0, len(pct))
	for h := range pct {
		holders = append(holders, h)
	}
	sort.Strings(holders)
	for _, h := range holders {
		if pct[h] >= thresholdPct && !declared[h] {
			r := pct[h]
			rev.Findings = append(rev.Findings, ReviewFinding{Code: FindingUndeclaredOverThreshold, HolderID: h, Register: &r,
				Detail: fmt.Sprintf("holder %s holds %.4f%% of voting shares and has no beneficial owner declaration", h, r)})
		}
	}
	return rev
}
