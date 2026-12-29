package events

// InboundTransferCreditConsumer is tracker TR-05c3 (CTO directive ZS-FIN-CTO-002 T8: "For each transfer leg
// authenticate actual debit/credit settlement evidence and value/effective dates"). The credit leg's evidence is
// banking-connector-svc's confirmed inbound settlement (D5): a person confirmed the credit and classified it TRANSFER.
// This consumer keeps those credits (and Banking's reversals of them) so a person can link one to the transfer it
// received; nothing here matches a credit to a transfer.
//
// Producer: banking-connector-svc, topic BANK_STATEMENT_EVENTS_TOPIC (its own events topic, default
// zoiko.banking.connector.events), events com.zoikosuite.banking.inbound-settlement.confirmed and .reversed. Credits of
// any other classification are not treasury's and are skipped. Same inbox pattern as the other consumers: one inbox
// transaction per delivery, so each effect is exactly once; contradictory evidence is quarantined, never overwritten.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/segmentio/kafka-go"
	"go.uber.org/zap"

	"zoiko.io/eventing/inbox"
	"zoiko.io/treasury-svc/internal/domain"
)

// InboundTransferCreditConsumerName is the stable inbox consumer name.
const InboundTransferCreditConsumerName = "treasury-svc.inbound-transfer-credit"

const (
	inboundSettlementConfirmedType       = "com.zoikosuite.banking.inbound-settlement.confirmed"
	legacyInboundSettlementConfirmedType = "banking.inbound-settlement.confirmed"
	inboundSettlementReversedType        = "com.zoikosuite.banking.inbound-settlement.reversed"
	legacyInboundSettlementReversedType  = "banking.inbound-settlement.reversed"
	transferClassification               = "TRANSFER"
)

// InboundTransferCreditWriter records the credits and reversals inside the inbox transaction.
type InboundTransferCreditWriter interface {
	RecordInboundTransferCreditInTx(ctx context.Context, tx pgx.Tx, c domain.InboundTransferCredit) (string, error)
	RecordInboundTransferCreditReversalInTx(ctx context.Context, tx pgx.Tx, r domain.InboundTransferCreditReversal) (string, error)
}

// inboundSettlementPayload mirrors the fields of banking-connector-svc's InboundSettlementConfirmedEvent and
// InboundSettlementReversedEvent this consumer reads (schema 1.1.0). value_date there is the booking date; the bank's
// value date is bank_value_date, absent when the bank gave none.
type inboundSettlementPayload struct {
	SettlementID      string          `json:"settlement_id"`
	ReversalID        string          `json:"reversal_id"`
	TenantID          string          `json:"tenant_id"`
	LegalEntityID     string          `json:"legal_entity_id"`
	BankAccountID     string          `json:"bank_account_id"`
	TransactionID     string          `json:"transaction_id"`
	Direction         string          `json:"direction"`
	Amount            json.RawMessage `json:"amount"`
	Currency          string          `json:"currency"`
	BookingDate       string          `json:"booking_date"`
	BankValueDate     *string         `json:"bank_value_date"`
	Classification    string          `json:"classification"`
	CustomerReference string          `json:"customer_reference"`
	Reason            string          `json:"reason"`
}

type InboundTransferCreditConsumer struct {
	log        *zap.Logger
	writer     InboundTransferCreditWriter
	proc       Processor
	retryDelay time.Duration
}

func NewInboundTransferCreditConsumer(log *zap.Logger, writer InboundTransferCreditWriter, proc Processor) *InboundTransferCreditConsumer {
	return &InboundTransferCreditConsumer{log: log, writer: writer, proc: proc, retryDelay: time.Second}
}

// SetRetryDelay sets the pause between in-process attempts of one delivery.
func (c *InboundTransferCreditConsumer) SetRetryDelay(d time.Duration) { c.retryDelay = d }

