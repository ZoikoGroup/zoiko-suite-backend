package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"zoiko.io/banking-connector-svc/internal/exact"
)

// D5 (CTO directive ZS-BNK05-CTO-001): Banking confirms inbound settlement. Settlement (this) is separate from the receipt
// (AR-08), the posting (GL) and the match (BNK-05): none of those confirms it, and none is confirmed by it.

// Classifications of a confirmed credit. DUPLICATE is system-assigned only.
const (
	ClassCustomerReceipt = "CUSTOMER_RECEIPT"
	ClassTransfer        = "TRANSFER"
	ClassFinancing       = "FINANCING"
	ClassInterest        = "INTEREST"
	ClassRefund          = "REFUND"
	ClassOther           = "OTHER"
	ClassDuplicate       = "DUPLICATE"
)

// Settlement statuses.
const (
	SettlementConfirmed    = "CONFIRMED"
	SettlementUnidentified = "UNIDENTIFIED" // a customer receipt with no customer reference: Treasury triage, never a fictitious customer
	SettlementDuplicate    = "DUPLICATE"
)

var (
	ErrSettlementNotFound       = errors.New("inbound settlement not found")
	ErrSettlementNotFinal       = errors.New("the canonical transaction is not final: it must be NORMALIZED on an ACCEPTED statement")
	ErrSettlementNotACredit     = errors.New("only a credit (positive amount) can be an inbound settlement")
	ErrSettlementClassification = errors.New("classification must be one of CUSTOMER_RECEIPT, TRANSFER, FINANCING, INTEREST, REFUND, OTHER")
	ErrSettlementConflict       = errors.New("the transaction is already confirmed with a different classification or reference")
	ErrSettlementNotReversible  = errors.New("a duplicate record is not a settlement and cannot be reversed")
	ErrSettlementSelfReversal   = errors.New("the principal who confirmed the settlement cannot reverse it")
	ErrSettlementInvalid        = errors.New("invalid inbound settlement request")
)

// ConfirmInboundSettlementParams is the confirmation command. Tenant and actor come from the verified request, never the body.
type ConfirmInboundSettlementParams struct {
	TenantID          string
	TransactionID     string
	Classification    string
	CustomerReference string // the payer's reference as the bank evidence carries it; "" = unidentified. Never a customer id.
	ProviderAlias     string
	Reason            string
	ActorPrincipalID  string
	CorrelationID     string
}

// Validate checks the shape the store relies on.
func (p ConfirmInboundSettlementParams) Validate() error {
	switch p.Classification {
	case ClassCustomerReceipt, ClassTransfer, ClassFinancing, ClassInterest, ClassRefund, ClassOther:
	default:
		return ErrSettlementClassification
	}
	switch {
	case strings.TrimSpace(p.TransactionID) == "", strings.TrimSpace(p.TenantID) == "", strings.TrimSpace(p.ActorPrincipalID) == "":
		return fmt.Errorf("%w: transaction, tenant and actor are required", ErrSettlementInvalid)
	case strings.TrimSpace(p.Reason) == "" || len(p.Reason) > 500:
		return fmt.Errorf("%w: reason is required, at most 500 characters", ErrSettlementInvalid)
	case len(p.CustomerReference) > 255 || len(p.ProviderAlias) > 255:
		return fmt.Errorf("%w: customer_reference and provider_alias are at most 255 characters", ErrSettlementInvalid)
	}
	return nil
}

// ReverseInboundSettlementParams is the compensating command.
type ReverseInboundSettlementParams struct {
	TenantID          string
	SettlementID      string
	Reason            string
	EvidenceReference string
	ActorPrincipalID  string
	CorrelationID     string
}

func (p ReverseInboundSettlementParams) Validate() error {
	switch {
	case strings.TrimSpace(p.SettlementID) == "", strings.TrimSpace(p.TenantID) == "", strings.TrimSpace(p.ActorPrincipalID) == "":
		return fmt.Errorf("%w: settlement, tenant and actor are required", ErrSettlementInvalid)
	case strings.TrimSpace(p.Reason) == "" || len(p.Reason) > 500:
		return fmt.Errorf("%w: reason is required, at most 500 characters", ErrSettlementInvalid)
	case strings.TrimSpace(p.EvidenceReference) == "" || len(p.EvidenceReference) > 255:
		return fmt.Errorf("%w: evidence_reference is required, at most 255 characters", ErrSettlementInvalid)
	}
	return nil
}

