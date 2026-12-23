package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/general-ledger-svc/internal/close"
	"zoiko.io/general-ledger-svc/internal/domain"
	svcenvelope "zoiko.io/general-ledger-svc/internal/envelope"
	"zoiko.io/general-ledger-svc/internal/handler"
	svcmiddleware "zoiko.io/general-ledger-svc/internal/middleware"
	"zoiko.io/general-ledger-svc/internal/shadowledger"
	"zoiko.io/general-ledger-svc/internal/store"
)

// ── stubs ────────────────────────────────────────────────────────────────────

type stubStore struct {
	journals      map[string]*domain.JournalHeader
	lines         map[string][]domain.JournalLine
	byCorrelation map[string]string // correlation_id -> journal_id, mirrors the real partial unique index

	createErr     error
	getErr        error
	listErr       error
	transitionErr error
	reverseErr    error
	sumErr        error

	// beforeTransition runs before a journal transition, so a test can stage what a
	// concurrent request did between the handler's read and its write.
	beforeTransition func()

	// Minor units (cents), matching the real store — the balance invariant is
	// decided by exact integer equality, not a float comparison.
	debitTotal  domain.Amount
	creditTotal domain.Amount

	// lastListFilter records what ListJournals was actually asked for, so a
	// test can assert the tenant the handler passed down rather than only the
	// rows that came back.
	lastListFilter domain.ListJournalsFilter

	trialBalances map[string]*domain.TrialBalanceSnapshot // by snapshot id
	compileErr    error
	getTBErr      error
	validateTBErr error
	// shadowReports are the Shadow Ledger reports, by id (shadow_ledger_test.go).
	shadowReports map[string]*shadowledger.Report
	// lastCompileArgs records what CompileTrialBalance was actually asked
	// for, so a test can assert the handler passed the right scope down.
	lastCompileLegalEntityID, lastCompileFiscalPeriod string
	// lastCompileKey is the Idempotency-Key CompileTrialBalance was given; compileReplayed is what it reports as a
	// replay (ID-13). The replay itself is the store's, tested against Postgres.
	lastCompileKey  string
	compileReplayed bool

	accounts         map[string]*domain.Account          // by account_id
	accountsByCode   map[string]*domain.Account          // by "tenant|code"
	accountVersions  map[string][]*domain.AccountVersion // by "tenant|code"
	createAccountErr error
	amendAccountErr  error
	// commandIdempotency mirrors command_idempotency rows, by "tenant|key".
	commandIdempotency map[string]commandIdempotencyEntry

	currentMappings map[string]*domain.AccountMapping // by "tenant|mapping_key"
	setMappingErr   error
	mappingsByID    map[string]*domain.AccountMapping // by account_mapping_id

	ledgerEntries []domain.LedgerEntry
	// lastLedgerFilter is the filter QueryLedger was last called with.
	lastLedgerFilter   domain.QueryLedgerFilter
	postingsPage       *domain.AccountPostingsPage
	postingsErr        error
	postingsCalls      []postingsCall
	wave4              wave4Stub
	wave5              wave5Stub
	acctBal            acctBalStub
	ledgerBalance      *domain.LedgerBalance
	rebuildCalled      bool
	lastRebuildRequest domain.RebuildBalanceProjectionRequest

	postingExecutions map[string]*domain.PostingExecution // by execution_id
	bySourceEvent     map[string]string                   // "tenant|source_event_id" -> execution_id
	claimedAt         map[string]time.Time                // execution_id -> reprocess claim time
	createExecErr     error
	markCommittedErr  error
	markFailedErr     error

	// accountChanges mirrors account_change_approvals, by change_id — ACC-01's
	// maker-checker gate (SPEC_DEVIATIONS A4/B16): a reparent or amendment
	// touching a control account lands here instead of being applied.
	accountChanges map[string]*domain.AccountChangeApproval

	// corrections mirrors journal_corrections and their allocations (tracker TR-05d1); correctionErr fails the posting
	// transaction, as a race or an outage would.
	corrections   []domain.JournalCorrection
	correctionErr error

	// bySourceErr fails GetPostingExecutionBySource, as an outage would (tracker TR-05d4b); for bySourceErrFor
	// only, when set.
	bySourceErr    error
	bySourceErrFor string
}

// commandIdempotencyEntry is one claimed Idempotency-Key: the command that
// claimed it and the account it ran on, mirroring one command_idempotency row.
type commandIdempotencyEntry struct {
	command     string
	accountCode string
}

// Command names recorded in the stub's idempotency map; same values the real
// store writes to command_idempotency.command.
const (
	commandStubAmendAccount    = "AMEND_ACCOUNT_VERSION"
	commandStubReparentAccount = "REPARENT_ACCOUNT"
)

func newStubStore() *stubStore {
	s := &stubStore{
		journals:           map[string]*domain.JournalHeader{},
		lines:              map[string][]domain.JournalLine{},
		byCorrelation:      map[string]string{},
		trialBalances:      map[string]*domain.TrialBalanceSnapshot{},
		accounts:           map[string]*domain.Account{},
		accountsByCode:     map[string]*domain.Account{},
		accountVersions:    map[string][]*domain.AccountVersion{},
		currentMappings:    map[string]*domain.AccountMapping{},
		postingExecutions:  map[string]*domain.PostingExecution{},
		bySourceEvent:      map[string]string{},
		claimedAt:          map[string]time.Time{},
		commandIdempotency: map[string]commandIdempotencyEntry{},
		accountChanges:     map[string]*domain.AccountChangeApproval{},
	}
	// ACC-02 is the only way a posting names an account, so every posting
	// test starts with the two mappings validPostEventReq uses. Individual
	// tests override these when they need a different resolution.
	for code, key := range map[string]string{"1000": "GL_TEST_DEBIT", "4000": "GL_TEST_CREDIT"} {
		s.currentMappings[testTenantID+"|"+key] = &domain.AccountMapping{
			TenantID: testTenantID, MappingKey: key, AccountCode: code,
		}
	}
	return s
}

func (s *stubStore) CreateJournal(_ context.Context, h *domain.JournalHeader, lines []domain.JournalLine) ([]domain.JournalLine, bool, error) {
	if s.createErr != nil {
		return nil, false, s.createErr
	}
	if h.CorrelationID != "" {
		if existingID, ok := s.byCorrelation[h.CorrelationID]; ok {
			existing := s.journals[existingID]
			// as the real store: a create request is answered only with its own journal (tracker ID-15)
			if h.RequestHash != nil && !existing.AnswersCreate(*h.RequestHash) {
				return nil, false, domain.ErrIdempotencyKeyConflict
			}
			*h = *existing
			return s.lines[existingID], false, nil
		}
		s.byCorrelation[h.CorrelationID] = h.JournalID
	}
	s.journals[h.JournalID] = h
	s.lines[h.JournalID] = lines
	return lines, true, nil
}

func (s *stubStore) GetJournal(_ context.Context, journalID string) (*domain.JournalHeader, []domain.JournalLine, error) {
	if s.getErr != nil {
		return nil, nil, s.getErr
	}
	h, ok := s.journals[journalID]
	if !ok {
		return nil, nil, nil
	}
	return h, s.lines[journalID], nil
}

func (s *stubStore) GetJournalByCorrelationID(_ context.Context, tenantID, correlationID string) (*domain.JournalHeader, []domain.JournalLine, error) {
	if s.getErr != nil {
		return nil, nil, s.getErr
	}
	journalID, ok := s.byCorrelation[correlationID]
	if !ok {
		return nil, nil, nil
	}
	h, ok := s.journals[journalID]
	if !ok || h.TenantID != tenantID {
		return nil, nil, nil
	}
	return h, s.lines[journalID], nil
}

func (s *stubStore) ListJournals(_ context.Context, filter domain.ListJournalsFilter) ([]domain.JournalHeader, error) {
	s.lastListFilter = filter
	if s.listErr != nil {
		return nil, s.listErr
	}
	// Filters by tenant like the real store, so a test that asks for another
	// tenant's ledger cannot pass merely because the stub ignored the scope.
	var out []domain.JournalHeader
	for _, h := range s.journals {
		if h.TenantID == filter.TenantID {
			out = append(out, *h)
		}
	}
	return out, nil
}

func (s *stubStore) TransitionJournal(_ context.Context, _, journalID string, from, to domain.JournalStatus, actor string) error {
	if s.beforeTransition != nil {
		s.beforeTransition()
	}
	if s.transitionErr != nil {
		return s.transitionErr
	}
	h, ok := s.journals[journalID]
	if !ok || h.Status != from {
		return domain.ErrInvalidTransition
	}
	h.Status = to
	return nil
}

// ReverseJournal mirrors the real store's atomicity: if the original is no
// longer FINALIZED the reversing journal is NOT created either. A stub that
// created it anyway would let the handler's double-counting regression pass.
func (s *stubStore) ReverseJournal(
	ctx context.Context,
	_, originalJournalID string,
	reversing *domain.JournalHeader,
	reversingLines []domain.JournalLine,
	actorPrincipalID string,
) ([]domain.JournalLine, bool, error) {
	if s.reverseErr != nil {
		return nil, false, s.reverseErr
	}
	if reversing.CorrelationID != "" {
		if existingID, ok := s.byCorrelation[reversing.CorrelationID]; ok {
			existing := s.journals[existingID]
			*reversing = *existing
			return s.lines[existingID], false, nil
		}
	}

	original, ok := s.journals[originalJournalID]
	if !ok || original.Status != domain.JournalStatusFinalized {
		return nil, false, domain.ErrInvalidTransition
	}

	if reversing.CorrelationID != "" {
		s.byCorrelation[reversing.CorrelationID] = reversing.JournalID
	}
	s.journals[reversing.JournalID] = reversing
	s.lines[reversing.JournalID] = reversingLines

	original.Status = domain.JournalStatusReversed
	original.ReversedByPrincipalID = &actorPrincipalID
	return reversingLines, true, nil
}

func (s *stubStore) SumLines(_ context.Context, _, _ string) (domain.Amount, domain.Amount, error) {
	return s.debitTotal, s.creditTotal, s.sumErr
}

// CompileTrialBalance mirrors the real store's own filtering rule (only
// FINALIZED/REVERSED journals contribute) and aggregation (net = debit -
// credit per account) against the stub's own journals/lines, rather than
// returning a canned result — a stub that faked this would let a handler
// regression that passes the wrong scope down go uncaught.
func (s *stubStore) CompileTrialBalance(_ context.Context, tenantID, legalEntityID, fiscalPeriod, _, principalID, idempotencyKey string) (*domain.TrialBalanceSnapshot, bool, error) {
	s.lastCompileLegalEntityID, s.lastCompileFiscalPeriod, s.lastCompileKey = legalEntityID, fiscalPeriod, idempotencyKey
	if s.compileErr != nil {
		return nil, false, s.compileErr
	}
	snap := &domain.TrialBalanceSnapshot{
		TrialBalanceSnapshotID: "tb-" + legalEntityID + "-" + fiscalPeriod,
		TenantID:               tenantID,
		LegalEntityID:          legalEntityID,
		FiscalPeriod:           fiscalPeriod,
		CompiledByPrincipalID:  principalID,
	}
	balances := map[string]*big.Rat{}
	for _, h := range s.journals {
		if h.TenantID != tenantID || h.LegalEntityID != legalEntityID || h.FiscalPeriod != fiscalPeriod {
			continue
		}
		if h.Status != domain.JournalStatusFinalized && h.Status != domain.JournalStatusReversed {
			continue
		}
		snap.LedgerWatermark++
		for _, l := range s.lines[h.JournalID] {
			if balances[l.AccountCode] == nil {
				balances[l.AccountCode] = new(big.Rat)
			}
			balances[l.AccountCode].Add(balances[l.AccountCode], new(big.Rat).Sub(l.DebitAmount.Rat(), l.CreditAmount.Rat()))
		}
	}
	for code, bal := range balances {
		snap.Lines = append(snap.Lines, domain.TrialBalanceLine{AccountCode: code, NetBalance: bal.FloatString(2)})
	}
	s.trialBalances[snap.TrialBalanceSnapshotID] = snap
	return snap, s.compileReplayed, nil
}

// ValidateTrialBalance: validateTBErr, when set, is returned (a mismatch returns the dataset with a validation).
func (s *stubStore) ValidateTrialBalance(_ context.Context, tenantID, snapshotID, principalID string) (*domain.TrialBalanceSnapshot, error) {
	snap, ok := s.trialBalances[snapshotID]
	if !ok || snap.TenantID != tenantID {
		return nil, domain.ErrTrialBalanceNotFound
	}
	if s.validateTBErr != nil {
		if s.validateTBErr == domain.ErrTrialBalanceMismatch {
			snap.Validation = &domain.TrialBalanceValidation{Differences: []domain.TrialBalanceDifference{{AccountCode: "1000", DatasetNet: "100.00", LedgerNet: "90.00", DifferenceNet: "10.00"}}, ValidatedBy: principalID}
			return snap, s.validateTBErr
		}
		return nil, s.validateTBErr
	}
	snap.Status = domain.TrialBalanceValidated
	snap.Validation = &domain.TrialBalanceValidation{Matched: true, Differences: []domain.TrialBalanceDifference{}, ValidatedBy: principalID}
	return snap, nil
}

func (s *stubStore) GetTrialBalanceMetadata(ctx context.Context, tenantID, snapshotID string) (*domain.TrialBalanceMetadata, error) {
	snap, err := s.GetTrialBalance(ctx, tenantID, snapshotID)
	if err != nil {
		return nil, err
	}
	return &domain.TrialBalanceMetadata{Snapshot: snap, History: []domain.TrialBalanceLifecycleRow{}}, nil
}

func (s *stubStore) GetTrialBalance(_ context.Context, tenantID, snapshotID string) (*domain.TrialBalanceSnapshot, error) {
	if s.getTBErr != nil {
		return nil, s.getTBErr
	}
	snap, ok := s.trialBalances[snapshotID]
	if !ok || snap.TenantID != tenantID {
		return nil, domain.ErrTrialBalanceNotFound
	}
	return snap, nil
}

func (s *stubStore) CreateAccount(_ context.Context, a *domain.Account) error {
	if s.createAccountErr != nil {
		return s.createAccountErr
	}
	if a.ParentAccountID != nil {
		if _, ok := s.accounts[*a.ParentAccountID]; !ok {
			return domain.ErrParentAccountNotFound
		}
	}
	key := a.TenantID + "|" + a.AccountCode
	if _, exists := s.accountsByCode[key]; exists {
		return domain.ErrAccountAlreadyExists
	}
	a.Version = 1
	s.accounts[a.AccountID] = a
	s.accountsByCode[key] = a
	s.accountVersions[key] = []*domain.AccountVersion{{
		AccountVersionID: "v1-" + key, AccountID: a.AccountID, TenantID: a.TenantID,
		AccountCode: a.AccountCode, Version: 1, AccountName: a.AccountName,
		AccountType: a.AccountType, ParentAccountID: a.ParentAccountID,
		IsControlAccount: a.IsControlAccount, DirectPostingRestricted: a.DirectPostingRestricted,
		Status: a.Status, EffectiveFrom: a.CreatedAt, ChangeKind: "CREATED",
		CreatedAt: a.CreatedAt, CreatedByPrincipalID: a.CreatedByPrincipalID,
	}}
	return nil
}

