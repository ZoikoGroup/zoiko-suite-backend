package domain

// CTO directive ZS-FIN-CTO-003 Q5–Q7 (tracker TR-15b): a transfer's fee is bounded before it is approved.
//
// Q5: "Treasury proposes and CFO/authorized independent checker approves versioned caps for route, bank, rail, legal
// entity, currency, amount band, charge bearer, fee currency and effective window. Caps must be evidenced, finite,
// conservatively calculated and contractually credible; store source and expiry ... Resolve active policy/quote at
// approval and release; bind id, version, cap and maximum source-account debit. Missing/expired policy or fee currency
// conversion without approved basis blocks. Any change invalidates approval."
// Q6: "External and internal routes block unless a binding valid quote, approved bounded fee policy or explicitly
// certified zero-fee route exists. Same-bank is not itself evidence of zero fees. Zero-fee certification names
// route/accounts, fee types covered, contract reference, expiry and independent Treasury/Banking approval."
// Q7: "Canonical charge-bearer OUR/SHA/BEN only when supported by provider and permitted for route; map to actual rail
// code explicitly (ISO 20022 DEBT/SHAR/CRED) ... QUOTED, CAPPED and CERTIFIED_ZERO ... For payer-borne fee, reserve
// principal plus max additional payer debit once, atomically under liquidity lock. For deducted charges do not
// double-reserve."
//
// Built: CAPPED and CERTIFIED_ZERO. QUOTED needs a provider's authenticated, unexpired quote (Q17) and is not accepted.

import (
	"fmt"
	"strings"
	"time"
)

// Charge bearers.
const (
	ChargeBearerOur = "OUR" // the payer bears all charges
	ChargeBearerSha = "SHA" // each side bears its own bank's charges
	ChargeBearerBen = "BEN" // the beneficiary bears them: deducted from the principal
)

// Fee methods.
const (
	FeeMethodCapped        = "CAPPED"
	FeeMethodCertifiedZero = "CERTIFIED_ZERO"
)

// Fee policy states.
const (
	FeePolicyPending  = "PENDING_APPROVAL"
	FeePolicyActive   = "ACTIVE"
	FeePolicyRejected = "REJECTED"
	FeePolicyRevoked  = "REVOKED"
)

var (
	ErrChargeBearerInvalid   = errorString("charge_bearer must be OUR, SHA or BEN")
	ErrChargeBearerRequired  = errorString("the transfer has no charge bearer; it is chosen before approval")
	ErrFeePolicyMissing      = errorString("no approved fee policy or certified zero-fee route covers this transfer; its fee is not bounded")
	ErrFeePolicyAmbiguous    = errorString("more than one fee policy covers this transfer; none is chosen")
	ErrFeePolicyNotActive    = errorString("the fee policy this transfer was approved under is no longer in force")
	ErrFeePolicyNotFound     = errorString("fee policy not found")
	ErrFeePolicyNotPending   = errorString("the fee policy is already decided")
	ErrFeePolicyNotRevocable = errorString("only an active fee policy can be revoked")
	ErrFeePolicySelfApproval = errorString("a fee policy is approved by someone other than its proposer")
	ErrFeePolicyOverlap      = errorString("an active fee policy already covers part of this scope and amount band and window")
	ErrFeePolicyInvalid      = errorString("invalid fee policy")
	ErrFeeBeneficiaryCredit  = errorString("the maximum fee would leave the beneficiary no credit")
)

// KnownChargeBearer: OUR, SHA or BEN.
func KnownChargeBearer(b string) bool {
	return b == ChargeBearerOur || b == ChargeBearerSha || b == ChargeBearerBen
}

// RailChargeCode is the ISO 20022 charge-bearer code a bearer is sent as (DEBT/SHAR/CRED); never inferred.
func RailChargeCode(bearer string) (string, error) {
	switch bearer {
	case ChargeBearerOur:
		return "DEBT", nil
	case ChargeBearerSha:
		return "SHAR", nil
	case ChargeBearerBen:
		return "CRED", nil
	}
	return "", ErrChargeBearerInvalid
}

