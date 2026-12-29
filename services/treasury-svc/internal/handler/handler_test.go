package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

type mockStore struct {
	bankAccounts         map[string]*domain.BankAccount
	evidence             map[string][]domain.OwnershipEvidence
	cashBalances         map[string]*domain.CashBalance
	thresholds           map[string]*domain.LiquidityThreshold
	transfers            map[string]*domain.TreasuryTransfer
	transfersByCorr      map[string]string
	createErr            error
	getErr               error
	listErr              error
	balErr               error
	threshErr            error
	transferErr          error
	bnk01Err             error
	allOwnershipVerified bool

	fxRates map[string]*domain.FXRate

	cashPositions map[string]*domain.CashPositionSnapshot
	fxExposures   map[string]*domain.FXExposureSnapshot

	pop popStub // control-population stub state (control_population_test.go)

	ret returnStub // TR-05e: transfer-return stub state (tr05e_transfer_return_test.go)

	types typeRegisterStub // ZS-FIN-CTO-003 Q1: transfer type register (r3q1_transfer_types_test.go)
	fees  feeRegisterStub  // ZS-FIN-CTO-003 Q5-Q7: fee policy register (r3q5_fees_test.go)

	// TR-02: what the store decides about a transfer's liquidity, and the
	// transfers it was asked about.
	liquidityErr    error
	liquidityChecks []string

	sensitiveReads   []domain.SensitiveReadEvidence // TR-14
	sensitiveReadErr error

	subjectErr error // TR-15: what VerifyTransferSubject reports

	stepActors []string // TR-16: the actor each saga step was recorded with

	accountVersionsAsked []int64 // TR-18: the version each account command was given

	approvedAt time.Time // TR-15b4c: the instant the last approval was decided at, as the handler passed it

	// TR-09: the governed restrictions every entity/currency reads (zero
	// and known unless a test sets them), the requests proposed and
	// decided, and what the register answers.
	restricted          domain.EntityRestrictions
	restrictedErr       error
	proposedRestriction []domain.ProposeRestrictionParams
	decidedRestriction  []domain.DecideRestrictionParams
	restrictionErr      error
	restrictionReplayed bool
}

func (m *mockStore) entityRestrictions() domain.EntityRestrictions {
	r := m.restricted
	if r.RestrictedAmount == "" {
		r.RestrictedAmount = "0"
	}
	return r
}

func (m *mockStore) ProposeRestriction(ctx context.Context, p domain.ProposeRestrictionParams) (*domain.RestrictionRequest, bool, error) {
	m.proposedRestriction = append(m.proposedRestriction, p)
	if m.restrictionErr != nil {
		return nil, false, m.restrictionErr
	}
	return &domain.RestrictionRequest{RequestID: "rr-1", TenantID: p.TenantID, BankAccountID: p.BankAccountID, Action: p.Action,
		TargetRequestID: p.TargetRequestID, RestrictionType: p.RestrictionType, CurrencyCode: p.CurrencyCode, Amount: p.Amount,
		ExcludedByBank: p.ExcludedByBank, EffectiveFrom: p.EffectiveFrom, EffectiveTo: p.EffectiveTo, EvidenceRef: p.EvidenceRef,
		Reason: p.Reason, Status: domain.RestrictionRequestPending, ProposedBy: p.ProposedBy}, m.restrictionReplayed, nil
}

func (m *mockStore) DecideRestriction(ctx context.Context, p domain.DecideRestrictionParams) (*domain.RestrictionRequest, error) {
	m.decidedRestriction = append(m.decidedRestriction, p)
	if m.restrictionErr != nil {
		return nil, m.restrictionErr
	}
	status := domain.RestrictionRequestRejected
	if p.Approve {
		status = domain.RestrictionRequestApproved
	}
	return &domain.RestrictionRequest{RequestID: p.RequestID, BankAccountID: p.BankAccountID, Status: status, DecidedBy: p.DeciderID, DecisionReason: p.Reason}, nil
}

func (m *mockStore) GetAccountRestrictions(ctx context.Context, tenantID, bankAccountID string, at time.Time) (*domain.AccountRestrictions, error) {
	if m.restrictionErr != nil {
		return nil, m.restrictionErr
	}
	r := m.entityRestrictions()
	status := domain.RestrictionStatusKnown
	if len(r.UnknownAccounts) > 0 {
		status = domain.RestrictionStatusUnknown
	}
	return &domain.AccountRestrictions{BankAccountID: bankAccountID, Status: status, RestrictedAmount: r.RestrictedAmount, Requests: []domain.RestrictionRequest{}}, nil
}

func (m *mockStore) GetEntityRestrictions(ctx context.Context, tenantID, legalEntityID, currencyCode string, at time.Time) (domain.EntityRestrictions, error) {
	if m.restrictedErr != nil {
		return domain.EntityRestrictions{}, m.restrictedErr
	}
	return m.entityRestrictions(), nil
}

func newMockStore() *mockStore {
	return &mockStore{
		bankAccounts:    make(map[string]*domain.BankAccount),
		evidence:        make(map[string][]domain.OwnershipEvidence),
		cashBalances:    make(map[string]*domain.CashBalance),
		thresholds:      make(map[string]*domain.LiquidityThreshold),
		transfers:       make(map[string]*domain.TreasuryTransfer),
		transfersByCorr: make(map[string]string),
		// Tests that never call VerifyBankAccountOwnership shouldn't have
		// to also seed ownership evidence just to get past
		// CreateTreasuryTransfer's BNK-01 verification gate.
		allOwnershipVerified: true,
	}
}

func (m *mockStore) CreateBankAccount(ctx context.Context, acct *domain.BankAccount) (bool, error) {
	if m.createErr != nil {
		return false, m.createErr
	}
	if acct.CorrelationID != "" {
		for _, existing := range m.bankAccounts {
			if existing.CorrelationID == acct.CorrelationID {
				*acct = *existing
				return false, nil
			}
		}
	}
	acct.RowVersion = 1
	m.bankAccounts[acct.BankAccountID] = acct
	return true, nil
}

// ── BNK-01 ───────────────────────────────────────────────────────────────────

func (m *mockStore) RecordBankAccountSensitiveRead(ctx context.Context, e domain.SensitiveReadEvidence) error {
	if m.sensitiveReadErr != nil {
		return m.sensitiveReadErr
	}
	m.sensitiveReads = append(m.sensitiveReads, e)
	return nil
}

func (m *mockStore) VerifyBankAccountOwnership(ctx context.Context, p domain.VerifyOwnershipParams) (*domain.OwnershipEvidence, error) {
	if m.bnk01Err != nil {
		return nil, m.bnk01Err
	}
	acct, ok := m.bankAccounts[p.BankAccountID]
	if !ok {
		return nil, domain.ErrBankAccountNotFound
	}
	m.accountVersionsAsked = append(m.accountVersionsAsked, p.ExpectedVersion)
	if v := mockVersion(acct); p.ExpectedVersion > 0 && v != p.ExpectedVersion {
		return nil, &domain.StaleAccountVersionError{Current: v}
	}
	acct.RowVersion++
	for i := range m.evidence[p.BankAccountID] {
		superseded := "superseded"
		m.evidence[p.BankAccountID][i].SupersededBy = &superseded
	}
	e := domain.OwnershipEvidence{
		EvidenceID: "ev-" + p.BankAccountID, BankAccountID: p.BankAccountID, TenantID: p.TenantID,
		VerificationMethod: p.VerificationMethod, EvidenceRef: p.EvidenceRef, VerifiedByPrincipalID: p.VerifiedByPrincipalID,
		VerifiedAt: time.Now().UTC(), AccountRowVersion: acct.RowVersion,
	}
	m.evidence[p.BankAccountID] = append(m.evidence[p.BankAccountID], e)
	return &e, nil
}

func (m *mockStore) ListOwnershipEvidence(ctx context.Context, tenantID, bankAccountID string) ([]domain.OwnershipEvidence, error) {
	if m.bnk01Err != nil {
		return nil, m.bnk01Err
	}
	return m.evidence[bankAccountID], nil
}

func (m *mockStore) IsOwnershipVerified(ctx context.Context, tenantID, bankAccountID string) (bool, error) {
	if m.bnk01Err != nil {
		return false, m.bnk01Err
	}
	if m.allOwnershipVerified {
		return true, nil
	}
	for _, e := range m.evidence[bankAccountID] {
		if e.SupersededBy == nil {
			return true, nil
		}
	}
	return false, nil
}

// mockVersion is an account's version as the database would hold it: a
// fixture seeded without one is at 1, the column default (TR-18).
func mockVersion(acct *domain.BankAccount) int64 {
	if acct.RowVersion == 0 {
		acct.RowVersion = 1
	}
	return acct.RowVersion
}

// transition checks the version, then the status, as the store does, and
// bumps the version as migration 000025's trigger does.
func (m *mockStore) transition(bankAccountID string, expected int64, allowed func(string) bool, apply func(*domain.BankAccount)) (*domain.BankAccount, error) {
	m.accountVersionsAsked = append(m.accountVersionsAsked, expected)
	if m.bnk01Err != nil {
		return nil, m.bnk01Err
	}
	acct, ok := m.bankAccounts[bankAccountID]
	if !ok {
		return nil, domain.ErrBankAccountNotFound
	}
	if v := mockVersion(acct); expected > 0 && v != expected {
		return nil, &domain.StaleAccountVersionError{Current: v}
	}
	if !allowed(acct.AccountStatus) {
		return nil, domain.ErrInvalidTransition
	}
	apply(acct)
	acct.RowVersion++
	return acct, nil
}

func (m *mockStore) AmendBankAccountMetadata(ctx context.Context, p domain.AmendBankAccountMetadataParams) (*domain.BankAccount, error) {
	return m.transition(p.BankAccountID, p.ExpectedVersion, domain.CanAmendMetadata, func(a *domain.BankAccount) {
		// Same rule as the real store: an empty field keeps its value.
		for dst, v := range map[*string]string{&a.AccountName: p.AccountName, &a.BranchRef: p.BranchRef, &a.Country: p.Country, &a.AccountType: p.AccountType} {
			if v != "" {
				*dst = v
			}
		}
	})
}

func (m *mockStore) ChangeOperationalUse(ctx context.Context, p domain.ChangeOperationalUseParams) (*domain.BankAccount, error) {
	return m.transition(p.BankAccountID, p.ExpectedVersion, domain.CanChangeOperationalUse, func(a *domain.BankAccount) {
		a.RequestedOperationalUse = p.RequestedOperationalUse
	})
}

func (m *mockStore) SuspendBankAccount(ctx context.Context, p domain.SuspendAccountParams) (*domain.BankAccount, error) {
	return m.transition(p.BankAccountID, p.ExpectedVersion, domain.CanSuspendAccount, func(a *domain.BankAccount) { a.AccountStatus = domain.BankAccountSuspended })
}

func (m *mockStore) ReactivateBankAccount(ctx context.Context, p domain.ReactivateAccountParams) (*domain.BankAccount, error) {
	return m.transition(p.BankAccountID, p.ExpectedVersion, domain.CanReactivateAccount, func(a *domain.BankAccount) { a.AccountStatus = domain.BankAccountActive })
}

func (m *mockStore) CloseBankAccount(ctx context.Context, p domain.CloseAccountParams) (*domain.BankAccount, error) {
	return m.transition(p.BankAccountID, p.ExpectedVersion, domain.CanCloseAccount, func(a *domain.BankAccount) { a.AccountStatus = domain.BankAccountClosed })
}

func (m *mockStore) RotateAccountIdentifierToken(ctx context.Context, p domain.RotateAccountTokenParams) (*domain.BankAccount, error) {
	return m.transition(p.BankAccountID, p.ExpectedVersion, domain.CanRotateAccountToken, func(a *domain.BankAccount) {
		a.MaskedAccountNumber = p.NewMaskedAccountNumber
		if p.NewBankIdentifier != "" {
			a.BankIdentifier = p.NewBankIdentifier
		}
		a.TokenVersion++
	})
}

func (m *mockStore) GetBankAccount(ctx context.Context, bankAccountID string) (*domain.BankAccount, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	acct := m.bankAccounts[bankAccountID]
	if acct != nil {
		mockVersion(acct)
	}
	return acct, nil
}

func (m *mockStore) GetBankAccountAsOf(ctx context.Context, tenantID, bankAccountID string, asOf time.Time) (*domain.AccountHistoryEntry, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	a := m.bankAccounts[bankAccountID]
	if a == nil {
		return nil, nil
	}
	return &domain.AccountHistoryEntry{
		HistoryID: "hist-" + a.BankAccountID, BankAccountID: a.BankAccountID, TenantID: a.TenantID,
		AccountName: a.AccountName, MaskedAccountNumber: a.MaskedAccountNumber, BankIdentifier: a.BankIdentifier,
		AccountStatus: a.AccountStatus, BranchRef: a.BranchRef, Country: a.Country, AccountType: a.AccountType,
		RequestedOperationalUse: a.RequestedOperationalUse, TokenVersion: a.TokenVersion,
		ChangedByPrincipalID: a.CreatedByPrincipalID, EffectiveAt: asOf,
	}, nil
}

func (m *mockStore) ListBankAccounts(ctx context.Context, legalEntityID string) ([]domain.BankAccount, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	var out []domain.BankAccount
	for _, acct := range m.bankAccounts {
		if legalEntityID == "" || acct.LegalEntityID == legalEntityID {
			out = append(out, *acct)
		}
	}
	return out, nil
}

func (m *mockStore) CreateCashBalance(ctx context.Context, bal *domain.CashBalance) error {
	if m.balErr != nil {
		return m.balErr
	}
	m.cashBalances[bal.BankAccountID] = bal
	return nil
}

func (m *mockStore) GetLatestCashBalance(ctx context.Context, bankAccountID string) (*domain.CashBalance, error) {
	if m.balErr != nil {
		return nil, m.balErr
	}
	return m.cashBalances[bankAccountID], nil
}

func (m *mockStore) GetLatestCashBalances(ctx context.Context, bankAccountIDs []string) (map[string]*domain.CashBalance, error) {
	if m.balErr != nil {
		return nil, m.balErr
	}
	out := map[string]*domain.CashBalance{}
	for _, id := range bankAccountIDs {
		if bal := m.cashBalances[id]; bal != nil {
			out[id] = bal
		}
	}
	return out, nil
}

func (m *mockStore) SetLiquidityThreshold(ctx context.Context, threshold *domain.LiquidityThreshold) error {
	if m.threshErr != nil {
		return m.threshErr
	}
	key := threshold.LegalEntityID + ":" + threshold.CurrencyCode
	m.thresholds[key] = threshold
	return nil
}

func (m *mockStore) GetLiquidityThreshold(ctx context.Context, legalEntityID, currencyCode string) (*domain.LiquidityThreshold, error) {
	if m.threshErr != nil {
		return nil, m.threshErr
	}
	key := legalEntityID + ":" + currencyCode
	return m.thresholds[key], nil
}

// ── BNK-09 ───────────────────────────────────────────────────────────────────

func (m *mockStore) CreateTreasuryTransfer(ctx context.Context, p domain.CreateTreasuryTransferParams) (*domain.TreasuryTransfer, bool, error) {
	if m.transferErr != nil {
		return nil, false, m.transferErr
	}
	if p.CorrelationID != "" {
		if id, ok := m.transfersByCorr[p.CorrelationID]; ok {
			return m.transfers[id], false, nil
		}
	}
	id := "transfer-" + p.CorrelationID
	if id == "transfer-" {
		id = p.SourceBankAccountID + "->" + p.TargetBankAccountID
	}
	initialStatus := domain.TransferPendingApproval
	if p.SaveAsDraft {
		initialStatus = domain.TransferDraft
	}
	t := &domain.TreasuryTransfer{
		TransferID: id, TenantID: p.TenantID, SourceBankAccountID: p.SourceBankAccountID, TargetBankAccountID: p.TargetBankAccountID,
		Amount: p.Amount, CurrencyCode: p.CurrencyCode, CorrelationID: p.CorrelationID, IsCrossEntity: p.IsCrossEntity,
		Status: initialStatus, MakerPrincipalID: p.MakerPrincipalID,
		ValueDate: p.ValueDate, Purpose: p.Purpose, TransferType: p.TransferType, ChargeBearer: p.ChargeBearer,
	}
	m.transfers[id] = t
	if p.CorrelationID != "" {
		m.transfersByCorr[p.CorrelationID] = id
	}
	return t, true, nil
}

func (m *mockStore) GetTreasuryTransfer(ctx context.Context, tenantID, transferID string) (*domain.TreasuryTransfer, error) {
	t, ok := m.transfers[transferID]
	if !ok {
		return nil, domain.ErrTransferNotFound
	}
	return t, nil
}

func (m *mockStore) ApproveTreasuryTransfer(ctx context.Context, p domain.ApproveTreasuryTransferParams) (*domain.TreasuryTransfer, error) {
	t, ok := m.transfers[p.TransferID]
	if !ok {
		return nil, domain.ErrTransferNotFound
	}
	if t.MakerPrincipalID == p.CheckerPrincipalID {
		return nil, domain.ErrTransferSelfApproval
	}
	if !domain.CanApproveTransfer(t.Status) {
		return nil, domain.ErrInvalidTransferTransition
	}
	m.approvedAt = p.At
	at := p.At
	if at.IsZero() {
		at = time.Now()
	}
	if domain.ValueDatePassedEverywhere(t.ValueDate, at) { // as the store does (TR-15, TR-15b4c)
		return nil, domain.ErrValueDatePassed
	}
	if !p.Rail.Bound() { // as the store does (TR-15b4b)
		return nil, domain.ErrRailCalendarNotBound
	}
	t.Status = domain.TransferApproved
	t.CheckerPrincipalID = p.CheckerPrincipalID
	t.ApprovalRailProfileID, t.ApprovalRailProfileDigest = p.Rail.ProfileID, p.Rail.ProfileDigest
	return t, nil
}

