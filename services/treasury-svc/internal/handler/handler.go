package handler

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
	"zoiko.io/treasury-svc/internal/problem"
	"zoiko.io/treasury-svc/internal/tokenization"
)

// Store defines persistence contract for treasury service.
type Store interface {
	CreateBankAccount(ctx context.Context, acct *domain.BankAccount) (created bool, err error)
	GetBankAccount(ctx context.Context, bankAccountID string) (*domain.BankAccount, error)
	ListBankAccounts(ctx context.Context, legalEntityID string) ([]domain.BankAccount, error)
	CreateCashBalance(ctx context.Context, bal *domain.CashBalance) error
	GetLatestCashBalance(ctx context.Context, bankAccountID string) (*domain.CashBalance, error)
	GetLatestCashBalances(ctx context.Context, bankAccountIDs []string) (map[string]*domain.CashBalance, error)
	SetLiquidityThreshold(ctx context.Context, threshold *domain.LiquidityThreshold) error
	GetLiquidityThreshold(ctx context.Context, legalEntityID, currencyCode string) (*domain.LiquidityThreshold, error)

	// BNK-09 — see internal/store/bnk09_store.go's own doc comments. The
	// old ExecuteTransfer (two internal cash_balances rows, no external
	// consequence) is removed and replaced wholesale by this real
	// maker-checker flow.
	CreateTreasuryTransfer(ctx context.Context, p domain.CreateTreasuryTransferParams) (*domain.TreasuryTransfer, bool, error)
	GetTreasuryTransfer(ctx context.Context, tenantID, transferID string) (*domain.TreasuryTransfer, error)
	ListTransfers(ctx context.Context, p domain.ListTransfersParams) ([]domain.TreasuryTransfer, error)
	ApproveTreasuryTransfer(ctx context.Context, p domain.ApproveTreasuryTransferParams) (*domain.TreasuryTransfer, error)
	AuthorizeTreasuryTransfer(ctx context.Context, p domain.AuthorizeTreasuryTransferParams) (*domain.TreasuryTransfer, error)
	RejectTreasuryTransfer(ctx context.Context, p domain.RejectTreasuryTransferParams) (*domain.TreasuryTransfer, error)
	MarkTransferSubmitted(ctx context.Context, tenantID, transferID, paymentAttemptID, actorPrincipalID string, rail domain.RailCalendarEvidence) (*domain.TreasuryTransfer, error)
	MarkTransferLedgerPosted(ctx context.Context, tenantID, transferID, sourceJournalID, actorPrincipalID string) (*domain.TreasuryTransfer, error)
	MarkTransferIntercompanyPaired(ctx context.Context, tenantID, transferID, intercompanyEntryID, actorPrincipalID string) (*domain.TreasuryTransfer, error)
	CompleteSettledTransfer(ctx context.Context, tenantID, transferID string) (*domain.TreasuryTransfer, error)
	AmendTreasuryTransfer(ctx context.Context, p domain.AmendTreasuryTransferParams) (*domain.TreasuryTransfer, error)
	SubmitTransferForApproval(ctx context.Context, p domain.SubmitTransferForApprovalParams) (*domain.TreasuryTransfer, error)
	CancelBeforeSubmission(ctx context.Context, p domain.CancelBeforeSubmissionParams) (*domain.TreasuryTransfer, error)
	MarkTransferReturned(ctx context.Context, p domain.MarkTransferReturnedParams) (*domain.TreasuryTransfer, error)
	// ZS-FIN-CTO-003 Q1: the transfer type register.
	ProposeTypeEnablement(ctx context.Context, p domain.ProposeTypeEnablementParams) (*domain.TransferTypeEnablement, bool, error)
	DecideTypeEnablement(ctx context.Context, p domain.DecideTypeEnablementParams) (*domain.TransferTypeEnablement, error)
	RevokeTypeEnablement(ctx context.Context, p domain.RevokeTypeEnablementParams) (*domain.TransferTypeEnablement, error)
	GetTypeEnablement(ctx context.Context, tenantID, id string) (*domain.TransferTypeEnablement, error)
	ListTypeEnablements(ctx context.Context, tenantID, legalEntityID string) ([]domain.TransferTypeEnablement, error)
	TransferTypeEnablementsActive(ctx context.Context, tenantID string, ids ...string) (bool, error)
	// ZS-FIN-CTO-003 Q5-Q7: the fee policy register.
	ProposeFeePolicy(ctx context.Context, p domain.ProposeFeePolicyParams) (*domain.FeePolicy, bool, error)
	DecideFeePolicy(ctx context.Context, p domain.DecideFeePolicyParams) (*domain.FeePolicy, error)
	RevokeFeePolicy(ctx context.Context, p domain.RevokeFeePolicyParams) (*domain.FeePolicy, error)
	GetFeePolicy(ctx context.Context, tenantID, id string) (*domain.FeePolicy, error)
	ListFeePolicies(ctx context.Context, tenantID, legalEntityID string) ([]domain.FeePolicy, error)
	TransferFeePolicyValid(ctx context.Context, tenantID, policyID string, now time.Time) (bool, error)
	// TR-05e (T10): a COMPLETED transfer's linked returns.
	ListTransferReturns(ctx context.Context, tenantID, transferID string) (*domain.TransferReturns, error)
	RecordReturnEvidence(ctx context.Context, p domain.RecordReturnEvidenceParams) (*domain.TransferReturn, error)
	VerifyTransferReturn(ctx context.Context, p domain.VerifyReturnParams) (*domain.TransferReturn, error)
	DisputeTransferReturn(ctx context.Context, p domain.DisputeReturnParams) (*domain.TransferReturn, error)
	ResolveTreasuryTransfer(ctx context.Context, p domain.ResolveTreasuryTransferParams) (*domain.TreasuryTransfer, error)
	CheckTransferLiquidity(ctx context.Context, tenantID, transferID string) error
	// VerifyTransferSubject (TR-15) reports domain.ErrTransferHashMismatch
	// when a transfer's protected fields no longer hash to what was stored.
	VerifyTransferSubject(t *domain.TreasuryTransfer) error

	// BNK-10 — see internal/store/bnk10_store.go's own doc comments.
	RecordFXRate(ctx context.Context, p domain.RecordFXRateParams) (*domain.FXRate, error)
	GetLatestFXRate(ctx context.Context, tenantID, currencyPair string) (*domain.FXRate, error)
	CreateFXExposureSnapshot(ctx context.Context, p domain.CalculateFXExposureParams, calc domain.FXExposureCalculation) (*domain.FXExposureSnapshot, error)
	RefreshFXExposureSnapshot(ctx context.Context, p domain.RefreshFXExposureParams, calc domain.FXExposureCalculation) (*domain.FXExposureSnapshot, error)
	GetFXExposureSnapshot(ctx context.Context, tenantID, snapshotID string) (*domain.FXExposureSnapshot, error)
	GetLatestFXExposure(ctx context.Context, tenantID, legalEntityID, exposureCurrency, functionalCurrency string) (*domain.FXExposureSnapshot, error)
	GetFXExposureAsOf(ctx context.Context, tenantID, legalEntityID, exposureCurrency, functionalCurrency string, asOf time.Time) (*domain.FXExposureSnapshot, error)
	PublishFXExposureSnapshot(ctx context.Context, p domain.PublishFXExposureParams) (*domain.FXExposureSnapshot, error)
	SupersedeFXExposureSnapshot(ctx context.Context, p domain.SupersedeFXExposureParams) (*domain.FXExposureSnapshot, error)
	ListFXCurrencyBreakdown(ctx context.Context, tenantID, legalEntityID string) ([]domain.FXExposureSnapshot, error)

	// BNK-08 — see internal/store/bnk08_store.go's own doc comments.
	CreateCashPositionSnapshot(ctx context.Context, p domain.CalculateCashPositionParams, calc domain.CashPositionCalculation) (*domain.CashPositionSnapshot, error)
	RefreshCashPositionSnapshot(ctx context.Context, p domain.RefreshCashPositionParams, calc domain.CashPositionCalculation) (*domain.CashPositionSnapshot, error)
	RecalculateCashPosition(ctx context.Context, p domain.CalculateCashPositionParams, calc domain.CashPositionCalculation) (*domain.CashPositionSnapshot, error) // TR-19
	GetCashPositionSnapshot(ctx context.Context, tenantID, snapshotID string) (*domain.CashPositionSnapshot, error)
	GetLatestCashPosition(ctx context.Context, tenantID, legalEntityID, reportingCurrency string) (*domain.CashPositionSnapshot, error)
	GetCashPositionAsOf(ctx context.Context, tenantID, legalEntityID, reportingCurrency string, asOf time.Time) (*domain.CashPositionSnapshot, error)
	ListCurrencyBreakdown(ctx context.Context, tenantID, legalEntityID string) ([]domain.CashPositionSnapshot, error)
	PublishCashPositionSnapshot(ctx context.Context, p domain.PublishCashPositionParams) (*domain.CashPositionSnapshot, error)
	SupersedeCashPositionSnapshot(ctx context.Context, p domain.SupersedeCashPositionParams) (*domain.CashPositionSnapshot, error)

	// BNK-01 — see internal/store/bnk01_store.go's own doc comments.
	VerifyBankAccountOwnership(ctx context.Context, p domain.VerifyOwnershipParams) (*domain.OwnershipEvidence, error)
	ListOwnershipEvidence(ctx context.Context, tenantID, bankAccountID string) ([]domain.OwnershipEvidence, error)
	IsOwnershipVerified(ctx context.Context, tenantID, bankAccountID string) (bool, error)
	AmendBankAccountMetadata(ctx context.Context, p domain.AmendBankAccountMetadataParams) (*domain.BankAccount, error)
	ChangeOperationalUse(ctx context.Context, p domain.ChangeOperationalUseParams) (*domain.BankAccount, error)
	SuspendBankAccount(ctx context.Context, p domain.SuspendAccountParams) (*domain.BankAccount, error)
	ReactivateBankAccount(ctx context.Context, p domain.ReactivateAccountParams) (*domain.BankAccount, error)
	CloseBankAccount(ctx context.Context, p domain.CloseAccountParams) (*domain.BankAccount, error)
	RotateAccountIdentifierToken(ctx context.Context, p domain.RotateAccountTokenParams) (*domain.BankAccount, error)
	// RecordBankAccountSensitiveRead records one real account number revealed (TR-14).
	RecordBankAccountSensitiveRead(ctx context.Context, e domain.SensitiveReadEvidence) error
	GetBankAccountAsOf(ctx context.Context, tenantID, bankAccountID string, asOf time.Time) (*domain.AccountHistoryEntry, error)

	// TR-09 restricted cash — see internal/store/restriction_store.go.
	ProposeRestriction(ctx context.Context, p domain.ProposeRestrictionParams) (*domain.RestrictionRequest, bool, error)
	DecideRestriction(ctx context.Context, p domain.DecideRestrictionParams) (*domain.RestrictionRequest, error)
	GetAccountRestrictions(ctx context.Context, tenantID, bankAccountID string, at time.Time) (*domain.AccountRestrictions, error)
	GetEntityRestrictions(ctx context.Context, tenantID, legalEntityID, currencyCode string, at time.Time) (domain.EntityRestrictions, error)

	// ZS-CONTROL-001 control populations — see internal/store/control_population.go.
	QueryFXRateObservations(ctx context.Context, tenantID string, q domain.FXRateObservationsQuery) (*domain.ControlPopulationPage, error)
	QueryBankAccountOwnership(ctx context.Context, tenantID string, q domain.BankAccountOwnershipQuery) (*domain.ControlPopulationPage, error)
}

