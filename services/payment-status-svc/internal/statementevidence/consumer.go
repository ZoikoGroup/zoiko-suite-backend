// Package statementevidence consumes banking-connector-svc's confirmed bank transactions so
// payment-status-svc (BNK-07) can settle, confirm or contradict a payment from statement evidence
// (tracker PY-06). BNK-07 §7: "near-real-time plus eventual statement confirmation";
// "conflicting provider/statement evidence raises exception rather than silent overwrite".
//
// Producer: banking-connector-svc, topic KAFKA_EVENTS_TOPIC (default zoiko.banking.connector.events),
// event com.zoikosuite.banking.canonical-transaction.confirmed: a NORMALIZED canonical transaction
// on an ACCEPTED statement, announced once per transaction. Every other event on the topic is ignored.
//
// Delivery is at-least-once (ZS-EVENT-001 §7). The store decides each statement line once
// (statement_payment_matches is unique per line), so a redelivery or a re-normalized line is a no-op.
package statementevidence

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/segmentio/kafka-go"
	"go.uber.org/zap"

	"zoiko.io/payment-status-svc/internal/domain"
	svcmiddleware "zoiko.io/payment-status-svc/internal/middleware"
)

const (
	eventType       = "com.zoikosuite.banking.canonical-transaction.confirmed"
	legacyEventType = "banking.transaction.confirmed"
)

// Outcome labels for Handler.Handle, exported for the metric. A decided line reports the
// domain.Match* value in lower case.
const (
	OutcomeNoMatch   = "no_match"  // the reference names no attempt this service knows: not an outgoing payment of ours
	OutcomeDuplicate = "duplicate" // the line was already decided
	OutcomeIgnored   = "ignored"   // another event type, or money into the account
	OutcomeMalformed = "malformed"
)

// Store is the slice of the store this consumer needs.
type Store interface {
	ApplyStatementTransaction(ctx context.Context, t domain.StatementTransaction, correlationID string) (outcome, paymentID string, err error)
}

// Handler decides what one event means.
type Handler struct {
	store Store
	log   *zap.Logger
}

func NewHandler(store Store, log *zap.Logger) *Handler { return &Handler{store: store, log: log} }

// IsTransient reports whether err is worth retrying: only an unavailable store. Anything else is a
// fact about the event that redelivery cannot change.
func IsTransient(err error) bool { return errors.Is(err, domain.ErrStoreUnavailable) }

// envelope reads the ZS-EVENT-001 fields, falling back to the legacy ones the outbox also writes.
type envelope struct {
	ID            string          `json:"id"`
	Type          string          `json:"type"`
	TenantID      string          `json:"tenantid"`
	LegalEntityID string          `json:"legalentityid"`
	CorrelationID string          `json:"correlationid"`
	Data          json.RawMessage `json:"data"`

	LegacyEventID   string          `json:"event_id"`
	LegacyEventType string          `json:"event_type"`
	LegacyTenantID  string          `json:"tenant_id"`
	LegacyPayload   json.RawMessage `json:"payload"`
}

type confirmed struct {
	TransactionID   string          `json:"transaction_id"`
	TenantID        string          `json:"tenant_id"`
	LegalEntityID   string          `json:"legal_entity_id"`
	StatementID     string          `json:"statement_id"`
	StatementLineID string          `json:"statement_line_id"`
	BankAccountID   string          `json:"bank_account_id"`
	TransactionDate time.Time       `json:"transaction_date"`
	Amount          json.RawMessage `json:"amount"`
	Currency        string          `json:"currency"`
	RawReference    string          `json:"raw_reference"`
	// ValueDate is the bank's value date (schema 1.1.0, TR-05c1); absent when the bank gave none.
	ValueDate *string `json:"value_date"`
}