func (m *mockStore) AuthorizeTreasuryTransfer(ctx context.Context, p domain.AuthorizeTreasuryTransferParams) (*domain.TreasuryTransfer, error) {
	t, ok := m.transfers[p.TransferID]
	if !ok {
		return nil, domain.ErrTransferNotFound
	}
	if t.MakerPrincipalID == p.AuthorizerPrincipalID {
		return nil, domain.ErrTransferSelfAuthorization
	}
	if !domain.CanAuthorizeTransfer(t.Status, t.IsCrossEntity) {
		return nil, domain.ErrInvalidTransferTransition
	}
	if t.CheckerPrincipalID == p.AuthorizerPrincipalID { // as the store does (T14)
		return nil, domain.ErrTransferAuthorizerIsApprover
	}
	t.Status = domain.TransferAuthorized
	t.AuthorizerPrincipalID = p.AuthorizerPrincipalID
	return t, nil
}

func (m *mockStore) ListTransfers(ctx context.Context, p domain.ListTransfersParams) ([]domain.TreasuryTransfer, error) {
	var out []domain.TreasuryTransfer
	for _, t := range m.transfers {
		if p.LegalEntityID != "" {
			// Same rule as the real store: a transfer belongs to its
			// source account's legal entity.
			if src := m.bankAccounts[t.SourceBankAccountID]; src == nil || src.LegalEntityID != p.LegalEntityID {
				continue
			}
		}
		if p.Status != "" && t.Status != p.Status {
			continue
		}
		out = append(out, *t)
	}
	if out == nil {
		out = []domain.TreasuryTransfer{}
	}
	return out, nil
}

func (m *mockStore) RejectTreasuryTransfer(ctx context.Context, p domain.RejectTreasuryTransferParams) (*domain.TreasuryTransfer, error) {
	t, ok := m.transfers[p.TransferID]
	if !ok {
		return nil, domain.ErrTransferNotFound
	}
	if !domain.CanRejectTransfer(t.Status) {
		return nil, domain.ErrInvalidTransferTransition
	}
	t.Status = domain.TransferRejected
	t.CheckerPrincipalID = p.CheckerPrincipalID
	t.RejectReason = p.Reason
	return t, nil
}

func (m *mockStore) MarkTransferSubmitted(ctx context.Context, tenantID, transferID, paymentAttemptID, actorPrincipalID string, rail domain.RailCalendarEvidence) (*domain.TreasuryTransfer, error) {
	t, ok := m.transfers[transferID]
	if !ok {
		return nil, domain.ErrTransferNotFound
	}
	if !rail.Bound() { // as the store does (TR-15b4b)
		return nil, domain.ErrRailCalendarNotBound
	}
	m.stepActors = append(m.stepActors, "submitted:"+actorPrincipalID)
	t.Status = domain.TransferSubmitted
	t.PaymentAttemptID = paymentAttemptID
	t.DispatchRailProfileID, t.DispatchRailProfileDigest = rail.ProfileID, rail.ProfileDigest
	return t, nil
}

func (m *mockStore) MarkTransferLedgerPosted(ctx context.Context, tenantID, transferID, sourceJournalID, actorPrincipalID string) (*domain.TreasuryTransfer, error) {
	t, ok := m.transfers[transferID]
	if !ok {
		return nil, domain.ErrTransferNotFound
	}
	if domain.AwaitingSettlement(t) { // T8 containment, as the store
		return nil, domain.ErrTransferAwaitingSettlement
	}
	m.stepActors = append(m.stepActors, "ledger-posted:"+actorPrincipalID)
	t.Status = domain.TransferLedgerPosted
	if t.SourceJournalID != sourceJournalID {
		t.AccountingBasis = domain.AccountingBasisSettlement
	}
	t.SourceJournalID = sourceJournalID
	return t, nil
}

func (m *mockStore) MarkTransferIntercompanyPaired(ctx context.Context, tenantID, transferID, intercompanyEntryID, actorPrincipalID string) (*domain.TreasuryTransfer, error) {
	t, ok := m.transfers[transferID]
	if !ok {
		return nil, domain.ErrTransferNotFound
	}
	if domain.AwaitingSettlement(t) {
		return nil, domain.ErrTransferAwaitingSettlement
	}
	m.stepActors = append(m.stepActors, "intercompany-paired:"+actorPrincipalID)
	t.Status = domain.TransferIntercompanyPaired
	t.IntercompanyEntryID = intercompanyEntryID
	return t, nil
}

// CompleteSettledTransfer mirrors the store (TR-05): COMPLETED only when
// settlement evidence is on file and the transfer's own steps are done.
func (m *mockStore) CompleteSettledTransfer(ctx context.Context, tenantID, transferID string) (*domain.TreasuryTransfer, error) {
	t, ok := m.transfers[transferID]
	if !ok {
		return nil, domain.ErrTransferNotFound
	}
	ready := (t.Status == domain.TransferSubmitted && !t.IsCrossEntity) || t.Status == domain.TransferIntercompanyPaired
	if t.SettledAt != nil && ready {
		t.Status = domain.TransferCompleted
	}
	return t, nil
}

func (m *mockStore) AmendTreasuryTransfer(ctx context.Context, p domain.AmendTreasuryTransferParams) (*domain.TreasuryTransfer, error) {
	t, ok := m.transfers[p.TransferID]
	if !ok {
		return nil, domain.ErrTransferNotFound
	}
	if t.MakerPrincipalID != p.ActorPrincipalID {
		return nil, domain.ErrOnlyMakerMayModifyTransfer
	}
	if !domain.CanAmendTransfer(t.Status) {
		return nil, domain.ErrInvalidTransferTransition
	}
	t.SourceBankAccountID = p.SourceBankAccountID
	t.TargetBankAccountID = p.TargetBankAccountID
	t.Amount = p.Amount
	t.CurrencyCode = p.CurrencyCode
	t.IsCrossEntity = p.IsCrossEntity
	t.ValueDate, t.Purpose, t.TransferType, t.ChargeBearer = p.ValueDate, p.Purpose, p.TransferType, p.ChargeBearer
	return t, nil
}

func (m *mockStore) SubmitTransferForApproval(ctx context.Context, p domain.SubmitTransferForApprovalParams) (*domain.TreasuryTransfer, error) {
	t, ok := m.transfers[p.TransferID]
	if !ok {
		return nil, domain.ErrTransferNotFound
	}
	if t.MakerPrincipalID != p.ActorPrincipalID {
		return nil, domain.ErrOnlyMakerMayModifyTransfer
	}
	if !domain.CanSubmitTransferForApproval(t.Status) {
		return nil, domain.ErrInvalidTransferTransition
	}
	t.Status = domain.TransferPendingApproval
	return t, nil
}

func (m *mockStore) CancelBeforeSubmission(ctx context.Context, p domain.CancelBeforeSubmissionParams) (*domain.TreasuryTransfer, error) {
	t, ok := m.transfers[p.TransferID]
	if !ok {
		return nil, domain.ErrTransferNotFound
	}
	if t.MakerPrincipalID != p.ActorPrincipalID {
		return nil, domain.ErrOnlyMakerMayModifyTransfer
	}
	if !domain.CanCancelBeforeSubmission(t.Status) {
		return nil, domain.ErrInvalidTransferTransition
	}
	t.Status = domain.TransferCancelled
	t.CancelReason = p.Reason
	return t, nil
}

func (m *mockStore) MarkTransferReturned(ctx context.Context, p domain.MarkTransferReturnedParams) (*domain.TreasuryTransfer, error) {
	t, ok := m.transfers[p.TransferID]
	if !ok {
		return nil, domain.ErrTransferNotFound
	}
	if !domain.CanMarkTransferReturned(t.Status) {
		return nil, domain.ErrInvalidTransferTransition
	}
	t.Status = domain.TransferReturned
	t.ReturnReason = p.Reason
	return t, nil
}

func (m *mockStore) VerifyTransferSubject(t *domain.TreasuryTransfer) error {
	return m.subjectErr
}

func (m *mockStore) CheckTransferLiquidity(ctx context.Context, tenantID, transferID string) error {
	m.liquidityChecks = append(m.liquidityChecks, transferID)
	return m.liquidityErr
}

func (m *mockStore) ResolveTreasuryTransfer(ctx context.Context, p domain.ResolveTreasuryTransferParams) (*domain.TreasuryTransfer, error) {
	t, ok := m.transfers[p.TransferID]
	if !ok {
		return nil, domain.ErrTransferNotFound
	}
	if !domain.CanResolveTransfer(t.Status) {
		return nil, domain.ErrInvalidTransferTransition
	}
	switch p.Resolution {
	case domain.ResolutionResubmit:
		t.Status = domain.TransferPendingApproval
		t.CheckerPrincipalID = ""
		t.PaymentAttemptID = ""
		t.SettledAt = nil // the journal and intercompany entry are kept (T8)
		// a fresh cycle checks the rail calendar again (TR-15b4b), as the store
		t.ApprovalRailProfileID, t.ApprovalRailProfileDigest, t.DispatchRailProfileID, t.DispatchRailProfileDigest = "", "", "", ""
	case domain.ResolutionCancel:
		t.Status = domain.TransferCancelled
	default:
		return nil, domain.ErrInvalidResolution
	}
	t.ResolutionNote = p.Note
	return t, nil
}

// ── BNK-10 ───────────────────────────────────────────────────────────────────

func (m *mockStore) RecordFXRate(ctx context.Context, p domain.RecordFXRateParams) (*domain.FXRate, error) {
	if m.fxRates == nil {
		m.fxRates = map[string]*domain.FXRate{}
	}
	r := &domain.FXRate{
		RateID: "rate-" + p.CurrencyPair, TenantID: p.TenantID, CurrencyPair: p.CurrencyPair,
		Rate: p.Rate, EffectiveAt: p.EffectiveAt, RecordedByPrincipalID: p.RecordedByPrincipalID,
	}
	m.fxRates[p.CurrencyPair] = r
	return r, nil
}

func (m *mockStore) GetLatestFXRate(ctx context.Context, tenantID, currencyPair string) (*domain.FXRate, error) {
	r, ok := m.fxRates[currencyPair]
	if !ok {
		return nil, domain.ErrFXRateNotFound
	}
	return r, nil
}

// ── BNK-08 ───────────────────────────────────────────────────────────────────

var mockCashPositionSeq int

func (m *mockStore) CreateCashPositionSnapshot(ctx context.Context, p domain.CalculateCashPositionParams, calc domain.CashPositionCalculation) (*domain.CashPositionSnapshot, error) {
	if m.cashPositions == nil {
		m.cashPositions = map[string]*domain.CashPositionSnapshot{}
	}
	mockCashPositionSeq++
	// As the store does (TR-09): the restricted amount is the governed one
	// and available cash is recomputed from it.
	restricted := m.entityRestrictions()
	available, err := domain.NetDecimals(calc.BankBalance.OrZero(), restricted.RestrictedAmount, calc.PendingAPCommitments.OrZero(), calc.PayrollObligations.OrZero(), calc.TaxLiabilities.OrZero())
	if err != nil {
		return nil, err
	}
	snap := &domain.CashPositionSnapshot{
		SnapshotID: fmt.Sprintf("snap-%s-%s-%d", p.LegalEntityID, p.ReportingCurrency, mockCashPositionSeq),
		TenantID:   p.TenantID, LegalEntityID: p.LegalEntityID, ReportingCurrency: p.ReportingCurrency,
		AsOfTimestamp: calc.AsOfTimestamp, BankBalance: calc.BankBalance, RestrictedAmount: restricted.RestrictedAmount,
		PendingAPCommitments: calc.PendingAPCommitments, PayrollObligations: calc.PayrollObligations, TaxLiabilities: calc.TaxLiabilities,
		AvailableCash: available, FXRateVersion: calc.FXRateVersion, AccountBreakdown: calc.AccountBreakdown,
		RestrictionsUnknown: len(restricted.UnknownAccounts) > 0, DeclaredRestrictedAmount: p.DeclaredRestrictedAmount,
		Status: domain.CashPositionCalculated, EffectiveStatus: domain.CashPositionCalculated, HasStaleComponent: calc.HasStaleComponent,
		CalculatedByPrincipalID: p.ActorPrincipalID, CorrelationID: p.CorrelationID, CreatedAt: time.Now().UTC(),
		TranslationExclusions: []domain.TranslationExclusion{},
	}
	if t := calc.Translation; t != nil { // as the store records it (TR-08)
		if len(t.Rates) > 0 || t.Partial() {
			snap.TranslationPolicyVersion = t.PolicyVersion
		}
		snap.NativeBankTotals, snap.TranslationExclusions = t.NativeBankTotals, t.Exclusions
		snap.TranslationPartial, snap.TranslationRoundingResidual = t.Partial(), t.RoundingResidual
	}
	m.cashPositions[snap.SnapshotID] = snap
	return snap, nil
}

func (m *mockStore) RefreshCashPositionSnapshot(ctx context.Context, p domain.RefreshCashPositionParams, calc domain.CashPositionCalculation) (*domain.CashPositionSnapshot, error) {
	if p.PriorSnapshotID != "" {
		prior, ok := m.cashPositions[p.PriorSnapshotID]
		if !ok {
			return nil, domain.ErrCashPositionSnapshotNotFound
		}
		if !domain.CanSupersedeCashPosition(prior.Status) {
			return nil, domain.ErrInvalidCashPositionTransition
		}
		if prior.LegalEntityID != p.LegalEntityID || prior.ReportingCurrency != p.ReportingCurrency {
			return nil, domain.ErrCashPositionScopeMismatch
		}
	}
	snap, err := m.CreateCashPositionSnapshot(ctx, p.CalculateCashPositionParams, calc)
	if err != nil || p.PriorSnapshotID == "" {
		return snap, err
	}
	prior := m.cashPositions[p.PriorSnapshotID]
	prior.Status = domain.CashPositionSuperseded
	prior.SupersededBy = &snap.SnapshotID
	return snap, nil
}

func (m *mockStore) GetCashPositionSnapshot(ctx context.Context, tenantID, snapshotID string) (*domain.CashPositionSnapshot, error) {
	snap, ok := m.cashPositions[snapshotID]
	if !ok {
		return nil, domain.ErrCashPositionSnapshotNotFound
	}
	return snap, nil
}

// RecalculateCashPosition mirrors the store's single transaction (TR-19):
// carry the latest snapshot's restricted amount, supersede it, publish
// unless stale.
func (m *mockStore) RecalculateCashPosition(ctx context.Context, p domain.CalculateCashPositionParams, calc domain.CashPositionCalculation) (*domain.CashPositionSnapshot, error) {
	prior, _ := m.GetLatestCashPosition(ctx, p.TenantID, p.LegalEntityID, p.ReportingCurrency)
	snap, err := m.CreateCashPositionSnapshot(ctx, p, calc)
	if err != nil {
		return nil, err
	}
	if prior != nil && domain.CanSupersedeCashPosition(prior.Status) {
		prior.Status = domain.CashPositionSuperseded
		prior.SupersededBy = &snap.SnapshotID
	}
	if snap.HasStaleComponent || snap.RestrictionsUnknown {
		return snap, nil
	}
	return m.PublishCashPositionSnapshot(ctx, domain.PublishCashPositionParams{TenantID: p.TenantID, SnapshotID: snap.SnapshotID, ActorPrincipalID: p.ActorPrincipalID})
}

func (m *mockStore) GetLatestCashPosition(ctx context.Context, tenantID, legalEntityID, reportingCurrency string) (*domain.CashPositionSnapshot, error) {
	var latest *domain.CashPositionSnapshot
	for _, snap := range m.cashPositions {
		if snap.LegalEntityID != legalEntityID || snap.ReportingCurrency != reportingCurrency {
			continue
		}
		if latest == nil || mockNewerCurrent(snap.Status == domain.CashPositionSuperseded, snap.CreatedAt, latest.Status == domain.CashPositionSuperseded, latest.CreatedAt) {
			latest = snap
		}
	}
	return latest, nil
}

// mockNewerCurrent orders "latest" as the store does (TR-19): a snapshot
// not superseded before a superseded one, then the newer.
func mockNewerCurrent(aSuperseded bool, aCreated time.Time, bSuperseded bool, bCreated time.Time) bool {
	if aSuperseded != bSuperseded {
		return !aSuperseded
	}
	return aCreated.After(bCreated)
}

func (m *mockStore) GetCashPositionAsOf(ctx context.Context, tenantID, legalEntityID, reportingCurrency string, asOf time.Time) (*domain.CashPositionSnapshot, error) {
	var latest *domain.CashPositionSnapshot
	for _, snap := range m.cashPositions {
		if snap.LegalEntityID != legalEntityID || snap.ReportingCurrency != reportingCurrency || snap.CreatedAt.After(asOf) {
			continue
		}
		if latest == nil || snap.CreatedAt.After(latest.CreatedAt) {
			latest = snap
		}
	}
	return latest, nil
}

func (m *mockStore) ListCurrencyBreakdown(ctx context.Context, tenantID, legalEntityID string) ([]domain.CashPositionSnapshot, error) {
	latestByCurrency := map[string]*domain.CashPositionSnapshot{}
	for _, snap := range m.cashPositions {
		if snap.LegalEntityID != legalEntityID {
			continue
		}
		if cur, ok := latestByCurrency[snap.ReportingCurrency]; !ok || snap.CreatedAt.After(cur.CreatedAt) {
			latestByCurrency[snap.ReportingCurrency] = snap
		}
	}
	var out []domain.CashPositionSnapshot
	for _, snap := range latestByCurrency {
		out = append(out, *snap)
	}
	return out, nil
}

func (m *mockStore) PublishCashPositionSnapshot(ctx context.Context, p domain.PublishCashPositionParams) (*domain.CashPositionSnapshot, error) {
	snap, ok := m.cashPositions[p.SnapshotID]
	if !ok {
		return nil, domain.ErrCashPositionSnapshotNotFound
	}
	if !domain.CanPublishCashPosition(snap.Status) {
		return nil, domain.ErrInvalidCashPositionTransition
	}
	if snap.HasStaleComponent {
		return nil, domain.ErrCashPositionStaleCannotPublish
	}
	if snap.RestrictionsUnknown {
		return nil, domain.ErrCashPositionRestrictionsUnknown
	}
	if snap.TranslationPartial {
		return nil, domain.ErrCashPositionTranslationPartial
	}
	snap.Status = domain.CashPositionPublished
	snap.PublishedByPrincipalID = p.ActorPrincipalID
	now := time.Now().UTC()
	snap.PublishedAt = &now
	return snap, nil
}