// AuthZClient defines authorization plane contract.
type AuthZClient interface {
	CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error
}

// Clients defines third-party internal integration interfaces.
type Clients interface {
	GetPendingAPCommitments(ctx context.Context, tenantID, legalEntityID, currencyCode string) (domain.Decimal, error)
	GetOutstandingObligations(ctx context.Context, tenantID, legalEntityID, currencyCode string) (domain.Decimal, domain.Decimal, error)
	GetForecastedInflows(ctx context.Context, tenantID, legalEntityID, currencyCode string) (domain.Decimal, error)
	GetLiquidityForecastData(ctx context.Context, tenantID, legalEntityID, currencyCode string) ([]domain.ExpectedCashFlow, []domain.ExpectedCashFlow, error)
	// GetFXExposureFlows is the receivables and payables an FX exposure counts (TR-17b1: not obligations).
	GetFXExposureFlows(ctx context.Context, tenantID, legalEntityID, currencyCode string) ([]domain.ExpectedCashFlow, []domain.ExpectedCashFlow, error)
}

// TransferClients defines BNK-09's outbound calls to
// payment-initiation-adapter-svc, general-ledger-svc and
// intercompany-accounting-svc — see internal/clients/bnk09_clients.go.
type TransferClients interface {
	SubmitTreasuryPayment(ctx context.Context, tenantID, principalID, correlationID, legalEntityID, paymentKey, payerAccountRef, payeeRef, fingerprint string, amount domain.Decimal, currency string, executionDate time.Time) (string, error)
	// lineage is the transfer's (TR-05b2): required when TransferPostingIdentity is WORKLOAD, not sent otherwise.
	PostTreasuryTransferJournal(ctx context.Context, tenantID, principalID, correlationID, legalEntityID string, period domain.PostingPeriod, transferID string, amount domain.Decimal, currency string, lineage *domain.PostingLineage) (string, error)
	// TransferPostingIdentity is how the tenant's transfer journals and pairs reach those services (TR-05b2):
	// domain.CorrectionIdentityWorkload or domain.CorrectionIdentityForwarded.
	TransferPostingIdentity(tenantID string) string
	// TR-16b: the journal's accounting period from accounting-period-svc (REF-05), and the journal
	// general-ledger-svc already committed for a transfer, if any.
	ResolvePostingPeriod(ctx context.Context, tenantID, legalEntityID string, date time.Time) (domain.PostingPeriod, error)
	FindTreasuryTransferJournal(ctx context.Context, tenantID, principalID, correlationID, transferID string) (string, bool, error)
	PairTreasuryTransferIntercompany(ctx context.Context, tenantID, principalID, correlationID, sourceLegalEntityID, targetLegalEntityID, sourceJournalID string, amount domain.Decimal, currencyCode string) (string, error)
}