// FeePolicy is one bounded fee policy or certified zero-fee route of a legal entity.
type FeePolicy struct {
	PolicyID        string     `json:"policy_id"`
	TenantID        string     `json:"tenant_id"`
	LegalEntityID   string     `json:"legal_entity_id"`
	SourceBankID    string     `json:"source_bank_identifier"`
	CurrencyCode    string     `json:"currency_code"`
	FeeCurrency     string     `json:"fee_currency"`
	AmountMin       Decimal    `json:"amount_min"`
	AmountMax       Decimal    `json:"amount_max"`
	ChargeBearer    string     `json:"charge_bearer"`
	FeeMethod       string     `json:"fee_method"`
	MaxFee          Decimal    `json:"max_fee"`
	EffectiveFrom   string     `json:"effective_from"`
	EffectiveTo     string     `json:"effective_to"`
	EvidenceRef     string     `json:"evidence_ref"`
	ContractRef     string     `json:"contract_ref"`
	CoveredFeeTypes string     `json:"covered_fee_types,omitempty"`
	Reason          string     `json:"reason"`
	Status          string     `json:"status"`
	ProposedBy      string     `json:"proposed_by"`
	DecidedBy       *string    `json:"decided_by,omitempty"`
	DecidedAt       *time.Time `json:"decided_at,omitempty"`
	DecisionNote    string     `json:"decision_note,omitempty"`
	RevokedBy       *string    `json:"revoked_by,omitempty"`
	RevokedAt       *time.Time `json:"revoked_at,omitempty"`
	RevokeReason    string     `json:"revoke_reason,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
}

// ProposeFeePolicyParams proposes a bounded fee policy (CAPPED) or a certified zero-fee route (CERTIFIED_ZERO) for
// transfers a legal entity pays from accounts at one bank, in one currency, within an amount band, for one bearer,
// over a finite window.
type ProposeFeePolicyParams struct {
	TenantID, LegalEntityID, SourceBankID, CurrencyCode, FeeCurrency string
	AmountMin, AmountMax, MaxFee                                     Decimal
	ChargeBearer, FeeMethod                                          string
	EffectiveFrom, EffectiveTo                                       string // YYYY-MM-DD, EffectiveTo required
	EvidenceRef, ContractRef, CoveredFeeTypes, Reason                string
	ProposedBy, RequestKey                                           string
}

// Validate normalises and checks a proposal.
func (p ProposeFeePolicyParams) Validate(now time.Time) (ProposeFeePolicyParams, error) {
	bad := func(msg string) (ProposeFeePolicyParams, error) {
		return p, fmt.Errorf("%w: %s", ErrFeePolicyInvalid, msg)
	}
	p.LegalEntityID, p.SourceBankID = strings.TrimSpace(p.LegalEntityID), strings.TrimSpace(p.SourceBankID)
	p.CurrencyCode, p.FeeCurrency = strings.ToUpper(strings.TrimSpace(p.CurrencyCode)), strings.ToUpper(strings.TrimSpace(p.FeeCurrency))
	p.ChargeBearer, p.FeeMethod = strings.ToUpper(strings.TrimSpace(p.ChargeBearer)), strings.ToUpper(strings.TrimSpace(p.FeeMethod))
	p.EvidenceRef, p.ContractRef, p.CoveredFeeTypes, p.Reason = strings.TrimSpace(p.EvidenceRef), strings.TrimSpace(p.ContractRef), strings.TrimSpace(p.CoveredFeeTypes), strings.TrimSpace(p.Reason)
	switch {
	case p.LegalEntityID == "" || p.SourceBankID == "" || p.CurrencyCode == "":
		return bad("legal_entity_id, source_bank_identifier and currency_code are required")
	case !KnownChargeBearer(p.ChargeBearer):
		return p, ErrChargeBearerInvalid
	case p.FeeMethod != FeeMethodCapped && p.FeeMethod != FeeMethodCertifiedZero:
		return bad("fee_method must be CAPPED or CERTIFIED_ZERO (QUOTED needs a provider quote source)")
	case p.FeeCurrency != p.CurrencyCode:
		return bad("fee_currency must be the transfer's currency: converting a fee needs an approved basis")
	case p.EvidenceRef == "" || p.ContractRef == "" || p.Reason == "":
		return bad("evidence_ref, contract_ref (the bank's contractual fee terms) and reason are required")
	case len([]rune(p.EvidenceRef)) > 1000 || len([]rune(p.Reason)) > 1000 || len([]rune(p.ContractRef)) > 255 || len([]rune(p.CoveredFeeTypes)) > 1000:
		return bad("evidence_ref and reason are at most 1000 characters, contract_ref 255")
	case strings.TrimSpace(p.RequestKey) == "":
		return bad("Idempotency-Key is required")
	}
	if p.FeeMethod == FeeMethodCertifiedZero && p.CoveredFeeTypes == "" {
		return bad("a certified zero-fee route names the fee types it covers")
	}
	min, err := ValidateNonNegativeMoney(p.AmountMin)
	if err != nil {
		return bad("amount_min must be zero or a positive decimal with at most four decimal places")
	}
	max, err := ValidatePositiveMoney(p.AmountMax)
	if err != nil || max.Cmp(min) < 0 {
		return bad("amount_max must be a positive decimal, not below amount_min")
	}
	fee, err := ValidateNonNegativeMoney(p.MaxFee)
	if err != nil {
		return bad("max_fee must be a finite decimal, zero or more")
	}
	switch {
	case p.FeeMethod == FeeMethodCapped && fee.Sign() == 0:
		return bad("a CAPPED policy has a positive max_fee (zero fees are certified, not capped)")
	case p.FeeMethod == FeeMethodCertifiedZero && fee.Sign() != 0:
		return bad("a CERTIFIED_ZERO route has a max_fee of zero")
	}
	p.AmountMin, p.AmountMax, p.MaxFee = Decimal(CanonicalAmount(min)), Decimal(CanonicalAmount(max)), Decimal(CanonicalAmount(fee))
	from, ferr := time.Parse(time.DateOnly, p.EffectiveFrom)
	to, terr := time.Parse(time.DateOnly, p.EffectiveTo)
	switch {
	case ferr != nil || terr != nil:
		return bad("effective_from and effective_to are required dates (YYYY-MM-DD): a policy is finite")
	case to.Before(from):
		return bad("effective_to is before effective_from")
	case to.Before(UTCDate(now)):
		return bad("effective_to has already passed")
	}
	return p, nil
}

// DecideFeePolicyParams approves or rejects a pending policy, by someone other than its proposer.
type DecideFeePolicyParams struct {
	TenantID, PolicyID, DeciderID, Note string
	Approve                             bool
}

// RevokeFeePolicyParams ends an active policy: transfers approved under it can no longer be released.
type RevokeFeePolicyParams struct {
	TenantID, PolicyID, RevokedBy, Reason string
}

// FeeBasis is the bounded fee a transfer is approved with.
type FeeBasis struct {
	MaxFee                    Decimal // the policy's cap
	AdditionalPayerDebit      Decimal // what the payer may be debited beyond the principal (reserved once)
	MaxPayerDebit             Decimal // principal plus AdditionalPayerDebit
	ExpectedBeneficiaryCredit Decimal // principal, less the cap when the beneficiary bears it
}

// ComputeFeeBasis applies Q7: OUR and SHA charge the payer up to the cap on top of the principal (reserved once); BEN's
// charge is deducted from the principal, so nothing more is reserved and the beneficiary receives at most the
// principal less the cap.
func ComputeFeeBasis(bearer string, amount, maxFee Decimal) (FeeBasis, error) {
	b := FeeBasis{MaxFee: maxFee, AdditionalPayerDebit: "0", ExpectedBeneficiaryCredit: amount}
	var err error
	switch bearer {
	case ChargeBearerOur, ChargeBearerSha:
		b.AdditionalPayerDebit = maxFee
	case ChargeBearerBen:
		if b.ExpectedBeneficiaryCredit, err = amount.Sub(maxFee); err != nil {
			return FeeBasis{}, err
		}
		if c, err := b.ExpectedBeneficiaryCredit.Cmp("0"); err != nil {
			return FeeBasis{}, err
		} else if c <= 0 {
			return FeeBasis{}, ErrFeeBeneficiaryCredit
		}
	default:
		return FeeBasis{}, ErrChargeBearerInvalid
	}
	if b.MaxPayerDebit, err = amount.Add(b.AdditionalPayerDebit); err != nil {
		return FeeBasis{}, err
	}
	return b, nil
}