// Handle processes one message. A non-nil error is transient and the message should be retried;
// every other outcome is final and returned as its label.
func (h *Handler) Handle(ctx context.Context, value []byte) (string, error) {
	var env envelope
	if err := json.Unmarshal(value, &env); err != nil {
		return OutcomeMalformed, nil
	}
	typ, data, tenant, id := env.Type, env.Data, env.TenantID, env.ID
	if typ == "" {
		typ, data, tenant, id = env.LegacyEventType, env.LegacyPayload, env.LegacyTenantID, env.LegacyEventID
	}
	if typ != eventType && typ != legacyEventType {
		return OutcomeIgnored, nil
	}
	var c confirmed
	if err := json.Unmarshal(data, &c); err != nil {
		return OutcomeMalformed, nil
	}
	amount, ok := amountText(c.Amount)
	t := domain.StatementTransaction{
		TenantID: tenant, LegalEntityID: c.LegalEntityID, TransactionID: c.TransactionID, StatementID: c.StatementID,
		StatementLineID: c.StatementLineID, BankAccountID: c.BankAccountID, TransactionDate: c.TransactionDate,
		Amount: amount, Currency: strings.TrimSpace(c.Currency), RawReference: strings.TrimSpace(c.RawReference),
		ValueDate: c.ValueDate,
	}
	// A value date that is not a calendar date breaks Banking's contract: refused, never guessed at (TR-05c2).
	validValueDate := true
	if c.ValueDate != nil {
		_, err := domain.ParseBankDate(*c.ValueDate)
		validValueDate = err == nil
	}
	// The envelope's tenant is the authority; a payload naming another is refused, not followed.
	if !ok || t.TenantID == "" || (c.TenantID != "" && c.TenantID != t.TenantID) || !isUUID(t.TenantID) || !isUUID(t.LegalEntityID) ||
		t.StatementLineID == "" || t.Currency == "" || t.TransactionDate.IsZero() || !validValueDate {
		h.log.Warn("bank transaction event refused as malformed", zap.String("event_id", id))
		return OutcomeMalformed, nil
	}
	if t.RawReference == "" || !isOutflow(amount) {
		// No reference cannot name a payment, and money into the account is not an outgoing payment.
		return OutcomeIgnored, nil
	}

	ctx = svcmiddleware.WithTenant(ctx, t.TenantID)
	outcome, paymentID, err := h.store.ApplyStatementTransaction(ctx, t, correlationOf(env, id))
	switch {
	case err != nil && IsTransient(err):
		return "", err
	case err != nil:
		h.log.Warn("bank transaction event refused", zap.String("event_id", id), zap.String("statement_line_id", t.StatementLineID), zap.Error(err))
		return OutcomeMalformed, nil
	}
	switch outcome {
	case "NO_MATCH":
		return OutcomeNoMatch, nil
	case "DUPLICATE":
		return OutcomeDuplicate, nil
	}
	if outcome != domain.MatchSettled && outcome != domain.MatchConfirmed {
		// Every outcome an operator must look at is logged with what it was about.
		h.log.Warn("statement evidence needs attention", zap.String("outcome", outcome), zap.String("payment_id", paymentID),
			zap.String("statement_line_id", t.StatementLineID), zap.String("event_id", id))
	}
	return strings.ToLower(outcome), nil
}

// amountText accepts the amount as a JSON string (what banking-connector-svc sends) or a JSON number,
// read as its exact digits, never through a float.
func amountText(raw json.RawMessage) (string, bool) {
	s := strings.TrimSpace(string(raw))
	if strings.HasPrefix(s, `"`) {
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", false
		}
		s = strings.TrimSpace(s)
	}
	if s == "" || s == "null" {
		return "", false
	}
	var n json.Number
	if err := json.Unmarshal([]byte(s), &n); err != nil {
		return "", false
	}
	return s, true
}

// isOutflow reports whether the exact amount is below zero ("-0" and "-0.00" are not money out).
func isOutflow(amount string) bool {
	r, ok := new(big.Rat).SetString(amount)
	return ok && r.Sign() < 0
}

func correlationOf(env envelope, id string) string {
	if env.CorrelationID != "" {
		return env.CorrelationID
	}
	return "bank-transaction-event-" + id
}

func isUUID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil
}

// Reader is the slice of kafka.Reader the loop uses.
type Reader interface {
	FetchMessage(ctx context.Context) (kafka.Message, error)
	CommitMessages(ctx context.Context, msgs ...kafka.Message) error
	Close() error
}

// Run consumes until ctx ends. A transient failure is retried with capped backoff; unlike a status
// event, a statement line is evidence that must not be dropped, so the message is retried until the
// store answers and is committed only then. observe records each outcome after its commit.
func Run(ctx context.Context, r Reader, h *Handler, log *zap.Logger, observe func(outcome string)) {
	for {
		m, err := r.FetchMessage(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Warn("bank transaction event fetch failed", zap.Error(err))
			sleep(ctx, 2*time.Second)
			continue
		}
		backoff := 500 * time.Millisecond
		var outcome string
		for attempt := 1; ; attempt++ {
			o, err := h.Handle(ctx, m.Value)
			if err == nil {
				outcome = o
				break
			}
			if ctx.Err() != nil {
				return
			}
			log.Warn("bank transaction event handling failed; retrying", zap.Int("attempt", attempt), zap.String("topic", m.Topic),
				zap.Int64("offset", m.Offset), zap.Error(err))
			sleep(ctx, backoff)
			if backoff < 30*time.Second {
				backoff *= 2
			}
		}
		if err := r.CommitMessages(ctx, m); err != nil && ctx.Err() == nil {
			log.Warn("bank transaction event commit failed", zap.Error(err))
		}
		observe(outcome)
	}
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