// BankingConnector is BNK-01's read-only dependency on banking-connector-svc
// for ListConnectionOptions (Wave 10d) — optional (nil is a valid value,
// same convention as bank-reconciliation-svc's own optional banking
// client): a deployment that hasn't wired banking-connector-svc's URL yet
// simply can't serve this one query, not a startup failure.
type BankingConnector interface {
	ListConnectionOptions(ctx context.Context, tenantID, legalEntityID, bankAccountID, correlationID string) ([]domain.ConnectionOption, error)
}

// CurrencyClient resolves a currency's real ISO 4217 minor-unit count from
// currency-registry-svc (REF-02) — see internal/currency. Optional (nil is a
// valid value): a deployment that hasn't wired CURRENCY_REGISTRY_URL simply
// can't enforce the per-currency decimal-places check in
// CreateTreasuryTransfer/AmendTreasuryTransfer, the same "missing client,
// not a startup failure" convention BankingConnector above already uses —
// existing callers (and every pre-existing test) are unaffected by this
// field's addition.
type CurrencyClient interface {
	MinorUnits(ctx context.Context, code string, asOf time.Time) (int, error)
}

const (
	actionRegisterAccount  = "TREASURY_ACCOUNT_REGISTER"
	actionSetThreshold     = "TREASURY_THRESHOLD_SET"
	actionInitiateTransfer = "TREASURY_TRANSFER_INITIATE"
	actionApproveTransfer  = "TREASURY_TRANSFER_APPROVE"
	// actionAuthorizeTransfer gates AuthorizeTreasuryTransfer — the doc's
	// "treasury.transfer.authorize" permission, distinct from approve.
	actionAuthorizeTransfer = "TREASURY_TRANSFER_AUTHORIZE"
	actionExecuteTransfer   = "TREASURY_TRANSFER_EXECUTE"
	// actionModifyTransfer gates Amend/SubmitForApproval/CancelBeforeSubmission
	// — the maker-only commands over a not-yet-approved transfer.
	// actionResolveTransfer gates MarkTransferReturned/ResolveTreasuryTransfer
	// — operator-facing, post-submission recovery actions.
	actionModifyTransfer  = "TREASURY_TRANSFER_MODIFY"
	actionResolveTransfer = "TREASURY_TRANSFER_RESOLVE"
	actionViewPositions   = "TREASURY_POSITIONS_VIEW"
	// actionCalculateCashPosition gates Calculate/RefreshCashPosition —
	// the doc's own "cash.position.calculate"-equivalent permission.
	// actionPublishCashPosition gates PublishCashPositionSnapshot only —
	// the doc lists cash.position.publish as a distinct permission from
	// calculate/read.
	actionCalculateCashPosition = "TREASURY_CASH_POSITION_CALCULATE"
	actionPublishCashPosition   = "TREASURY_CASH_POSITION_PUBLISH"
	// actionCalculateFXExposure/actionPublishFXExposure mirror the
	// cash-position pair above — the doc lists fx.exposure.calculate and
	// fx.exposure.publish as distinct permissions.
	actionCalculateFXExposure = "TREASURY_FX_EXPOSURE_CALCULATE"
	actionPublishFXExposure   = "TREASURY_FX_EXPOSURE_PUBLISH"
)

type Handler struct {
	store           Store
	authz           AuthZClient
	clients         Clients
	transferClients TransferClients
	banking         BankingConnector
	currency        CurrencyClient
	log             *zap.Logger

	// tokenizer and tokenizationEnforced back BNK-01's real
	// masking/tokenization of bank account numbers (the doc's own
	// "Security/KMS/Tokenization" dependency) — see WithTokenization.
	tokenizer            tokenization.Tokenizer
	tokenizationEnforced bool

	// fxRates (FX_RATE_SOURCE_MODE=registry) is REF-03: exposure is translated at its approved SPOT rate and
	// treasury's own fx_rates take no new rates. nil reads treasury's own table, as before.
	fxRates FXRates
	// entityCurrencies (TR-17b1) is REF-01: the legal entity's functional currency an FX exposure is measured against;
	// nil answers every exposure calculation 503.
	entityCurrencies EntityFunctionalCurrencies
	// cashRates (TR-08) is REF-03's direct SPOT rate cash positions
	// translate other currencies at; nil excludes them (partial position).
	cashRates CashTranslationRates
	// dispatch and bankValueDates (ZS-FIN-CTO-003 containment, r3_containment.go): nil refuses dispatch and holds
	// cross-entity journals.
	dispatch       DispatchPolicy
	bankValueDates BankValueDates
	// rails (TR-15b4b, tr15b4_rail_calendar.go): the certified bank and rail calendar approvals are checked against; nil
	// approves nothing.
	rails RailCalendar
	// now (TR-15b4c) is the clock a transfer's dates are decided by: the same instant is checked against the zone bounds,
	// asked of the calendar and held by the store.
	now func() time.Time

	// returnCorrections and returnCorrectionClients (TR-05d3, tr05d3_return_correction.go): nil answers 503.
	returnCorrections       ReturnCorrectionStore
	returnCorrectionClients ReturnCorrectionClients

	// transferLegs (TR-05c3, tr05c3_leg_evidence.go): nil answers 503.
	transferLegs TransferLegStore
}