// replayCommand mirrors the real store's command_idempotency lookup: a key
// already claimed by the same command and account replays the account as it
// now stands; a key claimed by a different command or account is the
// idempotency conflict; an unclaimed key returns ok=false to execute.
func (s *stubStore) replayCommand(tenantID, idempotencyKey, command, accountCode string) (bool, *domain.Account, bool, error) {
	entry, claimed := s.commandIdempotency[tenantID+"|"+idempotencyKey]
	if !claimed {
		return false, nil, false, nil
	}
	if entry.command != command || entry.accountCode != accountCode {
		return false, nil, false, fmt.Errorf("%w: key was claimed by %s on %s",
			domain.ErrIdempotencyKeyConflict, entry.command, entry.accountCode)
	}
	a, ok := s.accountsByCode[tenantID+"|"+accountCode]
	if !ok {
		return false, nil, false, domain.ErrAccountNotFound
	}
	return true, a, true, nil
}

// claimCommand records a key once its command has succeeded, mirroring the
// real store's insert after the write in the same transaction.
func (s *stubStore) claimCommand(tenantID, idempotencyKey, command, accountCode string) {
	s.commandIdempotency[tenantID+"|"+idempotencyKey] = commandIdempotencyEntry{
		command: command, accountCode: accountCode,
	}
}

// AmendAccountVersion mirrors the real store's core invariants: expected
// version is enforced, a new version is appended, and the head row advances.
// An Idempotency-Key already claimed by this command and account replays the
// account instead of appending a second version.
func (s *stubStore) AmendAccountVersion(_ context.Context, tenantID, accountCode, idempotencyKey string, expectedVersion int64, effectiveFrom time.Time, a *domain.Account, reason string, evidence []string, sourcePolicyRef string, principalID string) (*domain.Account, *domain.AccountChangeApproval, bool, error) {
	if s.amendAccountErr != nil {
		return nil, nil, false, s.amendAccountErr
	}
	if replay, acct, ok, err := s.replayCommand(tenantID, idempotencyKey, commandStubAmendAccount, accountCode); err != nil {
		return nil, nil, false, err
	} else if ok {
		return acct, nil, replay, nil
	}
	key := tenantID + "|" + accountCode
	cur, ok := s.accountsByCode[key]
	if !ok {
		return nil, nil, false, domain.ErrAccountNotFound
	}
	if expectedVersion > 0 && cur.Version != expectedVersion {
		return nil, nil, false, domain.ErrAccountVersionConflict
	}
	versions := s.accountVersions[key]
	if len(versions) > 0 {
		prev := versions[len(versions)-1]
		if effectiveFrom.Before(prev.EffectiveFrom) {
			return nil, nil, false, domain.ErrAccountEffectiveDate
		}
	}
	updated := *cur
	updated.AccountName = a.AccountName
	updated.AccountType = a.AccountType
	updated.ParentAccountID = a.ParentAccountID
	updated.IsControlAccount = a.IsControlAccount
	updated.DirectPostingRestricted = a.DirectPostingRestricted
	updated.Status = a.Status

	// SPEC_DEVIATIONS A4/B16: a control account on either side of the
	// amendment is recorded pending, not applied, mirroring the real store.
	if cur.IsControlAccount || updated.IsControlAccount {
		if strings.TrimSpace(reason) == "" {
			return nil, nil, false, domain.ErrAccountChangeReasonRequired
		}
		change := &domain.AccountChangeApproval{
			ChangeID: "change-" + fmt.Sprint(len(s.accountChanges)+1), TenantID: tenantID,
			AccountID: cur.AccountID, AccountCode: accountCode, ChangeKind: domain.AccountChangeKindAmended,
			ExpectedVersion: cur.Version, Amendment: &updated, EffectiveFrom: effectiveFrom,
			Reason: reason, EvidenceRefs: evidence, SourcePolicyRef: sourcePolicyRef, Status: domain.AccountChangeStatusPending,
			ProposedAt: time.Now().UTC(), ProposedByPrincipalID: principalID,
		}
		s.accountChanges[change.ChangeID] = change
		s.claimCommand(tenantID, idempotencyKey, commandStubAmendAccount, accountCode)
		return cur, change, false, nil
	}

	if len(versions) > 0 {
		versions[len(versions)-1].EffectiveTo = &effectiveFrom
	}
	updated.Version = cur.Version + 1
	*cur = updated
	s.accountVersions[key] = append(versions, &domain.AccountVersion{
		AccountVersionID: "v" + fmt.Sprint(updated.Version) + "-" + key,
		AccountID:        updated.AccountID, TenantID: updated.TenantID, AccountCode: updated.AccountCode,
		Version: updated.Version, AccountName: updated.AccountName, AccountType: updated.AccountType,
		ParentAccountID: updated.ParentAccountID, IsControlAccount: updated.IsControlAccount,
		DirectPostingRestricted: updated.DirectPostingRestricted, Status: updated.Status,
		EffectiveFrom: effectiveFrom, ChangeKind: "AMENDED", ChangeReason: reason,
		EvidenceRefs: evidence, CreatedAt: time.Now().UTC(), CreatedByPrincipalID: principalID,
	})
	s.claimCommand(tenantID, idempotencyKey, commandStubAmendAccount, accountCode)
	return cur, nil, false, nil
}

func (s *stubStore) GetAccountByCode(_ context.Context, tenantID, accountCode string) (*domain.Account, error) {
	a, ok := s.accountsByCode[tenantID+"|"+accountCode]
	if !ok {
		return nil, domain.ErrAccountNotFound
	}
	return a, nil
}

func (s *stubStore) ListAccounts(_ context.Context, tenantID string) ([]domain.Account, error) {
	var out []domain.Account
	for _, a := range s.accounts {
		if a.TenantID == tenantID {
			out = append(out, *a)
		}
	}
	return out, nil
}

// GetAccountAsOf mirrors the real store's half-open interval lookup
// [effective_from, effective_to) over the stub's own version history.
func (s *stubStore) GetAccountAsOf(_ context.Context, tenantID, accountCode string, asOf time.Time) (*domain.AccountVersion, error) {
	var found *domain.AccountVersion
	for _, v := range s.accountVersions[tenantID+"|"+accountCode] {
		if v.EffectiveFrom.After(asOf) {
			continue
		}
		if v.EffectiveTo != nil && !asOf.Before(*v.EffectiveTo) {
			continue
		}
		if found == nil || v.Version > found.Version {
			found = v
		}
	}
	if found == nil {
		return nil, domain.ErrAccountNotFound
	}
	return found, nil
}

// ReparentAccount mirrors the real store's guards: cycles are refused by
// walking the ancestors of the prospective parent, and a backdated effective
// date is refused before any version is written. An Idempotency-Key already
// claimed by this command and account replays the account instead of
// appending a second version.
func (s *stubStore) ReparentAccount(_ context.Context, tenantID, accountCode, idempotencyKey string, parentAccountID *string, expectedVersion int64, effectiveFrom time.Time, reason string, evidence []string, sourcePolicyRef string, principalID string) (*domain.Account, *domain.AccountChangeApproval, bool, error) {
	if replay, acct, ok, err := s.replayCommand(tenantID, idempotencyKey, commandStubReparentAccount, accountCode); err != nil {
		return nil, nil, false, err
	} else if ok {
		return acct, nil, replay, nil
	}
	key := tenantID + "|" + accountCode
	a, ok := s.accountsByCode[key]
	if !ok {
		return nil, nil, false, domain.ErrAccountNotFound
	}
	if expectedVersion > 0 && a.Version != expectedVersion {
		return nil, nil, false, domain.ErrAccountVersionConflict
	}
	parentIsControl := false
	if parentAccountID != nil {
		if *parentAccountID == a.AccountID {
			return nil, nil, false, domain.ErrAccountHierarchyCycle
		}
		ancestor, ok := s.accounts[*parentAccountID]
		if !ok {
			return nil, nil, false, domain.ErrParentAccountNotFound
		}
		parentIsControl = ancestor.IsControlAccount
		seen := map[string]bool{}
		for ancestor != nil {
			if ancestor.AccountID == a.AccountID {
				return nil, nil, false, domain.ErrAccountHierarchyCycle
			}
			if seen[ancestor.AccountID] {
				break
			}
			seen[ancestor.AccountID] = true
			if ancestor.ParentAccountID == nil {
				break
			}
			ancestor = s.accounts[*ancestor.ParentAccountID]
		}
	}
	sameParent := (a.ParentAccountID == nil && parentAccountID == nil) ||
		(a.ParentAccountID != nil && parentAccountID != nil && *a.ParentAccountID == *parentAccountID)
	if sameParent {
		return a, nil, false, nil
	}
	effective := effectiveFrom
	if effective.IsZero() {
		effective = time.Now().UTC()
	}
	if effective.Before(time.Now().UTC().Truncate(24 * time.Hour)) {
		return nil, nil, false, domain.ErrAccountHierarchyBackdated
	}
	versions := s.accountVersions[key]
	if len(versions) > 0 {
		prev := versions[len(versions)-1]
		if effective.Before(prev.EffectiveFrom) {
			return nil, nil, false, domain.ErrAccountEffectiveDate
		}
	}

	// SPEC_DEVIATIONS A4/B16: moving a control account, or moving an
	// ordinary account under one, is recorded pending, not applied.
	if a.IsControlAccount || parentIsControl {
		if strings.TrimSpace(reason) == "" {
			return nil, nil, false, domain.ErrAccountChangeReasonRequired
		}
		change := &domain.AccountChangeApproval{
			ChangeID: "change-" + fmt.Sprint(len(s.accountChanges)+1), TenantID: tenantID,
			AccountID: a.AccountID, AccountCode: accountCode, ChangeKind: domain.AccountChangeKindReparented,
			ExpectedVersion: a.Version, NewParentAccountID: parentAccountID, EffectiveFrom: effective,
			Reason: reason, EvidenceRefs: evidence, SourcePolicyRef: sourcePolicyRef, Status: domain.AccountChangeStatusPending,
			ProposedAt: time.Now().UTC(), ProposedByPrincipalID: principalID,
		}
		s.accountChanges[change.ChangeID] = change
		s.claimCommand(tenantID, idempotencyKey, commandStubReparentAccount, accountCode)
		return a, change, false, nil
	}

	if len(versions) > 0 {
		versions[len(versions)-1].EffectiveTo = &effective
	}
	a.ParentAccountID = parentAccountID
	a.Version++
	s.accountVersions[key] = append(versions, &domain.AccountVersion{
		AccountVersionID: "v" + fmt.Sprint(a.Version) + "-" + key,
		AccountID:        a.AccountID, TenantID: a.TenantID, AccountCode: a.AccountCode,
		Version: a.Version, AccountName: a.AccountName, AccountType: a.AccountType,
		ParentAccountID: a.ParentAccountID, IsControlAccount: a.IsControlAccount,
		DirectPostingRestricted: a.DirectPostingRestricted, Status: a.Status,
		EffectiveFrom: effective, ChangeKind: "REPARENTED", ChangeReason: reason,
		EvidenceRefs: evidence, CreatedAt: time.Now().UTC(), CreatedByPrincipalID: principalID,
	})
	s.claimCommand(tenantID, idempotencyKey, commandStubReparentAccount, accountCode)
	return a, nil, false, nil
}

func (s *stubStore) ActivateAccount(_ context.Context, tenantID, accountCode string, expectedVersion int64, effectiveFrom time.Time, reason string, evidence []string, principalID string) (*domain.Account, error) {
	return s.changeAccountStatus(tenantID, accountCode, "ACTIVE", "ACTIVATED", expectedVersion, effectiveFrom, reason, evidence, principalID)
}

func (s *stubStore) DeactivateAccount(_ context.Context, tenantID, accountCode string, expectedVersion int64, effectiveFrom time.Time, reason string, evidence []string, principalID string) (*domain.Account, error) {
	return s.changeAccountStatus(tenantID, accountCode, "INACTIVE", "DEACTIVATED", expectedVersion, effectiveFrom, reason, evidence, principalID)
}

func (s *stubStore) GetAccountChangeApproval(_ context.Context, tenantID, changeID string) (*domain.AccountChangeApproval, error) {
	c, ok := s.accountChanges[changeID]
	if !ok || c.TenantID != tenantID {
		return nil, domain.ErrAccountChangeNotFound
	}
	return c, nil
}

// ApproveAccountChange mirrors the real store's second half of a gated
// reparent/amendment: it refuses a self-approval, then applies exactly the
// same version-append-and-advance-head logic AmendAccountVersion/
// ReparentAccount use for an ungated change.
func (s *stubStore) ApproveAccountChange(_ context.Context, tenantID, changeID, principalID, idempotencyKey string) (*domain.Account, bool, error) {
	c, ok := s.accountChanges[changeID]
	if !ok || c.TenantID != tenantID {
		return nil, false, domain.ErrAccountChangeNotFound
	}
	if c.Status != domain.AccountChangeStatusPending {
		return nil, false, domain.ErrAccountChangeNotPending
	}
	if c.ProposedByPrincipalID == principalID {
		return nil, false, domain.ErrAccountChangeSelfApproval
	}
	key := tenantID + "|" + c.AccountCode
	cur, ok := s.accountsByCode[key]
	if !ok {
		return nil, false, domain.ErrAccountNotFound
	}
	if cur.Version != c.ExpectedVersion {
		return nil, false, domain.ErrAccountVersionConflict
	}

	updated := *cur
	switch c.ChangeKind {
	case domain.AccountChangeKindReparented:
		updated.ParentAccountID = c.NewParentAccountID
	case domain.AccountChangeKindAmended:
		updated.AccountName = c.Amendment.AccountName
		updated.AccountType = c.Amendment.AccountType
		updated.ParentAccountID = c.Amendment.ParentAccountID
		updated.IsControlAccount = c.Amendment.IsControlAccount
		updated.DirectPostingRestricted = c.Amendment.DirectPostingRestricted
		updated.Status = c.Amendment.Status
	}
	versions := s.accountVersions[key]
	if len(versions) > 0 {
		versions[len(versions)-1].EffectiveTo = &c.EffectiveFrom
	}
	updated.Version = cur.Version + 1
	*cur = updated
	s.accountVersions[key] = append(versions, &domain.AccountVersion{
		AccountVersionID: "v" + fmt.Sprint(updated.Version) + "-" + key,
		AccountID:        updated.AccountID, TenantID: updated.TenantID, AccountCode: updated.AccountCode,
		Version: updated.Version, AccountName: updated.AccountName, AccountType: updated.AccountType,
		ParentAccountID: updated.ParentAccountID, IsControlAccount: updated.IsControlAccount,
		DirectPostingRestricted: updated.DirectPostingRestricted, Status: updated.Status,
		EffectiveFrom: c.EffectiveFrom, ChangeKind: c.ChangeKind, ChangeReason: c.Reason,
		EvidenceRefs: c.EvidenceRefs, CreatedAt: time.Now().UTC(), CreatedByPrincipalID: c.ProposedByPrincipalID,
	})
	now := time.Now().UTC()
	c.Status = domain.AccountChangeStatusApproved
	c.ApprovedAt = &now
	c.ApprovedByPrincipalID = &principalID
	return cur, false, nil
}