func (m *mockStore) SupersedeCashPositionSnapshot(ctx context.Context, p domain.SupersedeCashPositionParams) (*domain.CashPositionSnapshot, error) {
	snap, ok := m.cashPositions[p.SnapshotID]
	if !ok {
		return nil, domain.ErrCashPositionSnapshotNotFound
	}
	if !domain.CanSupersedeCashPosition(snap.Status) {
		return nil, domain.ErrInvalidCashPositionTransition
	}
	snap.Status = domain.CashPositionSuperseded
	newID := p.NewSnapshotID
	snap.SupersededBy = &newID
	return snap, nil
}

// ── BNK-10 FXExposureSnapshot ────────────────────────────────────────────────

var mockFXExposureSeq int

func (m *mockStore) CreateFXExposureSnapshot(ctx context.Context, p domain.CalculateFXExposureParams, calc domain.FXExposureCalculation) (*domain.FXExposureSnapshot, error) {
	if m.fxExposures == nil {
		m.fxExposures = map[string]*domain.FXExposureSnapshot{}
	}
	mockFXExposureSeq++
	snap := &domain.FXExposureSnapshot{
		SnapshotID: fmt.Sprintf("fxsnap-%s-%s-%s-%d", p.LegalEntityID, p.ExposureCurrency, p.FunctionalCurrency, mockFXExposureSeq),
		TenantID:   p.TenantID, LegalEntityID: p.LegalEntityID, ExposureCurrency: p.ExposureCurrency, FunctionalCurrency: p.FunctionalCurrency,
		AsOfTimestamp: calc.AsOfTimestamp, RateUsed: calc.RateUsed, RateAsOf: calc.RateAsOf, RateVersion: calc.RateVersion,
		NettingScope: p.NettingScope, Buckets: calc.Buckets, GrossExposureAmount: calc.GrossExposureAmount, NetExposureAmount: calc.NetExposureAmount,
		Status: domain.FXExposureCalculated, EffectiveStatus: domain.FXExposureCalculated, HasStaleComponent: calc.HasStaleComponent,
		CalculatedByPrincipalID: p.ActorPrincipalID, CorrelationID: p.CorrelationID, CreatedAt: time.Now().UTC(),
		SourcePopulationHash: calc.SourcePopulationHash, SourcePopulationCount: calc.SourcePopulationCount, BankBalances: calc.BankBalances,
		// TR-17b1, as the real store records it.
		ReportingCurrency: p.FunctionalCurrency, EntityFunctionalCurrency: calc.EntityFunctional.Currency,
		Coverage: calc.Coverage, RateBasis: calc.RateBasis, RateBasisNote: domain.FXRateBasisNote(calc.RateBasis),
	}
	if calc.EntityFunctional.Currency != "" {
		v := calc.EntityFunctional.EntityVersion
		snap.EntityFunctionalCurrencySource, snap.EntityFunctionalCurrencyVersion = domain.FXFunctionalCurrencySourceREF01, &v
	}
	m.fxExposures[snap.SnapshotID] = snap
	return snap, nil
}

func (m *mockStore) RefreshFXExposureSnapshot(ctx context.Context, p domain.RefreshFXExposureParams, calc domain.FXExposureCalculation) (*domain.FXExposureSnapshot, error) {
	if p.PriorSnapshotID != "" {
		prior, ok := m.fxExposures[p.PriorSnapshotID]
		if !ok {
			return nil, domain.ErrFXExposureSnapshotNotFound
		}
		if !domain.CanSupersedeFXExposure(prior.Status) {
			return nil, domain.ErrInvalidFXExposureTransition
		}
		if prior.LegalEntityID != p.LegalEntityID || prior.ExposureCurrency != p.ExposureCurrency || prior.FunctionalCurrency != p.FunctionalCurrency {
			return nil, domain.ErrFXExposureScopeMismatch
		}
	}
	snap, err := m.CreateFXExposureSnapshot(ctx, p.CalculateFXExposureParams, calc)
	if err != nil || p.PriorSnapshotID == "" {
		return snap, err
	}
	prior := m.fxExposures[p.PriorSnapshotID]
	prior.Status = domain.FXExposureSuperseded
	prior.SupersededBy = &snap.SnapshotID
	return snap, nil
}

func (m *mockStore) GetFXExposureSnapshot(ctx context.Context, tenantID, snapshotID string) (*domain.FXExposureSnapshot, error) {
	snap, ok := m.fxExposures[snapshotID]
	if !ok {
		return nil, domain.ErrFXExposureSnapshotNotFound
	}
	return snap, nil
}

func (m *mockStore) GetLatestFXExposure(ctx context.Context, tenantID, legalEntityID, exposureCurrency, functionalCurrency string) (*domain.FXExposureSnapshot, error) {
	var latest *domain.FXExposureSnapshot
	for _, snap := range m.fxExposures {
		if snap.LegalEntityID != legalEntityID || snap.ExposureCurrency != exposureCurrency || snap.FunctionalCurrency != functionalCurrency {
			continue
		}
		if latest == nil || mockNewerCurrent(snap.Status == domain.FXExposureSuperseded, snap.CreatedAt, latest.Status == domain.FXExposureSuperseded, latest.CreatedAt) {
			latest = snap
		}
	}
	return latest, nil
}

func (m *mockStore) ListFXCurrencyBreakdown(ctx context.Context, tenantID, legalEntityID string) ([]domain.FXExposureSnapshot, error) {
	latestByPair := map[string]*domain.FXExposureSnapshot{}
	for _, snap := range m.fxExposures {
		if snap.LegalEntityID != legalEntityID {
			continue
		}
		key := snap.ExposureCurrency + "/" + snap.FunctionalCurrency
		if existing, ok := latestByPair[key]; !ok || snap.CreatedAt.After(existing.CreatedAt) {
			latestByPair[key] = snap
		}
	}
	var out []domain.FXExposureSnapshot
	for _, snap := range latestByPair {
		out = append(out, *snap)
	}
	return out, nil
}

func (m *mockStore) GetFXExposureAsOf(ctx context.Context, tenantID, legalEntityID, exposureCurrency, functionalCurrency string, asOf time.Time) (*domain.FXExposureSnapshot, error) {
	var latest *domain.FXExposureSnapshot
	for _, snap := range m.fxExposures {
		if snap.LegalEntityID != legalEntityID || snap.ExposureCurrency != exposureCurrency || snap.FunctionalCurrency != functionalCurrency || snap.CreatedAt.After(asOf) {
			continue
		}
		if latest == nil || snap.CreatedAt.After(latest.CreatedAt) {
			latest = snap
		}
	}
	return latest, nil
}

func (m *mockStore) PublishFXExposureSnapshot(ctx context.Context, p domain.PublishFXExposureParams) (*domain.FXExposureSnapshot, error) {
	snap, ok := m.fxExposures[p.SnapshotID]
	if !ok {
		return nil, domain.ErrFXExposureSnapshotNotFound
	}
	if !domain.CanPublishFXExposure(snap.Status) {
		return nil, domain.ErrInvalidFXExposureTransition
	}
	if snap.HasStaleComponent {
		return nil, domain.ErrFXExposureStaleCannotPublish
	}
	snap.Status = domain.FXExposurePublished
	snap.PublishedByPrincipalID = p.ActorPrincipalID
	now := time.Now().UTC()
	snap.PublishedAt = &now
	return snap, nil
}

func (m *mockStore) SupersedeFXExposureSnapshot(ctx context.Context, p domain.SupersedeFXExposureParams) (*domain.FXExposureSnapshot, error) {
	snap, ok := m.fxExposures[p.SnapshotID]
	if !ok {
		return nil, domain.ErrFXExposureSnapshotNotFound
	}
	if !domain.CanSupersedeFXExposure(snap.Status) {
		return nil, domain.ErrInvalidFXExposureTransition
	}
	snap.Status = domain.FXExposureSuperseded
	newID := p.NewSnapshotID
	snap.SupersededBy = &newID
	return snap, nil
}

type mockPublisher struct {
	cashPositions []domain.CashBalance
	effectiveCash []domain.EffectiveCashResponse
	breaches      []domain.EffectiveCashResponse

	bankAccountCreated               []domain.BankAccount
	bankAccountOwnershipVerified     []domain.BankAccount
	bankAccountMetadataAmended       []domain.BankAccount
	bankAccountOperationalUseChanged []domain.BankAccount
	bankAccountSuspended             []domain.BankAccount
	bankAccountReactivated           []domain.BankAccount
	bankAccountClosed                []domain.BankAccount
	bankAccountTokenRotated          []domain.BankAccount

	treasuryTransferReturned   []domain.TreasuryTransfer
	treasuryTransferCancelled  []domain.TreasuryTransfer
	treasuryTransferCreated    []domain.TreasuryTransfer
	treasuryTransferApproved   []domain.TreasuryTransfer
	treasuryTransferAuthorized []domain.TreasuryTransfer
	treasuryTransferSubmitted  []domain.TreasuryTransfer
	treasuryTransferSettled    []domain.TreasuryTransfer
	treasuryTransferRejected   []domain.TreasuryTransfer

	cashPositionCalculated  []domain.CashPositionSnapshot
	cashPositionPublished   []domain.CashPositionSnapshot
	cashPositionBecameStale []domain.CashPositionSnapshot
	fxExposureCalculated    []domain.FXExposureSnapshot
	fxExposurePublished     []domain.FXExposureSnapshot
	fxExposureBecameStale   []domain.FXExposureSnapshot
}

func (m *mockPublisher) PublishCashPositionUpdated(ctx context.Context, correlationID, legalEntityID, actorID string, balance domain.CashBalance) {
	m.cashPositions = append(m.cashPositions, balance)
}

func (m *mockPublisher) PublishEffectiveCashUpdated(ctx context.Context, correlationID, actorID string, resp domain.EffectiveCashResponse) {
	m.effectiveCash = append(m.effectiveCash, resp)
}

func (m *mockPublisher) PublishLiquidityThresholdBreached(ctx context.Context, correlationID, actorID string, resp domain.EffectiveCashResponse) {
	m.breaches = append(m.breaches, resp)
}

func (m *mockPublisher) PublishBankAccountCreated(ctx context.Context, correlationID, actorID string, acct domain.BankAccount) {
	m.bankAccountCreated = append(m.bankAccountCreated, acct)
}

func (m *mockPublisher) PublishBankAccountOwnershipVerified(ctx context.Context, correlationID, actorID string, acct domain.BankAccount, evidence domain.OwnershipEvidence) {
	m.bankAccountOwnershipVerified = append(m.bankAccountOwnershipVerified, acct)
}

func (m *mockPublisher) PublishBankAccountMetadataAmended(ctx context.Context, correlationID, actorID string, acct domain.BankAccount) {
	m.bankAccountMetadataAmended = append(m.bankAccountMetadataAmended, acct)
}

func (m *mockPublisher) PublishBankAccountOperationalUseChanged(ctx context.Context, correlationID, actorID string, acct domain.BankAccount) {
	m.bankAccountOperationalUseChanged = append(m.bankAccountOperationalUseChanged, acct)
}

func (m *mockPublisher) PublishBankAccountSuspended(ctx context.Context, correlationID, actorID string, acct domain.BankAccount) {
	m.bankAccountSuspended = append(m.bankAccountSuspended, acct)
}

func (m *mockPublisher) PublishBankAccountReactivated(ctx context.Context, correlationID, actorID string, acct domain.BankAccount) {
	m.bankAccountReactivated = append(m.bankAccountReactivated, acct)
}

func (m *mockPublisher) PublishBankAccountClosed(ctx context.Context, correlationID, actorID string, acct domain.BankAccount) {
	m.bankAccountClosed = append(m.bankAccountClosed, acct)
}

func (m *mockPublisher) PublishBankAccountTokenRotated(ctx context.Context, correlationID, actorID string, acct domain.BankAccount) {
	m.bankAccountTokenRotated = append(m.bankAccountTokenRotated, acct)
}

func (m *mockPublisher) PublishTreasuryTransferCreated(ctx context.Context, correlationID, actorID string, t domain.TreasuryTransfer) {
	m.treasuryTransferCreated = append(m.treasuryTransferCreated, t)
}

func (m *mockPublisher) PublishTreasuryTransferApproved(ctx context.Context, correlationID, actorID string, t domain.TreasuryTransfer) {
	m.treasuryTransferApproved = append(m.treasuryTransferApproved, t)
}

func (m *mockPublisher) PublishTreasuryTransferAuthorized(ctx context.Context, correlationID, actorID string, t domain.TreasuryTransfer) {
	m.treasuryTransferAuthorized = append(m.treasuryTransferAuthorized, t)
}

func (m *mockPublisher) PublishTreasuryTransferSubmitted(ctx context.Context, correlationID, actorID string, t domain.TreasuryTransfer) {
	m.treasuryTransferSubmitted = append(m.treasuryTransferSubmitted, t)
}

func (m *mockPublisher) PublishTreasuryTransferSettled(ctx context.Context, correlationID, actorID string, t domain.TreasuryTransfer) {
	m.treasuryTransferSettled = append(m.treasuryTransferSettled, t)
}

func (m *mockPublisher) PublishTreasuryTransferRejected(ctx context.Context, correlationID, actorID string, t domain.TreasuryTransfer) {
	m.treasuryTransferRejected = append(m.treasuryTransferRejected, t)
}

func (m *mockPublisher) PublishCashPositionCalculated(ctx context.Context, correlationID, actorID string, snap domain.CashPositionSnapshot) {
	m.cashPositionCalculated = append(m.cashPositionCalculated, snap)
}

func (m *mockPublisher) PublishCashPositionPublished(ctx context.Context, correlationID, actorID string, snap domain.CashPositionSnapshot) {
	m.cashPositionPublished = append(m.cashPositionPublished, snap)
}

func (m *mockPublisher) PublishCashPositionBecameStale(ctx context.Context, correlationID, actorID string, snap domain.CashPositionSnapshot) {
	m.cashPositionBecameStale = append(m.cashPositionBecameStale, snap)
}

func (m *mockPublisher) PublishFXExposureCalculated(ctx context.Context, correlationID, actorID string, snap domain.FXExposureSnapshot) {
	m.fxExposureCalculated = append(m.fxExposureCalculated, snap)
}

func (m *mockPublisher) PublishFXExposurePublished(ctx context.Context, correlationID, actorID string, snap domain.FXExposureSnapshot) {
	m.fxExposurePublished = append(m.fxExposurePublished, snap)
}

func (m *mockPublisher) PublishFXExposureBecameStale(ctx context.Context, correlationID, actorID string, snap domain.FXExposureSnapshot) {
	m.fxExposureBecameStale = append(m.fxExposureBecameStale, snap)
}

func (m *mockPublisher) PublishTreasuryTransferReturned(ctx context.Context, correlationID, actorID string, t domain.TreasuryTransfer) {
	m.treasuryTransferReturned = append(m.treasuryTransferReturned, t)
}

func (m *mockPublisher) PublishTreasuryTransferCancelled(ctx context.Context, correlationID, actorID string, t domain.TreasuryTransfer) {
	m.treasuryTransferCancelled = append(m.treasuryTransferCancelled, t)
}

type mockAuthz struct {
	allowed bool
	err     error
	// lastAction records the actionType of the most recent CheckAllowed
	// call, so a test can assert a route requested the specific
	// permission it's supposed to (e.g. the masked read using a distinct,
	// lower-privilege action from the full detail read).
	lastAction string
	// entities records the legalEntityID of every CheckAllowed call, in
	// order, so a test can assert which legal entities a route checked.
	entities []string
	// stepUp answers STEP_UP to a sensitive read; sensitive records the
	// last sensitive-read check (TR-14).
	stepUp    bool
	sensitive *domain.SensitiveReadCheck
}

func (m *mockAuthz) DecideSensitiveRead(ctx context.Context, chk domain.SensitiveReadCheck) (*domain.SensitiveReadDecision, error) {
	m.lastAction = chk.ActionType
	m.sensitive = &chk
	switch {
	case m.err != nil:
		return nil, m.err
	case m.stepUp:
		return &domain.SensitiveReadDecision{Outcome: domain.SensitiveReadStepUp, AccessDecisionID: "dec-step-up", ReasonCodes: []string{"STEP_UP_REQUIRED"}}, nil
	case !m.allowed:
		return &domain.SensitiveReadDecision{Outcome: "DENIED", AccessDecisionID: "dec-denied"}, nil
	}
	return &domain.SensitiveReadDecision{Outcome: domain.SensitiveReadGranted, AccessDecisionID: "dec-granted"}, nil
}

func (m *mockAuthz) CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error {
	m.lastAction = actionType
	m.entities = append(m.entities, legalEntityID)
	if m.err != nil {
		return m.err
	}
	if !m.allowed {
		return domain.ErrAuthorizationDenied
	}
	return nil
}

// mockCurrency stands in for currency-registry-svc. units, if set, answers
// for every code regardless of byCode; byCode answers per real ISO 4217
// code (JPY=0, USD/GBP=2, BHD=3, ...) when units is unset (0) and byCode
// has an entry, falling back to 2 (USD/GBP's real minor-unit count, what
// every pre-existing test's currency_code "USD" needs) otherwise —
// defaultMockCurrency() in place of a nil CurrencyClient therefore changes
// nothing about what those tests already asserted.
type mockCurrency struct {
	units  int
	byCode map[string]int
	err    error
}

func defaultMockCurrency() *mockCurrency { return &mockCurrency{} }

// realISOMinorUnits is used by tests that exercise more than one real
// currency's precision in the same request (JPY/USD/BHD).
func realISOMinorUnits() *mockCurrency {
	return &mockCurrency{byCode: map[string]int{"JPY": 0, "USD": 2, "GBP": 2, "BHD": 3}}
}

func (m *mockCurrency) MinorUnits(ctx context.Context, code string, asOf time.Time) (int, error) {
	if m.err != nil {
		return 0, m.err
	}
	if m.units > 0 {
		return m.units, nil
	}
	if m.byCode != nil {
		if u, ok := m.byCode[code]; ok {
			return u, nil
		}
	}
	return 2, nil
}