func New(store Store, authz AuthZClient, clients Clients, transferClients TransferClients, banking BankingConnector, log *zap.Logger, currency CurrencyClient) *Handler {
	return &Handler{
		store:           store,
		authz:           authz,
		clients:         clients,
		transferClients: transferClients,
		banking:         banking,
		currency:        currency,
		log:             log,
		now:             time.Now,
	}
}

// WithClock sets the clock transfer dates are decided by (TR-15b4c: tests of the day boundaries in each time zone).
func (h *Handler) WithClock(now func() time.Time) *Handler {
	h.now = now
	return h
}

// WithTokenization wires the key-management-svc client RegisterBankAccount,
// RotateAccountIdentifierToken and the privileged account-number read
// (bnk01_handler.go) use. enforced=false (the default) keeps every one of
// those paths behaving EXACTLY as before — t is still set whenever a
// tokenization service is configured (never nil-called only because
// enforcement is off), the same "needed for reads of already-tokenized rows
// regardless of the current flag" convention banking-connector-svc's and
// payee-banking-identity-svc's identical method uses.
func (h *Handler) WithTokenization(t tokenization.Tokenizer, enforced bool) *Handler {
	h.tokenizer, h.tokenizationEnforced = t, enforced
	return h
}

func RegisterRoutes(r chi.Router, h *Handler) {
	r.Get("/v1/control-populations/{population}", h.GetControlPopulation)
	r.Route("/v1/treasury", func(r chi.Router) {
		r.Post("/accounts", h.RegisterBankAccount)
		r.Get("/accounts", h.ListBankAccounts)
		r.Get("/accounts/{accountID}", h.GetBankAccountByID)
		r.Get("/positions", h.GetCashPositions)
		r.Post("/thresholds", h.SetLiquidityThreshold)
		r.Get("/effective-cash", h.GetEffectiveCash)
		r.Get("/forecasts", h.GetForecasts)

		// BNK-09 — see internal/handler/bnk09_handler.go.
		r.Post("/transfers", h.CreateTreasuryTransfer)
		r.Get("/transfers", h.ListTransfers)
		r.Get("/transfers/{transferID}", h.GetTreasuryTransfer)
		r.Get("/transfers/{transferID}/approval", h.GetTransferApproval)
		r.Get("/transfers/{transferID}/execution", h.GetTransferExecution)
		r.Get("/transfers/{transferID}/available-actions", h.GetTransferAvailableActions)
		r.Post("/transfers/{transferID}/approve", h.ApproveTreasuryTransfer)
		r.Post("/transfers/{transferID}/authorize", h.AuthorizeTreasuryTransfer)
		r.Post("/transfers/{transferID}/reject", h.RejectTreasuryTransfer)
		r.Post("/transfers/{transferID}/execute", h.ExecuteTreasuryTransfer)
		// InitiateTreasuryTransfer is the doc's own name for this same
		// step — an additive route alias to the identical handler, not a
		// second implementation to keep in sync.
		r.Post("/transfers/{transferID}/initiate", h.ExecuteTreasuryTransfer)
		r.Post("/transfers/{transferID}/amend", h.AmendTreasuryTransfer)
		r.Post("/transfers/{transferID}/submit-for-approval", h.SubmitTransferForApproval)
		r.Post("/transfers/{transferID}/cancel", h.CancelBeforeSubmission)
		r.Post("/transfers/{transferID}/mark-returned", h.MarkTransferReturned)
		r.Post("/transfers/{transferID}/resolve", h.ResolveTreasuryTransfer)
		r.Get("/transfers/{transferID}/legs", h.GetTransferLegs)
		r.Post("/transfers/{transferID}/legs/credit", h.LinkTransferCreditEvidence)
		r.Get("/close-blockers", h.ListTreasuryCloseBlockers)
		// ZS-FIN-CTO-003 Q1: the transfer type register.
		r.Get("/transfer-types/enablements", h.ListTypeEnablements)
		r.Post("/transfer-types/enablements", h.ProposeTypeEnablement)
		r.Post("/transfer-types/enablements/{enablementID}/approve", h.ApproveTypeEnablement)
		r.Post("/transfer-types/enablements/{enablementID}/reject", h.RejectTypeEnablement)
		r.Post("/transfer-types/enablements/{enablementID}/revoke", h.RevokeTypeEnablement)
		// ZS-FIN-CTO-003 Q5-Q7: the fee policy register.
		r.Get("/fee-policies", h.ListFeePolicies)
		r.Post("/fee-policies", h.ProposeFeePolicy)
		r.Post("/fee-policies/{policyID}/approve", h.ApproveFeePolicy)
		r.Post("/fee-policies/{policyID}/reject", h.RejectFeePolicy)
		r.Post("/fee-policies/{policyID}/revoke", h.RevokeFeePolicy)
		// TR-05e (T10): a COMPLETED transfer's linked returns.
		r.Get("/transfers/{transferID}/returns", h.ListTransferReturns)
		r.Post("/transfers/{transferID}/returns/{returnID}/evidence", h.RecordTransferReturnEvidence)
		r.Post("/transfers/{transferID}/returns/{returnID}/verify", h.VerifyTransferReturn)
		r.Post("/transfers/{transferID}/returns/{returnID}/dispute", h.DisputeTransferReturn)
		// TR-05d3: a return's fee breakdown, its accounting correction, and the recovery queue.
		r.Post("/transfers/{transferID}/returns/{returnID}/breakdown", h.RecordTransferReturnBreakdown)
		r.Post("/transfers/{transferID}/returns/{returnID}/breakdown/verify", h.VerifyTransferReturnBreakdown)
		r.Post("/transfers/{transferID}/returns/{returnID}/correct", h.CorrectTransferReturn)
		r.Get("/return-corrections", h.ListReturnCorrections)
		// Wave 11b — the live fingerprint payment-initiation-adapter-svc
		// re-fetches to verify a BNK-09-originated PrepareAttempt, same
		// idiom as payment-authorization-svc's own GET /authorizations/{id}.
		r.Get("/transfers/{transferID}/fingerprint", h.GetTreasuryTransferFingerprint)

		// BNK-10 — see internal/handler/bnk10_handler.go.
		r.Post("/fx/rates", h.RecordFXRate)
		r.Get("/fx/exposure", h.GetFXExposure)
		r.Post("/fx/scenario", h.RunFXScenario)
		r.Post("/fx/exposure-snapshot/calculate", h.CalculateFXExposure)
		r.Post("/fx/exposure-snapshot/refresh", h.RefreshFXExposure)
		r.Post("/fx/exposure-snapshot/{snapshotID}/publish", h.PublishFXExposureSnapshot)
		r.Post("/fx/exposure-snapshot/{snapshotID}/supersede", h.SupersedeFXExposureSnapshot)
		r.Get("/fx/exposure-snapshot", h.GetFXExposureSnapshotLatest)
		r.Get("/fx/exposure-snapshot/as-of", h.GetFXExposureSnapshotAsOf)
		r.Get("/fx/exposure-snapshot/currency-breakdown", h.GetFXCurrencyBreakdown)
		r.Get("/fx/exposure-snapshot/maturity-profile", h.GetMaturityProfile)
		r.Get("/fx/exposure-snapshot/{snapshotID}/lineage", h.GetSourceLineage)
		// GetScenario (doc query): no separate route exists — RunFXScenario
		// (POST /fx/scenario) already returns the full computed scenario
		// response synchronously, and scenario outputs are explicitly never
		// persisted ("scenario outputs remain analytical and separate from
		// approved treasury actions"). There is nothing stored to GET
		// later; inventing a persisted-scenario retrieval would contradict
		// that explicit doc constraint rather than fill a real gap.

		// BNK-01 — see internal/handler/bnk01_handler.go.
		r.Post("/accounts/{accountID}/verify-ownership", h.VerifyBankAccountOwnership)
		r.Get("/accounts/{accountID}/ownership-evidence", h.GetOwnershipEvidence)
		r.Post("/accounts/{accountID}/amend-metadata", h.AmendBankAccountMetadata)
		r.Post("/accounts/{accountID}/change-operational-use", h.ChangeOperationalUse)
		r.Post("/accounts/{accountID}/suspend", h.SuspendBankAccount)
		r.Post("/accounts/{accountID}/reactivate", h.ReactivateBankAccount)
		r.Post("/accounts/{accountID}/close", h.CloseBankAccount)
		r.Post("/accounts/{accountID}/rotate-token", h.RotateAccountIdentifierToken)
		r.Get("/accounts/{accountID}/as-of", h.GetBankAccountAsOf)
		r.Get("/accounts/{accountID}/masked", h.GetBankAccountMasked)
		r.Get("/accounts/{accountID}/available-actions", h.GetAvailableActions)
		r.Get("/accounts/{accountID}/connection-options", h.ListConnectionOptions)
		// The privileged, narrowly-scoped FULL account-number read — the
		// counterpart to /masked above, exactly banking-connector-svc's own
		// GET .../account-number pattern (BNK-02's
		// GetConnectionAccountNumber), gated by the same narrow
		// TOKEN_DETOKENIZE grant rather than any broader permission.
		r.Get("/accounts/{accountID}/account-number", h.GetBankAccountNumber)

		// TR-09 restricted cash — see internal/handler/tr09_restrictions_handler.go.
		r.Post("/accounts/{accountID}/restriction-requests", h.ProposeRestriction)
		r.Post("/accounts/{accountID}/restriction-requests/{requestID}/approve", h.ApproveRestriction)
		r.Post("/accounts/{accountID}/restriction-requests/{requestID}/reject", h.RejectRestriction)
		r.Get("/accounts/{accountID}/restrictions", h.GetAccountRestrictions)

		// BNK-08 — see internal/handler/bnk08_handler.go.
		r.Post("/cash-position/calculate", h.CalculateCashPosition)
		r.Post("/cash-position/refresh", h.RefreshCashPosition)
		r.Post("/cash-position/{snapshotID}/publish", h.PublishCashPositionSnapshot)
		r.Post("/cash-position/{snapshotID}/supersede", h.SupersedeCashPositionSnapshot)
		r.Get("/cash-position", h.GetCashPosition)
		r.Get("/cash-position/as-of", h.GetCashPositionAsOf)
		r.Get("/cash-position/{snapshotID}/freshness", h.GetSourceFreshness)
		r.Get("/cash-position/{snapshotID}/drilldown", h.GetAccountDrilldown)
		r.Get("/cash-position/currency-breakdown", h.GetCurrencyBreakdown)
	})
}