// InboundSettlement is the immutable confirmation.
type InboundSettlement struct {
	SettlementID       string                     `json:"settlement_id"`
	TenantID           string                     `json:"tenant_id"`
	LegalEntityID      string                     `json:"legal_entity_id"`
	BankAccountID      string                     `json:"bank_account_id"`
	TransactionID      string                     `json:"transaction_id"`
	TransactionVersion int                        `json:"transaction_version"`
	SettlementKey      string                     `json:"settlement_key"`
	Classification     string                     `json:"classification"`
	Status             string                     `json:"status"`
	Identified         bool                       `json:"identified"`
	CustomerReference  string                     `json:"customer_reference,omitempty"`
	ProviderAlias      string                     `json:"provider_alias,omitempty"`
	Amount             exact.Decimal              `json:"amount"`
	Currency           string                     `json:"currency"`
	ValueDate          string                     `json:"value_date"`
	BookingDate        string                     `json:"booking_date"`
	DuplicateOf        string                     `json:"duplicate_of,omitempty"`
	Reason             string                     `json:"reason"`
	ConfirmedBy        string                     `json:"confirmed_by"`
	ConfirmedAt        time.Time                  `json:"confirmed_at"`
	Reversal           *InboundSettlementReversal `json:"reversal,omitempty"`

	// BankValueDate is the bank's value date of the credit, from its statement line (TR-05c1); absent when the bank
	// gave none. ValueDate above is, despite its name, the transaction's booking date: it is part of the settlement
	// key and of AR-08's receipt, so it keeps its meaning (banking B17).
	BankValueDate *string `json:"bank_value_date,omitempty"`
}

// InboundSettlementReversal is the linked compensating record.
type InboundSettlementReversal struct {
	ReversalID        string    `json:"reversal_id"`
	SettlementID      string    `json:"settlement_id"`
	Reason            string    `json:"reason"`
	EvidenceReference string    `json:"evidence_reference"`
	ReversedBy        string    `json:"reversed_by"`
	ReversedAt        time.Time `json:"reversed_at"`
}

// InboundSettlementConfirmedEvent is the payload of com.zoikosuite.banking.inbound-settlement.confirmed (D5.4). It carries
// no counterparty name and no account number: a payer reference only, as the bank evidence gave it.
type InboundSettlementConfirmedEvent struct {
	SettlementID       string        `json:"settlement_id"`
	SettlementKey      string        `json:"settlement_key"`
	TenantID           string        `json:"tenant_id"`
	LegalEntityID      string        `json:"legal_entity_id"`
	BankAccountID      string        `json:"bank_account_id"`
	TransactionID      string        `json:"transaction_id"`
	TransactionVersion int           `json:"transaction_version"`
	Direction          string        `json:"direction"` // always CREDIT
	Amount             exact.Decimal `json:"amount"`
	Currency           string        `json:"currency"`
	ValueDate          string        `json:"value_date"`
	BookingDate        string        `json:"booking_date"`
	ConfirmedAt        time.Time     `json:"confirmed_at"`
	ProviderAlias      string        `json:"provider_alias"`
	Classification     string        `json:"classification"`
	Identified         bool          `json:"identified"`
	CustomerReference  string        `json:"customer_reference"`

	// BankValueDate is the bank's value date of the credit (TR-05c1); absent when the bank gave none. value_date is
	// the booking date (banking B17).
	BankValueDate *string `json:"bank_value_date,omitempty"`
}

// InboundSettlementReversedEvent announces the compensating record; it names the settlement it reverses.
type InboundSettlementReversedEvent struct {
	ReversalID        string        `json:"reversal_id"`
	SettlementID      string        `json:"settlement_id"`
	SettlementKey     string        `json:"settlement_key"`
	TenantID          string        `json:"tenant_id"`
	LegalEntityID     string        `json:"legal_entity_id"`
	TransactionID     string        `json:"transaction_id"`
	Amount            exact.Decimal `json:"amount"`
	Currency          string        `json:"currency"`
	Classification    string        `json:"classification"`
	Reason            string        `json:"reason"`
	EvidenceReference string        `json:"evidence_reference"`
	ReversedAt        time.Time     `json:"reversed_at"`
}

// SettlementKey is the business key of an inbound credit: the same bank event seen twice (a re-ingested statement, a
// provider repeat) gets the same key and so confirms once. It is derived only from bank evidence: tenant, account,
// currency, exact amount, value date and the bank's own reference. With no bank reference nothing says two equal credits
// are the same event, so the key is the canonical transaction alone.
func SettlementKey(tenantID, bankAccountID, transactionID, currency string, amount exact.Decimal, valueDate, bankReference string) string {
	ref := strings.ToLower(strings.TrimSpace(bankReference))
	if ref == "" {
		return "TXN:" + transactionID
	}
	sum := sha256.Sum256([]byte(strings.Join([]string{tenantID, bankAccountID, currency, canonicalAmount(amount), valueDate, ref}, "\x1f")))
	return "BANK:" + hex.EncodeToString(sum[:])
}

func canonicalAmount(a exact.Decimal) string {
	s := a.String()
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}