// changeAccountStatus mirrors the real store's transition invariants: idempotent
// when already in the target status, version-guarded, and one appended version
// per real transition.
func (s *stubStore) changeAccountStatus(tenantID, accountCode, newStatus, changeKind string, expectedVersion int64, effectiveFrom time.Time, reason string, evidence []string, principalID string) (*domain.Account, error) {
	key := tenantID + "|" + accountCode
	a, ok := s.accountsByCode[key]
	if !ok {
		return nil, domain.ErrAccountNotFound
	}
	if expectedVersion > 0 && a.Version != expectedVersion {
		return nil, domain.ErrAccountVersionConflict
	}
	if a.Status == newStatus {
		return a, nil
	}
	versions := s.accountVersions[key]
	if len(versions) > 0 {
		prev := versions[len(versions)-1]
		if effectiveFrom.Before(prev.EffectiveFrom) {
			return nil, domain.ErrAccountEffectiveDate
		}
		prev.EffectiveTo = &effectiveFrom
	}
	a.Status = newStatus
	a.Version++
	s.accountVersions[key] = append(versions, &domain.AccountVersion{
		AccountVersionID: "v" + fmt.Sprint(a.Version) + "-" + key,
		AccountID:        a.AccountID, TenantID: a.TenantID, AccountCode: a.AccountCode,
		Version: a.Version, AccountName: a.AccountName, AccountType: a.AccountType,
		ParentAccountID: a.ParentAccountID, IsControlAccount: a.IsControlAccount,
		DirectPostingRestricted: a.DirectPostingRestricted, Status: a.Status,
		EffectiveFrom: effectiveFrom, ChangeKind: changeKind, ChangeReason: reason,
		EvidenceRefs: evidence, CreatedAt: time.Now().UTC(), CreatedByPrincipalID: principalID,
	})
	return a, nil
}

// SetAccountMapping mirrors the real store's own validation rule (the
// target account must exist and be ACTIVE) against the stub's own
// accounts, rather than trusting the caller — a stub that skipped this
// would let a handler regression that forgets to validate go uncaught.
func (s *stubStore) SetAccountMapping(_ context.Context, m *domain.AccountMapping) error {
	if s.setMappingErr != nil {
		return s.setMappingErr
	}
	a, ok := s.accountsByCode[m.TenantID+"|"+m.AccountCode]
	if !ok || a.Status != "ACTIVE" {
		return domain.ErrMappingTargetAccountInvalid
	}
	s.currentMappings[m.TenantID+"|"+m.MappingKey] = m
	return nil
}

func (s *stubStore) GetCurrentAccountMapping(_ context.Context, tenantID, mappingKey string) (*domain.AccountMapping, error) {
	m, ok := s.currentMappings[tenantID+"|"+mappingKey]
	if !ok {
		return nil, domain.ErrAccountMappingNotFound
	}
	return m, nil
}

// GetCurrentAccountMappingScoped's tiered entity/book fallback is verified
// against real Postgres (acc02_account_mapping_governance_integration_test.go);
// the stub's flat map has no scope dimension, so this simply delegates to the
// tenant-wide lookup — sufficient for handler tests exercising the plumbing.
func (s *stubStore) GetCurrentAccountMappingScoped(ctx context.Context, tenantID, mappingKey, _, _ string) (*domain.AccountMapping, error) {
	return s.GetCurrentAccountMapping(ctx, tenantID, mappingKey)
}

func (s *stubStore) ListAccountMappings(_ context.Context, tenantID string) ([]domain.AccountMapping, error) {
	var out []domain.AccountMapping
	for _, m := range s.currentMappings {
		if m.TenantID == tenantID {
			out = append(out, *m)
		}
	}
	return out, nil
}

// CreateMapping, ApproveMapping, ActivateMapping and SupersedeMapping mirror
// the real store's state model (Draft -> Approved -> Active -> Superseded)
// and its maker-checker rule, against the stub's own accounts/mappings
// rather than trusting the caller — same rationale as SetAccountMapping's
// stub above.
// Idempotency replay itself is verified against real Postgres
// (acc02_account_mapping_governance_integration_test.go); these stubs take
// and ignore idempotencyKey (always behaving as a fresh call) so the
// handler's own plumbing (mandatory header, passing it through) is still
// exercised without duplicating that coverage here.
func (s *stubStore) CreateMapping(_ context.Context, m *domain.AccountMapping, _ string) (bool, error) {
	a, ok := s.accountsByCode[m.TenantID+"|"+m.AccountCode]
	if !ok || a.Status != "ACTIVE" {
		return false, domain.ErrMappingTargetAccountInvalid
	}
	m.Status = domain.AccountMappingStatusDraft
	m.IsHighRisk = a.IsControlAccount
	if s.mappingsByID == nil {
		s.mappingsByID = map[string]*domain.AccountMapping{}
	}
	s.mappingsByID[m.AccountMappingID] = m
	return false, nil
}

func (s *stubStore) ApproveMapping(_ context.Context, tenantID, mappingID, principalID, _, reason string) (*domain.AccountMapping, bool, error) {
	m, ok := s.mappingsByID[mappingID]
	if !ok || m.TenantID != tenantID {
		return nil, false, domain.ErrMappingNotFoundByID
	}
	if m.Status != domain.AccountMappingStatusDraft {
		return nil, false, domain.ErrMappingNotDraft
	}
	if m.IsHighRisk && m.CreatedByPrincipalID == principalID {
		return nil, false, domain.ErrMappingSelfApproval
	}
	now := time.Now().UTC()
	m.Status = domain.AccountMappingStatusApproved
	m.ApprovedAt = &now
	m.ApprovedByPrincipalID = principalID
	if reason != "" {
		m.Reason = reason
	}
	return m, false, nil
}

func (s *stubStore) ActivateMapping(_ context.Context, tenantID, mappingID string, effectiveFrom time.Time, _, reason string) (*domain.AccountMapping, bool, error) {
	m, ok := s.mappingsByID[mappingID]
	if !ok || m.TenantID != tenantID {
		return nil, false, domain.ErrMappingNotFoundByID
	}
	if m.Status != domain.AccountMappingStatusApproved {
		return nil, false, domain.ErrMappingNotApproved
	}
	at := effectiveFrom
	if at.IsZero() {
		at = time.Now().UTC()
	}
	key := tenantID + "|" + m.MappingKey
	if prev, ok := s.currentMappings[key]; ok && prev.Status == domain.AccountMappingStatusActive {
		prev.Status = domain.AccountMappingStatusSuperseded
		prev.EffectiveTo = &at
		prev.SupersededAt = &at
		id := mappingID
		prev.SupersededByMappingID = &id
	}
	m.Status = domain.AccountMappingStatusActive
	m.ActivatedAt = &at
	m.EffectiveFrom = at
	if reason != "" {
		m.Reason = reason
	}
	s.currentMappings[key] = m
	return m, false, nil
}

func (s *stubStore) SupersedeMapping(_ context.Context, tenantID, mappingID, _, _, reason string) (*domain.AccountMapping, bool, error) {
	m, ok := s.mappingsByID[mappingID]
	if !ok || m.TenantID != tenantID {
		return nil, false, domain.ErrMappingNotFoundByID
	}
	if m.Status != domain.AccountMappingStatusActive {
		return nil, false, domain.ErrMappingNotActive
	}
	now := time.Now().UTC()
	m.Status = domain.AccountMappingStatusSuperseded
	m.EffectiveTo = &now
	m.SupersededAt = &now
	if reason != "" {
		m.Reason = reason
	}
	delete(s.currentMappings, tenantID+"|"+m.MappingKey)
	return m, false, nil
}

func (s *stubStore) GetMappingByID(_ context.Context, tenantID, mappingID string) (*domain.AccountMapping, error) {
	m, ok := s.mappingsByID[mappingID]
	if !ok || m.TenantID != tenantID {
		return nil, domain.ErrMappingNotFoundByID
	}
	return m, nil
}

func (s *stubStore) GetMappingAsOf(_ context.Context, tenantID, mappingKey string, asOf time.Time) (*domain.AccountMapping, error) {
	var best *domain.AccountMapping
	for _, m := range s.mappingsByID {
		if m.TenantID != tenantID || m.MappingKey != mappingKey {
			continue
		}
		if m.Status != domain.AccountMappingStatusActive && m.Status != domain.AccountMappingStatusSuperseded {
			continue
		}
		if m.EffectiveFrom.After(asOf) {
			continue
		}
		if m.EffectiveTo != nil && !m.EffectiveTo.After(asOf) {
			continue
		}
		if best == nil || m.EffectiveFrom.After(best.EffectiveFrom) {
			best = m
		}
	}
	if best == nil {
		return nil, domain.ErrAccountMappingNotFound
	}
	return best, nil
}

func (s *stubStore) ListMappingAmbiguities(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}

func (s *stubStore) CreatePostingExecution(_ context.Context, e *domain.PostingExecution) error {
	if s.createExecErr != nil {
		return s.createExecErr
	}
	s.postingExecutions[e.ExecutionID] = e
	if e.SourceEventID != nil {
		s.bySourceEvent[e.TenantID+"|"+*e.SourceEventID] = e.ExecutionID
	}
	return nil
}

func (s *stubStore) GetPostingExecution(_ context.Context, tenantID, executionID string) (*domain.PostingExecution, error) {
	e, ok := s.postingExecutions[executionID]
	if !ok {
		return nil, domain.ErrPostingExecutionNotFound
	}
	return e, nil
}

func (s *stubStore) GetPostingExecutionBySource(_ context.Context, tenantID, sourceEventID string) (*domain.PostingExecution, error) {
	if s.bySourceErr != nil && (s.bySourceErrFor == "" || s.bySourceErrFor == sourceEventID) {
		return nil, s.bySourceErr
	}
	executionID, ok := s.bySourceEvent[tenantID+"|"+sourceEventID]
	if !ok {
		return nil, domain.ErrPostingExecutionNotFound
	}
	return s.postingExecutions[executionID], nil
}

func (s *stubStore) MarkPostingExecutionCommitted(_ context.Context, tenantID, executionID, journalID string, committedAt time.Time) error {
	if s.markCommittedErr != nil {
		return s.markCommittedErr
	}
	e, ok := s.postingExecutions[executionID]
	if !ok {
		return domain.ErrPostingExecutionNotFound
	}
	e.Status, e.JournalID, e.CommittedAt, e.FailureReason = domain.PostingExecutionStatusCommitted, &journalID, &committedAt, nil
	return nil
}

func (s *stubStore) MarkPostingExecutionFailed(_ context.Context, tenantID, executionID, status, reason string) error {
	if s.markFailedErr != nil {
		return s.markFailedErr
	}
	e, ok := s.postingExecutions[executionID]
	if !ok {
		return domain.ErrPostingExecutionNotFound
	}
	if e.Status == domain.PostingExecutionStatusCommitted {
		return nil // mirrors the store: COMMITTED is terminal
	}
	e.Status, e.FailureReason = status, &reason
	return nil
}

// ClaimPostingExecutionForReprocess mirrors the store's conditional UPDATE:
// only FAILED/QUARANTINED (or a VALIDATING claim older than the timeout)
// can be claimed.
func (s *stubStore) ClaimPostingExecutionForReprocess(_ context.Context, _, executionID string, now time.Time) (bool, error) {
	e, ok := s.postingExecutions[executionID]
	if !ok {
		return false, nil
	}
	stale := e.Status == domain.PostingExecutionStatusValidating && s.claimedAt[executionID].Before(now.Add(-store.ReprocessClaimTimeout))
	if e.Status != domain.PostingExecutionStatusFailed && e.Status != domain.PostingExecutionStatusQuarantined && !stale {
		return false, nil
	}
	e.Status = domain.PostingExecutionStatusValidating
	s.claimedAt[executionID] = now
	return true, nil
}

func (s *stubStore) SetPostingExecutionTrace(_ context.Context, _, executionID, trace string) error {
	if e, ok := s.postingExecutions[executionID]; ok {
		e.CalculationTrace = trace
	}
	return nil
}