// ── POST /v1/treasury/accounts ──────────────────────────────────────────────────

func (h *Handler) RegisterBankAccount(w http.ResponseWriter, r *http.Request) {
	var req domain.RegisterBankAccountRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}

	tenantID := svcmiddleware.TenantFromContext(r.Context())
	if tenantID == "" {
		writeError(w, http.StatusBadRequest, "missing_tenant", "X-Tenant-Id header is required")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionRegisterAccount); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	// BNK-01's real masking/tokenization of the account identifier
	// (Security/KMS/Tokenization dependency). While TOKENIZATION_ENFORCED is
	// false (the default), accountNumberToken stays empty and the masked
	// value is maskedWithoutTokenization's: derived from a real number if
	// one is sent (which is then dropped), otherwise the caller's value,
	// accepted only in the masked form (TR-13). When enforced, this service
	// requires the REAL value (req.AccountNumber), tokenizes it via
	// key-management-svc, and derives the stored masked form server-side —
	// never from caller input.
	maskedAccountNumber, masked := maskedWithoutTokenization(req.AccountNumber, req.MaskedAccountNumber)
	if !masked && !h.tokenizationEnforced {
		writeNotMasked(w, "masked_account_number")
		return
	}
	var accountNumberToken string
	if h.tokenizationEnforced {
		if req.AccountNumber == "" {
			writeError(w, http.StatusBadRequest, "missing_field", "account_number is required when tokenization is enforced")
			return
		}
		if h.tokenizer == nil {
			h.log.Error("RegisterBankAccount: tokenization enforced but no tokenizer configured")
			writeError(w, http.StatusServiceUnavailable, "tokenization_not_configured", "tokenization service not configured")
			return
		}
		token, err := h.tokenizer.Tokenize(r.Context(), tokenization.Scope{
			TenantID:      tenantID,
			PrincipalID:   principalID,
			LegalEntityID: req.LegalEntityID,
			CorrelationID: r.Header.Get("X-Correlation-ID"),
		}, tokenization.ClassificationRestricted, req.AccountNumber)
		if err != nil {
			h.log.Error("RegisterBankAccount: tokenize account number failed", zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "tokenization_service_unavailable", "tokenization service unavailable")
			return
		}
		maskedAccountNumber = domain.MaskAccountNumber(req.AccountNumber)
		accountNumberToken = token
	}

	acct := &domain.BankAccount{
		BankAccountID:           uuid.New().String(),
		TenantID:                tenantID,
		LegalEntityID:           req.LegalEntityID,
		AccountName:             req.AccountName,
		MaskedAccountNumber:     maskedAccountNumber,
		AccountNumberToken:      accountNumberToken,
		BankIdentifier:          req.BankIdentifier,
		CurrencyCode:            req.CurrencyCode,
		AccountStatus:           domain.BankAccountPendingVerification, // TR-11: ACTIVE once another principal verifies ownership
		BranchRef:               req.BranchRef,
		Country:                 req.Country,
		AccountType:             req.AccountType,
		RequestedOperationalUse: req.RequestedOperationalUse,
		CorrelationID:           req.CorrelationID,
		CreatedByPrincipalID:    principalID,
	}

	created, err := h.store.CreateBankAccount(r.Context(), acct)
	if err != nil {
		h.log.Error("failed to create bank account", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_error", err.Error())
		return
	}
	if !created {
		// Replay of a prior request with the same correlation_id — return
		// the original account, don't re-initialize its balance trace.
		writeJSON(w, http.StatusOK, acct)
		return
	}

	// No balance trace is written here any more. Before, this wrote a
	// permanent cash_balances row of exactly "0.00" with its own error
	// discarded — the single most severe Banking & Treasury audit finding:
	// treasury-svc never had a real bank balance, because nothing ever
	// updated that placeholder. A real cash_balances row now only ever
	// comes from a real BankStatementAccepted event
	// (internal/events/bank_statement_consumer.go) — a freshly registered
	// account correctly has NO balance on file until its bank actually
	// reports one, which composeBankBalances already treats as a stale/
	// partial position rather than presenting a fabricated zero as current.
	writeJSON(w, http.StatusCreated, acct)
}

