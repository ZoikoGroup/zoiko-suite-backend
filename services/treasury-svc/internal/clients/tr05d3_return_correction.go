package clients

// Tracker TR-05d3 (CTO directive ZS-FIN-CTO-003 Q8-Q10; SPEC_DEVIATIONS B47): the calls that turn a verified transfer
// return into its accounting correction. general-ledger-svc: the original journal (GET /v1/journals/{id}) and the
// linked correction (POST /v1/postings/events with a correction, TR-05d1). intercompany-accounting-svc: the paired
// correction (TR-05d2) and its source leg. Every call is idempotent downstream under treasury-return:<return_id>, so
// an attempt that failed half way is resumed by running it again.
//
// A definitive refusal (a 4xx other than a timeout or rate limit) is ErrLedgerRefused / ErrIntercompanyRefused, with
// general-ledger-svc's period and mapping refusals told apart; anything else is the service being unavailable.
//
// TR-05d4c: every call goes through returnCall, as treasury's own workload or (interim, per tenant) forwarded; a
// workload request names the person as accountable_actor_id, and a failure to obtain the workload's envelope is passed
// on as ErrWorkloadIdentityRefused / ErrWorkloadIdentityUnavailable.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
)

type ledgerJournalLine struct {
	JournalLineID string         `json:"journal_line_id"`
	DebitAmount   domain.Decimal `json:"debit_amount"`
	CreditAmount  domain.Decimal `json:"credit_amount"`
}

type ledgerJournal struct {
	JournalID     string              `json:"journal_id"`
	TenantID      string              `json:"tenant_id"`
	LegalEntityID string              `json:"legal_entity_id"`
	Status        string              `json:"status"`
	CurrencyCode  string              `json:"currency_code"`
	Lines         []ledgerJournalLine `json:"lines"`
}

// GetLedgerJournal reads a journal and its lines from general-ledger-svc.
func (c *TransferClients) GetLedgerJournal(ctx context.Context, tenantID, principalID, correlationID, journalID string) (*domain.LedgerJournal, error) {
	var j ledgerJournal
	err := c.returnCall(ctx, AudienceLedger, http.MethodGet, "/v1/journals/"+url.PathEscape(journalID), tenantID, principalID, correlationID, nil, &j)
	var se *statusError
	switch {
	case errors.As(err, &se) && se.status == http.StatusNotFound:
		return nil, fmt.Errorf("%w: %s", domain.ErrLedgerJournalNotFound, journalID)
	case identityErr(err):
		return nil, err
	case err != nil:
		if refused, ok := refusedByAdapter(err); ok {
			return nil, fmt.Errorf("%w: reading journal %s: %d %s %s", domain.ErrLedgerRefused, journalID, refused.status, refused.code, refused.message)
		}
		c.log.Error("general-ledger-svc GetJournal failed", zap.Error(err))
		return nil, domain.ErrGLServiceUnavailable
	}
	out := &domain.LedgerJournal{JournalID: j.JournalID, TenantID: j.TenantID, LegalEntityID: j.LegalEntityID, Status: j.Status,
		CurrencyCode: j.CurrencyCode, Lines: make([]domain.LedgerJournalLine, len(j.Lines))}
	for i, l := range j.Lines {
		out.Lines[i] = domain.LedgerJournalLine{JournalLineID: l.JournalLineID, DebitAmount: l.DebitAmount, CreditAmount: l.CreditAmount}
	}
	return out, nil
}

type correctionEventLine struct {
	MappingKey     string         `json:"mapping_key,omitempty"`
	CorrectsLineID string         `json:"corrects_line_id"`
	DebitAmount    domain.Decimal `json:"debit_amount,omitempty"`
	CreditAmount   domain.Decimal `json:"credit_amount,omitempty"`
}

type postingCorrection struct {
	CorrectsJournalID string `json:"corrects_journal_id"`
	CorrectionType    string `json:"correction_type"`
	CorrectionReason  string `json:"correction_reason"`
	EvidenceRef       string `json:"evidence_ref"`

	// AccountableActorID: the person who ran the correction, when treasury's workload posts it (TR-05d4c).
	AccountableActorID string `json:"accountable_actor_id,omitempty"`
}

type postCorrectionEventRequest struct {
	LegalEntityID       string                `json:"legal_entity_id"`
	FiscalPeriod        string                `json:"fiscal_period"`
	Description         string                `json:"description"`
	SourceEventID       string                `json:"source_event_id"`
	CorrelationID       string                `json:"correlation_id"`
	Lines               []correctionEventLine `json:"lines"`
	TransactionCurrency string                `json:"transaction_currency"`
	DocumentDate        string                `json:"document_date"`
	PostingDate         string                `json:"posting_date"`
	Correction          postingCorrection     `json:"correction"`
}