func (s *stubStore) FindJournalIDsBySourceEvent(_ context.Context, tenantID, sourceEventID string) ([]string, error) {
	var ids []string
	for id, h := range s.journals {
		if h.TenantID == tenantID && h.SourceEventID != nil && *h.SourceEventID == sourceEventID {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (s *stubStore) SubmitJournalForApproval(_ context.Context, _, journalID, principalID string) error {
	h, ok := s.journals[journalID]
	if !ok || h.ApprovalStatus != domain.ApprovalStatusDraft {
		return domain.ErrInvalidApprovalTransition
	}
	now := time.Now().UTC()
	h.ApprovalStatus, h.SubmittedAt, h.SubmittedByPrincipalID = domain.ApprovalStatusPendingApproval, &now, &principalID
	return nil
}

func (s *stubStore) ApproveJournal(_ context.Context, _, journalID, principalID, fingerprint string) error {
	h, ok := s.journals[journalID]
	if !ok || h.ApprovalStatus != domain.ApprovalStatusPendingApproval {
		return domain.ErrInvalidApprovalTransition
	}
	now := time.Now().UTC()
	h.ApprovalStatus, h.ApprovedAt, h.ApprovedByPrincipalID, h.ApprovalFingerprint = domain.ApprovalStatusApproved, &now, &principalID, &fingerprint
	return nil
}

func (s *stubStore) RejectJournal(_ context.Context, _, journalID, principalID, reason string) error {
	h, ok := s.journals[journalID]
	if !ok || h.ApprovalStatus != domain.ApprovalStatusPendingApproval {
		return domain.ErrInvalidApprovalTransition
	}
	now := time.Now().UTC()
	h.ApprovalStatus, h.RejectedAt, h.RejectedByPrincipalID, h.RejectionReason = domain.ApprovalStatusRejected, &now, &principalID, &reason
	return nil
}

func (s *stubStore) RequestJournalPosting(_ context.Context, _, journalID, principalID string) error {
	h, ok := s.journals[journalID]
	if !ok || h.ApprovalStatus != domain.ApprovalStatusApproved {
		return domain.ErrInvalidApprovalTransition
	}
	now := time.Now().UTC()
	h.ApprovalStatus, h.PostingRequestedAt, h.PostingRequestedByPrincipalID = domain.ApprovalStatusPostingRequested, &now, &principalID
	return nil
}

func (s *stubStore) MarkJournalPosted(_ context.Context, _, journalID string) error {
	h, ok := s.journals[journalID]
	if !ok || h.ApprovalStatus != domain.ApprovalStatusPostingRequested {
		return domain.ErrInvalidApprovalTransition
	}
	h.ApprovalStatus = domain.ApprovalStatusPosted
	return nil
}

func (s *stubStore) AmendDraftJournal(_ context.Context, _, journalID string, updated *domain.JournalHeader, lines []domain.JournalLine) error {
	h, ok := s.journals[journalID]
	if !ok || (h.ApprovalStatus != domain.ApprovalStatusDraft && h.ApprovalStatus != domain.ApprovalStatusPendingApproval) {
		return domain.ErrInvalidApprovalTransition
	}
	h.Description, h.JournalType, h.TransactionDate, h.PostingDate = updated.Description, updated.JournalType, updated.TransactionDate, updated.PostingDate
	h.CurrencyCode, h.BookID, h.ReportingBasis, h.EvidenceRefs = updated.CurrencyCode, updated.BookID, updated.ReportingBasis, updated.EvidenceRefs
	h.ApprovalStatus = domain.ApprovalStatusDraft
	for i := range lines {
		lines[i].JournalID = journalID
		lines[i].LineNumber = i + 1
	}
	s.lines[journalID] = lines
	return nil
}

func (s *stubStore) QueryLedger(_ context.Context, _ string, filter domain.QueryLedgerFilter, limit int) ([]domain.LedgerEntry, bool, error) {
	s.lastLedgerFilter = filter
	var out []domain.LedgerEntry
	for _, e := range s.ledgerEntries {
		if e.LegalEntityID != filter.LegalEntityID {
			continue
		}
		if filter.MaxEntrySeq != nil && e.EntrySeq > *filter.MaxEntrySeq {
			continue
		}
		if filter.AfterEntrySeq != nil && e.EntrySeq <= *filter.AfterEntrySeq {
			continue
		}
		out = append(out, e)
	}
	if limit > 0 && len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

func (s *stubStore) QueryAccountPostings(_ context.Context, tenantID string, q domain.AccountPostingsQuery) (*domain.AccountPostingsPage, error) {
	s.postingsCalls = append(s.postingsCalls, postingsCall{tenantID: tenantID, query: q})
	if s.postingsErr != nil {
		return nil, s.postingsErr
	}
	if s.postingsPage != nil {
		return s.postingsPage, nil
	}
	return &domain.AccountPostingsPage{}, nil
}

func (s *stubStore) QuerySourceEntries(_ context.Context, _, sourceEventID string) ([]domain.LedgerEntry, error) {
	var out []domain.LedgerEntry
	for _, e := range s.ledgerEntries {
		if e.SourceEventID != nil && *e.SourceEventID == sourceEventID {
			out = append(out, e)
		}
	}
	return out, nil
}

func (s *stubStore) QueryAccountBalance(_ context.Context, _ string, _ domain.QueryAccountBalanceRequest) (*domain.LedgerBalance, error) {
	if s.ledgerBalance != nil {
		return s.ledgerBalance, nil
	}
	return &domain.LedgerBalance{}, nil
}

func (s *stubStore) RebuildDerivedBalanceProjection(_ context.Context, _ string, req domain.RebuildBalanceProjectionRequest) error {
	s.rebuildCalled = true
	s.lastRebuildRequest = req
	return nil
}

// Compile-time proof the stub still satisfies the contract the handler
// depends on — a stub that has silently fallen behind the interface is how a
// green test suite stops meaning anything.
var _ handler.Store = (*stubStore)(nil)

type stubPublisher struct {
	created, validated, posted, reversed int
}

func (p *stubPublisher) PublishJournalCreated(_ context.Context, _ domain.JournalHeader) { p.created++ }
func (p *stubPublisher) PublishJournalValidated(_ context.Context, _ domain.JournalHeader) {
	p.validated++
}
func (p *stubPublisher) PublishJournalPosted(_ context.Context, _ domain.JournalHeader) { p.posted++ }
func (p *stubPublisher) PublishJournalReversed(_ context.Context, _ domain.JournalHeader, _ string) {
	p.reversed++
}

type stubAuthZ struct {
	err error

	// denyAction narrows err to a single action code, so a test can prove a
	// command needs its OWN grant rather than any authorization at all.
	denyAction string
	// actions records every action checked, in order.
	actions []string
}

func (a *stubAuthZ) CheckAllowed(_ context.Context, _, _, action string) error {
	a.actions = append(a.actions, action)
	if a.denyAction != "" && action == a.denyAction {
		return a.err
	}
	if a.denyAction != "" {
		return nil
	}
	return a.err
}

type stubClose struct {
	err error
}

func (c *stubClose) CheckPeriodOpen(_ context.Context, _, _, _ string) error { return c.err }

// Ensure stubClose satisfies the interface at compile-time.
var _ close.Client = (*stubClose)(nil)

func newRouter(s *stubStore, p *stubPublisher, a *stubAuthZ) chi.Router {
	return newRouterWithClose(s, p, a, &stubClose{})
}

func newRouterWithClose(s *stubStore, p *stubPublisher, a *stubAuthZ, c close.Client) chi.Router {
	r := chi.NewRouter()
	// The real TenantContext middleware, not a hand-rolled context stuffer:
	// tenant scope reaching the handler is now part of what these tests cover,
	// and a bare router would test a request pipeline this service never runs.
	r.Use(svcmiddleware.TenantContext())

	// The real §4 envelope middleware, pinned to observe mode.
	//
	// The handler reads book_id and evidence_refs off the envelope, so it has to
	// be parsed here or those code paths are never exercised. Observe rather
	// than the deployed write-strict because these are general-ledger tests:
	// what the envelope refuses is uniform middleware behaviour, covered once in
	// internal/envelope, and re-asserting it here would only mean every ledger
	// test had to carry a full envelope to reach the ledger logic it is about.
	r.Use(svcenvelope.MiddlewareWithMode(svcenvelope.ServicePolicy(), svcenvelope.ModeObserve, nil))

	h := handler.New(s, p, a, c, zap.NewNop())
	handler.RegisterRoutes(r, h)
	return r
}

// testTenantID is the verified tenant every request carries unless a test is
// specifically about tenant scope. It matches validCreateReq's body tenant_id.
const testTenantID = "t1"

func doRequest(r chi.Router, method, path string, body any, principalID string) *httptest.ResponseRecorder {
	return doRequestAs(r, method, path, body, principalID, testTenantID)
}

// doRequestAs sends a request as a caller the gateway verified as tenantID.
// An empty tenantID sends no X-Tenant-Id at all — a request that never passed
// ForwardAuth.
func doRequestAs(r chi.Router, method, path string, body any, principalID, tenantID string) *httptest.ResponseRecorder {
	return sendRequest(r, method, path, body, principalID, tenantID, nil)
}

// doRequestWithHeaders sends a request carrying extra §4 envelope headers, for
// the tests that cover inputs the handler reads off the envelope rather than
// the body — book_id and evidence_refs.
func doRequestWithHeaders(r chi.Router, method, path string, body any, principalID string, headers map[string]string) *httptest.ResponseRecorder {
	return sendRequest(r, method, path, body, principalID, testTenantID, headers)
}

// doIdempotentRequest sends an AmendAccountVersion or ReparentAccount request
// with the mandatory Idempotency-Key header those two commands require.
func doIdempotentRequest(r chi.Router, method, path string, body any, principalID, idempotencyKey string) *httptest.ResponseRecorder {
	return doRequestWithHeaders(r, method, path, body, principalID,
		map[string]string{"Idempotency-Key": idempotencyKey})
}

func sendRequest(r chi.Router, method, path string, body any, principalID, tenantID string, headers map[string]string) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if principalID != "" {
		req.Header.Set("X-Principal-Id", principalID)
	}
	if tenantID != "" {
		req.Header.Set("X-Tenant-Id", tenantID)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// ── CreateJournal ────────────────────────────────────────────────────────────

func validCreateReq() domain.CreateJournalRequest {
	return domain.CreateJournalRequest{
		TenantID:      "t1",
		LegalEntityID: "e1",
		FiscalPeriod:  "2026-07",
		Description:   "test journal",
		CorrelationID: "corr-1",

		// ACC-03 required business/source inputs. Posting date deliberately
		// later than transaction date — the ordinary case of a document dated
		// one day and posted another.
		JournalType:     domain.JournalTypeStandard,
		TransactionDate: domain.NewDate(2026, time.July, 28),
		PostingDate:     domain.NewDate(2026, time.July, 31),
		CurrencyCode:    "GBP",

		Lines: []domain.CreateJournalLineInput{
			{AccountCode: "1000", DebitAmount: domain.MustAmount("100")},
			{AccountCode: "4000", CreditAmount: domain.MustAmount("100")},
		},
	}
}

func TestCreateJournal_Success(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	rec := doRequest(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestCreateJournal_MissingPrincipalHeader_Returns401(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	rec := doRequest(r, http.MethodPost, "/v1/journals/", validCreateReq(), "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with no X-Principal-Id, got %d", rec.Code)
	}
}

func TestCreateJournal_AuthorizationDenied_Returns403(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{err: domain.ErrAuthorizationDenied})
	rec := doRequest(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when authorization-svc denies, got %d", rec.Code)
	}
}

func TestCreateJournal_AuthorizationServiceUnavailable_FailsClosed(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{err: domain.ErrAuthorizationServiceUnavailable})
	rec := doRequest(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when authorization-svc is unreachable (fail closed), got %d", rec.Code)
	}
}

func TestCreateJournal_NoLines_Rejected(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	req := validCreateReq()
	req.Lines = nil
	rec := doRequest(r, http.MethodPost, "/v1/journals/", req, "principal-1")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for a journal with no lines, got %d", rec.Code)
	}
}

func TestCreateJournal_LineWithBothDebitAndCredit_Rejected(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	req := validCreateReq()
	req.Lines[0].CreditAmount = domain.MustAmount("50") // now has both debit and credit set — invalid
	rec := doRequest(r, http.MethodPost, "/v1/journals/", req, "principal-1")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for a line with both debit and credit set, got %d", rec.Code)
	}
}

func TestCreateJournal_MissingCorrelationID_Rejected(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	req := validCreateReq()
	req.CorrelationID = ""
	rec := doRequest(r, http.MethodPost, "/v1/journals/", req, "principal-1")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 with no correlation_id (required as the idempotency key), got %d", rec.Code)
	}
}

func TestCreateJournal_RetriedCorrelationID_ReturnsOriginalNotDuplicate(t *testing.T) {
	s := newStubStore()
	pub := &stubPublisher{}
	r := newRouter(s, pub, &stubAuthZ{})

	req := validCreateReq()
	rec1 := doRequest(r, http.MethodPost, "/v1/journals/", req, "principal-1")
	if rec1.Code != http.StatusCreated {
		t.Fatalf("expected 201 on first call, got %d: %s", rec1.Code, rec1.Body.String())
	}
	var first domain.JournalWithLines
	if err := json.Unmarshal(rec1.Body.Bytes(), &first); err != nil {
		t.Fatalf("decode first response: %v", err)
	}

	// Simulate a client retry after a network timeout: identical request,
	// same correlation_id.
	rec2 := doRequest(r, http.MethodPost, "/v1/journals/", req, "principal-1")
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 on retried correlation_id (idempotent replay, not a new journal), got %d: %s", rec2.Code, rec2.Body.String())
	}
	var second domain.JournalWithLines
	if err := json.Unmarshal(rec2.Body.Bytes(), &second); err != nil {
		t.Fatalf("decode second response: %v", err)
	}

	if second.JournalID != first.JournalID {
		t.Fatalf("retried call returned a different journal_id (%s) than the original (%s) — this is the exact duplicate-posting bug idempotency keys exist to prevent",
			second.JournalID, first.JournalID)
	}
	if len(s.journals) != 1 {
		t.Fatalf("expected exactly 1 journal to exist in the store after a retry, got %d", len(s.journals))
	}
	if pub.created != 0 {
		t.Fatalf("Invariant I-13: handler must not publish synchronously to Kafka, got %d", pub.created)
	}
}

// ── ValidateJournal ──────────────────────────────────────────────────────────

func TestValidateJournal_Unbalanced_Rejected(t *testing.T) {
	s := newStubStore()
	s.journals["j1"] = &domain.JournalHeader{JournalID: "j1", TenantID: "t1", LegalEntityID: "e1", Status: domain.JournalStatusPending}
	s.debitTotal, s.creditTotal = domain.MustAmount("1.00"), domain.MustAmount("0.90") // deliberately unbalanced

	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	rec := doRequest(r, http.MethodPost, "/v1/journals/j1/validate", nil, "principal-1")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for an unbalanced journal, got %d: %s", rec.Code, rec.Body.String())
	}
	if s.journals["j1"].Status != domain.JournalStatusPending {
		t.Fatalf("an unbalanced journal must NOT transition to VALIDATED, still got %s", s.journals["j1"].Status)
	}
}

func TestValidateJournal_Balanced_Succeeds(t *testing.T) {
	s := newStubStore()
	s.journals["j1"] = &domain.JournalHeader{JournalID: "j1", TenantID: "t1", LegalEntityID: "e1", Status: domain.JournalStatusPending}
	s.debitTotal, s.creditTotal = domain.MustAmount("1.00"), domain.MustAmount("1.00")

	pub := &stubPublisher{}
	r := newRouter(s, pub, &stubAuthZ{})
	rec := doRequest(r, http.MethodPost, "/v1/journals/j1/validate", nil, "principal-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for a balanced journal, got %d: %s", rec.Code, rec.Body.String())
	}
	if s.journals["j1"].Status != domain.JournalStatusValidated {
		t.Fatalf("expected status VALIDATED, got %s", s.journals["j1"].Status)
	}
	if pub.validated != 0 {
		t.Fatalf("Invariant I-13: handler must not publish synchronously to Kafka, got %d", pub.validated)
	}
}

// ── PostJournal ──────────────────────────────────────────────────────────────

func TestPostJournal_FromPending_Rejected(t *testing.T) {
	// Tri-Phase Commit must be sequential: PENDING -> FINALIZED directly (skipping
	// VALIDATED) is not a legal transition.
	s := newStubStore()
	s.journals["j1"] = &domain.JournalHeader{JournalID: "j1", TenantID: "t1", LegalEntityID: "e1", Status: domain.JournalStatusPending}

	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	rec := doRequest(r, http.MethodPost, "/v1/journals/j1/post", nil, "principal-1")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 posting a PENDING (not VALIDATED) journal, got %d", rec.Code)
	}
}

func TestPostJournal_FromValidated_Succeeds(t *testing.T) {
	s := newStubStore()
	s.journals["j1"] = &domain.JournalHeader{JournalID: "j1", TenantID: "t1", LegalEntityID: "e1", Status: domain.JournalStatusValidated}

	pub := &stubPublisher{}
	r := newRouter(s, pub, &stubAuthZ{})
	rec := doRequest(r, http.MethodPost, "/v1/journals/j1/post", nil, "principal-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if s.journals["j1"].Status != domain.JournalStatusFinalized {
		t.Fatalf("expected status FINALIZED, got %s", s.journals["j1"].Status)
	}
	if pub.posted != 0 {
		t.Fatalf("Invariant I-13: handler must not publish synchronously to Kafka, got %d", pub.posted)
	}
}

// ── ReverseJournal ───────────────────────────────────────────────────────────