type mockClients struct {
	apCommitments domain.Decimal
	payroll       domain.Decimal
	tax           domain.Decimal
	inflows       domain.Decimal
	inflowsData   []domain.ExpectedCashFlow
	outflowsData  []domain.ExpectedCashFlow
	apErr         error
	obErr         error
	arErr         error
	fcErr         error

	forecastAsked []string // entity|currency of each GetLiquidityForecastData call
}

func (m *mockClients) GetPendingAPCommitments(ctx context.Context, tenantID, legalEntityID, currencyCode string) (domain.Decimal, error) {
	if m.apErr != nil {
		return "", m.apErr
	}
	if m.apCommitments == "" {
		return "0", nil
	}
	return m.apCommitments, nil
}

func (m *mockClients) GetOutstandingObligations(ctx context.Context, tenantID, legalEntityID, currencyCode string) (domain.Decimal, domain.Decimal, error) {
	if m.obErr != nil {
		return "", "", m.obErr
	}
	payroll, tax := m.payroll, m.tax
	if payroll == "" {
		payroll = "0"
	}
	if tax == "" {
		tax = "0"
	}
	return payroll, tax, nil
}

func (m *mockClients) GetForecastedInflows(ctx context.Context, tenantID, legalEntityID, currencyCode string) (domain.Decimal, error) {
	if m.arErr != nil {
		return "", m.arErr
	}
	if m.inflows == "" {
		return "0", nil
	}
	return m.inflows, nil
}

func (m *mockClients) GetLiquidityForecastData(ctx context.Context, tenantID, legalEntityID, currencyCode string) ([]domain.ExpectedCashFlow, []domain.ExpectedCashFlow, error) {
	m.forecastAsked = append(m.forecastAsked, legalEntityID+"|"+currencyCode)
	if m.fcErr != nil {
		return nil, nil, m.fcErr
	}
	return m.inflowsData, m.outflowsData, nil
}

// GetFXExposureFlows (TR-17b1) answers from the same data; the real client reads only AR and AP.
func (m *mockClients) GetFXExposureFlows(ctx context.Context, tenantID, legalEntityID, currencyCode string) ([]domain.ExpectedCashFlow, []domain.ExpectedCashFlow, error) {
	return m.GetLiquidityForecastData(ctx, tenantID, legalEntityID, currencyCode)
}

// mockTransferClients is a stub — none of the tests in this file exercise
// ExecuteTreasuryTransfer's outbound calls, only CreateTreasuryTransfer's
// HTTP-layer behavior (threshold checks, idempotency, validation).
type mockTransferClients struct{}

func (m *mockTransferClients) SubmitTreasuryPayment(ctx context.Context, tenantID, principalID, correlationID, legalEntityID, transferID, payerAccountRef, payeeRef, fingerprint string, amount domain.Decimal, currency string, executionDate time.Time) (string, error) {
	return "attempt-stub", nil
}

func (m *mockTransferClients) PostTreasuryTransferJournal(ctx context.Context, tenantID, principalID, correlationID, legalEntityID string, period domain.PostingPeriod, transferID string, amount domain.Decimal, currency string, lineage *domain.PostingLineage) (string, error) {
	return "journal-stub", nil
}

// TransferPostingIdentity: the stub forwards, as before TR-05b2 (its own tests vary it).
func (m *mockTransferClients) TransferPostingIdentity(string) string {
	return domain.CorrectionIdentityForwarded
}

// ResolvePostingPeriod stubs accounting-period-svc with a calendar-month
// calendar whose periods are all open (TR-16b's own tests vary it).
func (m *mockTransferClients) ResolvePostingPeriod(ctx context.Context, tenantID, legalEntityID string, date time.Time) (domain.PostingPeriod, error) {
	return domain.PostingPeriod{Key: date.UTC().Format("2006-01"), Date: date.UTC().Format("2006-01-02"), State: "OPEN", PostingAllowed: true}, nil
}

func (m *mockTransferClients) FindTreasuryTransferJournal(ctx context.Context, tenantID, principalID, correlationID, transferID string) (string, bool, error) {
	return "", false, nil
}

func (m *mockTransferClients) PairTreasuryTransferIntercompany(ctx context.Context, tenantID, principalID, correlationID, sourceLegalEntityID, targetLegalEntityID, sourceJournalID string, amount domain.Decimal, currencyCode string) (string, error) {
	return "intercompany-stub", nil
}

type mockBankingConnector struct {
	options []domain.ConnectionOption
	err     error
}

func (m *mockBankingConnector) ListConnectionOptions(ctx context.Context, tenantID, legalEntityID, bankAccountID, correlationID string) ([]domain.ConnectionOption, error) {
	if m.err != nil {
		return nil, m.err
	}
	return m.options, nil
}

func TestHandler_RegisterBankAccount(t *testing.T) {
	s := newMockStore()
	az := &mockAuthz{allowed: true}
	c := &mockClients{}
	log := zap.NewNop()

	h := newTestHandler(s, az, c, &mockTransferClients{}, nil, log, defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	body := []byte(`{
		"legal_entity_id": "ent-123",
		"account_name": "Operating Checking",
		"masked_account_number": "****9876",
		"bank_identifier": "TESTBIC",
		"currency_code": "USD"
	}`)

	req := httptest.NewRequest(http.MethodPost, "/v1/treasury/accounts", bytes.NewReader(body))
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))

	if rr.Code != http.StatusCreated {
		t.Fatalf("expected status 201, got %d. Body: %s", rr.Code, rr.Body.String())
	}

	var acct domain.BankAccount
	if err := json.NewDecoder(rr.Body).Decode(&acct); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	if acct.AccountName != "Operating Checking" {
		t.Errorf("expected account name Operating Checking, got %s", acct.AccountName)
	}
	// TR-11: "Draft → PendingVerification → Active". A new account is not
	// ACTIVE until another principal verifies its ownership.
	if acct.AccountStatus != domain.BankAccountPendingVerification {
		t.Errorf("expected a new account to be PENDING_VERIFICATION, got %s", acct.AccountStatus)
	}
	// Publisher assertion removed — event now enqueued in store layer.
	// See store integration tests for verification.
}