// PostReturnCorrection posts the linked correction. Everything in the request is derived from the return and the
// original journal, the correlation id included, so a retry sends the same request and general-ledger-svc answers
// with the journal it already posted (a different request under the same source event is refused there).
func (c *TransferClients) PostReturnCorrection(ctx context.Context, tenantID, principalID, correlationID string, p *domain.ReturnCorrectionPosting) (string, error) {
	req := postCorrectionEventRequest{
		LegalEntityID: p.LegalEntityID, FiscalPeriod: p.Period.Key, Description: "Treasury transfer return correction " + p.SourceEventID,
		SourceEventID: p.SourceEventID, CorrelationID: p.SourceEventID, TransactionCurrency: p.CurrencyCode,
		DocumentDate: p.Period.Date, PostingDate: p.Period.Date,
		Correction: postingCorrection{CorrectsJournalID: p.CorrectsJournalID, CorrectionType: p.CorrectionType,
			CorrectionReason: p.Reason, EvidenceRef: p.EvidenceRef, AccountableActorID: c.accountableActor(tenantID, principalID)},
	}
	for _, l := range p.Lines {
		req.Lines = append(req.Lines, correctionEventLine{MappingKey: l.MappingKey, CorrectsLineID: l.CorrectsLineID,
			DebitAmount: l.DebitAmount, CreditAmount: l.CreditAmount})
	}
	body, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	var resp postingExecutionResponse
	if err := c.returnCall(ctx, AudienceLedger, http.MethodPost, "/v1/postings/events", tenantID, principalID, correlationID, body, &resp); err != nil {
		if identityErr(err) {
			return "", err
		}
		if refused := glPeriodRefusal(err); refused != nil {
			return "", refused
		}
		if refused, ok := refusedByAdapter(err); ok {
			if refused.code == "posting_rule_ambiguous" {
				return "", fmt.Errorf("%w: %s", domain.ErrLedgerMappingMissing, refused.message)
			}
			if refused.code == "source_event_conflict" {
				return "", fmt.Errorf("%w: %w: %s", domain.ErrLedgerRefused, domain.ErrLedgerSourceEventConflict, refused.message)
			}
			return "", fmt.Errorf("%w: %d %s %s", domain.ErrLedgerRefused, refused.status, refused.code, refused.message)
		}
		c.log.Error("general-ledger-svc correction posting failed", zap.Error(err))
		return "", domain.ErrGLServiceUnavailable
	}
	if resp.JournalID == nil || *resp.JournalID == "" {
		return "", fmt.Errorf("%w: the posting execution is %s without a journal", domain.ErrLedgerRefused, resp.Status)
	}
	return *resp.JournalID, nil
}

type openIntercompanyCorrectionRequest struct {
	CorrectionRef string         `json:"correction_ref"`
	Principal     domain.Decimal `json:"principal"`
	Reason        string         `json:"reason"`
	EvidenceRef   string         `json:"evidence_ref"`

	// AccountableActorID: the person who ran the correction, when treasury's workload opens it (TR-05d4c).
	AccountableActorID string `json:"accountable_actor_id,omitempty"`
}

type intercompanyCorrection struct {
	CorrectionID string `json:"correction_id"`
}

// OpenIntercompanyCorrection opens the paired correction of the transfer's intercompany entry (idempotent by
// correction_ref: the same content answers the correction already open).
func (c *TransferClients) OpenIntercompanyCorrection(ctx context.Context, tenantID, principalID, correlationID, entryID, ref string, principal domain.Decimal, reason, evidenceRef string) (string, error) {
	body, err := json.Marshal(openIntercompanyCorrectionRequest{CorrectionRef: ref, Principal: principal, Reason: reason, EvidenceRef: evidenceRef,
		AccountableActorID: c.accountableActor(tenantID, principalID)})
	if err != nil {
		return "", err
	}
	var out intercompanyCorrection
	if err := c.returnCall(ctx, AudienceIntercompany, http.MethodPost, "/v1/intercompany/entries/"+url.PathEscape(entryID)+"/corrections",
		tenantID, principalID, correlationID, body, &out); err != nil {
		return "", c.intercompanyErr("open", err)
	}
	if out.CorrectionID == "" {
		return "", domain.ErrIntercompanyServiceUnavailable
	}
	return out.CorrectionID, nil
}

type recordCorrectionLegRequest struct {
	Leg                 string `json:"leg"`
	CorrectionJournalID string `json:"correction_journal_id"`
	EvidenceRef         string `json:"evidence_ref"`

	// AccountableActorID: the person who ran the correction, when treasury's workload records the leg (TR-05d4c).
	AccountableActorID string `json:"accountable_actor_id,omitempty"`
}

// RecordIntercompanySourceLeg records the paying entity's correction journal as the correction's source leg
// (idempotent: the same journal answers the leg already recorded).
func (c *TransferClients) RecordIntercompanySourceLeg(ctx context.Context, tenantID, principalID, correlationID, correctionID, journalID, evidenceRef string) error {
	body, err := json.Marshal(recordCorrectionLegRequest{Leg: "source", CorrectionJournalID: journalID, EvidenceRef: evidenceRef,
		AccountableActorID: c.accountableActor(tenantID, principalID)})
	if err != nil {
		return err
	}
	var out intercompanyCorrection
	if err := c.returnCall(ctx, AudienceIntercompany, http.MethodPost, "/v1/intercompany/corrections/"+url.PathEscape(correctionID)+"/legs",
		tenantID, principalID, correlationID, body, &out); err != nil {
		return c.intercompanyErr("record the source leg of", err)
	}
	return nil
}

func (c *TransferClients) intercompanyErr(step string, err error) error {
	if identityErr(err) {
		return err
	}
	if refused, ok := refusedByAdapter(err); ok {
		return fmt.Errorf("%w: %s the correction: %d %s %s", domain.ErrIntercompanyRefused, step, refused.status, refused.code, refused.message)
	}
	c.log.Error("intercompany-accounting-svc correction call failed", zap.String("step", step), zap.Error(err))
	return domain.ErrIntercompanyServiceUnavailable
}