func TestReverseJournal_OnlyFinalizedIsReversible(t *testing.T) {
	s := newStubStore()
	s.journals["j1"] = &domain.JournalHeader{JournalID: "j1", TenantID: "t1", LegalEntityID: "e1", Status: domain.JournalStatusValidated}

	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	rec := doRequest(r, http.MethodPost, "/v1/journals/j1/reverse",
		domain.ReverseJournalRequest{Reason: "correction", CorrelationID: "corr-reverse-1"}, "principal-1")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 reversing a non-FINALIZED journal, got %d", rec.Code)
	}
}

func TestReverseJournal_Finalized_CreatesInvertedReversingJournal(t *testing.T) {
	s := newStubStore()
	s.journals["j1"] = &domain.JournalHeader{JournalID: "j1", TenantID: "t1", LegalEntityID: "e1", Status: domain.JournalStatusFinalized}
	s.lines["j1"] = []domain.JournalLine{
		{AccountCode: "1000", DebitAmount: domain.MustAmount("100"), CreditAmount: domain.MustAmount("0")},
		{AccountCode: "4000", DebitAmount: domain.MustAmount("0"), CreditAmount: domain.MustAmount("100")},
	}

	pub := &stubPublisher{}
	r := newRouter(s, pub, &stubAuthZ{})
	rec := doRequest(r, http.MethodPost, "/v1/journals/j1/reverse",
		domain.ReverseJournalRequest{Reason: "correction", CorrelationID: "corr-reverse-1"}, "principal-1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var result domain.JournalWithLines
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if len(result.Lines) != 2 {
		t.Fatalf("expected 2 lines on the reversing journal, got %d", len(result.Lines))
	}
	// Debit/credit must be inverted relative to the original.
	if result.Lines[0].DebitAmount != domain.MustAmount("0") || result.Lines[0].CreditAmount != domain.MustAmount("100") {
		t.Fatalf("expected line 0 inverted to credit=100/debit=0, got debit=%v credit=%v",
			result.Lines[0].DebitAmount, result.Lines[0].CreditAmount)
	}
	if result.Lines[1].DebitAmount != domain.MustAmount("100") || result.Lines[1].CreditAmount != domain.MustAmount("0") {
		t.Fatalf("expected line 1 inverted to debit=100/credit=0, got debit=%v credit=%v",
			result.Lines[1].DebitAmount, result.Lines[1].CreditAmount)
	}

	// The original must now be REVERSED, and its own lines must be untouched
	// (never hard-edited) — only its status column changed.
	if s.journals["j1"].Status != domain.JournalStatusReversed {
		t.Fatalf("expected original journal status REVERSED, got %s", s.journals["j1"].Status)
	}
	if s.lines["j1"][0].DebitAmount != domain.MustAmount("100") {
		t.Fatalf("original journal's lines must never be mutated by a reversal")
	}
	if pub.reversed != 0 {
		t.Fatalf("Invariant I-13: handler must not publish synchronously to Kafka, got %d", pub.reversed)
	}
}

// ── GetJournal / ListJournals ────────────────────────────────────────────────

func TestGetJournal_NotFound(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	rec := doRequest(r, http.MethodGet, "/v1/journals/does-not-exist", nil, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

// SPEC_DEVIATIONS A5 (intercompany-accounting-svc): "no intercompany-account
// resolution ('Server-resolved: intercompany accounts')." GetJournal now
// resolves each line's account against the chart of accounts and sets
// IsIntercompanyAccount — the "Server-resolved" context intercompany-
// accounting-svc's MatchEntry reads off this same response, not a separate
// call. An unregistered account code resolves to false, the same bootstrap
// posture checkAccountRestrictions already uses, and an unrelated account
// (the tax line) stays false even though the journal has an intercompany
// line.
func TestGetJournal_ResolvesIntercompanyAccountPerLine(t *testing.T) {
	s := newStubStore()
	s.journals["j1"] = &domain.JournalHeader{
		JournalID: "j1", TenantID: testTenantID, LegalEntityID: "e1",
		Status: domain.JournalStatusFinalized,
	}
	s.lines["j1"] = []domain.JournalLine{
		{JournalLineID: "l1", JournalID: "j1", LineNumber: 1, AccountCode: "1890", DebitAmount: domain.MustAmount("1000")},
		{JournalLineID: "l2", JournalID: "j1", LineNumber: 2, AccountCode: "2200-TAX", CreditAmount: domain.MustAmount("50")},
		{JournalLineID: "l3", JournalID: "j1", LineNumber: 3, AccountCode: "6000", CreditAmount: domain.MustAmount("950")},
	}
	s.accountsByCode[testTenantID+"|1890"] = &domain.Account{
		AccountCode: "1890", IsIntercompanyAccount: true,
	}
	s.accountsByCode[testTenantID+"|6000"] = &domain.Account{
		AccountCode: "6000", IsIntercompanyAccount: false,
	}
	// "2200-TAX" is deliberately left unregistered in the chart.

	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	rec := doRequest(r, http.MethodGet, "/v1/journals/j1", nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var result domain.JournalWithLines
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if len(result.Lines) != 3 {
		t.Fatalf("expected 3 lines, got %d", len(result.Lines))
	}
	if !result.Lines[0].IsIntercompanyAccount {
		t.Fatal("expected line against account 1890 to resolve is_intercompany_account=true")
	}
	if result.Lines[1].IsIntercompanyAccount {
		t.Fatal("expected the unregistered tax line to resolve is_intercompany_account=false")
	}
	if result.Lines[2].IsIntercompanyAccount {
		t.Fatal("expected the ordinary expense line to resolve is_intercompany_account=false")
	}
}

func TestListJournals_RequiresVerifiedTenantScope(t *testing.T) {
	// tenant_id in the query string is no longer what scopes this read, so
	// supplying one cannot substitute for having passed identity verification.
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	rec := doRequestAs(r, http.MethodGet, "/v1/journals/?tenant_id=t1", nil, "", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with no verified X-Tenant-Id, got %d: %s", rec.Code, rec.Body.String())
	}
}

// ── tenant scope ─────────────────────────────────────────────────────────────

func TestListJournals_ForeignTenantIDInQuery_Refused(t *testing.T) {
	// The leak this closes: ListJournals passed ?tenant_id straight to the
	// WHERE clause, so any verified caller could read any tenant's entire
	// general ledger without needing to guess a single id.
	s := newStubStore()
	s.journals["theirs"] = &domain.JournalHeader{
		JournalID: "theirs", TenantID: "t2", LegalEntityID: "e9",
		Status: domain.JournalStatusFinalized, Description: "another tenant's ledger",
	}

	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	rec := doRequestAs(r, http.MethodGet, "/v1/journals/?tenant_id=t2", nil, "principal-1", "t1")

	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 asking for another tenant's ledger, got %d: %s", rec.Code, rec.Body.String())
	}
	if bytes.Contains(rec.Body.Bytes(), []byte("another tenant's ledger")) {
		t.Fatal("response leaked the other tenant's journal")
	}
}

func TestListJournals_ScopedToVerifiedTenant_NotQueryParam(t *testing.T) {
	s := newStubStore()
	s.journals["mine"] = &domain.JournalHeader{JournalID: "mine", TenantID: "t1", Status: domain.JournalStatusPending}
	s.journals["theirs"] = &domain.JournalHeader{JournalID: "theirs", TenantID: "t2", Status: domain.JournalStatusPending}

	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	// No tenant_id query parameter at all: the verified scope is enough, and
	// is what the store must be asked for.
	rec := doRequestAs(r, http.MethodGet, "/v1/journals/", nil, "principal-1", "t1")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if s.lastListFilter.TenantID != "t1" {
		t.Fatalf("store was asked for tenant %q, expected the verified tenant t1", s.lastListFilter.TenantID)
	}

	var journals []domain.JournalHeader
	if err := json.Unmarshal(rec.Body.Bytes(), &journals); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(journals) != 1 || journals[0].JournalID != "mine" {
		t.Fatalf("expected only this tenant's journal, got %+v", journals)
	}
}

func TestListJournals_EmptyLedger_IsEmptyArrayNotNull(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	rec := doRequest(r, http.MethodGet, "/v1/journals/", nil, "principal-1")
	if got := bytes.TrimSpace(rec.Body.Bytes()); string(got) != "[]" {
		t.Fatalf("expected an empty JSON array, got %q — null forces every caller to special-case it", got)
	}
}

func TestListJournals_InvalidLimit_Rejected(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	for _, limit := range []string{"0", "-5", "all"} {
		rec := doRequest(r, http.MethodGet, "/v1/journals/?limit="+limit, nil, "principal-1")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("limit=%s: expected 400, got %d", limit, rec.Code)
		}
	}
}

func TestCreateJournal_BodyTenantDisagreesWithVerifiedScope_Refused(t *testing.T) {
	// The write half of the same leak: the row used to be inserted under the
	// body's tenant_id while the transaction was scoped to the verified one,
	// filing a journal into a ledger the caller has no relationship with.
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})

	req := validCreateReq()
	req.TenantID = "t2" // caller is verified as t1

	rec := doRequestAs(r, http.MethodPost, "/v1/journals/", req, "principal-1", "t1")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(s.journals) != 0 {
		t.Fatalf("expected no journal to be written, got %d", len(s.journals))
	}
}

func TestCreateJournal_MissingTenantScope_Returns401(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	rec := doRequestAs(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with no verified tenant scope, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(s.journals) != 0 {
		t.Fatalf("expected no journal to be written, got %d", len(s.journals))
	}
}

func TestCreateJournal_MalformedUUID_Returns400Not503(t *testing.T) {
	// SQLSTATE 22P02 from a uuid column used to reach the caller as
	// "store_unavailable" — a typo reported as an outage.
	s := newStubStore()
	s.createErr = domain.ErrInvalidIdentifier

	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	rec := doRequest(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for a non-UUID identifier, got %d: %s", rec.Code, rec.Body.String())
	}
}

// ── reversal integrity ───────────────────────────────────────────────────────

func TestReverseJournal_ReversingJournalCarriesLinkAndPostingStamps(t *testing.T) {
	// reversal_of_journal_id and the posted_* pair were absent from the INSERT
	// column list, so the link back to the original — the whole basis for
	// tracing a correction — was generated, returned, and then dropped.
	s := newStubStore()
	s.journals["j1"] = &domain.JournalHeader{JournalID: "j1", TenantID: "t1", LegalEntityID: "e1", Status: domain.JournalStatusFinalized}
	s.lines["j1"] = []domain.JournalLine{{AccountCode: "1000", DebitAmount: domain.MustAmount("100")}}

	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	rec := doRequest(r, http.MethodPost, "/v1/journals/j1/reverse",
		domain.ReverseJournalRequest{Reason: "correction", CorrelationID: "corr-reverse-1"}, "principal-1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var result domain.JournalWithLines
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// What the response claims must be what was handed to the store — the
	// defect was precisely a response that outlived the row behind it.
	stored, ok := s.journals[result.JournalID]
	if !ok {
		t.Fatalf("the reversing journal in the response (%s) was never written to the store", result.JournalID)
	}
	if stored.ReversalOfJournalID == nil || *stored.ReversalOfJournalID != "j1" {
		t.Fatalf("stored reversing journal must point back at j1, got %v", stored.ReversalOfJournalID)
	}
	if stored.Status != domain.JournalStatusFinalized {
		t.Fatalf("a reversal is an authoritative posting, expected FINALIZED, got %s", stored.Status)
	}
	if stored.PostedByPrincipalID == nil || *stored.PostedByPrincipalID != "principal-1" {
		t.Fatalf("stored reversing journal must record who posted it, got %v", stored.PostedByPrincipalID)
	}
	if result.ReversalOfJournalID == nil || *result.ReversalOfJournalID != "j1" {
		t.Fatalf("response must carry the reversal link too, got %v", result.ReversalOfJournalID)
	}
}

func TestReverseJournal_TransitionRefused_LeavesNoOrphanReversal(t *testing.T) {
	// The double-counting window: the reversing journal was created FINALIZED
	// by one call and the original marked REVERSED by a second. If the second
	// failed, the books held a posting and its inverse, both live.
	s := newStubStore()
	s.journals["j1"] = &domain.JournalHeader{JournalID: "j1", TenantID: "t1", LegalEntityID: "e1", Status: domain.JournalStatusFinalized}
	s.lines["j1"] = []domain.JournalLine{{AccountCode: "1000", DebitAmount: domain.MustAmount("100")}}
	s.reverseErr = domain.ErrInvalidTransition // the original stopped being FINALIZED

	pub := &stubPublisher{}
	r := newRouter(s, pub, &stubAuthZ{})
	rec := doRequest(r, http.MethodPost, "/v1/journals/j1/reverse",
		domain.ReverseJournalRequest{Reason: "correction", CorrelationID: "corr-reverse-1"}, "principal-1")

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 when the original is no longer FINALIZED, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(s.journals) != 1 {
		t.Fatalf("a refused reversal must leave no reversing journal behind, store holds %d journals", len(s.journals))
	}
	if pub.reversed != 0 {
		t.Fatalf("journal.reversed must not be published for a reversal that did not happen, got %d", pub.reversed)
	}
}

func TestReverseJournal_RetriedCorrelationID_ReturnsStoredReversalNotAFreshID(t *testing.T) {
	s := newStubStore()
	s.journals["j1"] = &domain.JournalHeader{JournalID: "j1", TenantID: "t1", LegalEntityID: "e1", Status: domain.JournalStatusFinalized}
	s.lines["j1"] = []domain.JournalLine{{AccountCode: "1000", DebitAmount: domain.MustAmount("100")}}

	pub := &stubPublisher{}
	r := newRouter(s, pub, &stubAuthZ{})
	body := domain.ReverseJournalRequest{Reason: "correction", CorrelationID: "corr-reverse-1"}

	rec1 := doRequest(r, http.MethodPost, "/v1/journals/j1/reverse", body, "principal-1")
	if rec1.Code != http.StatusCreated {
		t.Fatalf("expected 201 on the first reversal, got %d: %s", rec1.Code, rec1.Body.String())
	}
	var first domain.JournalWithLines
	if err := json.Unmarshal(rec1.Body.Bytes(), &first); err != nil {
		t.Fatalf("decode first: %v", err)
	}

	rec2 := doRequest(r, http.MethodPost, "/v1/journals/j1/reverse", body, "principal-1")
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 on the retry, got %d: %s", rec2.Code, rec2.Body.String())
	}
	var second domain.JournalWithLines
	if err := json.Unmarshal(rec2.Body.Bytes(), &second); err != nil {
		t.Fatalf("decode second: %v", err)
	}

	if second.JournalID != first.JournalID {
		t.Fatalf("the retry returned journal_id %s, but the stored reversal is %s — a fresh id for a row that was never written",
			second.JournalID, first.JournalID)
	}
	if pub.reversed != 0 {
		t.Fatalf("Invariant I-13: handler must not publish synchronously to Kafka, got %d", pub.reversed)
	}
}

// ── Trial Balance (ACC-15) ────────────────────────────────────────────────────

// createFinalizedJournal drives a journal through the real Create -> Validate
// -> Post lifecycle over HTTP (not a shortcut that writes FINALIZED directly
// into the stub) — so a trial balance test genuinely exercises "only
// FINALIZED/REVERSED journals contribute," not a fixture that assumes it.
func createFinalizedJournal(t *testing.T, r chi.Router, req domain.CreateJournalRequest) string {
	t.Helper()
	rec := doRequest(r, http.MethodPost, "/v1/journals/", req, "principal-1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var created domain.JournalWithLines
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}

	recV := doRequest(r, http.MethodPost, "/v1/journals/"+created.JournalID+"/validate", nil, "principal-1")
	if recV.Code != http.StatusOK {
		t.Fatalf("validate: expected 200, got %d: %s", recV.Code, recV.Body.String())
	}
	recP := doRequest(r, http.MethodPost, "/v1/journals/"+created.JournalID+"/post", nil, "principal-1")
	if recP.Code != http.StatusOK {
		t.Fatalf("post: expected 200, got %d: %s", recP.Code, recP.Body.String())
	}
	return created.JournalID
}

func TestCompileTrialBalance_OnlyFinalizedJournalsContribute(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})

	// One FINALIZED journal (100 debit to 1000, 100 credit to 4000)...
	createFinalizedJournal(t, r, validCreateReq())

	// ...and one left PENDING (never validated/posted) — must NOT contribute.
	pendingReq := validCreateReq()
	pendingReq.CorrelationID = "corr-pending"
	doRequest(r, http.MethodPost, "/v1/journals/", pendingReq, "principal-1")

	rec := doIdempotentRequest(r, http.MethodPost, "/v1/trial-balance/compile",
		domain.CompileTrialBalanceRequest{LegalEntityID: "e1", FiscalPeriod: "2026-07"}, "principal-1", "tb-key-1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var snap domain.TrialBalanceSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if snap.LedgerWatermark != 1 {
		t.Errorf("expected watermark reflecting exactly 1 included journal, got %d", snap.LedgerWatermark)
	}
	byAccount := map[string]string{}
	for _, l := range snap.Lines {
		byAccount[l.AccountCode] = l.NetBalance
	}
	if byAccount["1000"] != "100.00" || byAccount["4000"] != "-100.00" {
		t.Errorf("expected only the FINALIZED journal's lines counted, got %+v", byAccount)
	}
}