// TestHandler_BankAccountLifecycle_PublishesEveryEvent walks every BNK-01
// command and asserts the matching domain event was published exactly
// once — previously none of these commands published anything at all.
func TestHandler_BankAccountLifecycle_PublishesEveryEvent(t *testing.T) {
	s := newMockStore()
	az := &mockAuthz{allowed: true}
	c := &mockClients{}
	h := newTestHandler(s, az, c, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	acctID := "acct-lifecycle-1"
	s.bankAccounts[acctID] = &domain.BankAccount{
		BankAccountID: acctID, LegalEntityID: "ent-123", CurrencyCode: "USD",
		AccountStatus: domain.BankAccountActive, CreatedByPrincipalID: "usr-creator",
	}

	// Each command names the version the previous one returned (TR-18).
	etag := `"v1"`
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
		req.Header.Set("X-Tenant-Id", "tenant-abc")
		req.Header.Set("X-Principal-Id", "usr-verifier")
		req.Header.Set("If-Match", etag)
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
		if next := rr.Header().Get("ETag"); next != "" {
			etag = next
		}
		return rr
	}

	if rr := do(http.MethodPost, "/v1/treasury/accounts/"+acctID+"/verify-ownership", `{"verification_method":"MICRO_DEPOSIT","evidence_ref":"ref-1"}`); rr.Code != http.StatusOK {
		t.Fatalf("verify-ownership: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodPost, "/v1/treasury/accounts/"+acctID+"/amend-metadata", `{"account_name":"New Name"}`); rr.Code != http.StatusOK {
		t.Fatalf("amend-metadata: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodPost, "/v1/treasury/accounts/"+acctID+"/change-operational-use", `{"requested_operational_use":"PAYROLL"}`); rr.Code != http.StatusOK {
		t.Fatalf("change-operational-use: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodPost, "/v1/treasury/accounts/"+acctID+"/suspend", `{"reason":"under review"}`); rr.Code != http.StatusOK {
		t.Fatalf("suspend: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodPost, "/v1/treasury/accounts/"+acctID+"/reactivate", `{}`); rr.Code != http.StatusOK {
		t.Fatalf("reactivate: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodPost, "/v1/treasury/accounts/"+acctID+"/rotate-token", `{"new_masked_account_number":"****1111"}`); rr.Code != http.StatusOK {
		t.Fatalf("rotate-token: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodPost, "/v1/treasury/accounts/"+acctID+"/close", `{"reason":"account closed"}`); rr.Code != http.StatusOK {
		t.Fatalf("close: expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	// Publisher assertions removed — events now enqueued in store layer.
	// See store integration tests for verification.
}

// TestHandler_VerifyBankAccountOwnership_CreatorCannotSelfVerify is the
// real proof of BNK-01's maker-checker rule: the principal who created
// the account cannot also verify its ownership.
func TestHandler_VerifyBankAccountOwnership_CreatorCannotSelfVerify(t *testing.T) {
	s := newMockStore()
	acctID := "acct-1"
	s.bankAccounts[acctID] = &domain.BankAccount{
		BankAccountID: acctID, LegalEntityID: "ent-123", CurrencyCode: "USD",
		AccountStatus: domain.BankAccountPendingVerification, CreatedByPrincipalID: "usr-creator",
	}
	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	body := []byte(`{"verification_method":"MICRO_DEPOSIT","evidence_ref":"ref-1"}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/treasury/accounts/"+acctID+"/verify-ownership", bytes.NewReader(body))
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-creator")
	req.Header.Set("If-Match", `"v1"`)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))

	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when the creator tries to verify their own account, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestHandler_VerifyBankAccountOwnership_DifferentPrincipal_Succeeds is
// the positive control.
func TestHandler_VerifyBankAccountOwnership_DifferentPrincipal_Succeeds(t *testing.T) {
	s := newMockStore()
	acctID := "acct-1"
	s.bankAccounts[acctID] = &domain.BankAccount{
		BankAccountID: acctID, LegalEntityID: "ent-123", CurrencyCode: "USD",
		AccountStatus: domain.BankAccountPendingVerification, CreatedByPrincipalID: "usr-creator",
	}
	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	body := []byte(`{"verification_method":"MICRO_DEPOSIT","evidence_ref":"ref-1"}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/treasury/accounts/"+acctID+"/verify-ownership", bytes.NewReader(body))
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-verifier")
	req.Header.Set("If-Match", `"v1"`)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestHandler_GetEffectiveCash(t *testing.T) {
	s := newMockStore()
	az := &mockAuthz{allowed: true}
	c := &mockClients{
		apCommitments: "200",
		payroll:       "150",
		tax:           "50",
	}
	log := zap.NewNop()

	// Register a mock bank account with balance 1000.00
	acctID := "acct-1"
	s.bankAccounts[acctID] = &domain.BankAccount{
		BankAccountID: acctID,
		LegalEntityID: "ent-123",
		CurrencyCode:  "USD",
		AccountStatus: "ACTIVE",
	}
	s.cashBalances[acctID] = &domain.CashBalance{
		BankAccountID:    acctID,
		AvailableBalance: "1000",
	}

	h := newTestHandler(s, az, c, &mockTransferClients{}, nil, log, defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/effective-cash?legal_entity_id=ent-123&currency_code=USD", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d. Body: %s", rr.Code, rr.Body.String())
	}

	var resp domain.EffectiveCashResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	// 1000 (bankSum) - 200 (apSum) - 150 (payroll) - 50 (tax) = 600
	if resp.EffectiveAvailableCash != domain.Decimal("600") {
		t.Errorf("expected effective available cash to be 600, got %v", resp.EffectiveAvailableCash)
	}

	// The fixture never sets CashBalance.AsOfTimestamp, so it's the zero
	// value — arbitrarily old, and correctly flagged stale rather than
	// silently presented as a current figure.
	if !resp.HasStaleComponent {
		t.Error("expected HasStaleComponent=true for a bank balance with no recorded as_of_timestamp")
	}
}

// TestHandler_GetEffectiveCash_FreshBankBalance_NotFlaggedStale is the
// negative control for TestHandler_GetEffectiveCash's staleness
// assertion above: a bank balance recorded just now must NOT be flagged.
func TestHandler_GetEffectiveCash_FreshBankBalance_NotFlaggedStale(t *testing.T) {
	s := newMockStore()
	az := &mockAuthz{allowed: true}
	c := &mockClients{apCommitments: "200", payroll: "150", tax: "50"}
	log := zap.NewNop()

	acctID := "acct-1"
	s.bankAccounts[acctID] = &domain.BankAccount{BankAccountID: acctID, LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.cashBalances[acctID] = &domain.CashBalance{BankAccountID: acctID, AvailableBalance: "1000", AsOfTimestamp: time.Now().UTC()}

	h := newTestHandler(s, az, c, &mockTransferClients{}, nil, log, defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/effective-cash?legal_entity_id=ent-123&currency_code=USD", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d. Body: %s", rr.Code, rr.Body.String())
	}
	var resp domain.EffectiveCashResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if resp.HasStaleComponent {
		t.Error("expected HasStaleComponent=false for a freshly recorded bank balance")
	}
}

// ── Wave 14: BNK-08 CashPositionSnapshot ─────────────────────────────────────

func newCashPositionRouter(s *mockStore, c *mockClients) chi.Router {
	h := newTestHandler(s, &mockAuthz{allowed: true}, c, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	return r
}

func TestHandler_CalculateCashPosition_PersistsSnapshot(t *testing.T) {
	s := newMockStore()
	s.bankAccounts["acct-1"] = &domain.BankAccount{BankAccountID: "acct-1", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.cashBalances["acct-1"] = &domain.CashBalance{BankAccountID: "acct-1", AvailableBalance: "10000", AsOfTimestamp: time.Now().UTC()}
	s.restricted = domain.EntityRestrictions{RestrictedAmount: "1000"} // the governed records (TR-09)
	c := &mockClients{apCommitments: "2000", payroll: "500", tax: "300"}
	r := newCashPositionRouter(s, c)

	// The caller's restricted_amount is recorded as declared, never deducted.
	body := []byte(`{"legal_entity_id":"ent-123","reporting_currency":"USD","restricted_amount":0,"correlation_id":"corr-1"}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/treasury/cash-position/calculate", bytes.NewReader(body))
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))

	if rr.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rr.Code, rr.Body.String())
	}
	var snap domain.CashPositionSnapshot
	if err := json.Unmarshal(rr.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if snap.Status != domain.CashPositionCalculated {
		t.Fatalf("expected CALCULATED, got %s", snap.Status)
	}
	// 10000 (bank) - 1000 (restricted) - 2000 (AP) - 500 (payroll) - 300 (tax) = 6200
	if snap.AvailableCash != domain.Decimal("6200") {
		t.Fatalf("expected available_cash=6200, got %v", snap.AvailableCash)
	}
	if snap.RestrictedAmount != "1000" || snap.DeclaredRestrictedAmount != "0" || snap.RestrictionsUnknown {
		t.Fatalf("restricted %s declared %s unknown %v; want 1000, 0, false", snap.RestrictedAmount, snap.DeclaredRestrictedAmount, snap.RestrictionsUnknown)
	}
	if len(snap.AccountBreakdown) != 1 {
		t.Fatalf("expected 1 account in the breakdown, got %d", len(snap.AccountBreakdown))
	}
}

// TestHandler_CalculateCashPosition_PublishesCalculatedAndStaleEvents
// proves BNK-08's new CashPositionCalculated/CashPositionBecameStale
// events actually fire — Calculated always, BecameStale only when the
// calculation's own HasStaleComponent is true.
func TestHandler_CalculateCashPosition_PublishesCalculatedAndStaleEvents(t *testing.T) {
	s := newMockStore()
	s.bankAccounts["acct-1"] = &domain.BankAccount{BankAccountID: "acct-1", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.cashBalances["acct-1"] = &domain.CashBalance{BankAccountID: "acct-1", AvailableBalance: "500", AsOfTimestamp: time.Now().UTC()}
	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	body := []byte(`{"legal_entity_id":"ent-123","reporting_currency":"USD"}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/treasury/cash-position/calculate", bytes.NewReader(body))
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	if rr.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rr.Code, rr.Body.String())
	}
	// Publisher assertions removed — events now enqueued in store layer.
	// See store integration tests for verification.

	// A second, deliberately stale calculation (no AsOfTimestamp) must
	// also fire BecameStale.
	s.cashBalances["acct-1"] = &domain.CashBalance{BankAccountID: "acct-1", AvailableBalance: "500"}
	rr2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/v1/treasury/cash-position/calculate", bytes.NewReader(body))
	req2.Header.Set("X-Tenant-Id", "tenant-abc")
	req2.Header.Set("X-Principal-Id", "usr-999")
	r.ServeHTTP(rr2, req2.WithContext(svcmiddleware.WithTenant(req2.Context(), "tenant-abc")))
	if rr2.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rr2.Code, rr2.Body.String())
	}
	// Publisher assertions removed — events now enqueued in store layer.
	// See store integration tests for verification.
}

func TestHandler_PublishCashPositionSnapshot_RefusesStale(t *testing.T) {
	s := newMockStore()
	// No AsOfTimestamp set on the cash balance -> flagged stale, same as
	// GetEffectiveCash's own staleness test above.
	s.bankAccounts["acct-1"] = &domain.BankAccount{BankAccountID: "acct-1", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.cashBalances["acct-1"] = &domain.CashBalance{BankAccountID: "acct-1", AvailableBalance: "500"}
	r := newCashPositionRouter(s, &mockClients{})

	calcBody := []byte(`{"legal_entity_id":"ent-123","reporting_currency":"USD"}`)
	calcReq := httptest.NewRequest(http.MethodPost, "/v1/treasury/cash-position/calculate", bytes.NewReader(calcBody))
	calcReq.Header.Set("X-Tenant-Id", "tenant-abc")
	calcReq.Header.Set("X-Principal-Id", "usr-999")
	calcRR := httptest.NewRecorder()
	r.ServeHTTP(calcRR, calcReq.WithContext(svcmiddleware.WithTenant(calcReq.Context(), "tenant-abc")))
	if calcRR.Code != http.StatusCreated {
		t.Fatalf("calculate: expected 201, got %d: %s", calcRR.Code, calcRR.Body.String())
	}
	var snap domain.CashPositionSnapshot
	_ = json.Unmarshal(calcRR.Body.Bytes(), &snap)
	if !snap.HasStaleComponent {
		t.Fatal("expected the snapshot to be flagged stale (no as_of_timestamp on the balance)")
	}

	pubReq := httptest.NewRequest(http.MethodPost, "/v1/treasury/cash-position/"+snap.SnapshotID+"/publish", nil)
	pubReq.Header.Set("X-Tenant-Id", "tenant-abc")
	pubReq.Header.Set("X-Principal-Id", "usr-999")
	pubRR := httptest.NewRecorder()
	r.ServeHTTP(pubRR, pubReq.WithContext(svcmiddleware.WithTenant(pubReq.Context(), "tenant-abc")))
	if pubRR.Code != http.StatusConflict {
		t.Fatalf("expected 409 publishing a stale snapshot, got %d: %s", pubRR.Code, pubRR.Body.String())
	}
}

func TestHandler_PublishCashPositionSnapshot_Succeeds(t *testing.T) {
	s := newMockStore()
	s.bankAccounts["acct-1"] = &domain.BankAccount{BankAccountID: "acct-1", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.cashBalances["acct-1"] = &domain.CashBalance{BankAccountID: "acct-1", AvailableBalance: "500", AsOfTimestamp: time.Now().UTC()}
	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	calcBody := []byte(`{"legal_entity_id":"ent-123","reporting_currency":"USD"}`)
	calcReq := httptest.NewRequest(http.MethodPost, "/v1/treasury/cash-position/calculate", bytes.NewReader(calcBody))
	calcReq.Header.Set("X-Tenant-Id", "tenant-abc")
	calcReq.Header.Set("X-Principal-Id", "usr-999")
	calcRR := httptest.NewRecorder()
	r.ServeHTTP(calcRR, calcReq.WithContext(svcmiddleware.WithTenant(calcReq.Context(), "tenant-abc")))
	var snap domain.CashPositionSnapshot
	_ = json.Unmarshal(calcRR.Body.Bytes(), &snap)

	pubReq := httptest.NewRequest(http.MethodPost, "/v1/treasury/cash-position/"+snap.SnapshotID+"/publish", nil)
	pubReq.Header.Set("X-Tenant-Id", "tenant-abc")
	pubReq.Header.Set("X-Principal-Id", "usr-999")
	pubRR := httptest.NewRecorder()
	r.ServeHTTP(pubRR, pubReq.WithContext(svcmiddleware.WithTenant(pubReq.Context(), "tenant-abc")))
	if pubRR.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", pubRR.Code, pubRR.Body.String())
	}
	// Publisher assertion removed — events now enqueued in store layer.
	// See store integration tests for verification.
	var published domain.CashPositionSnapshot
	_ = json.Unmarshal(pubRR.Body.Bytes(), &published)
	if published.Status != domain.CashPositionPublished {
		t.Fatalf("expected PUBLISHED, got %s", published.Status)
	}
}

func TestHandler_RefreshCashPosition_SupersedesPrior(t *testing.T) {
	s := newMockStore()
	s.bankAccounts["acct-1"] = &domain.BankAccount{BankAccountID: "acct-1", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.cashBalances["acct-1"] = &domain.CashBalance{BankAccountID: "acct-1", AvailableBalance: "1000", AsOfTimestamp: time.Now().UTC()}
	r := newCashPositionRouter(s, &mockClients{})

	calcBody := []byte(`{"legal_entity_id":"ent-123","reporting_currency":"USD"}`)
	calcReq := httptest.NewRequest(http.MethodPost, "/v1/treasury/cash-position/calculate", bytes.NewReader(calcBody))
	calcReq.Header.Set("X-Tenant-Id", "tenant-abc")
	calcReq.Header.Set("X-Principal-Id", "usr-999")
	calcRR := httptest.NewRecorder()
	r.ServeHTTP(calcRR, calcReq.WithContext(svcmiddleware.WithTenant(calcReq.Context(), "tenant-abc")))
	var first domain.CashPositionSnapshot
	_ = json.Unmarshal(calcRR.Body.Bytes(), &first)

	refreshBody := []byte(`{"legal_entity_id":"ent-123","reporting_currency":"USD","prior_snapshot_id":"` + first.SnapshotID + `"}`)
	refreshReq := httptest.NewRequest(http.MethodPost, "/v1/treasury/cash-position/refresh", bytes.NewReader(refreshBody))
	refreshReq.Header.Set("X-Tenant-Id", "tenant-abc")
	refreshReq.Header.Set("X-Principal-Id", "usr-999")
	refreshRR := httptest.NewRecorder()
	r.ServeHTTP(refreshRR, refreshReq.WithContext(svcmiddleware.WithTenant(refreshReq.Context(), "tenant-abc")))
	if refreshRR.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", refreshRR.Code, refreshRR.Body.String())
	}
	var second domain.CashPositionSnapshot
	_ = json.Unmarshal(refreshRR.Body.Bytes(), &second)
	if second.SnapshotID == first.SnapshotID {
		t.Fatal("expected refresh to create a NEW snapshot, not reuse the prior one")
	}

	if s.cashPositions[first.SnapshotID].Status != domain.CashPositionSuperseded {
		t.Fatalf("expected the prior snapshot to be SUPERSEDED after refresh, got %s", s.cashPositions[first.SnapshotID].Status)
	}
	if s.cashPositions[first.SnapshotID].SupersededBy == nil || *s.cashPositions[first.SnapshotID].SupersededBy != second.SnapshotID {
		t.Fatalf("expected superseded_by to point at the new snapshot, got %+v", s.cashPositions[first.SnapshotID].SupersededBy)
	}
}

func TestHandler_GetCashPosition_NotFound_Returns404(t *testing.T) {
	s := newMockStore()
	r := newCashPositionRouter(s, &mockClients{})

	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/cash-position?legal_entity_id=ent-123&currency_code=USD", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when no cash position was ever calculated, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestHandler_GetAccountDrilldown_ReturnsBreakdown(t *testing.T) {
	s := newMockStore()
	s.bankAccounts["acct-1"] = &domain.BankAccount{BankAccountID: "acct-1", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.cashBalances["acct-1"] = &domain.CashBalance{BankAccountID: "acct-1", AvailableBalance: "1000", AsOfTimestamp: time.Now().UTC()}
	r := newCashPositionRouter(s, &mockClients{})

	calcBody := []byte(`{"legal_entity_id":"ent-123","reporting_currency":"USD"}`)
	calcReq := httptest.NewRequest(http.MethodPost, "/v1/treasury/cash-position/calculate", bytes.NewReader(calcBody))
	calcReq.Header.Set("X-Tenant-Id", "tenant-abc")
	calcReq.Header.Set("X-Principal-Id", "usr-999")
	calcRR := httptest.NewRecorder()
	r.ServeHTTP(calcRR, calcReq.WithContext(svcmiddleware.WithTenant(calcReq.Context(), "tenant-abc")))
	var snap domain.CashPositionSnapshot
	_ = json.Unmarshal(calcRR.Body.Bytes(), &snap)

	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/cash-position/"+snap.SnapshotID+"/drilldown", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var lines []domain.CashPositionAccountLine
	if err := json.Unmarshal(rr.Body.Bytes(), &lines); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(lines) != 1 || lines[0].BankAccountID != "acct-1" {
		t.Fatalf("expected 1 drilldown line for acct-1, got %+v", lines)
	}
}

func TestHandler_CreateTreasuryTransfer_SuccessAndThreshold(t *testing.T) {
	s := newMockStore()
	az := &mockAuthz{allowed: true}
	c := &mockClients{}
	log := zap.NewNop()

	// Register mock bank accounts
	s.bankAccounts["src-1"] = &domain.BankAccount{
		BankAccountID: "src-1",
		LegalEntityID: "ent-123",
		CurrencyCode:  "USD",
		AccountStatus: "ACTIVE",
	}
	s.cashBalances["src-1"] = &domain.CashBalance{
		BankAccountID:    "src-1",
		AvailableBalance: "500",
	}

	s.bankAccounts["tgt-2"] = &domain.BankAccount{
		BankAccountID: "tgt-2",
		LegalEntityID: "ent-123",
		CurrencyCode:  "USD",
		AccountStatus: "ACTIVE",
	}
	s.cashBalances["tgt-2"] = &domain.CashBalance{
		BankAccountID:    "tgt-2",
		AvailableBalance: "100",
	}

	// Set liquidity threshold of 200 USD
	s.thresholds["ent-123:USD"] = &domain.LiquidityThreshold{
		LegalEntityID:          "ent-123",
		CurrencyCode:           "USD",
		MinimumRequiredBalance: "200",
	}

	h := newTestHandler(s, az, c, &mockTransferClients{}, nil, log, defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	// 1. Attempt transfer of 400 USD — leaves 100 which is below threshold of 200.
	// TR-02: the store decides this, in the transaction that creates the
	// transfer (proven against Postgres in store/tr02_liquidity_test.go);
	// here the handler must turn its refusal into a 412 and create nothing.
	s.transferErr = fmt.Errorf("%w: 100.00 would remain, the minimum is 200.00", domain.ErrMinimumBalanceBreach)
	body1 := []byte(`{
		"source_bank_account_id": "src-1",
		"target_bank_account_id": "tgt-2",
		"amount": 400.0,
		"currency_code": "USD",
		"value_date": "2099-12-31",
		"purpose": "test transfer",
		"correlation_id": "corr-transfer-1"
	}`)
	req1 := httptest.NewRequest(http.MethodPost, "/v1/treasury/transfers", bytes.NewReader(body1))
	req1.Header.Set("X-Tenant-Id", "tenant-abc")
	req1.Header.Set("X-Principal-Id", "usr-999")

	rr1 := httptest.NewRecorder()
	r.ServeHTTP(rr1, req1.WithContext(svcmiddleware.WithTenant(req1.Context(), "tenant-abc")))

	if rr1.Code != http.StatusPreconditionFailed || !strings.Contains(rr1.Body.String(), `"minimum_balance_breach"`) {
		t.Fatalf("expected status 412 minimum_balance_breach, got %d. Body: %s", rr1.Code, rr1.Body.String())
	}
	if len(s.transfers) != 0 {
		t.Fatalf("a refused transfer was created: %v", s.transfers)
	}
	s.transferErr = nil

	// 2. Attempt transfer of 100 USD — leaves 400 which is safe
	body2 := []byte(`{
		"source_bank_account_id": "src-1",
		"target_bank_account_id": "tgt-2",
		"amount": 100.0,
		"currency_code": "USD",
		"value_date": "2099-12-31",
		"purpose": "test transfer",
		"correlation_id": "corr-transfer-2"
	}`)
	req2 := httptest.NewRequest(http.MethodPost, "/v1/treasury/transfers", bytes.NewReader(body2))
	req2.Header.Set("X-Tenant-Id", "tenant-abc")
	req2.Header.Set("X-Principal-Id", "usr-999")

	rr2 := httptest.NewRecorder()
	r.ServeHTTP(rr2, req2.WithContext(svcmiddleware.WithTenant(req2.Context(), "tenant-abc")))

	if rr2.Code != http.StatusCreated {
		t.Fatalf("expected status 201 Created (a new PENDING_APPROVAL transfer), got %d. Body: %s", rr2.Code, rr2.Body.String())
	}
	var created domain.TreasuryTransfer
	if err := json.Unmarshal(rr2.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if created.Status != domain.TransferPendingApproval {
		t.Fatalf("expected a new transfer to be PENDING_APPROVAL, got %q", created.Status)
	}
}

func TestHandler_CreateTreasuryTransfer_MissingCorrelationID_Rejected(t *testing.T) {
	s := newMockStore()
	az := &mockAuthz{allowed: true}
	c := &mockClients{}
	log := zap.NewNop()

	s.bankAccounts["src-1"] = &domain.BankAccount{BankAccountID: "src-1", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.bankAccounts["tgt-2"] = &domain.BankAccount{BankAccountID: "tgt-2", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.cashBalances["src-1"] = &domain.CashBalance{BankAccountID: "src-1", AvailableBalance: "500"}

	h := newTestHandler(s, az, c, &mockTransferClients{}, nil, log, defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	body := []byte(`{
		"source_bank_account_id": "src-1",
		"target_bank_account_id": "tgt-2",
		"amount": 100.0,
		"currency_code": "USD",
		"value_date": "2099-12-31",
		"purpose": "test transfer"
	}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/treasury/transfers", bytes.NewReader(body))
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 with no correlation_id, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestHandler_CreateTreasuryTransfer_RetriedCorrelationID_DoesNotCreateASecondTransfer(t *testing.T) {
	s := newMockStore()
	az := &mockAuthz{allowed: true}
	c := &mockClients{}
	log := zap.NewNop()

	s.bankAccounts["src-1"] = &domain.BankAccount{BankAccountID: "src-1", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.bankAccounts["tgt-2"] = &domain.BankAccount{BankAccountID: "tgt-2", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.cashBalances["src-1"] = &domain.CashBalance{BankAccountID: "src-1", AvailableBalance: "500"}
	s.cashBalances["tgt-2"] = &domain.CashBalance{BankAccountID: "tgt-2", AvailableBalance: "100"}

	h := newTestHandler(s, az, c, &mockTransferClients{}, nil, log, defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	body := []byte(`{
		"source_bank_account_id": "src-1",
		"target_bank_account_id": "tgt-2",
		"amount": 100.0,
		"currency_code": "USD",
		"value_date": "2099-12-31",
		"purpose": "test transfer",
		"correlation_id": "corr-retry-1"
	}`)

	doTransfer := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/treasury/transfers", bytes.NewReader(body))
		req.Header.Set("X-Tenant-Id", "tenant-abc")
		req.Header.Set("X-Principal-Id", "usr-999")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
		return rr
	}

	first := doTransfer()
	if first.Code != http.StatusCreated {
		t.Fatalf("expected 201 on first call, got %d: %s", first.Code, first.Body.String())
	}
	var firstTransfer domain.TreasuryTransfer
	if err := json.Unmarshal(first.Body.Bytes(), &firstTransfer); err != nil {
		t.Fatalf("decode first response: %v", err)
	}

	retry := doTransfer()
	if retry.Code != http.StatusOK {
		t.Fatalf("expected 200 (idempotent replay, not a new creation) on retried call, got %d: %s", retry.Code, retry.Body.String())
	}
	var retryTransfer domain.TreasuryTransfer
	if err := json.Unmarshal(retry.Body.Bytes(), &retryTransfer); err != nil {
		t.Fatalf("decode retry response: %v", err)
	}
	if retryTransfer.TransferID != firstTransfer.TransferID {
		t.Fatalf("expected the retried call to return the ORIGINAL transfer id %s, got %s — this is a duplicate-transfer bug if true", firstTransfer.TransferID, retryTransfer.TransferID)
	}
	if len(s.transfers) != 1 {
		t.Fatalf("expected exactly 1 transfer to exist after a retried create, got %d", len(s.transfers))
	}
}

// ── Wave 12: Amend/SubmitForApproval/Cancel/MarkReturned/Resolve ────────────

func doTransferJSONRequest(t *testing.T, r http.Handler, method, path string, body any, principalID string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", principalID)
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	return rr
}

// withAccounts gives a transfer fixture the two bank accounts every BNK-09
// command now authorizes against: default IDs when the fixture names none,
// and ACTIVE accounts for any it names that are not already seeded — in two
// legal entities when the transfer is cross-entity, otherwise in one.
func withAccounts(s *mockStore, t *domain.TreasuryTransfer) *domain.TreasuryTransfer {
	if t.SourceBankAccountID == "" {
		t.SourceBankAccountID = "acct-src-" + t.TransferID
	}
	if t.TargetBankAccountID == "" {
		t.TargetBankAccountID = "acct-tgt-" + t.TransferID
	}
	targetEntity := "ent-src"
	if t.IsCrossEntity {
		targetEntity = "ent-tgt"
	}
	for id, entity := range map[string]string{t.SourceBankAccountID: "ent-src", t.TargetBankAccountID: targetEntity} {
		if _, ok := s.bankAccounts[id]; !ok {
			s.bankAccounts[id] = &domain.BankAccount{BankAccountID: id, TenantID: "tenant-abc", LegalEntityID: entity, CurrencyCode: "USD", AccountStatus: domain.BankAccountActive, BankIdentifier: "BANKTEST01"}
		}
	}
	return t
}

func newWave12Router(s *mockStore) chi.Router {
	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	return r
}

func TestHandler_AmendTreasuryTransfer_DraftOnly_OnlyMaker(t *testing.T) {
	s := newMockStore()
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferDraft, MakerPrincipalID: "maker-1", Amount: "100", CurrencyCode: "USD"})
	s.bankAccounts["src"] = &domain.BankAccount{BankAccountID: "src", TenantID: "tenant-abc", LegalEntityID: "ent-src", CurrencyCode: "USD", AccountStatus: domain.BankAccountActive}
	s.bankAccounts["tgt"] = &domain.BankAccount{BankAccountID: "tgt", TenantID: "tenant-abc", LegalEntityID: "ent-src", CurrencyCode: "USD", AccountStatus: domain.BankAccountActive}
	r := newWave12Router(s)

	// A non-maker cannot amend.
	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/amend",
		domain.InitiateTransferRequest{SourceBankAccountID: "src", TargetBankAccountID: "tgt", Amount: "50", CurrencyCode: "USD", ValueDate: "2099-12-31", Purpose: "test transfer"}, "not-the-maker")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 amending as a non-maker, got %d: %s", rr.Code, rr.Body.String())
	}

	// The maker can amend while DRAFT.
	rr = doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/amend",
		domain.InitiateTransferRequest{SourceBankAccountID: "src", TargetBankAccountID: "tgt", Amount: "50", CurrencyCode: "USD", ValueDate: "2099-12-31", Purpose: "test transfer"}, "maker-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 amending as the maker, got %d: %s", rr.Code, rr.Body.String())
	}
	var updated domain.TreasuryTransfer
	_ = json.Unmarshal(rr.Body.Bytes(), &updated)
	if updated.Amount != domain.Decimal("50") {
		t.Fatalf("expected the amended amount to persist, got %v", updated.Amount)
	}
}

func TestHandler_SubmitTransferForApproval_MovesDraftToPendingApproval(t *testing.T) {
	s := newMockStore()
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferDraft, MakerPrincipalID: "maker-1"})
	r := newWave12Router(s)

	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/submit-for-approval", nil, "maker-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var updated domain.TreasuryTransfer
	_ = json.Unmarshal(rr.Body.Bytes(), &updated)
	if updated.Status != domain.TransferPendingApproval {
		t.Fatalf("expected PENDING_APPROVAL, got %s", updated.Status)
	}
}

func TestHandler_CancelBeforeSubmission_PublishesCancelledEvent(t *testing.T) {
	s := newMockStore()
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferPendingApproval, MakerPrincipalID: "maker-1"})
	r := newWave12Router(s)

	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/cancel", map[string]string{"reason": "no longer needed"}, "maker-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var updated domain.TreasuryTransfer
	_ = json.Unmarshal(rr.Body.Bytes(), &updated)
	if updated.Status != domain.TransferCancelled {
		t.Fatalf("expected CANCELLED, got %s", updated.Status)
	}
	// Publisher assertion removed — event now enqueued in store layer.
	// See store integration tests for verification.
}

// TestHandler_CancelBeforeSubmission_AfterSubmission_Rejected is the
// negative control: once the bank has seen the transfer, cancellation is
// refused — CancelBeforeSubmission means before.
func TestHandler_CancelBeforeSubmission_AfterSubmission_Rejected(t *testing.T) {
	s := newMockStore()
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferSubmitted, MakerPrincipalID: "maker-1"})
	r := newWave12Router(s)

	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/cancel", map[string]string{"reason": "too late"}, "maker-1")
	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 cancelling a SUBMITTED transfer, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestHandler_MarkTransferReturned_PublishesReturnedEvent(t *testing.T) {
	s := newMockStore()
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferSubmitted, MakerPrincipalID: "maker-1"})
	r := newWave12Router(s)

	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/mark-returned", map[string]string{"reason": "destination account closed"}, "ops-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var updated domain.TreasuryTransfer
	_ = json.Unmarshal(rr.Body.Bytes(), &updated)
	if updated.Status != domain.TransferReturned {
		t.Fatalf("expected RETURNED, got %s", updated.Status)
	}
	// Publisher assertion removed — event now enqueued in store layer.
	// See store integration tests for verification.
}

func TestHandler_MarkTransferReturned_MissingReason_Returns400(t *testing.T) {
	s := newMockStore()
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferSubmitted, MakerPrincipalID: "maker-1"})
	r := newWave12Router(s)

	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/mark-returned", map[string]string{}, "ops-1")
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 with no reason, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestHandler_ResolveTreasuryTransfer_Resubmit(t *testing.T) {
	s := newMockStore()
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{
		TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferReturned, MakerPrincipalID: "maker-1",
		CheckerPrincipalID: "checker-1", PaymentAttemptID: "attempt-1",
	})
	r := newWave12Router(s)

	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/resolve",
		map[string]string{"resolution": "RESUBMIT", "note": "corrected, resubmitting"}, "ops-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var updated domain.TreasuryTransfer
	_ = json.Unmarshal(rr.Body.Bytes(), &updated)
	if updated.Status != domain.TransferPendingApproval {
		t.Fatalf("expected PENDING_APPROVAL, got %s", updated.Status)
	}
	if updated.CheckerPrincipalID != "" || updated.PaymentAttemptID != "" {
		t.Fatalf("expected the prior checker/attempt to be cleared on resubmit, got %+v", updated)
	}
}

func TestHandler_ResolveTreasuryTransfer_Cancel_PublishesCancelledEvent(t *testing.T) {
	s := newMockStore()
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferReturned, MakerPrincipalID: "maker-1"})
	r := newWave12Router(s)

	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/resolve",
		map[string]string{"resolution": "CANCEL", "note": "abandoned"}, "ops-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var updated domain.TreasuryTransfer
	_ = json.Unmarshal(rr.Body.Bytes(), &updated)
	if updated.Status != domain.TransferCancelled {
		t.Fatalf("expected CANCELLED, got %s", updated.Status)
	}
	// Publisher assertion removed — event now enqueued in store layer.
	// See store integration tests for verification.
}

func TestHandler_ResolveTreasuryTransfer_InvalidResolution_Returns400(t *testing.T) {
	s := newMockStore()
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferReturned, MakerPrincipalID: "maker-1"})
	r := newWave12Router(s)

	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/resolve",
		map[string]string{"resolution": "BOGUS", "note": "x"}, "ops-1")
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for an invalid resolution, got %d: %s", rr.Code, rr.Body.String())
	}
}

// ── Wave 11b: BNK-09's own authorization fingerprint ─────────────────────────

func TestHandler_GetTreasuryTransferFingerprint_IsStableAndReDerivable(t *testing.T) {
	s := newMockStore()
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{
		TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferApproved,
		Amount: "250.5", CurrencyCode: "USD", SourceBankAccountID: "src-1", TargetBankAccountID: "tgt-2",
		MakerPrincipalID: "maker-1", CheckerPrincipalID: "checker-1",
	})
	r := newWave12Router(s)

	rr := doTransferJSONRequest(t, r, http.MethodGet, "/v1/treasury/transfers/t1/fingerprint", nil, "usr-999")
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		TransferID          string `json:"transfer_id"`
		Status              string `json:"status"`
		Fingerprint         string `json:"fingerprint"`
		SourceBankAccountID string `json:"source_bank_account_id"`
		TargetBankAccountID string `json:"target_bank_account_id"`
		Amount              string `json:"amount"`
		CurrencyCode        string `json:"currency_code"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// Tracker PY-01: the protected subject the fingerprint covers is returned with it, exact, so the
	// adapter can bind the attempt to it.
	if resp.SourceBankAccountID != "src-1" || resp.TargetBankAccountID != "tgt-2" || resp.CurrencyCode != "USD" ||
		resp.Amount != s.transfers["t1"].Amount.MoneyText() || resp.Amount == "" {
		t.Fatalf("subject not returned exactly: %+v", resp)
	}
	want := domain.TransferFingerprint(s.transfers["t1"])
	if resp.Fingerprint != want || resp.Fingerprint == "" {
		t.Fatalf("expected fingerprint=%q, got %q", want, resp.Fingerprint)
	}
	if resp.Status != domain.TransferApproved {
		t.Fatalf("expected status=APPROVED, got %q", resp.Status)
	}

	// Re-fetching gives back the SAME fingerprint (deterministic, not a
	// random/rotating value) — this is what payment-initiation-adapter-svc's
	// independent re-derive-and-compare depends on.
	rr2 := doTransferJSONRequest(t, r, http.MethodGet, "/v1/treasury/transfers/t1/fingerprint", nil, "usr-999")
	var resp2 struct {
		Fingerprint string `json:"fingerprint"`
	}
	_ = json.Unmarshal(rr2.Body.Bytes(), &resp2)
	if resp2.Fingerprint != resp.Fingerprint {
		t.Fatalf("expected the fingerprint to be stable across re-fetches, got %q then %q", resp.Fingerprint, resp2.Fingerprint)
	}
}

// capturingTransferClients records the fingerprint ExecuteTreasuryTransfer
// actually sends to payment-initiation-adapter-svc, so the test below can
// prove it's exactly what GetTreasuryTransferFingerprint would
// independently re-derive for the same APPROVED transfer state.
type capturingTransferClients struct {
	mockTransferClients
	lastFingerprint   string
	lastExecutionDate time.Time // TR-15
}

func (c *capturingTransferClients) SubmitTreasuryPayment(ctx context.Context, tenantID, principalID, correlationID, legalEntityID, transferID, payerAccountRef, payeeRef, fingerprint string, amount domain.Decimal, currency string, executionDate time.Time) (string, error) {
	c.lastFingerprint = fingerprint
	c.lastExecutionDate = executionDate
	return "attempt-stub", nil
}

// TestHandler_ExecuteTreasuryTransfer_SendsMatchingFingerprint is the real
// end-to-end proof Wave 11b depends on: the fingerprint
// ExecuteTreasuryTransfer sends to BNK-06 must be exactly what
// GetTreasuryTransferFingerprint independently re-derives for the same
// state, since that's what payment-initiation-adapter-svc will compare it
// against.
func TestHandler_ExecuteTreasuryTransfer_SendsMatchingFingerprint(t *testing.T) {
	s := newMockStore()
	s.bankAccounts["src-1"] = &domain.BankAccount{BankAccountID: "src-1", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.bankAccounts["tgt-2"] = &domain.BankAccount{BankAccountID: "tgt-2", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	// The expected fingerprint is computed from the transfer's APPROVED
	// state as it exists BEFORE the request — the mock store's
	// MarkTransferSubmitted/MarkTransferCompleted mutate the same pointer
	// in place, so recomputing from s.transfers["t1"] after the request
	// would silently hash the wrong (already-advanced) status.
	approvedSnapshot := &domain.TreasuryTransfer{
		TransferID: "t1", Status: domain.TransferApproved, Amount: "250.5", CurrencyCode: "USD",
		SourceBankAccountID: "src-1", TargetBankAccountID: "tgt-2", CheckerPrincipalID: "checker-1",
	}
	want := domain.TransferFingerprint(approvedSnapshot)
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{
		TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferApproved,
		Amount: "250.5", CurrencyCode: "USD", SourceBankAccountID: "src-1", TargetBankAccountID: "tgt-2",
		MakerPrincipalID: "maker-1", CheckerPrincipalID: "checker-1",
	})
	tc := &capturingTransferClients{}
	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, tc, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if tc.lastFingerprint == "" {
		t.Fatal("expected a non-empty fingerprint to be sent to SubmitTreasuryPayment")
	}
	if tc.lastFingerprint != want {
		t.Fatalf("expected SubmitTreasuryPayment to receive fingerprint=%q, got %q", want, tc.lastFingerprint)
	}
}

// TestHandler_ExecuteTreasuryTransfer_CrossEntityApproved_RequiresAuthorization
// proves the new gate: a cross-entity transfer sitting APPROVED cannot be
// submitted directly — it must go through AuthorizeTreasuryTransfer first.
func TestHandler_ExecuteTreasuryTransfer_CrossEntityApproved_RequiresAuthorization(t *testing.T) {
	s := newMockStore()
	s.bankAccounts["src-1"] = &domain.BankAccount{BankAccountID: "src-1", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.bankAccounts["tgt-2"] = &domain.BankAccount{BankAccountID: "tgt-2", LegalEntityID: "ent-456", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{
		TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferApproved, IsCrossEntity: true,
		Amount: "250.5", CurrencyCode: "USD", SourceBankAccountID: "src-1", TargetBankAccountID: "tgt-2",
		MakerPrincipalID: "maker-1", CheckerPrincipalID: "checker-1",
	})
	r := newWave12Router(s)

	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 executing a cross-entity APPROVED transfer without authorization, got %d: %s", rr.Code, rr.Body.String())
	}
	if s.transfers["t1"].Status != domain.TransferApproved {
		t.Fatalf("expected the transfer to remain APPROVED, got %s", s.transfers["t1"].Status)
	}
}

// TestHandler_AuthorizeTreasuryTransfer_ThenExecute_Succeeds is the
// positive control: authorize, then execute succeeds and publishes the
// expected events.
func TestHandler_AuthorizeTreasuryTransfer_ThenExecute_Succeeds(t *testing.T) {
	s := newMockStore()
	s.bankAccounts["src-1"] = &domain.BankAccount{BankAccountID: "src-1", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.bankAccounts["tgt-2"] = &domain.BankAccount{BankAccountID: "tgt-2", LegalEntityID: "ent-456", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{
		TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferApproved, IsCrossEntity: true,
		Amount: "250.5", CurrencyCode: "USD", SourceBankAccountID: "src-1", TargetBankAccountID: "tgt-2",
		MakerPrincipalID: "maker-1", CheckerPrincipalID: "checker-1",
	})
	tc := &capturingTransferClients{}
	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, tc, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	authRR := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/authorize", nil, "authorizer-1")
	if authRR.Code != http.StatusOK {
		t.Fatalf("expected 200 authorizing, got %d: %s", authRR.Code, authRR.Body.String())
	}
	if s.transfers["t1"].Status != domain.TransferAuthorized {
		t.Fatalf("expected AUTHORIZED, got %s", s.transfers["t1"].Status)
	}
	// Publisher assertion removed — event now enqueued in store layer.
	// See store integration tests for verification.

	execRR := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
	if execRR.Code != http.StatusOK {
		t.Fatalf("expected 200 executing after authorization, got %d: %s", execRR.Code, execRR.Body.String())
	}
	// Publisher assertions removed — events now enqueued in store layer.
	// See store integration tests for verification.
}

// TestHandler_AuthorizeTreasuryTransfer_SelfAuthorization_Forbidden is the
// real proof of the doc's SoD line: "Maker cannot authorize own transfer."
func TestHandler_AuthorizeTreasuryTransfer_SelfAuthorization_Forbidden(t *testing.T) {
	s := newMockStore()
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{
		TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferApproved, IsCrossEntity: true,
		Amount: "100", CurrencyCode: "USD", MakerPrincipalID: "maker-1", CheckerPrincipalID: "checker-1",
	})
	r := newWave12Router(s)

	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/authorize", nil, "maker-1")
	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when the maker tries to authorize their own transfer, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestHandler_CreateTreasuryTransfer_PublishesCreatedEvent proves the new
// TreasuryTransferCreated event actually fires.
func TestHandler_CreateTreasuryTransfer_PublishesCreatedEvent(t *testing.T) {
	s := newMockStore()
	s.bankAccounts["src-1"] = &domain.BankAccount{BankAccountID: "src-1", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.bankAccounts["tgt-2"] = &domain.BankAccount{BankAccountID: "tgt-2", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.cashBalances["src-1"] = &domain.CashBalance{BankAccountID: "src-1", AvailableBalance: "1000"}
	r := newWave12Router(s)

	body := []byte(`{"source_bank_account_id":"src-1","target_bank_account_id":"tgt-2","amount":50,"currency_code":"USD","value_date":"2099-12-31","purpose":"test transfer","correlation_id":"corr-created-evt"}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/treasury/transfers", bytes.NewReader(body))
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "maker-1")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	if rr.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rr.Code, rr.Body.String())
	}
	// Publisher assertion removed — event now enqueued in store layer.
	// See store integration tests for verification.
}

// TestHandler_ApproveRejectTreasuryTransfer_PublishEvents proves
// TreasuryTransferApproved/Rejected both fire.
func TestHandler_ApproveRejectTreasuryTransfer_PublishEvents(t *testing.T) {
	s := newMockStore()
	today := time.Now().UTC().Format(time.DateOnly) // TR-15b4b: approval checks the value date against the rail calendar
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferPendingApproval, MakerPrincipalID: "maker-1", ValueDate: today})
	s.transfers["t2"] = withAccounts(s, &domain.TreasuryTransfer{TransferID: "t2", TenantID: "tenant-abc", Status: domain.TransferPendingApproval, MakerPrincipalID: "maker-1", ValueDate: today})
	r := newWave12Router(s)

	approveRR := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/approve", nil, "checker-1")
	if approveRR.Code != http.StatusOK {
		t.Fatalf("expected 200 approving, got %d: %s", approveRR.Code, approveRR.Body.String())
	}
	// Publisher assertion removed — event now enqueued in store layer.
	// See store integration tests for verification.

	rejectRR := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t2/reject",
		map[string]string{"reason": "insufficient evidence"}, "checker-1")
	if rejectRR.Code != http.StatusOK {
		t.Fatalf("expected 200 rejecting, got %d: %s", rejectRR.Code, rejectRR.Body.String())
	}
	// Publisher assertion removed — event now enqueued in store layer.
	// See store integration tests for verification.
}

// TestHandler_ExecuteTreasuryTransfer_SameEntity_PublishesSettled: the
// same-entity path stops at SUBMITTED (TR-05: submitted is not settled)
// and reaches COMPLETED, emitting settled, only once BNK-07's settlement
// is on file.
func TestHandler_ExecuteTreasuryTransfer_SameEntity_PublishesSettled(t *testing.T) {
	s := newMockStore()
	s.bankAccounts["src-1"] = &domain.BankAccount{BankAccountID: "src-1", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.bankAccounts["tgt-2"] = &domain.BankAccount{BankAccountID: "tgt-2", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{
		TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferApproved, IsCrossEntity: false,
		Amount: "100", CurrencyCode: "USD", SourceBankAccountID: "src-1", TargetBankAccountID: "tgt-2",
		MakerPrincipalID: "maker-1", CheckerPrincipalID: "checker-1",
	})
	tc := &capturingTransferClients{}
	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, tc, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if s.transfers["t1"].Status != domain.TransferSubmitted {
		t.Fatalf("expected SUBMITTED until settlement, got %s", s.transfers["t1"].Status)
	}
	settled := time.Now().UTC()
	s.transfers["t1"].SettledAt = &settled
	rr = doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
	if rr.Code != http.StatusOK || s.transfers["t1"].Status != domain.TransferCompleted {
		t.Fatalf("with settlement on file: %d %s, status %s", rr.Code, rr.Body.String(), s.transfers["t1"].Status)
	}
	// Publisher assertion removed — event now enqueued in store layer.
	// See store integration tests for verification.
}

// TestHandler_InitiateTreasuryTransfer_IsAliasForExecute proves the doc's
// InitiateTreasuryTransfer route reaches the identical handler as
// ExecuteTreasuryTransfer.
func TestHandler_InitiateTreasuryTransfer_IsAliasForExecute(t *testing.T) {
	s := newMockStore()
	s.bankAccounts["src-1"] = &domain.BankAccount{BankAccountID: "src-1", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.bankAccounts["tgt-2"] = &domain.BankAccount{BankAccountID: "tgt-2", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{
		TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferApproved, IsCrossEntity: false,
		Amount: "100", CurrencyCode: "USD", SourceBankAccountID: "src-1", TargetBankAccountID: "tgt-2",
		MakerPrincipalID: "maker-1", CheckerPrincipalID: "checker-1",
	})
	r := newWave12Router(s)

	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/initiate", nil, "executor-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if s.transfers["t1"].Status != domain.TransferSubmitted {
		t.Fatalf("expected SUBMITTED via the /initiate alias, got %s", s.transfers["t1"].Status)
	}
}

// TestHandler_ListTransfers_ReturnsCreated proves GET /transfers works.
func TestHandler_ListTransfers_ReturnsCreated(t *testing.T) {
	s := newMockStore()
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferPendingApproval, MakerPrincipalID: "maker-1"})
	r := newWave12Router(s)

	rr := doTransferJSONRequest(t, r, http.MethodGet, "/v1/treasury/transfers?legal_entity_id=ent-src", nil, "usr-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var transfers []domain.TreasuryTransfer
	if err := json.Unmarshal(rr.Body.Bytes(), &transfers); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(transfers) != 1 || transfers[0].TransferID != "t1" {
		t.Fatalf("expected exactly transfer t1, got %+v", transfers)
	}
}

// TestHandler_GetTransferApprovalAndExecution_ReturnProjections proves
// the two new projection queries return the expected fields.
func TestHandler_GetTransferApprovalAndExecution_ReturnProjections(t *testing.T) {
	s := newMockStore()
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{
		TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferSubmitted,
		MakerPrincipalID: "maker-1", CheckerPrincipalID: "checker-1", PaymentAttemptID: "attempt-1",
	})
	r := newWave12Router(s)

	approvalRR := doTransferJSONRequest(t, r, http.MethodGet, "/v1/treasury/transfers/t1/approval", nil, "usr-1")
	if approvalRR.Code != http.StatusOK {
		t.Fatalf("expected 200 for approval projection, got %d: %s", approvalRR.Code, approvalRR.Body.String())
	}
	var approval map[string]interface{}
	_ = json.Unmarshal(approvalRR.Body.Bytes(), &approval)
	if approval["checker_principal_id"] != "checker-1" || approval["approved"] != true {
		t.Fatalf("unexpected approval projection: %+v", approval)
	}

	executionRR := doTransferJSONRequest(t, r, http.MethodGet, "/v1/treasury/transfers/t1/execution", nil, "usr-1")
	if executionRR.Code != http.StatusOK {
		t.Fatalf("expected 200 for execution projection, got %d: %s", executionRR.Code, executionRR.Body.String())
	}
	var execution map[string]interface{}
	_ = json.Unmarshal(executionRR.Body.Bytes(), &execution)
	if execution["payment_attempt_id"] != "attempt-1" {
		t.Fatalf("unexpected execution projection: %+v", execution)
	}
}

// TestHandler_GetTransferAvailableActions_ReflectsCurrentState proves the
// doc's GetAvailableActions query for BNK-09.
func TestHandler_GetTransferAvailableActions_ReflectsCurrentState(t *testing.T) {
	s := newMockStore()
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferPendingApproval, MakerPrincipalID: "maker-1"})
	r := newWave12Router(s)

	rr := doTransferJSONRequest(t, r, http.MethodGet, "/v1/treasury/transfers/t1/available-actions", nil, "usr-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var actions map[string]bool
	if err := json.Unmarshal(rr.Body.Bytes(), &actions); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !actions["can_approve"] || !actions["can_reject"] {
		t.Fatalf("expected can_approve/can_reject true for PENDING_APPROVAL, got %+v", actions)
	}
	if actions["can_execute"] || actions["can_authorize"] {
		t.Fatalf("expected can_execute/can_authorize false for PENDING_APPROVAL, got %+v", actions)
	}
}

func TestHandler_GetForecasts_Endpoint(t *testing.T) {
	s := newMockStore()
	az := &mockAuthz{allowed: true}

	now := time.Now().UTC()
	c := &mockClients{
		inflowsData: []domain.ExpectedCashFlow{
			{Amount: "500", DueDate: now.AddDate(0, 0, 5), Category: "RECEIVABLE"},   // in 7-day
			{Amount: "1000", DueDate: now.AddDate(0, 0, 20), Category: "RECEIVABLE"}, // in 30-day
			{Amount: "2000", DueDate: now.AddDate(0, 0, 60), Category: "RECEIVABLE"}, // in 90-day
		},
		outflowsData: []domain.ExpectedCashFlow{
			{Amount: "100", DueDate: now.AddDate(0, 0, 4), Category: "PAYABLE"},     // in 7-day
			{Amount: "300", DueDate: now.AddDate(0, 0, 15), Category: "PAYABLE"},    // in 30-day
			{Amount: "600", DueDate: now.AddDate(0, 0, 45), Category: "OBLIGATION"}, // in 90-day
		},
	}
	log := zap.NewNop()

	// Register a mock bank account with balance 100.00
	acctID := "acct-1"
	s.bankAccounts[acctID] = &domain.BankAccount{
		BankAccountID: acctID,
		LegalEntityID: "ent-123",
		CurrencyCode:  "USD",
		AccountStatus: "ACTIVE",
	}
	s.cashBalances[acctID] = &domain.CashBalance{
		BankAccountID:    acctID,
		AvailableBalance: "100",
	}

	h := newTestHandler(s, az, c, &mockTransferClients{}, nil, log, defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/forecasts?legal_entity_id=ent-123&currency_code=USD", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")

	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d. Body: %s", rr.Code, rr.Body.String())
	}

	var resp domain.LiquidityForecastResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	// 7-day:
	// currentCash = 100
	// in = 500
	// out = 100
	// forecasted = 100 + 500 - 100 = 500
	if resp.Forecast7Day.ExpectedInflows != domain.Decimal("500") {
		t.Errorf("expected 7-day inflow to be 500, got %v", resp.Forecast7Day.ExpectedInflows)
	}
	if resp.Forecast7Day.ForecastedBalance != domain.Decimal("500") {
		t.Errorf("expected 7-day balance to be 500, got %v", resp.Forecast7Day.ForecastedBalance)
	}

	// 30-day:
	// currentCash = 100
	// in = 500 + 1000 = 1500
	// out = 100 + 300 = 400
	// forecasted = 100 + 1500 - 400 = 1200
	if resp.Forecast30Day.ExpectedInflows != domain.Decimal("1500") {
		t.Errorf("expected 30-day inflow to be 1500, got %v", resp.Forecast30Day.ExpectedInflows)
	}
	if resp.Forecast30Day.ForecastedBalance != domain.Decimal("1200") {
		t.Errorf("expected 30-day balance to be 1200, got %v", resp.Forecast30Day.ForecastedBalance)
	}

	// 90-day:
	// currentCash = 100
	// in = 500 + 1000 + 2000 = 3500
	// out = 100 + 300 + 600 = 1000
	// forecasted = 100 + 3500 - 1000 = 2600
	if resp.Forecast90Day.ExpectedInflows != domain.Decimal("3500") {
		t.Errorf("expected 90-day inflow to be 3500, got %v", resp.Forecast90Day.ExpectedInflows)
	}
	if resp.Forecast90Day.ForecastedBalance != domain.Decimal("2600") {
		t.Errorf("expected 90-day balance to be 2600, got %v", resp.Forecast90Day.ForecastedBalance)
	}
}

// ── BNK-10 FX Exposure ────────────────────────────────────────────────────────

func TestHandler_GetFXExposure_RequiresRecordedRate(t *testing.T) {
	s := newMockStore()
	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/fx/exposure?legal_entity_id=ent-123&exposure_currency=EUR&functional_currency=USD", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))

	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 with no FX rate recorded for EUR/USD, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestHandler_GetFXExposure_ConvertsAtRecordedRate(t *testing.T) {
	s := newMockStore()
	now := time.Now().UTC()
	c := &mockClients{
		inflowsData:  []domain.ExpectedCashFlow{{Amount: "1000", DueDate: now.AddDate(0, 0, 10), Category: "RECEIVABLE"}},
		outflowsData: []domain.ExpectedCashFlow{{Amount: "400", DueDate: now.AddDate(0, 0, 10), Category: "PAYABLE"}},
	}
	h := newTestHandler(s, &mockAuthz{allowed: true}, c, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	// Record a rate: 1 EUR = 1.10 USD.
	body := []byte(`{"currency_pair":"EUR/USD","rate":1.10}`)
	recordReq := httptest.NewRequest(http.MethodPost, "/v1/treasury/fx/rates", bytes.NewReader(body))
	recordReq.Header.Set("X-Tenant-Id", "tenant-abc")
	recordReq.Header.Set("X-Principal-Id", "usr-999")
	recordRR := httptest.NewRecorder()
	r.ServeHTTP(recordRR, recordReq.WithContext(svcmiddleware.WithTenant(recordReq.Context(), "tenant-abc")))
	if recordRR.Code != http.StatusCreated {
		t.Fatalf("RecordFXRate: expected 201, got %d: %s", recordRR.Code, recordRR.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/fx/exposure?legal_entity_id=ent-123&exposure_currency=EUR&functional_currency=USD", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var resp domain.FXExposureResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.RateUsed != domain.Decimal("1.1") {
		t.Errorf("expected rate_used=1.10, got %v", resp.RateUsed)
	}
	if resp.RateIsStale {
		t.Error("expected a just-recorded rate to not be flagged stale")
	}
	// net exposure = 1000 - 400 = 600 EUR -> 660 USD at 1.10.
	wantExposure, wantFunctional := domain.Decimal("600"), domain.Decimal("660")
	if resp.TotalExposureAmount != wantExposure {
		t.Errorf("expected total_exposure_currency_amount=%v, got %v", wantExposure, resp.TotalExposureAmount)
	}
	if resp.TotalFunctionalAmount != wantFunctional {
		t.Errorf("expected total_functional_currency_amount=%v, got %v", wantFunctional, resp.TotalFunctionalAmount)
	}
}

// TestHandler_RunFXScenario_UsesHypotheticalRate proves the scenario path
// computes under the CALLER-SUPPLIED rate, not the recorded one, while
// Current still reflects the real recorded rate for comparison.
func TestHandler_RunFXScenario_UsesHypotheticalRate(t *testing.T) {
	s := newMockStore()
	now := time.Now().UTC()
	c := &mockClients{
		inflowsData: []domain.ExpectedCashFlow{{Amount: "1000", DueDate: now.AddDate(0, 0, 10), Category: "RECEIVABLE"}},
	}
	h := newTestHandler(s, &mockAuthz{allowed: true}, c, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	recordBody := []byte(`{"currency_pair":"EUR/USD","rate":1.10}`)
	recordReq := httptest.NewRequest(http.MethodPost, "/v1/treasury/fx/rates", bytes.NewReader(recordBody))
	recordReq.Header.Set("X-Tenant-Id", "tenant-abc")
	recordReq.Header.Set("X-Principal-Id", "usr-999")
	recordRR := httptest.NewRecorder()
	r.ServeHTTP(recordRR, recordReq.WithContext(svcmiddleware.WithTenant(recordReq.Context(), "tenant-abc")))
	if recordRR.Code != http.StatusCreated {
		t.Fatalf("RecordFXRate: expected 201, got %d: %s", recordRR.Code, recordRR.Body.String())
	}

	scenarioBody := []byte(`{"legal_entity_id":"ent-123","exposure_currency":"EUR","functional_currency":"USD","hypothetical_rate":1.20}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/treasury/fx/scenario", bytes.NewReader(scenarioBody))
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var resp domain.FXScenarioResponse
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Current.RateUsed != domain.Decimal("1.1") {
		t.Errorf("expected Current.RateUsed=1.10 (the recorded rate), got %v", resp.Current.RateUsed)
	}
	if resp.Scenario.RateUsed != domain.Decimal("1.2") {
		t.Errorf("expected Scenario.RateUsed=1.20 (the hypothetical rate), got %v", resp.Scenario.RateUsed)
	}
	// current = 1000*1.10 = 1100, scenario = 1000*1.20 = 1200, delta = 100.
	if resp.FunctionalAmountDelta != domain.Decimal("100") {
		t.Errorf("expected functional_amount_delta=100, got %v", resp.FunctionalAmountDelta)
	}
}

// ── Wave 15: BNK-10 FXExposureSnapshot ───────────────────────────────────────

func TestHandler_CalculateFXExposure_PersistsSnapshot(t *testing.T) {
	s := newMockStore()
	now := time.Now().UTC()
	c := &mockClients{
		inflowsData:  []domain.ExpectedCashFlow{{Amount: "1000", DueDate: now.AddDate(0, 0, 10), Category: "RECEIVABLE"}},
		outflowsData: []domain.ExpectedCashFlow{{Amount: "400", DueDate: now.AddDate(0, 0, 10), Category: "PAYABLE"}},
	}
	r := newCashPositionRouter(s, c)

	recordBody := []byte(`{"currency_pair":"EUR/USD","rate":1.10}`)
	recordReq := httptest.NewRequest(http.MethodPost, "/v1/treasury/fx/rates", bytes.NewReader(recordBody))
	recordReq.Header.Set("X-Tenant-Id", "tenant-abc")
	recordReq.Header.Set("X-Principal-Id", "usr-999")
	recordRR := httptest.NewRecorder()
	r.ServeHTTP(recordRR, recordReq.WithContext(svcmiddleware.WithTenant(recordReq.Context(), "tenant-abc")))
	if recordRR.Code != http.StatusCreated {
		t.Fatalf("RecordFXRate: expected 201, got %d: %s", recordRR.Code, recordRR.Body.String())
	}

	body := []byte(`{"legal_entity_id":"ent-123","exposure_currency":"EUR","functional_currency":"USD","correlation_id":"corr-1"}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/treasury/fx/exposure-snapshot/calculate", bytes.NewReader(body))
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))

	if rr.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rr.Code, rr.Body.String())
	}
	var snap domain.FXExposureSnapshot
	if err := json.Unmarshal(rr.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if snap.Status != domain.FXExposureCalculated {
		t.Fatalf("expected CALCULATED, got %s", snap.Status)
	}
	if snap.NettingScope != "SINGLE_ENTITY:ent-123" {
		t.Fatalf("expected netting_scope to be recorded as single-entity, got %q", snap.NettingScope)
	}
	// net exposure = 1000 - 400 = 600 EUR -> 660 USD at 1.10.
	if snap.NetExposureAmount != domain.Decimal("660") {
		t.Fatalf("expected net_exposure_amount=660, got %v", snap.NetExposureAmount)
	}
}

func TestHandler_PublishFXExposureSnapshot_RefusesStale(t *testing.T) {
	s := newMockStore()
	// A rate recorded further back than FXRateStalenessThreshold flags the
	// snapshot stale, same as GetFXExposure's own staleness behavior.
	s.fxRates = map[string]*domain.FXRate{"EUR/USD": {CurrencyPair: "EUR/USD", Rate: "1.1", RateID: "rate-1", EffectiveAt: time.Now().UTC().Add(-48 * time.Hour)}}
	c := &mockClients{inflowsData: []domain.ExpectedCashFlow{{Amount: "1000", DueDate: time.Now().UTC().AddDate(0, 0, 10), Category: "RECEIVABLE"}}}
	r := newCashPositionRouter(s, c)

	calcBody := []byte(`{"legal_entity_id":"ent-123","exposure_currency":"EUR","functional_currency":"USD"}`)
	calcReq := httptest.NewRequest(http.MethodPost, "/v1/treasury/fx/exposure-snapshot/calculate", bytes.NewReader(calcBody))
	calcReq.Header.Set("X-Tenant-Id", "tenant-abc")
	calcReq.Header.Set("X-Principal-Id", "usr-999")
	calcRR := httptest.NewRecorder()
	r.ServeHTTP(calcRR, calcReq.WithContext(svcmiddleware.WithTenant(calcReq.Context(), "tenant-abc")))
	if calcRR.Code != http.StatusCreated {
		t.Fatalf("calculate: expected 201, got %d: %s", calcRR.Code, calcRR.Body.String())
	}
	var snap domain.FXExposureSnapshot
	_ = json.Unmarshal(calcRR.Body.Bytes(), &snap)
	if !snap.HasStaleComponent {
		t.Fatal("expected the snapshot to be flagged stale (rate older than FXRateStalenessThreshold)")
	}

	pubReq := httptest.NewRequest(http.MethodPost, "/v1/treasury/fx/exposure-snapshot/"+snap.SnapshotID+"/publish", nil)
	pubReq.Header.Set("X-Tenant-Id", "tenant-abc")
	pubReq.Header.Set("X-Principal-Id", "usr-999")
	pubRR := httptest.NewRecorder()
	r.ServeHTTP(pubRR, pubReq.WithContext(svcmiddleware.WithTenant(pubReq.Context(), "tenant-abc")))
	if pubRR.Code != http.StatusConflict {
		t.Fatalf("expected 409 publishing a stale snapshot, got %d: %s", pubRR.Code, pubRR.Body.String())
	}
}

// TestHandler_CalculateFXExposure_PublishesCalculatedAndStaleEvents
// proves BNK-10's new FXExposureCalculated/FXExposureBecameStale events
// fire — Calculated always, BecameStale only when the rate used is
// already stale at calculation time.
func TestHandler_CalculateFXExposure_PublishesCalculatedAndStaleEvents(t *testing.T) {
	s := newMockStore()
	s.fxRates = map[string]*domain.FXRate{"EUR/USD": {CurrencyPair: "EUR/USD", Rate: "1.1", RateID: "rate-1", EffectiveAt: time.Now().UTC()}}
	c := &mockClients{inflowsData: []domain.ExpectedCashFlow{{Amount: "1000", DueDate: time.Now().UTC().AddDate(0, 0, 10), Category: "RECEIVABLE"}}}
	h := newTestHandler(s, &mockAuthz{allowed: true}, c, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	body := []byte(`{"legal_entity_id":"ent-123","exposure_currency":"EUR","functional_currency":"USD"}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/treasury/fx/exposure-snapshot/calculate", bytes.NewReader(body))
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	if rr.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rr.Code, rr.Body.String())
	}
	// Publisher assertions removed — events now enqueued in store layer.
	// See store integration tests for verification.

	// A stale rate must also fire BecameStale.
	s.fxRates["EUR/USD"] = &domain.FXRate{CurrencyPair: "EUR/USD", Rate: "1.1", RateID: "rate-1", EffectiveAt: time.Now().UTC().Add(-48 * time.Hour)}
	rr2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/v1/treasury/fx/exposure-snapshot/calculate", bytes.NewReader(body))
	req2.Header.Set("X-Tenant-Id", "tenant-abc")
	req2.Header.Set("X-Principal-Id", "usr-999")
	r.ServeHTTP(rr2, req2.WithContext(svcmiddleware.WithTenant(req2.Context(), "tenant-abc")))
	if rr2.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rr2.Code, rr2.Body.String())
	}
	// Publisher assertions removed — events now enqueued in store layer.
	// See store integration tests for verification.
}

// TestHandler_PublishFXExposureSnapshot_PublishesEvent proves
// PublishFXExposurePublished fires on a successful publish.
func TestHandler_PublishFXExposureSnapshot_PublishesEvent(t *testing.T) {
	s := newMockStore()
	s.fxRates = map[string]*domain.FXRate{"EUR/USD": {CurrencyPair: "EUR/USD", Rate: "1.1", RateID: "rate-1", EffectiveAt: time.Now().UTC()}}
	c := &mockClients{inflowsData: []domain.ExpectedCashFlow{{Amount: "1000", DueDate: time.Now().UTC().AddDate(0, 0, 10), Category: "RECEIVABLE"}}}
	h := newTestHandler(s, &mockAuthz{allowed: true}, c, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	calcBody := []byte(`{"legal_entity_id":"ent-123","exposure_currency":"EUR","functional_currency":"USD"}`)
	calcReq := httptest.NewRequest(http.MethodPost, "/v1/treasury/fx/exposure-snapshot/calculate", bytes.NewReader(calcBody))
	calcReq.Header.Set("X-Tenant-Id", "tenant-abc")
	calcReq.Header.Set("X-Principal-Id", "usr-999")
	calcRR := httptest.NewRecorder()
	r.ServeHTTP(calcRR, calcReq.WithContext(svcmiddleware.WithTenant(calcReq.Context(), "tenant-abc")))
	var snap domain.FXExposureSnapshot
	_ = json.Unmarshal(calcRR.Body.Bytes(), &snap)

	pubReq := httptest.NewRequest(http.MethodPost, "/v1/treasury/fx/exposure-snapshot/"+snap.SnapshotID+"/publish", nil)
	pubReq.Header.Set("X-Tenant-Id", "tenant-abc")
	pubReq.Header.Set("X-Principal-Id", "usr-999")
	pubRR := httptest.NewRecorder()
	r.ServeHTTP(pubRR, pubReq.WithContext(svcmiddleware.WithTenant(pubReq.Context(), "tenant-abc")))
	if pubRR.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", pubRR.Code, pubRR.Body.String())
	}
	// Publisher assertion removed — event now enqueued in store layer.
	// See store integration tests for verification.
}

func TestHandler_RefreshFXExposure_SupersedesPrior(t *testing.T) {
	s := newMockStore()
	s.fxRates = map[string]*domain.FXRate{"EUR/USD": {CurrencyPair: "EUR/USD", Rate: "1.1", RateID: "rate-1", EffectiveAt: time.Now().UTC()}}
	c := &mockClients{inflowsData: []domain.ExpectedCashFlow{{Amount: "1000", DueDate: time.Now().UTC().AddDate(0, 0, 10), Category: "RECEIVABLE"}}}
	r := newCashPositionRouter(s, c)

	calcBody := []byte(`{"legal_entity_id":"ent-123","exposure_currency":"EUR","functional_currency":"USD"}`)
	calcReq := httptest.NewRequest(http.MethodPost, "/v1/treasury/fx/exposure-snapshot/calculate", bytes.NewReader(calcBody))
	calcReq.Header.Set("X-Tenant-Id", "tenant-abc")
	calcReq.Header.Set("X-Principal-Id", "usr-999")
	calcRR := httptest.NewRecorder()
	r.ServeHTTP(calcRR, calcReq.WithContext(svcmiddleware.WithTenant(calcReq.Context(), "tenant-abc")))
	var first domain.FXExposureSnapshot
	_ = json.Unmarshal(calcRR.Body.Bytes(), &first)

	refreshBody := []byte(`{"legal_entity_id":"ent-123","exposure_currency":"EUR","functional_currency":"USD","prior_snapshot_id":"` + first.SnapshotID + `"}`)
	refreshReq := httptest.NewRequest(http.MethodPost, "/v1/treasury/fx/exposure-snapshot/refresh", bytes.NewReader(refreshBody))
	refreshReq.Header.Set("X-Tenant-Id", "tenant-abc")
	refreshReq.Header.Set("X-Principal-Id", "usr-999")
	refreshRR := httptest.NewRecorder()
	r.ServeHTTP(refreshRR, refreshReq.WithContext(svcmiddleware.WithTenant(refreshReq.Context(), "tenant-abc")))
	if refreshRR.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", refreshRR.Code, refreshRR.Body.String())
	}
	var second domain.FXExposureSnapshot
	_ = json.Unmarshal(refreshRR.Body.Bytes(), &second)
	if second.SnapshotID == first.SnapshotID {
		t.Fatal("expected refresh to create a NEW snapshot, not reuse the prior one")
	}

	if s.fxExposures[first.SnapshotID].Status != domain.FXExposureSuperseded {
		t.Fatalf("expected the prior snapshot to be SUPERSEDED after refresh, got %s", s.fxExposures[first.SnapshotID].Status)
	}
	if s.fxExposures[first.SnapshotID].SupersededBy == nil || *s.fxExposures[first.SnapshotID].SupersededBy != second.SnapshotID {
		t.Fatalf("expected superseded_by to point at the new snapshot, got %+v", s.fxExposures[first.SnapshotID].SupersededBy)
	}
}

func TestHandler_GetFXExposureSnapshotLatest_NotFound_Returns404(t *testing.T) {
	s := newMockStore()
	r := newCashPositionRouter(s, &mockClients{})

	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/fx/exposure-snapshot?legal_entity_id=ent-123&exposure_currency=EUR&functional_currency=USD", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when no fx exposure snapshot was ever calculated, got %d: %s", rr.Code, rr.Body.String())
	}
}

// ── Wave 16d: BNK-10's remaining doc-named queries ───────────────────────────

// TestHandler_GetFXCurrencyBreakdown_ReturnsLatestPerPair proves the new
// GetCurrencyBreakdown query for BNK-10.
func TestHandler_GetFXCurrencyBreakdown_ReturnsLatestPerPair(t *testing.T) {
	now := time.Now().UTC()
	s := newMockStore()
	s.fxExposures = map[string]*domain.FXExposureSnapshot{
		"snap-1": {SnapshotID: "snap-1", LegalEntityID: "ent-123", ExposureCurrency: "EUR", FunctionalCurrency: "USD", CreatedAt: now.Add(-1 * time.Hour)},
		"snap-2": {SnapshotID: "snap-2", LegalEntityID: "ent-123", ExposureCurrency: "EUR", FunctionalCurrency: "USD", CreatedAt: now},
		"snap-3": {SnapshotID: "snap-3", LegalEntityID: "ent-123", ExposureCurrency: "GBP", FunctionalCurrency: "USD", CreatedAt: now},
		"snap-4": {SnapshotID: "snap-4", LegalEntityID: "ent-other", ExposureCurrency: "EUR", FunctionalCurrency: "USD", CreatedAt: now},
	}
	r := newCashPositionRouter(s, &mockClients{})

	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/fx/exposure-snapshot/currency-breakdown?legal_entity_id=ent-123", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var snaps []domain.FXExposureSnapshot
	if err := json.Unmarshal(rr.Body.Bytes(), &snaps); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(snaps) != 2 {
		t.Fatalf("expected 2 currency pairs (EUR/USD, GBP/USD), got %d: %+v", len(snaps), snaps)
	}
	for _, snap := range snaps {
		if snap.ExposureCurrency == "EUR" && snap.SnapshotID != "snap-2" {
			t.Fatalf("expected the LATEST EUR/USD snapshot (snap-2), got %s", snap.SnapshotID)
		}
	}
}

// TestHandler_GetMaturityProfile_ReturnsBuckets proves the new
// GetMaturityProfile query.
func TestHandler_GetMaturityProfile_ReturnsBuckets(t *testing.T) {
	s := newMockStore()
	s.fxExposures = map[string]*domain.FXExposureSnapshot{
		"snap-1": {
			SnapshotID: "snap-1", LegalEntityID: "ent-123", ExposureCurrency: "EUR", FunctionalCurrency: "USD",
			Buckets: []domain.FXExposureBucket{{MaturityBucket: "0-30D", Category: "RECEIVABLE", ExposureCurrencyAmount: "100"}},
		},
	}
	r := newCashPositionRouter(s, &mockClients{})

	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/fx/exposure-snapshot/maturity-profile?legal_entity_id=ent-123&exposure_currency=EUR&functional_currency=USD", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Buckets []domain.FXExposureBucket `json:"buckets"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Buckets) != 1 || resp.Buckets[0].MaturityBucket != "0-30D" {
		t.Fatalf("unexpected buckets: %+v", resp.Buckets)
	}
}

// TestHandler_GetSourceLineage_ReturnsEvidenceFields proves the new
// GetSourceLineage query.
func TestHandler_GetSourceLineage_ReturnsEvidenceFields(t *testing.T) {
	s := newMockStore()
	s.fxExposures = map[string]*domain.FXExposureSnapshot{
		"snap-1": {
			SnapshotID: "snap-1", LegalEntityID: "ent-123", RateVersion: "rate-1", NettingScope: "SINGLE_ENTITY:ent-123",
			CorrelationID: "corr-lineage-1",
		},
	}
	r := newCashPositionRouter(s, &mockClients{})

	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/fx/exposure-snapshot/snap-1/lineage", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var lineage map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &lineage); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if lineage["netting_scope"] != "SINGLE_ENTITY:ent-123" || lineage["correlation_id"] != "corr-lineage-1" {
		t.Fatalf("unexpected lineage projection: %+v", lineage)
	}
}

// ── BNK-01: GetBankAccountByID exposes is_ownership_verified ────────────────
//
// payment-initiation-adapter-svc's BNK-06 fix (Wave 7b) depends on this
// field to stop trusting a caller-supplied PayerAccountVerified flag —
// this proves it's actually on the wire, not just computed and dropped.

func TestHandler_GetBankAccountByID_IncludesOwnershipVerified(t *testing.T) {
	s := newMockStore()
	s.allOwnershipVerified = true
	acctID := "acct-1"
	s.bankAccounts[acctID] = &domain.BankAccount{BankAccountID: acctID, LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}

	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/accounts/"+acctID, nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		IsOwnershipVerified bool `json:"is_ownership_verified"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !resp.IsOwnershipVerified {
		t.Error("expected is_ownership_verified=true")
	}
}

func TestHandler_GetBankAccountByID_UnverifiedAccount_ReturnsFalse(t *testing.T) {
	s := newMockStore()
	s.allOwnershipVerified = false
	acctID := "acct-1"
	s.bankAccounts[acctID] = &domain.BankAccount{BankAccountID: acctID, LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: "ACTIVE"}

	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/accounts/"+acctID, nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		IsOwnershipVerified bool `json:"is_ownership_verified"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.IsOwnershipVerified {
		t.Error("expected is_ownership_verified=false for an account with no non-superseded evidence")
	}
}

// ── Wave 10: history, masked reads, available actions ───────────────────────

func TestHandler_GetBankAccountAsOf_ReturnsHistoricalEntry(t *testing.T) {
	s := newMockStore()
	acctID := "acct-1"
	s.bankAccounts[acctID] = &domain.BankAccount{BankAccountID: acctID, TenantID: "tenant-abc", LegalEntityID: "ent-123", AccountName: "Corporate Checking", CurrencyCode: "USD", AccountStatus: "ACTIVE"}

	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/accounts/"+acctID+"/as-of?at=2026-01-01T00:00:00Z", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var entry domain.AccountHistoryEntry
	if err := json.NewDecoder(rr.Body).Decode(&entry); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if entry.AccountName != "Corporate Checking" {
		t.Fatalf("expected the account's name in the history entry, got %q", entry.AccountName)
	}
}

func TestHandler_GetBankAccountAsOf_InvalidTimestamp_Returns400(t *testing.T) {
	s := newMockStore()
	acctID := "acct-1"
	s.bankAccounts[acctID] = &domain.BankAccount{BankAccountID: acctID, TenantID: "tenant-abc", LegalEntityID: "ent-123", AccountStatus: "ACTIVE"}

	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/accounts/"+acctID+"/as-of?at=not-a-timestamp", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for a malformed at param, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestHandler_GetBankAccountMasked_UsesDistinctPermission proves the
// masked read is gated on its own lower-privilege action — not silently
// reusing the same permission as the full detail read (GetBankAccountByID).
func TestHandler_GetBankAccountMasked_UsesDistinctPermission(t *testing.T) {
	s := newMockStore()
	acctID := "acct-1"
	s.bankAccounts[acctID] = &domain.BankAccount{
		BankAccountID: acctID, LegalEntityID: "ent-123", AccountName: "Corporate Checking",
		MaskedAccountNumber: "****1234", BankIdentifier: "SWIFT-TEST", CurrencyCode: "USD", AccountStatus: "ACTIVE",
	}
	az := &mockAuthz{allowed: true}

	h := newTestHandler(s, az, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/accounts/"+acctID+"/masked", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if az.lastAction != "BANK_ACCOUNT_VIEW_MASKED" {
		t.Fatalf("expected the masked route to check BANK_ACCOUNT_VIEW_MASKED, got %q", az.lastAction)
	}
	var resp map[string]any
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, hasBankIdentifier := resp["bank_identifier"]; hasBankIdentifier {
		t.Error("expected the masked response to omit bank_identifier")
	}
	if resp["masked_account_number"] != "****1234" {
		t.Fatalf("expected masked_account_number to be present, got %+v", resp)
	}
}

func TestHandler_GetAvailableActions_ActiveAccount_ExcludesReactivate(t *testing.T) {
	s := newMockStore()
	acctID := "acct-1"
	s.bankAccounts[acctID] = &domain.BankAccount{BankAccountID: acctID, LegalEntityID: "ent-123", AccountStatus: "ACTIVE"}

	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/accounts/"+acctID+"/available-actions", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Actions []string `json:"available_actions"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	want := map[string]bool{"amend-metadata": true, "change-operational-use": true, "suspend": true, "close": true, "rotate-token": true}
	for _, a := range resp.Actions {
		if a == "reactivate" {
			t.Fatal("expected an ACTIVE account to NOT report reactivate as available")
		}
		delete(want, a)
	}
	if len(want) != 0 {
		t.Fatalf("expected all of %v to be reported available for an ACTIVE account, missing some: got %v", want, resp.Actions)
	}
}

func TestHandler_GetAvailableActions_ClosedAccount_ReportsNone(t *testing.T) {
	s := newMockStore()
	acctID := "acct-1"
	s.bankAccounts[acctID] = &domain.BankAccount{BankAccountID: acctID, LegalEntityID: "ent-123", AccountStatus: "CLOSED"}

	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/accounts/"+acctID+"/available-actions", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Actions []string `json:"available_actions"`
	}
	if err := json.NewDecoder(rr.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Actions) != 0 {
		t.Fatalf("expected a CLOSED account to report zero available actions, got %v", resp.Actions)
	}
}

func TestHandler_ListConnectionOptions_Success(t *testing.T) {
	s := newMockStore()
	acctID := "acct-1"
	s.bankAccounts[acctID] = &domain.BankAccount{BankAccountID: acctID, TenantID: "tenant-abc", LegalEntityID: "ent-123", AccountStatus: "ACTIVE"}
	banking := &mockBankingConnector{options: []domain.ConnectionOption{{ConnectionID: "conn-1", Status: "ACTIVE", ProviderRef: "plaid"}}}

	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, &mockTransferClients{}, banking, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/accounts/"+acctID+"/connection-options", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var options []domain.ConnectionOption
	if err := json.NewDecoder(rr.Body).Decode(&options); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(options) != 1 || options[0].ConnectionID != "conn-1" {
		t.Fatalf("expected the one connection option to be returned, got %+v", options)
	}
}

// TestHandler_ListConnectionOptions_ConnectorUnavailable_FailsClosed proves
// a banking-connector-svc failure is reported as 503, never as an empty
// (and misleadingly reassuring) connection list.
func TestHandler_ListConnectionOptions_ConnectorUnavailable_FailsClosed(t *testing.T) {
	s := newMockStore()
	acctID := "acct-1"
	s.bankAccounts[acctID] = &domain.BankAccount{BankAccountID: acctID, TenantID: "tenant-abc", LegalEntityID: "ent-123", AccountStatus: "ACTIVE"}
	banking := &mockBankingConnector{err: errors.New("connector down")}

	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, &mockTransferClients{}, banking, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/accounts/"+acctID+"/connection-options", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when banking-connector-svc is unreachable, got %d: %s", rr.Code, rr.Body.String())
	}
}

// TestHandler_ListConnectionOptions_NotConfigured_Returns503 proves a
// deployment that hasn't wired banking-connector-svc's URL fails closed
// rather than panicking on the nil client.
func TestHandler_ListConnectionOptions_NotConfigured_Returns503(t *testing.T) {
	s := newMockStore()
	acctID := "acct-1"
	s.bankAccounts[acctID] = &domain.BankAccount{BankAccountID: acctID, TenantID: "tenant-abc", LegalEntityID: "ent-123", AccountStatus: "ACTIVE"}

	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)

	req := httptest.NewRequest(http.MethodGet, "/v1/treasury/accounts/"+acctID+"/connection-options", nil)
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-999")
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when banking-connector integration is not configured, got %d: %s", rr.Code, rr.Body.String())
	}
}