// ── GET /v1/treasury/accounts ────────────────────────────────────────────────────

// ListBankAccounts lists one legal entity's accounts. legal_entity_id is
// required: permission is granted per legal entity, and without one there
// was nothing to authorize against — the list skipped the permission check
// and returned every account in the tenant.
func (h *Handler) ListBankAccounts(w http.ResponseWriter, r *http.Request) {
	legalEntityID := r.URL.Query().Get("legal_entity_id")
	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "legal_entity_id is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionViewPositions); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	list, err := h.store.ListBankAccounts(r.Context(), legalEntityID)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "store_error", err.Error())
		return
	}

	writeJSON(w, http.StatusOK, list)
}

// ── GET /v1/treasury/positions ───────────────────────────────────────────────────

func (h *Handler) GetCashPositions(w http.ResponseWriter, r *http.Request) {
	legalEntityID := r.URL.Query().Get("legal_entity_id")
	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "legal_entity_id is required")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionViewPositions); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	accts, err := h.store.ListBankAccounts(r.Context(), legalEntityID)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "store_error", err.Error())
		return
	}

	ids := make([]string, 0, len(accts))
	for _, acct := range accts {
		ids = append(ids, acct.BankAccountID)
	}
	// One batched read; a store failure fails closed instead of silently
	// omitting accounts.
	balances, err := h.store.GetLatestCashBalances(r.Context(), ids)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "store_error", err.Error())
		return
	}

	// Each row carries its freshness verdict (TR-19c). An ACTIVE account
	// with no balance is listed as MISSING, with null amounts, instead of
	// being left out; a balance past BankBalanceStalenessThreshold is
	// STALE. Before, a missing account was simply absent and an old
	// balance looked current. An entity with no rows gets [], not null.
	now := time.Now()
	out := make([]domain.CashPositionResponse, 0, len(accts))
	for _, acct := range accts {
		bal := balances[acct.BankAccountID]
		status, listed := domain.PositionBalanceStatus(acct.AccountStatus, bal, now)
		if !listed {
			continue
		}
		row := domain.CashPositionResponse{
			BankAccountID:             acct.BankAccountID,
			AccountName:               acct.AccountName,
			CurrencyCode:              acct.CurrencyCode,
			BalanceStatus:             status,
			IsStale:                   status != domain.PositionBalanceCurrent,
			StalenessThresholdSeconds: int(domain.BankBalanceStalenessThreshold.Seconds()),
		}
		if bal != nil {
			asOf := bal.AsOfTimestamp
			row.LedgerBalance = bal.LedgerBalance
			row.AvailableBalance = bal.AvailableBalance
			row.AsOfTimestamp = &asOf
		} else {
			h.log.Warn("positions: active account has no bank balance — listed as missing",
				zap.String("legal_entity_id", legalEntityID), zap.String("bank_account_id", acct.BankAccountID))
		}
		out = append(out, row)
	}

	writeJSON(w, http.StatusOK, out)
}

// ── POST /v1/treasury/thresholds ──────────────────────────────────────────────────

