package events

// PaymentStatusConsumer is tracker TR-05 (treasury A23): a treasury
// transfer is COMPLETED only when payment-status-svc (BNK-07) reports its
// payment SETTLED, and RETURNED when BNK-07 reports it rejected, returned or
// cancelled. ZS-SVC-E-001 §2 invariant 18: "Payment initiation does not
// equal payment settlement"; §8: Settled is "authoritative rail/provider/
// bank evidence satisfies configured finality definition"; the BNK-09 state
// model: "Submitted/Pending → Settled / Rejected / Returned / Cancelled".
//
// Producer: payment-status-svc, topic KAFKA_EVENTS_TOPIC there (default
// zoiko.payment-status.events). Every payment-execution-state event
// carries the payment's whole PaymentExecutionState as its data
// (PascalCase, no json tags there). The consumer acts on that state, not
// on the event type, so a late or redelivered event cannot move a transfer
// backwards. A transfer's payment is found by SourceReference, which
// treasury sets when it prepares the BNK-06 attempt:
// "treasury-transfer:<transfer_id>", with ":<generation>" for a
// resubmission's payment (TR-06; domain.TransferSourceReference).
//
// Same inbox pattern as BankStatementConsumer: one inbox transaction per
// delivery, so the effect is exactly once.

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

// PaymentStatusConsumerName is the stable inbox consumer name.
const PaymentStatusConsumerName = "treasury-svc.payment-execution-state"

// treasuryTransferSourcePrefix is the SourceReference prefix treasury gives
// its BNK-06 attempts.
const treasuryTransferSourcePrefix = "treasury-transfer:"

const paymentExecutionStateTypePrefix = "com.zoikosuite.banking.payment-execution-state."

// legacyPaymentStatusTypes are payment-status-svc's pre-standard event
// types for the same events (domain.EventPayment* there).
var legacyPaymentStatusTypes = map[string]bool{
	"PAYMENT_SETTLED": true, "PAYMENT_REJECTED": true, "PAYMENT_RETURNED": true, "PAYMENT_CANCELLED": true,
	"PAYMENT_STATUS_CONFLICT_RESOLVED": true, "PAYMENT_ACCEPTED": true, "PAYMENT_PENDING": true,
	"PAYMENT_SUBMITTED": true, "PAYMENT_PENDING_UNKNOWN": true, "PAYMENT_STATUS_CONFLICT_RAISED": true,
	"PAYMENT_EXECUTION_STATE_RECORDED": true, "PAYMENT_STATUS_UPDATED": true,
}

// PaymentFinalityWriter applies BNK-07's report inside the inbox transaction.
type PaymentFinalityWriter interface {
	ApplyPaymentFinalityInTx(ctx context.Context, tx pgx.Tx, tenantID string, f domain.PaymentFinality) (string, error)
}

// paymentExecutionState mirrors the fields of payment-status-svc's
// domain.PaymentExecutionState this consumer reads.
type paymentExecutionState struct {
	PaymentID       string    `json:"PaymentID"`
	TenantID        *string   `json:"TenantID"`
	SourceReference string    `json:"SourceReference"`
	Status          string    `json:"Status"`
	FinalitySource  string    `json:"FinalitySource"`
	HasOpenConflict bool      `json:"HasOpenConflict"`
	UpdatedAt       time.Time `json:"UpdatedAt"`

	// TR-05c3: the statement line's settlement evidence (payment-status-svc TR-05c2, schema 1.1.0); absent unless a
	// statement line settled or confirmed the payment. The value date is the bank's, absent when it gave none.
	SettlementBookingDate       *string `json:"SettlementBookingDate"`
	SettlementValueDate         *string `json:"SettlementValueDate"`
	SettlementEvidenceReference *string `json:"SettlementEvidenceReference"`
}

type PaymentStatusConsumer struct {
	log        *zap.Logger
	writer     PaymentFinalityWriter
	proc       Processor
	retryDelay time.Duration
}

func NewPaymentStatusConsumer(log *zap.Logger, writer PaymentFinalityWriter, proc Processor) *PaymentStatusConsumer {
	return &PaymentStatusConsumer{log: log, writer: writer, proc: proc, retryDelay: time.Second}
}

// SetRetryDelay sets the pause between in-process attempts of one delivery.
func (c *PaymentStatusConsumer) SetRetryDelay(d time.Duration) { c.retryDelay = d }

// Run consumes until ctx is cancelled; a missing broker never stops the
// service (same posture as BankStatementConsumer.Run).
func (c *PaymentStatusConsumer) Run(ctx context.Context, reader *kafka.Reader) {
	defer func() {
		if err := reader.Close(); err != nil {
			c.log.Warn("payment-status consumer: kafka reader close failed", zap.Error(err))
		}
	}()
	c.log.Info("payment-status consumer started",
		zap.Strings("brokers", reader.Config().Brokers),
		zap.String("topic", reader.Config().Topic),
		zap.String("group_id", reader.Config().GroupID))

	consecutiveFailures := 0
	for {
		msg, err := reader.FetchMessage(ctx)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, io.EOF) {
				c.log.Info("payment-status consumer stopped")
				return
			}
			consecutiveFailures++
			if consecutiveFailures == 1 {
				c.log.Warn("payment-status consumer: kafka read failed — retrying until it recovers", zap.Error(err))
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
			c.log.Warn("payment-status consumer: could not record the delivery — offset left uncommitted, retrying", zap.Error(err))
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
		}
		if err := reader.CommitMessages(ctx, msg); err != nil && ctx.Err() == nil {
			c.log.Warn("payment-status consumer: offset commit failed — the delivery may be seen again and will be deduplicated", zap.Error(err))
		}
	}
}