func TestCompileTrialBalance_MissingFields_Returns400(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	rec := doIdempotentRequest(r, http.MethodPost, "/v1/trial-balance/compile",
		domain.CompileTrialBalanceRequest{LegalEntityID: "e1"}, "principal-1", "tb-key-1")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

func TestCompileTrialBalance_AuthorizationDenied_Returns403(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{err: domain.ErrAuthorizationDenied})
	rec := doIdempotentRequest(r, http.MethodPost, "/v1/trial-balance/compile",
		domain.CompileTrialBalanceRequest{LegalEntityID: "e1", FiscalPeriod: "2026-07"}, "principal-1", "tb-key-1")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec.Code)
	}
}

func compileTB(r chi.Router, key string) *httptest.ResponseRecorder {
	return doIdempotentRequest(r, http.MethodPost, "/v1/trial-balance/compile",
		domain.CompileTrialBalanceRequest{LegalEntityID: "e1", FiscalPeriod: "2026-07"}, "principal-1", key)
}

// ID-13: compiling writes a dataset and raises an event, so a retry must be recognisable by its key.
func TestCompileTrialBalance_RequiresAValidIdempotencyKey(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	for name, key := range map[string]string{"missing": "", "blank": "   ", "too long": strings.Repeat("k", 256)} {
		if rec := compileTB(r, key); rec.Code != http.StatusBadRequest {
			t.Errorf("%s key: expected 400, got %d: %s", name, rec.Code, rec.Body.String())
		}
	}
	if s.lastCompileFiscalPeriod != "" {
		t.Error("nothing may be compiled without a valid key")
	}
}

func TestCompileTrialBalance_PassesTheKeyAndAnswers201ForAFirstCompile(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	rec := compileTB(r, "tb-key-1")
	if rec.Code != http.StatusCreated || rec.Header().Get("Idempotent-Replay") != "" {
		t.Fatalf("expected 201 without Idempotent-Replay, got %d %q", rec.Code, rec.Header().Get("Idempotent-Replay"))
	}
	if s.lastCompileKey != "tb-key-1" {
		t.Errorf("the store must get the request's key, got %q", s.lastCompileKey)
	}
}

func TestCompileTrialBalance_AReplayAnswers200AndSaysSo(t *testing.T) {
	s := newStubStore()
	s.compileReplayed = true
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	rec := compileTB(r, "tb-key-1")
	if rec.Code != http.StatusOK || rec.Header().Get("Idempotent-Replay") != "true" {
		t.Fatalf("expected 200 with Idempotent-Replay: true, got %d %q", rec.Code, rec.Header().Get("Idempotent-Replay"))
	}
}