func (h *Handler) SetLiquidityThreshold(w http.ResponseWriter, r *http.Request) {
	var req domain.SetThresholdRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}

	tenantID := svcmiddleware.TenantFromContext(r.Context())
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionSetThreshold); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	// A threshold the NUMERIC(20,4) column would round is refused, never
	// silently changed: the breach comparison uses the stored figure.
	if _, err := domain.ValidateNonNegativeMoney(req.MinimumRequiredBalance); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_amount", err.Error())
		return
	}

	threshold := &domain.LiquidityThreshold{
		ThresholdID:            uuid.New().String(),
		TenantID:               tenantID,
		LegalEntityID:          req.LegalEntityID,
		CurrencyCode:           req.CurrencyCode,
		MinimumRequiredBalance: req.MinimumRequiredBalance,
		EscalationEmail:        req.EscalationEmail,
	}

	if err := h.store.SetLiquidityThreshold(r.Context(), threshold); err != nil {
		writeError(w, http.StatusServiceUnavailable, "store_error", err.Error())
		return
	}

	writeJSON(w, http.StatusCreated, threshold)
}

// ── GET /v1/treasury/effective-cash ──────────────────────────────────────────────

func (h *Handler) GetEffectiveCash(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	legalEntityID := q.Get("legal_entity_id")
	currencyCode := q.Get("currency_code")

	if legalEntityID == "" || currencyCode == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id and currency_code are required")
		return
	}

	tenantID := svcmiddleware.TenantFromContext(r.Context())
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionViewPositions); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	// 1. Current bank balance — the same composition the BNK-08 snapshot
	// uses: one batched read, fail closed on a store error, and an ACTIVE
	// account with no balance marks the figure partial. The position as a
	// whole is only as fresh as its oldest contributing balance.
	//
	// Flagged, not blocked: unlike AP/obligations being fully unreachable
	// (nothing to show at all, so this handler fails closed), a stale
	// bank balance is real data that's merely old — the doc's rule is
	// "never show it AS CURRENT," which HasStaleComponent/IsStale below
	// satisfies by labeling it, not by withholding the whole response.
	breakdown, bankSum, bankBalanceStale, ok := h.composeBankBalances(w, r, legalEntityID, currencyCode)
	if !ok {
		return
	}
	oldestBankBalanceAsOf, _ := domain.OldestBankBalanceAsOf(breakdown)

	// 2. Pending AP Commitments — fail closed: if AP is unavailable the figure is
	// unreliable; return an error rather than presenting a partial cash position
	// as authoritative (consistent with evidence-manifest-svc doctrine).
	apSum, err := h.clients.GetPendingAPCommitments(r.Context(), tenantID, legalEntityID, currencyCode)
	if err != nil {
		h.log.Error("AP service unavailable — failing closed on effective cash", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "upstream_dependency_unavailable",
			"accounts-payable-svc is unreachable; effective cash figure cannot be computed reliably")
		return
	}

	// 3. Obligations (Tax, payroll, etc) — same fail-closed doctrine.
	payrollSum, taxSum, err := h.clients.GetOutstandingObligations(r.Context(), tenantID, legalEntityID, currencyCode)
	if err != nil {
		h.log.Error("Obligations service unavailable — failing closed on effective cash", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "upstream_dependency_unavailable",
			"obligations-svc is unreachable; effective cash figure cannot be computed reliably")
		return
	}

	// 3b. Restricted cash (TR-09, directive T12): the governed restrictions
	// in force today on the same accounts. Fail closed: without them the
	// figure would count restricted cash as available. Accounts with no
	// approved attestation are listed and the figure is labelled partial.
	restrictions, err := h.store.GetEntityRestrictions(r.Context(), tenantID, legalEntityID, currencyCode, time.Now())
	if err != nil {
		h.log.Error("effective cash: restricted cash unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_error", "restricted cash could not be read; effective cash cannot be computed reliably")
		return
	}

	effectiveCash, err := domain.NetDecimals(bankSum, restrictions.RestrictedAmount, apSum, payrollSum, taxSum)
	if err != nil {
		h.log.Error("effective cash: exact decimal arithmetic failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "invalid_amount", err.Error())
		return
	}

	// 4. Threshold check
	threshold, err := h.store.GetLiquidityThreshold(r.Context(), legalEntityID, currencyCode)
	var details *domain.ThresholdAlertDetail
	if err == nil && threshold != nil {
		cmp, cmpErr := effectiveCash.Cmp(threshold.MinimumRequiredBalance)
		if cmpErr != nil {
			h.log.Error("effective cash: threshold comparison failed", zap.Error(cmpErr))
			writeError(w, http.StatusInternalServerError, "invalid_amount", cmpErr.Error())
			return
		}
		details = &domain.ThresholdAlertDetail{
			MinimumRequiredBalance: threshold.MinimumRequiredBalance,
			IsBreached:             cmp < 0,
		}
	}

	now := time.Now().UTC()
	components := []domain.ComponentFreshness{
		{Component: "current_bank_balance", AsOfTimestamp: oldestBankBalanceAsOf, StalenessThresholdSeconds: int(domain.BankBalanceStalenessThreshold.Seconds()), IsStale: bankBalanceStale},
		// AP/obligations are synchronous live queries — see
		// domain.ComponentFreshness's own doc comment on why they are
		// always as-of-now and never stale.
		{Component: "pending_ap_commitments", AsOfTimestamp: now, StalenessThresholdSeconds: 0, IsStale: false},
		{Component: "payroll_obligations", AsOfTimestamp: now, StalenessThresholdSeconds: 0, IsStale: false},
		{Component: "tax_liabilities", AsOfTimestamp: now, StalenessThresholdSeconds: 0, IsStale: false},
	}

	resp := domain.EffectiveCashResponse{
		TenantID:                 tenantID,
		LegalEntityID:            legalEntityID,
		CurrencyCode:             currencyCode,
		CurrentBankBalance:       bankSum,
		RestrictedAmount:         restrictions.RestrictedAmount,
		PendingAPCommitments:     apSum,
		PayrollObligations:       payrollSum,
		TaxLiabilities:           taxSum,
		ReservedPendingApprovals: "0",
		EffectiveAvailableCash:   effectiveCash,
		AsOfTimestamp:            now,
		ThresholdDetails:         details,
		Components:               components,
		HasStaleComponent:        bankBalanceStale,

		RestrictionsUnknown:        len(restrictions.UnknownAccounts) > 0,
		UnknownRestrictionAccounts: restrictions.UnknownAccounts,
	}

	writeJSON(w, http.StatusOK, resp)
}

