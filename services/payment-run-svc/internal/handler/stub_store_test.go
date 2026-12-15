package handler_test

import (
	"context"
	"time"

	"github.com/google/uuid"

	"zoiko.io/payment-run-svc/internal/domain"
	"zoiko.io/payment-run-svc/internal/store"
)

// stubStore is a real, working in-memory implementation of store.Store —
// replicates PgStore's actual state-machine and uniqueness semantics.
type stubStore struct {
	runs              map[string]*domain.PaymentRun
	instructions      map[string]*domain.RunInstruction
	instructionsByRun map[string][]string
	consumedAuth      map[string]string          // authorization_id -> instruction_id, once ever consumed
	reconciledEvents  map[string]map[string]bool // instruction_id -> provider_event_ref -> applied
	events            map[string][]domain.RunEvent
	accounting        map[string][]*store.AccountingRequest // run_id -> posting requests
	claims            map[string][2]string                  // "tenant|key" -> {request hash, run id}; mirrors command_idempotency

	// control-population stub state
	popTenant string
	popQuery  domain.UnappliedPaymentsQuery
	popPage   *domain.ControlPopulationPage
	popErr    error
}

func newStubStore() *stubStore {
	return &stubStore{
		runs:              map[string]*domain.PaymentRun{},
		instructions:      map[string]*domain.RunInstruction{},
		instructionsByRun: map[string][]string{},
		consumedAuth:      map[string]string{},
		reconciledEvents:  map[string]map[string]bool{},
		events:            map[string][]domain.RunEvent{},
		accounting:        map[string][]*store.AccountingRequest{},
		claims:            map[string][2]string{},
	}
}

// ReplayCreateRun and CreateRunClaimed mirror PgStore's ID-06 rule: a known key with the same hash replays the run,
// with another hash it is a conflict, and an unknown key creates the run and records the claim.
func (s *stubStore) ReplayCreateRun(_ context.Context, tenantID, key, hash string) (*domain.PaymentRun, []domain.RunInstruction, bool, error) {
	if tenantID == "" {
		return nil, nil, false, domain.ErrTenantRequired
	}
	c, ok := s.claims[tenantID+"|"+key]
	if !ok {
		return nil, nil, false, nil
	}
	if c[0] != hash {
		return nil, nil, false, domain.ErrIdempotencyKeyConflict
	}
	var out []domain.RunInstruction
	for _, id := range s.instructionsByRun[c[1]] {
		out = append(out, *s.instructions[id])
	}
	return s.runs[c[1]], out, true, nil
}

func (s *stubStore) CreateRunClaimed(ctx context.Context, tenantID string, req domain.CreateRunRequest, instructions []domain.RunInstruction, principalID, key, hash string) (*domain.PaymentRun, []domain.RunInstruction, bool, error) {
	if run, out, found, err := s.ReplayCreateRun(ctx, tenantID, key, hash); err != nil || found {
		return run, out, found, err
	}
	run, out, err := s.CreateRun(ctx, tenantID, req, instructions, principalID)
	if err != nil {
		return nil, nil, false, err
	}
	s.claims[tenantID+"|"+key] = [2]string{hash, run.RunID}
	return run, out, false, nil
}

// QueryUnappliedSupplierPayments records the query it was given and returns the configured page.
func (s *stubStore) QueryUnappliedSupplierPayments(_ context.Context, tenantID string, q domain.UnappliedPaymentsQuery) (*domain.ControlPopulationPage, error) {
	s.popTenant, s.popQuery = tenantID, q
	if s.popErr != nil {
		return nil, s.popErr
	}
	if s.popPage == nil {
		return &domain.ControlPopulationPage{Watermark: "pr1:n=0;md5=x"}, nil
	}
	return s.popPage, nil
}