func TestCompileTrialBalance_TheSameKeyForAnotherRequestIs409(t *testing.T) {
	s := newStubStore()
	s.compileErr = domain.ErrIdempotencyKeyConflict
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	rec := compileTB(r, "tb-key-1")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "idempotency_key_conflict") {
		t.Fatalf("expected 409 idempotency_key_conflict, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestGetTrialBalance_RoundTrip(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createFinalizedJournal(t, r, validCreateReq())

	compileRec := doIdempotentRequest(r, http.MethodPost, "/v1/trial-balance/compile",
		domain.CompileTrialBalanceRequest{LegalEntityID: "e1", FiscalPeriod: "2026-07"}, "principal-1", "tb-key-1")
	var snap domain.TrialBalanceSnapshot
	_ = json.Unmarshal(compileRec.Body.Bytes(), &snap)

	rec := doRequest(r, http.MethodGet, "/v1/trial-balance/"+snap.TrialBalanceSnapshotID, nil, "principal-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var fetched domain.TrialBalanceSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &fetched); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if fetched.TrialBalanceSnapshotID != snap.TrialBalanceSnapshotID || len(fetched.Lines) != len(snap.Lines) {
		t.Errorf("expected the fetched snapshot to match what was compiled, got %+v", fetched)
	}
}

// ACC-15 ValidateTrialBalance, GetGenerationMetadata and ExportTrialBalance over HTTP.
func TestTrialBalanceLifecycleRoutes(t *testing.T) {
	compile := func(t *testing.T, s *stubStore, a *stubAuthZ) (chi.Router, string) {
		t.Helper()
		r := newRouter(s, &stubPublisher{}, a)
		createFinalizedJournal(t, r, validCreateReq())
		rec := doIdempotentRequest(r, http.MethodPost, "/v1/trial-balance/compile",
			domain.CompileTrialBalanceRequest{LegalEntityID: "e1", FiscalPeriod: "2026-07"}, "principal-1", "tb-key-1")
		var snap domain.TrialBalanceSnapshot
		_ = json.Unmarshal(rec.Body.Bytes(), &snap)
		return r, snap.TrialBalanceSnapshotID
	}

	t.Run("validate", func(t *testing.T) {
		a := &stubAuthZ{}
		r, id := compile(t, newStubStore(), a)
		rec := doRequest(r, http.MethodPost, "/v1/trial-balance/"+id+"/validate", nil, "principal-2")
		var snap domain.TrialBalanceSnapshot
		_ = json.Unmarshal(rec.Body.Bytes(), &snap)
		if rec.Code != http.StatusOK || snap.Status != domain.TrialBalanceValidated || snap.Validation == nil || !snap.Validation.Matched {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
		if a.actions[len(a.actions)-1] != "GL_TRIAL_BALANCE_VALIDATE" {
			t.Fatalf("validate needs its own action: %v", a.actions)
		}
	})
	t.Run("mismatch is 422 with the reconciliation", func(t *testing.T) {
		s := newStubStore()
		r, id := compile(t, s, &stubAuthZ{})
		s.validateTBErr = domain.ErrTrialBalanceMismatch
		rec := doRequest(r, http.MethodPost, "/v1/trial-balance/"+id+"/validate", nil, "principal-2")
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "trial_balance_mismatch") || !strings.Contains(rec.Body.String(), `"difference_net":"10.00"`) {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
	})
	for _, c := range []struct {
		err  error
		code string
	}{{domain.ErrTrialBalanceSuperseded, "trial_balance_superseded"}, {domain.ErrTrialBalanceNewerValidated, "trial_balance_newer_validated"}, {domain.ErrTrialBalanceNotValidatable, "trial_balance_not_validatable"}} {
		t.Run(c.code, func(t *testing.T) {
			s := newStubStore()
			r, id := compile(t, s, &stubAuthZ{})
			s.validateTBErr = c.err
			rec := doRequest(r, http.MethodPost, "/v1/trial-balance/"+id+"/validate", nil, "principal-2")
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), c.code) {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
		})
	}
	t.Run("validate unknown is 404", func(t *testing.T) {
		r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
		if rec := doRequest(r, http.MethodPost, "/v1/trial-balance/nope/validate", nil, "principal-1"); rec.Code != http.StatusNotFound {
			t.Fatalf("%d", rec.Code)
		}
	})
	t.Run("metadata", func(t *testing.T) {
		r, id := compile(t, newStubStore(), &stubAuthZ{})
		rec := doRequest(r, http.MethodGet, "/v1/trial-balance/"+id+"/metadata", nil, "principal-1")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"history":[]`) {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("export is CSV with its identity", func(t *testing.T) {
		r, id := compile(t, newStubStore(), &stubAuthZ{})
		rec := doRequest(r, http.MethodGet, "/v1/trial-balance/"+id+"/export", nil, "principal-1")
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/csv") ||
			rec.Header().Get("X-Trial-Balance-Id") != id || !strings.HasPrefix(rec.Body.String(), "account_code,debit_total,credit_total,net_balance") ||
			!strings.Contains(rec.Body.String(), "1000,,,100.00") {
			t.Fatalf("%d %v %q", rec.Code, rec.Header(), rec.Body.String())
		}
	})
	// ACC-15 negative path 3: viewing does not imply exporting.
	t.Run("export needs its own grant", func(t *testing.T) {
		a := &stubAuthZ{}
		r, id := compile(t, newStubStore(), a)
		a.err, a.denyAction = domain.ErrAuthorizationDenied, "GL_TRIAL_BALANCE_EXPORT"
		if rec := doRequest(r, http.MethodGet, "/v1/trial-balance/"+id, nil, "principal-1"); rec.Code != http.StatusOK {
			t.Fatalf("view: %d", rec.Code)
		}
		if rec := doRequest(r, http.MethodGet, "/v1/trial-balance/"+id+"/export", nil, "principal-1"); rec.Code != http.StatusForbidden {
			t.Fatalf("export without the grant: %d", rec.Code)
		}
	})
}

func TestGetTrialBalance_NotFound_Returns404(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	rec := doRequest(r, http.MethodGet, "/v1/trial-balance/does-not-exist", nil, "principal-1")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

// ── Chart of Accounts (ACC-01) ────────────────────────────────────────────────

func TestCreateAccount_Success(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	rec := doRequest(r, http.MethodPost, "/v1/chart-of-accounts/", domain.CreateAccountRequest{
		AccountCode: "1000-Cash", AccountName: "Cash", AccountType: domain.AccountTypeAsset,
	}, "principal-1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestCreateAccount_InvalidType_Returns400(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	rec := doRequest(r, http.MethodPost, "/v1/chart-of-accounts/", domain.CreateAccountRequest{
		AccountCode: "1000-Cash", AccountName: "Cash", AccountType: "NOT_A_REAL_TYPE",
	}, "principal-1")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}
}

func TestCreateAccount_DuplicateCode_Returns409(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	req := domain.CreateAccountRequest{AccountCode: "1000-Cash", AccountName: "Cash", AccountType: domain.AccountTypeAsset}
	doRequest(r, http.MethodPost, "/v1/chart-of-accounts/", req, "principal-1")
	rec := doRequest(r, http.MethodPost, "/v1/chart-of-accounts/", req, "principal-1")
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d", rec.Code)
	}
}

func TestAmendAccountVersion_UpdatesHeadAndAppendsVersion(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000-Cash", AccountName: "Cash", AccountType: domain.AccountTypeAsset})

	rec := doIdempotentRequest(r, http.MethodPost, "/v1/chart-of-accounts/1000-Cash/amend", map[string]any{
		"account_name": "Cash on hand",
		"reason":       "renamed by finance",
	}, "principal-1", "amend-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var updated domain.Account
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("amended account is not valid JSON: %v", err)
	}
	if updated.AccountName != "Cash on hand" || updated.Version != 2 {
		t.Fatalf("expected name %q at version 2, got %q at version %d",
			"Cash on hand", updated.AccountName, updated.Version)
	}

	rec = doRequest(r, http.MethodGet, "/v1/chart-of-accounts/1000-Cash", nil, "principal-1")
	var fetched domain.Account
	if err := json.Unmarshal(rec.Body.Bytes(), &fetched); err != nil {
		t.Fatalf("fetched account is not valid JSON: %v", err)
	}
	if fetched.Version != 2 || fetched.AccountName != "Cash on hand" {
		t.Fatalf("GetAccount did not read the amended head: %+v", fetched)
	}
	if got := len(s.accountVersions["t1|1000-Cash"]); got != 2 {
		t.Fatalf("expected two account versions after amendment, got %d", got)
	}
}

func TestAmendAccountVersion_ExpectedVersionConflict_Returns409(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000-Cash", AccountName: "Cash", AccountType: domain.AccountTypeAsset})

	rec := doIdempotentRequest(r, http.MethodPost, "/v1/chart-of-accounts/1000-Cash/amend", map[string]any{
		"account_name":     "Stale rename",
		"expected_version": 99,
	}, "principal-1", "amend-stale")
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on stale expected_version, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := len(s.accountVersions["t1|1000-Cash"]); got != 1 {
		t.Fatalf("a refused amendment must not append a version; got %d versions", got)
	}
}

func TestAmendAccountVersion_UnknownAccount_Returns404(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	rec := doIdempotentRequest(r, http.MethodPost, "/v1/chart-of-accounts/no-such/amend", map[string]any{
		"account_name": "Nope",
	}, "principal-1", "amend-missing")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestAmendAccountVersion_ExplicitNullParentClearsParent(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000", AccountName: "Assets", AccountType: domain.AccountTypeAsset})
	parent := s.accountsByCode["t1|1000"].AccountID
	createAccount(t, r, domain.CreateAccountRequest{
		AccountCode: "1010", AccountName: "Cash", AccountType: domain.AccountTypeAsset, ParentAccountID: &parent,
	})

	rec := doIdempotentRequest(r, http.MethodPost, "/v1/chart-of-accounts/1010/amend", map[string]any{
		"parent_account_id": nil,
	}, "principal-1", "amend-clear-parent")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var updated domain.Account
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("amended account is not valid JSON: %v", err)
	}
	if updated.ParentAccountID != nil {
		t.Fatalf("explicit null parent_account_id should clear the parent, got %v", *updated.ParentAccountID)
	}
}

func TestActivateAccount_ReactivatesAndAppendsVersion(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000-Cash", AccountName: "Cash", AccountType: domain.AccountTypeAsset})
	doRequest(r, http.MethodPost, "/v1/chart-of-accounts/1000-Cash/deactivate", nil, "principal-1")

	rec := doRequest(r, http.MethodPost, "/v1/chart-of-accounts/1000-Cash/activate", map[string]any{
		"reason": "cash desk reopened",
	}, "principal-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var activated domain.Account
	if err := json.Unmarshal(rec.Body.Bytes(), &activated); err != nil {
		t.Fatalf("activated account is not valid JSON: %v", err)
	}
	if activated.Status != "ACTIVE" || activated.Version != 3 {
		t.Fatalf("expected ACTIVE at version 3, got %s at version %d", activated.Status, activated.Version)
	}

	// A reactivated account must be postable again: the original Deactivate
	// path blocked it, and an Activate that does not inverse that exactly is
	// worse than no Activate at all.
	rec = doRequest(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected posting to succeed after reactivation, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestActivateAccount_AlreadyActive_IsIdempotentNoNewVersion(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000-Cash", AccountName: "Cash", AccountType: domain.AccountTypeAsset})

	rec := doRequest(r, http.MethodPost, "/v1/chart-of-accounts/1000-Cash/activate", nil, "principal-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := len(s.accountVersions["t1|1000-Cash"]); got != 1 {
		t.Fatalf("activating an already-active account must not append a version, got %d", got)
	}
}

func TestActivateAccount_ExpectedVersionConflict_Returns409(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000-Cash", AccountName: "Cash", AccountType: domain.AccountTypeAsset})
	doRequest(r, http.MethodPost, "/v1/chart-of-accounts/1000-Cash/deactivate", nil, "principal-1")

	rec := doRequest(r, http.MethodPost, "/v1/chart-of-accounts/1000-Cash/activate", map[string]any{
		"expected_version": 1,
	}, "principal-1")
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on stale expected_version, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestReparentAccount_MovesAccountAndAppendsVersion(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000", AccountName: "Assets", AccountType: domain.AccountTypeAsset})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1010", AccountName: "Cash", AccountType: domain.AccountTypeAsset})

	assetsID := s.accountsByCode["t1|1000"].AccountID
	rec := doIdempotentRequest(r, http.MethodPost, "/v1/chart-of-accounts/1010/reparent", map[string]any{
		"parent_account_id": assetsID,
		"reason":            "moving cash under assets",
	}, "principal-1", "reparent-move")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var moved domain.Account
	if err := json.Unmarshal(rec.Body.Bytes(), &moved); err != nil {
		t.Fatalf("reparented account is not valid JSON: %v", err)
	}
	if moved.ParentAccountID == nil || *moved.ParentAccountID != assetsID {
		t.Fatalf("expected parent %s, got %v", assetsID, moved.ParentAccountID)
	}
	if moved.Version != 2 {
		t.Fatalf("expected version 2 after reparent, got %d", moved.Version)
	}
}

func TestReparentAccount_CycleRefused_Returns422(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000", AccountName: "Assets", AccountType: domain.AccountTypeAsset})
	assetsID := s.accountsByCode["t1|1000"].AccountID
	createAccount(t, r, domain.CreateAccountRequest{
		AccountCode: "1010", AccountName: "Cash", AccountType: domain.AccountTypeAsset, ParentAccountID: &assetsID,
	})

	// Assets cannot become a child of its own child.
	rec := doIdempotentRequest(r, http.MethodPost, "/v1/chart-of-accounts/1000/reparent", map[string]any{
		"parent_account_id": s.accountsByCode["t1|1010"].AccountID,
	}, "principal-1", "reparent-cycle")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for a hierarchy cycle, got %d: %s", rec.Code, rec.Body.String())
	}
	if s.accountsByCode["t1|1000"].Version != 1 {
		t.Fatal("a refused cycle must not append a version")
	}
}

func TestReparentAccount_SelfParentRefused_Returns422(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000", AccountName: "Assets", AccountType: domain.AccountTypeAsset})

	rec := doIdempotentRequest(r, http.MethodPost, "/v1/chart-of-accounts/1000/reparent", map[string]any{
		"parent_account_id": s.accountsByCode["t1|1000"].AccountID,
	}, "principal-1", "reparent-self")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for self-parenting, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestReparentAccount_BackdatedEffectiveDate_Returns422(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000", AccountName: "Assets", AccountType: domain.AccountTypeAsset})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1010", AccountName: "Cash", AccountType: domain.AccountTypeAsset})

	rec := doIdempotentRequest(r, http.MethodPost, "/v1/chart-of-accounts/1010/reparent", map[string]any{
		"parent_account_id": s.accountsByCode["t1|1000"].AccountID,
		"effective_from":    "2020-01-01T00:00:00Z",
	}, "principal-1", "reparent-backdated")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for a backdated hierarchy change, got %d: %s", rec.Code, rec.Body.String())
	}
	if s.accountsByCode["t1|1010"].Version != 1 {
		t.Fatal("a refused backdated change must not append a version")
	}
}

func TestReparentAccount_MissingParentField_Returns400(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1010", AccountName: "Cash", AccountType: domain.AccountTypeAsset})

	rec := doIdempotentRequest(r, http.MethodPost, "/v1/chart-of-accounts/1010/reparent", map[string]any{
		"reason": "no parent named",
	}, "principal-1", "reparent-missing-parent")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when parent_account_id is absent, got %d: %s", rec.Code, rec.Body.String())
	}
}

// ── ACC-01 Idempotency-Key (SPEC_DEVIATIONS A6/B12) ──────────────────────────

func TestAmendAccountVersion_MissingIdempotencyKey_Returns400(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000", AccountName: "Cash", AccountType: domain.AccountTypeAsset})

	rec := doRequest(r, http.MethodPost, "/v1/chart-of-accounts/1000/amend", map[string]any{
		"account_name": "Cash on hand",
	}, "principal-1")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 without an Idempotency-Key, got %d: %s", rec.Code, rec.Body.String())
	}
	if got := len(s.accountVersions["t1|1000"]); got != 1 {
		t.Fatalf("a request without a key must not amend the account; got %d versions", got)
	}
}

func TestReparentAccount_MissingIdempotencyKey_Returns400(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000", AccountName: "Assets", AccountType: domain.AccountTypeAsset})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1010", AccountName: "Cash", AccountType: domain.AccountTypeAsset})

	rec := doRequest(r, http.MethodPost, "/v1/chart-of-accounts/1010/reparent", map[string]any{
		"parent_account_id": s.accountsByCode["t1|1000"].AccountID,
	}, "principal-1")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 without an Idempotency-Key, got %d: %s", rec.Code, rec.Body.String())
	}
	if s.accountsByCode["t1|1010"].Version != 1 {
		t.Fatal("a request without a key must not reparent the account")
	}
}

// TestAmendAccountVersion_IdempotencyKeyReplayDoesNotAppendVersion is the A6
// regression test: a retry with the same Idempotency-Key returns the recorded
// result instead of appending a second identical version.
func TestAmendAccountVersion_IdempotencyKeyReplayDoesNotAppendVersion(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000", AccountName: "Cash", AccountType: domain.AccountTypeAsset})

	body := map[string]any{"account_name": "Cash on hand", "reason": "renamed by finance"}
	rec := doIdempotentRequest(r, http.MethodPost, "/v1/chart-of-accounts/1000/amend", body, "principal-1", "amend-retry-key")
	if rec.Code != http.StatusOK {
		t.Fatalf("first amend: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Idempotent-Replay") != "" {
		t.Fatalf("first call must not be a replay, got Idempotent-Replay: %s", rec.Header().Get("Idempotent-Replay"))
	}

	rec = doIdempotentRequest(r, http.MethodPost, "/v1/chart-of-accounts/1000/amend", body, "principal-1", "amend-retry-key")
	if rec.Code != http.StatusOK {
		t.Fatalf("replayed amend: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Idempotent-Replay") != "true" {
		t.Fatalf("a retried key must answer Idempotent-Replay: true, got %q", rec.Header().Get("Idempotent-Replay"))
	}
	var replayed domain.Account
	if err := json.Unmarshal(rec.Body.Bytes(), &replayed); err != nil {
		t.Fatalf("replayed account is not valid JSON: %v", err)
	}
	if replayed.Version != 2 || replayed.AccountName != "Cash on hand" {
		t.Fatalf("expected the recorded result at version 2, got %q at version %d", replayed.AccountName, replayed.Version)
	}
	if got := len(s.accountVersions["t1|1000"]); got != 2 {
		t.Fatalf("a replayed key must not append a second version; got %d versions", got)
	}
}

func TestReparentAccount_IdempotencyKeyReplayDoesNotAppendVersion(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000", AccountName: "Assets", AccountType: domain.AccountTypeAsset})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1010", AccountName: "Cash", AccountType: domain.AccountTypeAsset})

	body := map[string]any{"parent_account_id": s.accountsByCode["t1|1000"].AccountID, "reason": "move"}
	rec := doIdempotentRequest(r, http.MethodPost, "/v1/chart-of-accounts/1010/reparent", body, "principal-1", "reparent-retry-key")
	if rec.Code != http.StatusOK {
		t.Fatalf("first reparent: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = doIdempotentRequest(r, http.MethodPost, "/v1/chart-of-accounts/1010/reparent", body, "principal-1", "reparent-retry-key")
	if rec.Code != http.StatusOK {
		t.Fatalf("replayed reparent: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Idempotent-Replay") != "true" {
		t.Fatalf("a retried key must answer Idempotent-Replay: true, got %q", rec.Header().Get("Idempotent-Replay"))
	}
	if got := len(s.accountVersions["t1|1010"]); got != 2 {
		t.Fatalf("a replayed key must not append a second version; got %d versions", got)
	}
}

func TestAmendAccountVersion_IdempotencyKeyReusedForOtherCommand_Returns409(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000", AccountName: "Assets", AccountType: domain.AccountTypeAsset})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1010", AccountName: "Cash", AccountType: domain.AccountTypeAsset})

	rec := doIdempotentRequest(r, http.MethodPost, "/v1/chart-of-accounts/1000/amend", map[string]any{
		"account_name": "Assets (renamed)",
	}, "principal-1", "one-key-one-command")
	if rec.Code != http.StatusOK {
		t.Fatalf("amend: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// The same key on a different command must conflict, not execute.
	rec = doIdempotentRequest(r, http.MethodPost, "/v1/chart-of-accounts/1010/reparent", map[string]any{
		"parent_account_id": s.accountsByCode["t1|1000"].AccountID,
	}, "principal-1", "one-key-one-command")
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 when a key is reused for another command, got %d: %s", rec.Code, rec.Body.String())
	}
	if s.accountsByCode["t1|1010"].Version != 1 {
		t.Fatal("a conflicting key must not execute the other command")
	}
}

func TestResolvePostingEligibility_UnregisteredAccount_StaysEligible(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	rec := doRequest(r, http.MethodGet, "/v1/chart-of-accounts/no-such/posting-eligibility", nil, "principal-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var result domain.PostingEligibility
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("eligibility is not valid JSON: %v", err)
	}
	if result.Registered || !result.Eligible || result.Status != "UNREGISTERED" {
		t.Fatalf("unregistered codes must stay postable (the bootstrap gap), got %+v", result)
	}
}

func TestResolvePostingEligibility_InactiveAccount_NotEligible(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000", AccountName: "Cash", AccountType: domain.AccountTypeAsset})
	doRequest(r, http.MethodPost, "/v1/chart-of-accounts/1000/deactivate", nil, "principal-1")

	rec := doRequest(r, http.MethodGet, "/v1/chart-of-accounts/1000/posting-eligibility", nil, "principal-1")
	var result domain.PostingEligibility
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("eligibility is not valid JSON: %v", err)
	}
	if result.Eligible || !result.Registered || result.Status != "INACTIVE" {
		t.Fatalf("inactive account must not be eligible, got %+v", result)
	}
}

func TestResolvePostingEligibility_ControlRestricted_RequiresOverride(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{
		AccountCode: "2100", AccountName: "AP Control", AccountType: domain.AccountTypeLiability,
		IsControlAccount: true, DirectPostingRestricted: true,
	})

	rec := doRequest(r, http.MethodGet, "/v1/chart-of-accounts/2100/posting-eligibility", nil, "principal-1")
	var result domain.PostingEligibility
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("eligibility is not valid JSON: %v", err)
	}
	if result.Eligible || !result.RequiresOverride || result.OverrideApplied {
		t.Fatalf("restricted control account must report override required, got %+v", result)
	}
}

func TestResolvePostingEligibility_ControlRestricted_OverrideGranted(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{
		AccountCode: "2100", AccountName: "AP Control", AccountType: domain.AccountTypeLiability,
		IsControlAccount: true, DirectPostingRestricted: true,
	})

	rec := doRequest(r, http.MethodPost, "/v1/chart-of-accounts/2100/posting-eligibility", map[string]any{
		"override_control_account_restriction": true,
		"legal_entity_id":                      "e1",
	}, "principal-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var result domain.PostingEligibility
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("eligibility is not valid JSON: %v", err)
	}
	if !result.Eligible || !result.RequiresOverride || !result.OverrideApplied {
		t.Fatalf("authorized override should make the account eligible, got %+v", result)
	}
}

func TestResolvePostingEligibility_OverrideDenied_Returns403(t *testing.T) {
	s := newStubStore()
	authz := &stubAuthZ{err: domain.ErrAuthorizationDenied, denyAction: "COA_CONTROL_ACCOUNT_POSTING_OVERRIDE"}
	r := newRouter(s, &stubPublisher{}, authz)
	createAccount(t, r, domain.CreateAccountRequest{
		AccountCode: "2100", AccountName: "AP Control", AccountType: domain.AccountTypeLiability,
		IsControlAccount: true, DirectPostingRestricted: true,
	})

	rec := doRequest(r, http.MethodGet,
		"/v1/chart-of-accounts/2100/posting-eligibility?override_control_account_restriction=true&legal_entity_id=e1",
		nil, "principal-1")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when only the override action is denied, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestResolvePostingEligibility_StaticRouteReadsAccountCodeFromBody(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000", AccountName: "Cash", AccountType: domain.AccountTypeAsset})

	rec := doRequest(r, http.MethodPost, "/v1/chart-of-accounts/resolve-posting-eligibility", map[string]any{
		"account_code": "1000",
	}, "principal-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var result domain.PostingEligibility
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("eligibility is not valid JSON: %v", err)
	}
	if !result.Registered || !result.Eligible || result.Version != 1 {
		t.Fatalf("expected the registered account to be eligible at version 1, got %+v", result)
	}
}

func TestGetAccountAsOf_ReturnsVersionInForceAtInstant(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000", AccountName: "Cash", AccountType: domain.AccountTypeAsset})

	created := s.accountVersions["t1|1000"][0].EffectiveFrom
	amendAt := created.Add(time.Hour).Truncate(time.Second)
	rec := doIdempotentRequest(r, http.MethodPost, "/v1/chart-of-accounts/1000/amend", map[string]any{
		"account_name":   "Cash on hand",
		"effective_from": amendAt.Format(time.RFC3339),
	}, "principal-1", "amend-as-of")
	if rec.Code != http.StatusOK {
		t.Fatalf("amend: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Between creation and the amendment, version 1 was in force — with its
	// interval closed exactly at the amendment.
	rec = doRequest(r, http.MethodGet,
		"/v1/chart-of-accounts/1000/as-of?as_of="+url.QueryEscape(created.Add(30*time.Minute).Format(time.RFC3339)),
		nil, "principal-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var v1 domain.AccountVersion
	if err := json.Unmarshal(rec.Body.Bytes(), &v1); err != nil {
		t.Fatalf("as-of result is not valid JSON: %v", err)
	}
	if v1.Version != 1 || v1.AccountName != "Cash" {
		t.Fatalf("expected version 1 named %q, got version %d named %q", "Cash", v1.Version, v1.AccountName)
	}
	if v1.EffectiveTo == nil || !v1.EffectiveTo.Equal(amendAt) {
		t.Fatalf("version 1 interval must close at the amendment, got %v", v1.EffectiveTo)
	}

	// At the amendment instant the interval is half-open, so version 2 applies.
	rec = doRequest(r, http.MethodGet,
		"/v1/chart-of-accounts/1000/as-of?as_of="+url.QueryEscape(amendAt.Format(time.RFC3339)),
		nil, "principal-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var v2 domain.AccountVersion
	if err := json.Unmarshal(rec.Body.Bytes(), &v2); err != nil {
		t.Fatalf("as-of result is not valid JSON: %v", err)
	}
	if v2.Version != 2 || v2.AccountName != "Cash on hand" || v2.EffectiveTo != nil {
		t.Fatalf("expected the open version 2 named %q at the amendment instant, got %+v", "Cash on hand", v2)
	}
}

func TestGetAccountAsOf_MissingAsOf_Returns400(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	rec := doRequest(r, http.MethodGet, "/v1/chart-of-accounts/1000/as-of", nil, "principal-1")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when as_of is absent, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestGetAccountAsOf_BeforeAccountExisted_Returns404(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000", AccountName: "Cash", AccountType: domain.AccountTypeAsset})

	created := s.accountVersions["t1|1000"][0].EffectiveFrom
	before := created.Add(-time.Hour).Format(time.RFC3339)
	rec := doRequest(r, http.MethodGet,
		"/v1/chart-of-accounts/1000/as-of?as_of="+url.QueryEscape(before), nil, "principal-1")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 before the account's first version, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestGetAccountAsOf_StaticRouteReadsAccountCodeFromBody(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000", AccountName: "Cash", AccountType: domain.AccountTypeAsset})

	created := s.accountVersions["t1|1000"][0].EffectiveFrom
	rec := doRequest(r, http.MethodPost, "/v1/chart-of-accounts/as-of", map[string]any{
		"account_code": "1000",
		"as_of":        created.Add(time.Second).Format(time.RFC3339),
	}, "principal-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var result domain.AccountVersion
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("as-of result is not valid JSON: %v", err)
	}
	if result.Version != 1 || result.AccountName != "Cash" {
		t.Fatalf("expected the creation version, got %+v", result)
	}
}

// createAccount is a test helper that drives the real HTTP endpoint rather
// than writing into the stub directly — so downstream tests genuinely
// exercise "this account was registered through the real API," not a
// fixture that assumes the registration path works.
func createAccount(t *testing.T, r chi.Router, req domain.CreateAccountRequest) {
	t.Helper()
	rec := doRequest(r, http.MethodPost, "/v1/chart-of-accounts/", req, "principal-1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("createAccount: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestCreateJournal_UnregisteredAccountCode_StillAllowed proves the
// deliberate bootstrap gap: an account code the chart has never heard of
// must NOT block posting — every existing caller platform-wide posts using
// codes nothing has ever validated, and this must not become a flag day.
func TestCreateJournal_UnregisteredAccountCode_StillAllowed(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	rec := doRequest(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 (unregistered account codes must not block posting), got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestCreateJournal_InactiveAccount_Returns422 proves a REGISTERED but
// deactivated account genuinely blocks posting — unlike the unregistered
// case above, this is a real, deliberate fact someone recorded.
func TestCreateJournal_InactiveAccount_Returns422(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "1000", AccountName: "Cash", AccountType: domain.AccountTypeAsset})
	doRequest(r, http.MethodPost, "/v1/chart-of-accounts/1000/deactivate", nil, "principal-1")

	rec := doRequest(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 posting to an INACTIVE registered account, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestCreateJournal_ControlAccountRestricted_BlocksWithoutOverride and its
// pair below are the direct test of invariant #7: "Control accounts cannot
// be bypassed by ordinary manual journals where policy restricts direct
// posting."
func TestCreateJournal_ControlAccountRestricted_BlocksWithoutOverride(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{
		AccountCode: "1000", AccountName: "Cash", AccountType: domain.AccountTypeAsset,
		IsControlAccount: true, DirectPostingRestricted: true,
	})

	rec := doRequest(r, http.MethodPost, "/v1/journals/", validCreateReq(), "principal-1")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 blocking direct posting to a restricted control account, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestCreateJournal_ControlAccountRestricted_OverrideRequiresAuthorization(t *testing.T) {
	s := newStubStore()
	// Denies specifically the override action — proves the override needs
	// its OWN authorization, not merely the ordinary journal-create grant.
	denyOverride := &stubAuthZ{}
	r := newRouter(s, &stubPublisher{}, denyOverride)
	createAccount(t, r, domain.CreateAccountRequest{
		AccountCode: "1000", AccountName: "Cash", AccountType: domain.AccountTypeAsset,
		IsControlAccount: true, DirectPostingRestricted: true,
	})

	req := validCreateReq()
	req.OverrideControlAccountRestriction = true
	denyOverride.err = domain.ErrAuthorizationDenied
	rec := doRequest(r, http.MethodPost, "/v1/journals/", req, "principal-1")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when the override itself is denied, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestCreateJournal_ControlAccountRestricted_OverrideSucceeds(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{}) // grants by default
	createAccount(t, r, domain.CreateAccountRequest{
		AccountCode: "1000", AccountName: "Cash", AccountType: domain.AccountTypeAsset,
		IsControlAccount: true, DirectPostingRestricted: true,
	})

	req := validCreateReq()
	req.OverrideControlAccountRestriction = true
	rec := doRequest(r, http.MethodPost, "/v1/journals/", req, "principal-1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 with a granted override, got %d: %s", rec.Code, rec.Body.String())
	}
}

// ── Account Mapping (ACC-02) ─────────────────────────────────────────────────

func TestSetAccountMapping_Success(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "6100-Meals", AccountName: "Meals Expense", AccountType: domain.AccountTypeExpense})

	rec := doRequest(r, http.MethodPost, "/v1/account-mappings/", domain.SetAccountMappingRequest{
		MappingKey: "EXPENSE_CATEGORY:MEALS", AccountCode: "6100-Meals",
	}, "principal-1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestSetAccountMapping_TargetAccountDoesNotExist_Returns400 proves ACC-02
// cannot map a business concept onto an account the chart doesn't know
// about — unlike CreateJournal's own deliberate bootstrap allowance for
// unregistered codes, a NEW mapping is an explicit administrative act with
// no such backward-compatibility need, so it's validated strictly.
func TestSetAccountMapping_TargetAccountDoesNotExist_Returns400(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	rec := doRequest(r, http.MethodPost, "/v1/account-mappings/", domain.SetAccountMappingRequest{
		MappingKey: "EXPENSE_CATEGORY:MEALS", AccountCode: "does-not-exist",
	}, "principal-1")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestSetAccountMapping_TargetAccountInactive_Returns400(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "6100-Meals", AccountName: "Meals Expense", AccountType: domain.AccountTypeExpense})
	doRequest(r, http.MethodPost, "/v1/chart-of-accounts/6100-Meals/deactivate", nil, "principal-1")

	rec := doRequest(r, http.MethodPost, "/v1/account-mappings/", domain.SetAccountMappingRequest{
		MappingKey: "EXPENSE_CATEGORY:MEALS", AccountCode: "6100-Meals",
	}, "principal-1")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 mapping onto an INACTIVE account, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestSetAccountMapping_SecondMapping_SupersedesRatherThanDuplicates proves
// the effective-dated versioning: setting a new mapping for a key already
// mapped must replace what GetAccountMapping resolves as current, not
// create two simultaneously "current" answers.
func TestSetAccountMapping_SecondMapping_SupersedesRatherThanDuplicates(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "6100-Meals", AccountName: "Meals Expense", AccountType: domain.AccountTypeExpense})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "6200-Meals-New", AccountName: "Meals Expense v2", AccountType: domain.AccountTypeExpense})

	doRequest(r, http.MethodPost, "/v1/account-mappings/", domain.SetAccountMappingRequest{
		MappingKey: "EXPENSE_CATEGORY:MEALS", AccountCode: "6100-Meals",
	}, "principal-1")
	doRequest(r, http.MethodPost, "/v1/account-mappings/", domain.SetAccountMappingRequest{
		MappingKey: "EXPENSE_CATEGORY:MEALS", AccountCode: "6200-Meals-New",
	}, "principal-1")

	rec := doRequest(r, http.MethodGet, "/v1/account-mappings/EXPENSE_CATEGORY:MEALS", nil, "principal-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var m domain.AccountMapping
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if m.AccountCode != "6200-Meals-New" {
		t.Fatalf("expected the current mapping to be the newer one (6200-Meals-New), got %q", m.AccountCode)
	}
}

func TestGetAccountMapping_NotFound_Returns404(t *testing.T) {
	r := newRouter(newStubStore(), &stubPublisher{}, &stubAuthZ{})
	rec := doRequest(r, http.MethodGet, "/v1/account-mappings/does-not-exist", nil, "principal-1")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

// ── ACC-02 governed lifecycle over real HTTP ────────────────────────────────
//
// posting_engine_test.go already proves the governance gate holds on the
// posting path by calling the stub store directly; these drive the actual
// HTTP commands, including the Engineering Interaction Wireframe's mandatory
// Idempotency-Key control — mirroring the ACC-01 Idempotency-Key tests
// below exactly, since both commands live in the same file under the same
// convention (SPEC_DEVIATIONS A6/B12).

func TestCreateMapping_MissingIdempotencyKey_Returns400(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "6100-Meals", AccountName: "Meals Expense", AccountType: domain.AccountTypeExpense})

	rec := doRequest(r, http.MethodPost, "/v1/account-mappings/draft", domain.CreateMappingRequest{
		MappingKey: "EXPENSE_CATEGORY:MEALS", AccountCode: "6100-Meals",
	}, "principal-1")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 without an Idempotency-Key, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(s.mappingsByID) != 0 {
		t.Fatalf("a request without a key must not draft a mapping, got %d", len(s.mappingsByID))
	}
}

func TestApproveActivateSupersedeMapping_MissingIdempotencyKey_Returns400(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	createAccount(t, r, domain.CreateAccountRequest{AccountCode: "6100-Meals", AccountName: "Meals Expense", AccountType: domain.AccountTypeExpense})

	rec := doIdempotentRequest(r, http.MethodPost, "/v1/account-mappings/draft", domain.CreateMappingRequest{
		MappingKey: "EXPENSE_CATEGORY:MEALS", AccountCode: "6100-Meals",
	}, "principal-1", "create-key-1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("CreateMapping: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var m domain.AccountMapping
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode: %v", err)
	}

	for _, path := range []string{"approve", "activate", "supersede"} {
		rec := doRequest(r, http.MethodPost, "/v1/account-mappings/by-id/"+m.AccountMappingID+"/"+path, nil, "approver-2")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s without an Idempotency-Key: expected 400, got %d: %s", path, rec.Code, rec.Body.String())
		}
	}
	if s.mappingsByID[m.AccountMappingID].Status != domain.AccountMappingStatusDraft {
		t.Fatalf("the mapping must still be DRAFT — no command without a key may have executed, got %s", s.mappingsByID[m.AccountMappingID].Status)
	}
}

// TestAccountMappingLifecycle_FullHTTPRoundTrip drives CreateMapping ->
// ApproveMapping -> ActivateMapping -> SupersedeMapping entirely over HTTP
// (not the stub directly), proving the routes, the Idempotency-Key plumbing,
// and the self-approval SoD check all wire together correctly end to end.
func TestAccountMappingLifecycle_FullHTTPRoundTrip(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubPublisher{}, &stubAuthZ{})
	control := domain.CreateAccountRequest{AccountCode: "1100", AccountName: "AR Control", AccountType: domain.AccountTypeAsset, IsControlAccount: true}
	createAccount(t, r, control)

	rec := doIdempotentRequest(r, http.MethodPost, "/v1/account-mappings/draft", domain.CreateMappingRequest{
		MappingKey: "SUBLEDGER:AR", AccountCode: "1100",
	}, "author-1", "create-key-2")
	if rec.Code != http.StatusCreated {
		t.Fatalf("CreateMapping: expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var m domain.AccountMapping
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	if !m.IsHighRisk {
		t.Fatalf("expected IsHighRisk=true for a control-account mapping")
	}

	// The author cannot approve their own high-risk mapping.
	rec = doIdempotentRequest(r, http.MethodPost, "/v1/account-mappings/by-id/"+m.AccountMappingID+"/approve", nil, "author-1", "approve-key-2")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("self-approval of a high-risk mapping: expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = doIdempotentRequest(r, http.MethodPost, "/v1/account-mappings/by-id/"+m.AccountMappingID+"/approve", nil, "approver-2", "approve-key-2")
	if rec.Code != http.StatusOK {
		t.Fatalf("ApproveMapping by a different principal: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = doIdempotentRequest(r, http.MethodPost, "/v1/account-mappings/by-id/"+m.AccountMappingID+"/activate", nil, "approver-2", "activate-key-2")
	if rec.Code != http.StatusOK {
		t.Fatalf("ActivateMapping: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	resolved, err := s.GetCurrentAccountMapping(context.Background(), "t1", "SUBLEDGER:AR")
	if err != nil || resolved.AccountCode != "1100" {
		t.Fatalf("expected SUBLEDGER:AR to resolve to 1100 after activation, got %+v (err %v)", resolved, err)
	}

	rec = doIdempotentRequest(r, http.MethodPost, "/v1/account-mappings/by-id/"+m.AccountMappingID+"/supersede", nil, "approver-2", "supersede-key-2")
	if rec.Code != http.StatusOK {
		t.Fatalf("SupersedeMapping: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := s.GetCurrentAccountMapping(context.Background(), "t1", "SUBLEDGER:AR"); !errors.Is(err, domain.ErrAccountMappingNotFound) {
		t.Fatalf("expected ErrAccountMappingNotFound after supersede, got %v", err)
	}
}

// postingsCall records one QueryAccountPostings invocation.
type postingsCall struct {
	tenantID string
	query    domain.AccountPostingsQuery
}

func (c *stubClose) CheckPeriodOpenAt(ctx context.Context, tenantID string, ref close.PeriodRef) error {
	return c.CheckPeriodOpen(ctx, tenantID, ref.LegalEntityID, ref.PeriodName)
}