// BNK-09 treasury transfer handlers (CreateTreasuryTransfer,
// GetTreasuryTransfer, ApproveTreasuryTransfer, RejectTreasuryTransfer,
// ExecuteTreasuryTransfer) live in internal/handler/bnk09_handler.go —
// see that file for the real maker-checker flow that replaces the old
// InitiateTransfer wholesale.

// ── GET /v1/treasury/forecasts ───────────────────────────────────────────────────

func (h *Handler) GetForecasts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	legalEntityID := q.Get("legal_entity_id")
	currencyCode := q.Get("currency_code")

	if legalEntityID == "" || currencyCode == "" {
		writeError(w, http.StatusBadRequest, "missing_fields", "legal_entity_id and currency_code are required")
		return
	}

	tenantID := svcmiddleware.TenantFromContext(r.Context())
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionViewPositions); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	// 1. Starting cash — the same bank-balance composition as the cash
	// position and effective cash (TR-19b): one batched read that fails
	// closed on a store error, an ACTIVE account with no balance marks the
	// figure partial, and a balance past BankBalanceStalenessThreshold
	// marks it stale. Before, a missing balance was left out silently and
	// a balance of any age was used as current.
	breakdown, currentCash, bankBalanceStale, ok := h.composeBankBalances(w, r, legalEntityID, currencyCode)
	if !ok {
		return
	}
	oldestBankBalanceAsOf, _ := domain.OldestBankBalanceAsOf(breakdown)
	currentCashRat, err := currentCash.Rat()
	if err != nil {
		h.log.Error("forecast: invalid composed balance", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "invalid_amount", err.Error())
		return
	}

	// 2. Fetch forecast data from clients
	inflows, outflows, err := h.clients.GetLiquidityForecastData(r.Context(), tenantID, legalEntityID, currencyCode)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "forecast_failed", err.Error())
		return
	}

	now := time.Now().UTC()
	t7 := now.AddDate(0, 0, 7)
	t30 := now.AddDate(0, 0, 30)
	t90 := now.AddDate(0, 0, 90)

	in7, in30, in90 := new(big.Rat), new(big.Rat), new(big.Rat)
	out7, out30, out90 := new(big.Rat), new(big.Rat), new(big.Rat)

	for _, flow := range inflows {
		r, rerr := flow.Amount.Rat()
		if rerr != nil {
			writeError(w, http.StatusBadGateway, "invalid_amount", rerr.Error())
			return
		}
		if flow.DueDate.Before(t7) || flow.DueDate.Equal(t7) {
			in7.Add(in7, r)
		}
		if flow.DueDate.Before(t30) || flow.DueDate.Equal(t30) {
			in30.Add(in30, r)
		}
		if flow.DueDate.Before(t90) || flow.DueDate.Equal(t90) {
			in90.Add(in90, r)
		}
	}

	for _, flow := range outflows {
		r, rerr := flow.Amount.Rat()
		if rerr != nil {
			writeError(w, http.StatusBadGateway, "invalid_amount", rerr.Error())
			return
		}
		if flow.DueDate.Before(t7) || flow.DueDate.Equal(t7) {
			out7.Add(out7, r)
		}
		if flow.DueDate.Before(t30) || flow.DueDate.Equal(t30) {
			out30.Add(out30, r)
		}
		if flow.DueDate.Before(t90) || flow.DueDate.Equal(t90) {
			out90.Add(out90, r)
		}
	}

	decimalOf := func(r *big.Rat) domain.Decimal { return domain.Decimal(domain.CanonicalAmount(r)) }
	forecastOf := func(in, out *big.Rat) domain.Decimal {
		return decimalOf(new(big.Rat).Sub(new(big.Rat).Add(currentCashRat, in), out))
	}

	resp := domain.LiquidityForecastResponse{
		TenantID:           tenantID,
		LegalEntityID:      legalEntityID,
		CurrencyCode:       currencyCode,
		CurrentCashBalance: currentCash,
		AsOfTimestamp:      now,
		Forecast7Day: domain.ForecastIntervalDetail{
			IntervalDays:      7,
			ExpectedInflows:   decimalOf(in7),
			ExpectedOutflows:  decimalOf(out7),
			ForecastedBalance: forecastOf(in7, out7),
		},
		Forecast30Day: domain.ForecastIntervalDetail{
			IntervalDays:      30,
			ExpectedInflows:   decimalOf(in30),
			ExpectedOutflows:  decimalOf(out30),
			ForecastedBalance: forecastOf(in30, out30),
		},
		Forecast90Day: domain.ForecastIntervalDetail{
			IntervalDays:      90,
			ExpectedInflows:   decimalOf(in90),
			ExpectedOutflows:  decimalOf(out90),
			ForecastedBalance: forecastOf(in90, out90),
		},
		Components: []domain.ComponentFreshness{
			{Component: "current_bank_balance", AsOfTimestamp: oldestBankBalanceAsOf, StalenessThresholdSeconds: int(domain.BankBalanceStalenessThreshold.Seconds()), IsStale: bankBalanceStale},
			// The expected inflows/outflows are a synchronous live read
			// (GetLiquidityForecastData): as of now, never stale.
			{Component: "expected_cash_flows", AsOfTimestamp: now, StalenessThresholdSeconds: 0, IsStale: false},
		},
		HasStaleComponent: bankBalanceStale,
	}

	writeJSON(w, http.StatusOK, resp)
}

// ── Private Helpers ─────────────────────────────────────────────────────────────

func (h *Handler) requirePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	principalID := r.Header.Get("X-Principal-Id")
	if principalID == "" {
		writeError(w, http.StatusUnauthorized, "identity_missing", string(domain.ErrIdentityMissing))
		return "", false
	}
	return principalID, true
}

func (h *Handler) writeAuthzErr(w http.ResponseWriter, err error) {
	if errors.Is(err, domain.ErrAuthzServiceUnavailable) {
		writeError(w, http.StatusServiceUnavailable, "authz_unavailable", err.Error())
	} else {
		writeError(w, http.StatusForbidden, "authz_denied", err.Error())
	}
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

// writeError answers a refusal as an RFC 9457 problem document (TR-18b, B52):
// code is the stable code, msg the detail, and the request ids come from the
// request problem.Capture stored on w. See internal/problem.
func writeError(w http.ResponseWriter, status int, code, msg string) {
	problem.WriteFor(w, status, code, msg)
}