// Run consumes until ctx is cancelled; a missing broker never stops the service.
func (c *InboundTransferCreditConsumer) Run(ctx context.Context, reader *kafka.Reader) {
	defer func() {
		if err := reader.Close(); err != nil {
			c.log.Warn("inbound-transfer-credit consumer: kafka reader close failed", zap.Error(err))
		}
	}()
	c.log.Info("inbound-transfer-credit consumer started",
		zap.Strings("brokers", reader.Config().Brokers),
		zap.String("topic", reader.Config().Topic),
		zap.String("group_id", reader.Config().GroupID))
	consecutiveFailures := 0
	for {
		msg, err := reader.FetchMessage(ctx)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, io.EOF) {
				c.log.Info("inbound-transfer-credit consumer stopped")
				return
			}
			consecutiveFailures++
			if consecutiveFailures == 1 {
				c.log.Warn("inbound-transfer-credit consumer: kafka read failed — retrying until it recovers", zap.Error(err))
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			continue
		}
		consecutiveFailures = 0
		for {
			err := c.Handle(ctx, msg.Value)
			if err == nil {
				break
			}
			c.log.Warn("inbound-transfer-credit consumer: could not record the delivery — offset left uncommitted, retrying", zap.Error(err))
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
		}
		if err := reader.CommitMessages(ctx, msg); err != nil && ctx.Err() == nil {
			c.log.Warn("inbound-transfer-credit consumer: offset commit failed — the delivery may be seen again and will be deduplicated", zap.Error(err))
		}
	}
}

// Handle decodes and applies one delivery. Anything but a TRANSFER credit's confirmation or reversal is skipped.
func (c *InboundTransferCreditConsumer) Handle(ctx context.Context, raw []byte) error {
	var env envelopeWire
	if err := json.Unmarshal(raw, &env); err != nil {
		c.log.Error("inbound-transfer-credit consumer: undecodable event — dropped", zap.Error(err))
		return nil
	}
	eventType := first(env.Type, env.LegacyType)
	reversal := eventType == inboundSettlementReversedType || eventType == legacyInboundSettlementReversedType
	if !reversal && eventType != inboundSettlementConfirmedType && eventType != legacyInboundSettlementConfirmedType {
		return nil
	}
	var p inboundSettlementPayload
	decodeErr := json.Unmarshal(env.Data, &p)
	if decodeErr == nil && p.Classification != transferClassification {
		return nil // a customer receipt, financing, interest...: not a transfer's credit
	}
	payloadHash := env.PayloadHash
	if payloadHash == "" {
		sum := sha256.Sum256(env.Data)
		payloadHash = "sha256:" + hex.EncodeToString(sum[:])
	}
	msg := inbox.Message{
		EventID:        first(env.ID, env.LegacyID),
		EventType:      eventType,
		TenantID:       first(env.TenantID, env.LegacyTenant),
		PayloadHash:    payloadHash,
		Region:         env.Region,
		Classification: env.Classification,
	}
	if msg.EventID == "" || msg.TenantID == "" {
		c.log.Error("inbound-transfer-credit consumer: event lacks event_id/tenant — dropped, cannot be deduplicated",
			zap.String("event_id", msg.EventID), zap.String("tenant_id", msg.TenantID))
		return nil
	}
	for attempt := 1; attempt <= maxInProcessAttempts; attempt++ {
		res, err := c.proc.Process(ctx, msg, func(hctx context.Context, tx pgx.Tx, _ inbox.Receipt) (string, error) {
			if decodeErr != nil {
				return "", inbox.Poison(fmt.Errorf("undecodable payload: %w", decodeErr))
			}
			if reversal {
				return c.applyReversal(hctx, tx, msg, p)
			}
			return c.applyCredit(hctx, tx, msg, p)
		})
		switch {
		case err == nil:
			c.log.Info("inbound-transfer-credit consumer: delivery applied", zap.String("event_id", msg.EventID),
				zap.String("outcome", string(res.Outcome)), zap.String("result", res.ResultRef))
			return nil
		case res.FailureState == inbox.StateQuarantine:
			c.log.Error("inbound-transfer-credit consumer: event quarantined — needs an approved repair and replay",
				zap.String("event_id", msg.EventID), zap.Error(err))
			return nil
		case res.FailureState == inbox.StateFailed:
			c.log.Warn("inbound-transfer-credit consumer: attempt failed, retrying", zap.String("event_id", msg.EventID), zap.Int("attempt", res.Attempt), zap.Error(err))
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(c.retryDelay):
			}
		default:
			return err
		}
	}
	return fmt.Errorf("event %s still failing after %d attempts", msg.EventID, maxInProcessAttempts)
}

