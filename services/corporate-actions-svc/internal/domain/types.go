package domain

import (
	"errors"
	"time"
)

var (
	ErrCorporateActionNotFound = errors.New("corporate action not found")
	ErrActionAlreadyExecuted   = errors.New("corporate action is already executed")

	// ErrSelfApprovalNotAllowed enforces the platform's Segregation of Duties
	// doctrine (docs/original_doc/zoiko_suite_doc1.txt §12.3): the principal
	// who created a record may not be the same principal who approves,
	// executes, or resolves it.
	ErrSelfApprovalNotAllowed = errors.New("principal may not approve or decide on their own submission")

	// ErrTenantMissing means the request carried no X-Tenant-Id. It is an
	// unauthenticated request, not an empty tenant named "default".
	ErrTenantMissing = errors.New("tenant scope missing")

	// ErrWrongLifecycleStatus is returned when a caller attempts to mutate a
	// corporate action that is no longer in a mutable state. Only PROPOSED
	// actions may be updated — once board-approved, executed, or cancelled the
	// record is immutable.
	ErrWrongLifecycleStatus = errors.New("corporate action is not in a mutable state: only PROPOSED actions can be updated")

	// ErrSelfAttributionMismatch is returned when the request body's
	// created_by field names a principal other than the authenticated caller.
	// Attribution is pinned to X-Principal-Id, not to whatever the body says.
	ErrSelfAttributionMismatch = errors.New("created_by must match the authenticated principal (X-Principal-Id)")
)

type ActionType string

const (
	ActionTypeMerger              ActionType = "MERGER"
	ActionTypeAcquisition         ActionType = "ACQUISITION"
	ActionTypeShareIssuance       ActionType = "SHARE_ISSUANCE"
	ActionTypeShareBuyback        ActionType = "SHARE_BUYBACK"
	ActionTypeRestructure         ActionType = "RESTRUCTURE"
	ActionTypeDividendDeclaration ActionType = "DIVIDEND_DECLARATION"
	ActionTypeNameChange          ActionType = "NAME_CHANGE"
)

type ActionStatus string

const (
	ActionStatusProposed      ActionStatus = "PROPOSED"
	ActionStatusBoardApproved ActionStatus = "BOARD_APPROVED"
	ActionStatusExecuted      ActionStatus = "EXECUTED"
	ActionStatusCancelled     ActionStatus = "CANCELLED"
)

type CorporateAction struct {
	ActionID        string       `json:"action_id"`
	TenantID        string       `json:"tenant_id"`
	LegalEntityID   string       `json:"legal_entity_id"`
	Title           string       `json:"title"`
	ActionType      ActionType   `json:"action_type"`
	Description     string       `json:"description,omitempty"`
	ResolutionID    string       `json:"resolution_id,omitempty"`
	EffectiveDate   string       `json:"effective_date"`
	Status          ActionStatus `json:"status"`
	ValuationAmount float64      `json:"valuation_amount,omitempty"`
	Currency        string       `json:"currency,omitempty"`
	ExecutedAt      *time.Time   `json:"executed_at,omitempty"`
	ExecutedBy      *string      `json:"executed_by,omitempty"`
	DocumentVaultID *string      `json:"document_vault_id,omitempty"`
	EffectiveFrom   string       `json:"effective_from"`
	EffectiveTo     *string      `json:"effective_to,omitempty"`
	CreatedBy       string       `json:"created_by"`
	CreatedAt       time.Time    `json:"created_at"`
	UpdatedAt       time.Time    `json:"updated_at"`
	// RowVersion counts the changes the action has been through; send it back as expected_version.
	RowVersion int64 `json:"row_version"`
}

type CreateCorporateActionRequest struct {
	LegalEntityID   string     `json:"legal_entity_id"`
	Title           string     `json:"title"`
	ActionType      ActionType `json:"action_type"`
	Description     string     `json:"description,omitempty"`
	ResolutionID    string     `json:"resolution_id,omitempty"`
	EffectiveDate   string     `json:"effective_date"`
	ValuationAmount float64    `json:"valuation_amount,omitempty"`
	Currency        string     `json:"currency,omitempty"`
	EffectiveFrom   string     `json:"effective_from"`
	CreatedBy       string     `json:"created_by"`
}

type UpdateCorporateActionRequest struct {
	Title           string       `json:"title,omitempty"`
	ActionType      ActionType   `json:"action_type,omitempty"`
	Description     string       `json:"description,omitempty"`
	ResolutionID    string       `json:"resolution_id,omitempty"`
	EffectiveDate   string       `json:"effective_date,omitempty"`
	Status          ActionStatus `json:"status,omitempty"`
	ValuationAmount float64      `json:"valuation_amount,omitempty"`
	Currency        string       `json:"currency,omitempty"`
	EffectiveTo     *string      `json:"effective_to,omitempty"`
	UpdatedBy       string       `json:"updated_by"`
}

type ExecuteCorporateActionRequest struct {
	ExecutedBy      string  `json:"executed_by"`
	DocumentVaultID *string `json:"document_vault_id,omitempty"`
}

// ErrVersionConflict is the cause of a VersionConflict, for errors.Is.
var ErrVersionConflict = errors.New("version_conflict")

// VersionConflict reports that the caller's expected_version is not the row's current row_version. Nothing was
// changed. Current is the row_version the caller should re-read against.
type VersionConflict struct {
	Expected int64
	Current  int64
}

func (e *VersionConflict) Error() string { return ErrVersionConflict.Error() }
func (e *VersionConflict) Unwrap() error { return ErrVersionConflict }