func strp(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (s *stubStore) recordEvent(runID string, tenantID *string, eventType, detail, actor string) {
	s.events[runID] = append(s.events[runID], domain.RunEvent{
		EventID: uuid.New().String(), TenantID: tenantID, RunID: runID,
		EventType: eventType, Detail: detail, ActorPrincipalID: actor, CreatedAt: time.Now().UTC(),
	})
}

func (s *stubStore) CreateRun(_ context.Context, tenantID string, req domain.CreateRunRequest, instructions []domain.RunInstruction, principalID string) (*domain.PaymentRun, []domain.RunInstruction, error) {
	for _, ins := range instructions {
		if _, taken := s.consumedAuth[ins.AuthorizationID+"|"+ins.PayeeRef]; taken {
			return nil, nil, domain.ErrAuthorizationNotEligible
		}
	}
	now := time.Now().UTC()
	run := &domain.PaymentRun{
		RunID: uuid.New().String(), TenantID: strp(tenantID), LegalEntityID: req.LegalEntityID,
		PayingBankAccountRef: req.PayingBankAccountRef, Currency: req.Currency, ValueDate: req.ValueDate,
		PaymentMethod: req.PaymentMethod, Status: domain.StatusDraft, CreatedByPrincipalID: principalID,
		CreatedAt: now, UpdatedAt: now,
	}
	s.runs[run.RunID] = run
	var out []domain.RunInstruction
	for _, ins := range instructions {
		created := domain.RunInstruction{
			InstructionID: uuid.New().String(), TenantID: run.TenantID, RunID: run.RunID,
			AuthorizationID: ins.AuthorizationID, AuthorizationFingerprint: ins.AuthorizationFingerprint,
			PayeeRef: ins.PayeeRef, NetAmount: ins.NetAmount, NetAmountText: ins.NetAmountText,
			Currency: ins.Currency, Status: domain.InstructionPending, CreatedAt: now,
		}
		for _, p := range ins.Payables {
			p.InstructionID = created.InstructionID
			created.Payables = append(created.Payables, p)
		}
		s.instructions[created.InstructionID] = &created
		s.instructionsByRun[run.RunID] = append(s.instructionsByRun[run.RunID], created.InstructionID)
		s.consumedAuth[ins.AuthorizationID+"|"+ins.PayeeRef] = created.InstructionID
		out = append(out, created)
	}
	s.recordEvent(run.RunID, run.TenantID, domain.EventRunCreated, "", principalID)
	return run, out, nil
}

func (s *stubStore) FindRun(_ context.Context, runID string) (*domain.PaymentRun, error) {
	r, ok := s.runs[runID]
	if !ok {
		return nil, domain.ErrRunNotFound
	}
	return r, nil
}

func (s *stubStore) ListInstructions(_ context.Context, runID string) ([]domain.RunInstruction, error) {
	var out []domain.RunInstruction
	for _, id := range s.instructionsByRun[runID] {
		out = append(out, *s.instructions[id])
	}
	return out, nil
}

func (s *stubStore) FindInstruction(_ context.Context, instructionID string) (*domain.RunInstruction, error) {
	i, ok := s.instructions[instructionID]
	if !ok {
		return nil, domain.ErrInstructionNotFound
	}
	return i, nil
}

func (s *stubStore) ValidateRun(_ context.Context, runID, principalID string) (*domain.PaymentRun, error) {
	r, ok := s.runs[runID]
	if !ok || !domain.CanValidate(r.Status) {
		return nil, domain.ErrInvalidTransition
	}
	now := time.Now().UTC()
	r.Status = domain.StatusValidated
	r.ValidatedAt = &now
	r.UpdatedAt = now
	s.recordEvent(runID, r.TenantID, domain.EventRunValidated, "", principalID)
	return r, nil
}

func (s *stubStore) MarkInstructionConsumed(_ context.Context, instructionID string) error {
	i, ok := s.instructions[instructionID]
	if !ok {
		return domain.ErrInstructionNotFound
	}
	now := time.Now().UTC()
	i.ConsumedAt = &now
	return nil
}

// setOnce mirrors the real write-once guard: same value is a no-op, a
// different value is refused.
func setOnce(field *string, value string) error {
	if *field == value {
		return nil
	}
	if *field != "" {
		return domain.ErrStoreUnavailable
	}
	*field = value
	return nil
}

func (s *stubStore) SetInstructionAttemptID(_ context.Context, instructionID, providerAttemptID string) error {
	i, ok := s.instructions[instructionID]
	if !ok {
		return domain.ErrInstructionNotFound
	}
	return setOnce(&i.ProviderAttemptID, providerAttemptID)
}

func (s *stubStore) SetInstructionBnk07PaymentID(_ context.Context, instructionID, bnk07PaymentID string) error {
	i, ok := s.instructions[instructionID]
	if !ok {
		return domain.ErrInstructionNotFound
	}
	return setOnce(&i.Bnk07PaymentID, bnk07PaymentID)
}

func (s *stubStore) BindSubmitKey(_ context.Context, runID, idempotencyKey string) (*domain.PaymentRun, error) {
	r, ok := s.runs[runID]
	if !ok {
		return nil, domain.ErrRunNotFound
	}
	if r.IdempotencyKey != "" {
		if r.IdempotencyKey != idempotencyKey {
			return nil, domain.ErrIdempotencyKeyMismatch
		}
		return r, nil
	}
	if r.Status != domain.StatusLocked {
		return nil, domain.ErrInvalidTransition
	}
	r.IdempotencyKey = idempotencyKey
	return r, nil
}

func (s *stubStore) ListUnappliedPayables(_ context.Context, instructionID string) ([]domain.InstructionPayable, error) {
	i, ok := s.instructions[instructionID]
	if !ok {
		return nil, nil
	}
	var out []domain.InstructionPayable
	for _, p := range i.Payables {
		if p.PayableAppliedAt == nil {
			out = append(out, p)
		}
	}
	return out, nil
}

func (s *stubStore) MarkPayableApplied(_ context.Context, instructionID, payableSource, sourceReference string) error {
	i, ok := s.instructions[instructionID]
	if !ok {
		return domain.ErrInstructionNotFound
	}
	now := time.Now().UTC()
	for idx := range i.Payables {
		p := &i.Payables[idx]
		if p.PayableSource == payableSource && p.SourceReference == sourceReference && p.PayableAppliedAt == nil {
			p.PayableAppliedAt = &now
		}
	}
	return nil
}

func (s *stubStore) LockRun(_ context.Context, runID, principalID string) (*domain.PaymentRun, error) {
	r, ok := s.runs[runID]
	if !ok || !domain.CanLock(r.Status) {
		return nil, domain.ErrInvalidTransition
	}
	now := time.Now().UTC()
	r.Status = domain.StatusLocked
	r.LockedAt = &now
	r.UpdatedAt = now
	s.recordEvent(runID, r.TenantID, domain.EventRunLocked, "", principalID)
	return r, nil
}

func (s *stubStore) MarkRunException(_ context.Context, runID, reason, principalID string) (*domain.PaymentRun, error) {
	r, ok := s.runs[runID]
	if !ok || r.Status == domain.StatusCompleted || r.Status == domain.StatusCancelled {
		return nil, domain.ErrInvalidTransition
	}
	r.Status = domain.StatusException
	r.ExceptionReason = reason
	r.UpdatedAt = time.Now().UTC()
	s.recordEvent(runID, r.TenantID, domain.EventRunExceptionRaised, reason, principalID)
	return r, nil
}

func (s *stubStore) SubmitRun(_ context.Context, runID, idempotencyKey, principalID string) (*domain.PaymentRun, error) {
	r, ok := s.runs[runID]
	if !ok || !domain.CanSubmit(r.Status) {
		return nil, domain.ErrInvalidTransition
	}
	now := time.Now().UTC()
	r.Status = domain.StatusSubmitted
	r.IdempotencyKey = idempotencyKey
	r.SubmittedAt = &now
	r.UpdatedAt = now
	s.recordEvent(runID, r.TenantID, domain.EventRunSubmitted, "", principalID)
	return r, nil
}

func (s *stubStore) CancelRun(_ context.Context, runID string, req domain.CancelRunRequest, principalID string) (*domain.PaymentRun, error) {
	r, ok := s.runs[runID]
	if !ok || !domain.CanCancel(r.Status) {
		return nil, domain.ErrInvalidTransition
	}
	r.Status = domain.StatusCancelled
	r.CancelReason = req.Reason
	r.UpdatedAt = time.Now().UTC()
	s.recordEvent(runID, r.TenantID, domain.EventRunCancelled, req.Reason, principalID)
	return r, nil
}

func (s *stubStore) CloseRun(_ context.Context, runID string, req domain.CloseRunRequest, principalID string) (*domain.PaymentRun, error) {
	r, ok := s.runs[runID]
	if !ok || !domain.CanClose(r.Status) {
		return nil, domain.ErrInvalidTransition
	}
	now := time.Now().UTC()
	r.Status = domain.StatusCompleted
	r.CloseNote = req.Note
	r.ClosedAt = &now
	r.UpdatedAt = now
	s.recordEvent(runID, r.TenantID, domain.EventRunCompleted, req.Note, principalID)
	return r, nil
}

func (s *stubStore) ReconcileInstruction(_ context.Context, req domain.ReconcileInstructionRequest, principalID string) (*domain.RunInstruction, bool, error) {
	i, ok := s.instructions[req.InstructionID]
	if !ok {
		return nil, false, domain.ErrInstructionNotFound
	}
	if s.reconciledEvents[req.InstructionID] == nil {
		s.reconciledEvents[req.InstructionID] = map[string]bool{}
	}
	if s.reconciledEvents[req.InstructionID][req.ProviderEventRef] {
		return i, false, nil
	}
	s.reconciledEvents[req.InstructionID][req.ProviderEventRef] = true
	i.Status = req.ExternalStatus
	i.StatusReason = req.Reason
	i.ProviderEventRef = req.ProviderEventRef
	// A bank-confirmed settlement records one posting request, keyed by the
	// instruction, in the same step (as PgStore does in the same transaction).
	if req.ExternalStatus == domain.InstructionSettled {
		src := "ap11:settle:" + i.InstructionID
		seen := false
		for _, q := range s.accounting[i.RunID] {
			seen = seen || q.SourceEventID == src
		}
		if !seen {
			s.accounting[i.RunID] = append(s.accounting[i.RunID], &store.AccountingRequest{
				RequestID: uuid.New().String(), InstructionID: i.InstructionID, SourceEventID: src, Status: "PENDING",
			})
		}
	}
	return i, true, nil
}

func (s *stubStore) ListAccountingRequests(_ context.Context, runID string) ([]store.AccountingRequest, error) {
	var out []store.AccountingRequest
	for _, q := range s.accounting[runID] {
		out = append(out, *q)
	}
	return out, nil
}

func (s *stubStore) RequeueAccountingRequests(_ context.Context, runID string) (int64, error) {
	if _, ok := s.runs[runID]; !ok {
		return 0, domain.ErrRunNotFound
	}
	var n int64
	for _, q := range s.accounting[runID] {
		if q.Status == "FAILED" || q.Status == "QUARANTINED" {
			q.Status, q.Attempts = "PENDING", 0
			n++
		}
	}
	return n, nil
}

func (s *stubStore) UpdateRunAggregateStatus(_ context.Context, runID string, newStatus domain.RunStatus, principalID string) (*domain.PaymentRun, error) {
	r, ok := s.runs[runID]
	allowed := map[domain.RunStatus]bool{
		domain.StatusSubmitted: true, domain.StatusPendingUnknown: true, domain.StatusAccepted: true,
		domain.StatusRejected: true, domain.StatusPartiallyAccepted: true, domain.StatusException: true,
	}
	if !ok || !allowed[r.Status] {
		return nil, domain.ErrInvalidTransition
	}
	r.Status = newStatus
	r.UpdatedAt = time.Now().UTC()
	s.recordEvent(runID, r.TenantID, "PAYMENT_RUN_STATUS_"+string(newStatus), "", principalID)
	return r, nil
}

func (s *stubStore) RetryInstruction(_ context.Context, instructionID, principalID string) error {
	i, ok := s.instructions[instructionID]
	if !ok {
		return domain.ErrInstructionNotFound
	}
	s.recordEvent(i.RunID, i.TenantID, domain.EventInstructionRetried, instructionID, principalID)
	return nil
}

func (s *stubStore) ListEvents(_ context.Context, runID string) ([]domain.RunEvent, error) {
	return s.events[runID], nil
}