// applyCredit checks the confirmed credit is well formed and this tenant's, then keeps it. Anything malformed breaks
// Banking's contract and is quarantined with its evidence.
func (c *InboundTransferCreditConsumer) applyCredit(ctx context.Context, tx pgx.Tx, msg inbox.Message, p inboundSettlementPayload) (string, error) {
	if p.TenantID != msg.TenantID {
		return "", inbox.Poison(fmt.Errorf("settlement %s: payload tenant %q is not the event's tenant %q", p.SettlementID, p.TenantID, msg.TenantID))
	}
	amount, amountErr := exactAmount(p.Amount)
	switch {
	case strings.TrimSpace(p.SettlementID) == "" || strings.TrimSpace(p.BankAccountID) == "" || strings.TrimSpace(p.LegalEntityID) == "":
		return "", inbox.Poison(fmt.Errorf("settlement %q: settlement, account and legal entity are required", p.SettlementID))
	case p.Direction != "CREDIT":
		return "", inbox.Poison(fmt.Errorf("settlement %s: direction %q is not CREDIT", p.SettlementID, p.Direction))
	case amountErr != nil:
		return "", inbox.Poison(fmt.Errorf("settlement %s: %w", p.SettlementID, amountErr))
	case len(strings.TrimSpace(p.Currency)) != 3:
		return "", inbox.Poison(fmt.Errorf("settlement %s: currency %q", p.SettlementID, p.Currency))
	case !isCalendarDate(p.BookingDate):
		return "", inbox.Poison(fmt.Errorf("settlement %s: booking date %q is not YYYY-MM-DD", p.SettlementID, p.BookingDate))
	case p.BankValueDate != nil && !isCalendarDate(*p.BankValueDate):
		return "", inbox.Poison(fmt.Errorf("settlement %s: bank value date %q is not YYYY-MM-DD", p.SettlementID, *p.BankValueDate))
	}
	ref, err := c.writer.RecordInboundTransferCreditInTx(ctx, tx, domain.InboundTransferCredit{
		TenantID: p.TenantID, SettlementID: p.SettlementID, LegalEntityID: p.LegalEntityID, BankAccountID: p.BankAccountID,
		TransactionID: p.TransactionID, Amount: amount, CurrencyCode: strings.TrimSpace(p.Currency), BookingDate: p.BookingDate,
		BankValueDate: p.BankValueDate, CustomerReference: p.CustomerReference, SourceEventID: msg.EventID, SourcePayloadHash: msg.PayloadHash,
	})
	if errors.Is(err, domain.ErrInboundCreditMismatch) || errors.Is(err, domain.ErrLegEvidenceConflict) {
		return "", inbox.Poison(err)
	}
	return ref, err
}

func (c *InboundTransferCreditConsumer) applyReversal(ctx context.Context, tx pgx.Tx, msg inbox.Message, p inboundSettlementPayload) (string, error) {
	if p.TenantID != msg.TenantID {
		return "", inbox.Poison(fmt.Errorf("settlement %s: payload tenant %q is not the event's tenant %q", p.SettlementID, p.TenantID, msg.TenantID))
	}
	if strings.TrimSpace(p.SettlementID) == "" || strings.TrimSpace(p.ReversalID) == "" {
		return "", inbox.Poison(fmt.Errorf("reversal %q: settlement and reversal ids are required", p.ReversalID))
	}
	return c.writer.RecordInboundTransferCreditReversalInTx(ctx, tx, domain.InboundTransferCreditReversal{
		TenantID: p.TenantID, SettlementID: p.SettlementID, ReversalID: p.ReversalID, Reason: p.Reason, SourceEventID: msg.EventID,
	})
}

// exactAmount reads Banking's exact amount (a bare JSON number of the statement's own digits, or its text) without
// float64, and requires it positive.
func exactAmount(raw json.RawMessage) (string, error) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return "", errors.New("amount is missing")
	}
	if strings.HasPrefix(s, `"`) {
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", fmt.Errorf("amount: %w", err)
		}
	}
	r, err := domain.ParseAmount(s)
	if err != nil {
		return "", fmt.Errorf("amount %q: %w", s, err)
	}
	if r.Sign() <= 0 {
		return "", fmt.Errorf("amount %q is not positive", s)
	}
	return domain.CanonicalAmount(r), nil
}

func isCalendarDate(s string) bool {
	_, err := time.Parse(time.DateOnly, s)
	return err == nil
}