// Handle decodes and applies one delivery. Events that are not a payment
// execution state, or whose payment is not a treasury transfer's, are
// ignored without an inbox receipt.
func (c *PaymentStatusConsumer) Handle(ctx context.Context, raw []byte) error {
	var env envelopeWire
	if err := json.Unmarshal(raw, &env); err != nil {
		c.log.Error("payment-status consumer: undecodable event — dropped", zap.Error(err))
		return nil
	}
	eventType := first(env.Type, env.LegacyType)
	if !strings.HasPrefix(eventType, paymentExecutionStateTypePrefix) && !legacyPaymentStatusTypes[eventType] {
		return nil
	}
	var state paymentExecutionState
	decodeErr := json.Unmarshal(env.Data, &state)
	if decodeErr == nil && !strings.HasPrefix(state.SourceReference, treasuryTransferSourcePrefix) {
		return nil // another domain's payment (AP, AR, payroll)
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
		c.log.Error("payment-status consumer: event lacks event_id/tenant — dropped, cannot be deduplicated",
			zap.String("event_id", msg.EventID), zap.String("tenant_id", msg.TenantID))
		return nil
	}

	for attempt := 1; attempt <= maxInProcessAttempts; attempt++ {
		res, err := c.proc.Process(ctx, msg, func(hctx context.Context, tx pgx.Tx, _ inbox.Receipt) (string, error) {
			if decodeErr != nil {
				return "", inbox.Poison(fmt.Errorf("undecodable payload: %w", decodeErr))
			}
			return c.apply(hctx, tx, msg, state)
		})
		switch {
		case err == nil:
			c.log.Info("payment-status consumer: delivery applied", zap.String("event_id", msg.EventID),
				zap.String("outcome", string(res.Outcome)), zap.String("result", res.ResultRef))
			return nil
		case res.FailureState == inbox.StateQuarantine:
			c.log.Error("payment-status consumer: event quarantined — needs an approved repair and replay",
				zap.String("event_id", msg.EventID), zap.Error(err))
			return nil
		case res.FailureState == inbox.StateFailed:
			c.log.Warn("payment-status consumer: attempt failed, retrying", zap.String("event_id", msg.EventID), zap.Int("attempt", res.Attempt), zap.Error(err))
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

// apply checks the report is this tenant's and about a transfer, then hands
// it to the store. A report treasury cannot act on safely — another
// tenant's, an unknown transfer, a settled transfer reversed, a payment on
// a transfer not recorded as sent — is quarantined with its evidence.
func (c *PaymentStatusConsumer) apply(ctx context.Context, tx pgx.Tx, msg inbox.Message, st paymentExecutionState) (string, error) {
	envelopeTenant := msg.TenantID
	if st.TenantID == nil || *st.TenantID != envelopeTenant {
		return "", inbox.Poison(fmt.Errorf("payment %s: payload tenant is not the event's tenant %q", st.PaymentID, envelopeTenant))
	}
	// TR-06: "treasury-transfer:<id>" or, for a resubmission's payment,
	// "treasury-transfer:<id>:<generation>".
	transferID, generation, ok := domain.ParseTransferSourceReference(st.SourceReference)
	if !ok || st.PaymentID == "" {
		return "", inbox.Poison(fmt.Errorf("payment execution state without a payment id or transfer reference (%q)", st.SourceReference))
	}
	if st.Status == domain.PaymentSettled && st.UpdatedAt.IsZero() {
		// Settlement evidence must say when: a settled_at of year 1 would
		// be recorded as fact.
		return "", inbox.Poison(fmt.Errorf("payment %s reported SETTLED without a time", st.PaymentID))
	}
	ref, err := c.writer.ApplyPaymentFinalityInTx(ctx, tx, envelopeTenant, domain.PaymentFinality{
		TransferID: transferID, Generation: generation, PaymentID: st.PaymentID, Status: st.Status, HasOpenConflict: st.HasOpenConflict,
		FinalitySource: st.FinalitySource, ObservedAt: st.UpdatedAt, SourceEventID: msg.EventID, SourcePayloadHash: msg.PayloadHash,
		SettlementBookingDate: st.SettlementBookingDate, SettlementValueDate: st.SettlementValueDate,
		SettlementEvidenceReference: st.SettlementEvidenceReference,
	})
	switch {
	case errors.Is(err, domain.ErrTransferNotFound),
		errors.Is(err, domain.ErrSettledTransferReversed),
		errors.Is(err, domain.ErrReturnedPaymentSettled),
		errors.Is(err, domain.ErrInvalidTransferTransition),
		errors.Is(err, domain.ErrLegEvidenceConflict):
		return "", inbox.Poison(fmt.Errorf("transfer %s: %w", transferID, err))
	case err != nil:
		return "", err
	}
	return ref, nil
}
