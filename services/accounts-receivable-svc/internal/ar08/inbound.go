package ar08

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"zoiko.io/accounts-receivable-svc/internal/kit"
)

// Inbound is the AR-08 consumer of Banking.InboundSettlementConfirmed.v1 / Reversed.v1 (directive ZS-BNK05-CTO-001 D5).
//
// Banking confirms settlement and classifies the credit; AR-08 owns the receipt. This consumer:
//   - creates (or links, if the same bank transaction was already registered) the AR-08 receipt for a CONFIRMED customer
//     receipt, and nothing else: a transfer / financing / interest / refund / other credit is recorded and ignored;
//   - never assigns a customer it was not told about: an unidentified credit becomes a receipt with no customer plus a triage
//     record (Treasury triages, AR investigates);
//   - never posts to the GL. Posting happens when a receipt is applied, through the approved accounting contract; the accounting
//     treatment of unapplied / suspense cash is NOT decided here and needs Accounting sign-off;
//   - treats a reversal as a linked compensating fact: the receipt is blocked (it is never deleted), and a reversal of cash that
//     was already applied raises a control exception for a human to unapply, rather than unwinding postings silently.
//
// Delivery is at-least-once, so every event is deduplicated by (tenant, event id) in the same transaction as its effect, and a
// settlement is unique by id, by business key and by bank transaction.
type Inbound struct{ deps kit.Deps }

func NewInbound(deps kit.Deps) *Inbound { return &Inbound{deps: deps} }

// Banking event types (canonical CloudEvents type, and the legacy type the envelope also carries).
const (
	EventSettlementConfirmed       = "com.zoikosuite.banking.inbound-settlement.confirmed"
	EventSettlementConfirmedLegacy = "banking.inbound-settlement.confirmed"
	EventSettlementReversed        = "com.zoikosuite.banking.inbound-settlement.reversed"
	EventSettlementReversedLegacy  = "banking.inbound-settlement.reversed"

	// InboundActor is the principal stamped on what the consumer writes: there is no human to attribute a Banking fact to.
	InboundActor = "system:banking-inbound-settlement"
)

// Outcome labels (also written to the inbox row, so an operator can see what happened to every event).
const (
	OutReceipted       = "RECEIPTED"        // a new receipt was created
	OutLinked          = "LINKED"           // the bank transaction already had a receipt; it was linked, no second receipt
	OutNotARCash       = "NOT_AR_CASH"      // Banking classified it as not customer cash: recorded, no receipt
	OutDuplicate       = "DUPLICATE"        // this event id was already processed
	OutNoop            = "NOOP"             // this settlement was already known (a different event id for the same fact)
	OutConflict        = "CONFLICT"         // another settlement already owns this business key / bank transaction: nothing created
	OutReversed        = "REVERSED"         // the receipt was blocked
	OutReversedApplied = "REVERSED_APPLIED" // the receipt was blocked AND had been applied: control exception raised
	OutReversalFirst   = "REVERSAL_FIRST"   // the reversal arrived before the confirmation
	OutReversedBefore  = "REVERSED_BEFORE_CONFIRMATION"
	OutIgnoredType     = "IGNORED_TYPE"
	OutMalformed       = "MALFORMED"
)

// ErrMalformedInbound marks a message no redelivery can fix.
var ErrMalformedInbound = errors.New("malformed inbound settlement event")

type wireEnvelope struct {
	ID            string          `json:"id"`
	LegacyID      string          `json:"event_id"`
	Type          string          `json:"type"`
	LegacyType    string          `json:"event_type"`
	TenantID      string          `json:"tenantid"`
	LegacyTenant  string          `json:"tenant_id"`
	LegalEntityID string          `json:"legalentityid"`
	LegacyLegal   string          `json:"legal_entity_id"`
	CorrelationID string          `json:"correlationid"`
	LegacyCorr    string          `json:"correlation_id"`
	Data          json.RawMessage `json:"data"`
	LegacyPayload json.RawMessage `json:"payload"`
}

func first(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

type confirmedData struct {
	SettlementID      string     `json:"settlement_id"`
	SettlementKey     string     `json:"settlement_key"`
	TenantID          string     `json:"tenant_id"`
	LegalEntityID     string     `json:"legal_entity_id"`
	TransactionID     string     `json:"transaction_id"`
	Direction         string     `json:"direction"`
	Amount            kit.Amount `json:"amount"`
	Currency          string     `json:"currency"`
	ValueDate         string     `json:"value_date"`
	Classification    string     `json:"classification"`
	Identified        bool       `json:"identified"`
	CustomerReference string     `json:"customer_reference"`
}

type reversedData struct {
	ReversalID     string     `json:"reversal_id"`
	SettlementID   string     `json:"settlement_id"`
	SettlementKey  string     `json:"settlement_key"`
	TenantID       string     `json:"tenant_id"`
	LegalEntityID  string     `json:"legal_entity_id"`
	TransactionID  string     `json:"transaction_id"`
	Amount         kit.Amount `json:"amount"`
	Currency       string     `json:"currency"`
	Classification string     `json:"classification"`
	Reason         string     `json:"reason"`
	ReversedAt     time.Time  `json:"reversed_at"`
}

var knownClassifications = map[string]bool{"CUSTOMER_RECEIPT": true, "TRANSFER": true, "FINANCING": true, "INTEREST": true, "REFUND": true, "OTHER": true}

func malformed(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrMalformedInbound, fmt.Sprintf(format, a...))
}

func validCommon(tenantEnv, tenant, entity, settlementID, key, txn, currency string, amount kit.Amount, class string) error {
	for f, v := range map[string]string{"tenant_id": tenant, "legal_entity_id": entity, "settlement_id": settlementID, "transaction_id": txn} {
		if _, err := uuid.Parse(v); err != nil {
			return malformed("%s is not a UUID", f)
		}
	}
	switch {
	case !strings.EqualFold(tenantEnv, tenant):
		return malformed("the event data names a different tenant than its envelope")
	case strings.TrimSpace(key) == "":
		return malformed("settlement_key is empty")
	case !currencyRE.MatchString(currency):
		return malformed("currency is not a three-letter code")
	case !amount.IsPositive():
		return malformed("amount is not positive: an inbound settlement is a credit")
	case !amount.FitsCurrency(currency):
		return malformed("amount does not fit the currency")
	case !knownClassifications[class]:
		return malformed("unknown classification %q", class)
	}
	return nil
}

// Handle processes one Kafka message value. A non-nil error is TRANSIENT (retry); every other result is final and returned as
// the outcome label. ErrMalformedInbound is returned wrapped with OutMalformed so the caller can dead-letter it.
func (h *Inbound) Handle(ctx context.Context, value []byte) (string, error) {
	var w wireEnvelope
	if err := json.Unmarshal(value, &w); err != nil {
		return OutMalformed, malformed("not JSON: %v", err)
	}
	typ := first(w.Type, w.LegacyType)
	var confirmed bool
	switch typ {
	case EventSettlementConfirmed, EventSettlementConfirmedLegacy:
		confirmed = true
	case EventSettlementReversed, EventSettlementReversedLegacy:
	default:
		return OutIgnoredType, nil // another service's event on a shared topic
	}
	eventID, tenantEnv := first(w.ID, w.LegacyID), first(w.TenantID, w.LegacyTenant)
	if eventID == "" {
		return OutMalformed, malformed("event id is empty: the event cannot be deduplicated")
	}
	if _, err := uuid.Parse(tenantEnv); err != nil {
		return OutMalformed, malformed("envelope tenant is not a UUID")
	}
	data := w.Data
	if len(data) == 0 {
		data = w.LegacyPayload
	}
	corr := first(w.CorrelationID, w.LegacyCorr)
	if corr == "" {
		corr = "inbound-settlement-" + eventID
	}
	if confirmed {
		var d confirmedData
		if err := json.Unmarshal(data, &d); err != nil {
			return OutMalformed, malformed("confirmed data: %v", err)
		}
		if err := validCommon(tenantEnv, d.TenantID, d.LegalEntityID, d.SettlementID, d.SettlementKey, d.TransactionID, d.Currency, d.Amount, d.Classification); err != nil {
			return OutMalformed, err
		}
		if d.Direction != "CREDIT" {
			return OutMalformed, malformed("direction is %q, not CREDIT", d.Direction)
		}
		out, err := h.confirm(ctx, eventID, typ, corr, d)
		return out, err
	}
	var d reversedData
	if err := json.Unmarshal(data, &d); err != nil {
		return OutMalformed, malformed("reversed data: %v", err)
	}
	if err := validCommon(tenantEnv, d.TenantID, d.LegalEntityID, d.SettlementID, d.SettlementKey, d.TransactionID, d.Currency, d.Amount, d.Classification); err != nil {
		return OutMalformed, err
	}
	if _, err := uuid.Parse(d.ReversalID); err != nil {
		return OutMalformed, malformed("reversal_id is not a UUID")
	}
	return h.reverse(ctx, eventID, typ, corr, d)
}

type settlementRow struct {
	State       string
	ReceiptID   string
	LegalEntity string
}

func lockSettlement(ctx context.Context, tx pgx.Tx, tenant, settlementID string) (*settlementRow, error) {
	var s settlementRow
	err := tx.QueryRow(ctx, `SELECT state, COALESCE(receipt_id::text,''), legal_entity_id::text FROM ar08_inbound_settlements
		WHERE tenant_id = $1 AND settlement_id = $2 FOR UPDATE`, tenant, settlementID).Scan(&s.State, &s.ReceiptID, &s.LegalEntity)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &s, err
}

// claimEvent inserts the inbox row; false means this event id was already processed.
func claimEvent(ctx context.Context, tx pgx.Tx, tenant, eventID, typ, settlementID string) (bool, error) {
	tag, err := tx.Exec(ctx, `INSERT INTO ar08_inbound_inbox (tenant_id, event_id, event_type, settlement_id) VALUES ($1,$2,$3,$4)
		ON CONFLICT (tenant_id, event_id) DO NOTHING`, tenant, eventID, typ, settlementID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func finishEvent(ctx context.Context, tx pgx.Tx, tenant, eventID, outcome string) error {
	_, err := tx.Exec(ctx, `UPDATE ar08_inbound_inbox SET outcome = $3 WHERE tenant_id = $1 AND event_id = $2`, tenant, eventID, outcome)
	return err
}

func lockReceiptByBankTxn(ctx context.Context, tx pgx.Tx, tenant, bankTxnID string) (*Receipt, error) {
	r, err := scanReceipt(tx.QueryRow(ctx, `SELECT `+receiptCols+` FROM ar08_receipts WHERE tenant_id = $1 AND bank_transaction_id = $2 FOR UPDATE`, tenant, bankTxnID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if r != nil {
		r.TenantID = tenant
	}
	return r, err
}

// keyOwnedElsewhere reports another settlement already holding this business key or bank transaction.
func keyOwnedElsewhere(ctx context.Context, tx pgx.Tx, tenant, settlementID, key, bankTxnID string) (string, error) {
	var other string
	err := tx.QueryRow(ctx, `SELECT settlement_id::text FROM ar08_inbound_settlements
		WHERE tenant_id = $1 AND settlement_id <> $2 AND (settlement_key = $3 OR bank_transaction_id = $4) LIMIT 1`, tenant, settlementID, key, bankTxnID).Scan(&other)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return other, err
}

func blockReceipt(ctx context.Context, tx pgx.Tx, tenant, receiptID, exception string, now time.Time) error {
	_, err := tx.Exec(ctx, `UPDATE ar08_receipts SET blocked = TRUE,
			control_exception = LEFT(CASE WHEN COALESCE(control_exception,'') = '' THEN $3 ELSE control_exception || '; ' || $3 END, 500),
			version = version + 1, updated_at = $4
		WHERE tenant_id = $1 AND receipt_id = $2`, tenant, receiptID, exception, now)
	return err
}

func (h *Inbound) confirm(ctx context.Context, eventID, typ, corr string, d confirmedData) (string, error) {
	tenant, settlementID := strings.ToLower(d.TenantID), strings.ToLower(d.SettlementID)
	txnID := strings.ToLower(d.TransactionID)
	now := h.deps.Now()
	outcome := ""
	err := h.deps.DB.WithTx(ctx, tenant, func(tx pgx.Tx) error {
		fresh, err := claimEvent(ctx, tx, tenant, eventID, typ, settlementID)
		if err != nil {
			return err
		}
		if !fresh {
			outcome = OutDuplicate
			return nil
		}
		c := kit.Caller{TenantID: tenant, PrincipalID: InboundActor, CorrelationID: corr, CausationID: eventID, LegalEntityID: strings.ToLower(d.LegalEntityID)}
		row, err := lockSettlement(ctx, tx, tenant, settlementID)
		if err != nil {
			return err
		}
		if row != nil {
			// The same Banking fact under another event id, or its reversal that overtook it.
			if row.State == "REVERSAL_FIRST" {
				if _, err := tx.Exec(ctx, `UPDATE ar08_inbound_settlements SET state = 'REVERSED', value_date = NULLIF($3,'')::date, identified = $4,
						customer_reference = $5, updated_at = $6 WHERE tenant_id = $1 AND settlement_id = $2`,
					tenant, settlementID, d.ValueDate, d.Identified, d.CustomerReference, now); err != nil {
					return err
				}
				outcome = OutReversedBefore
			} else {
				outcome = OutNoop
			}
			return finishEvent(ctx, tx, tenant, eventID, outcome)
		}
		if other, err := keyOwnedElsewhere(ctx, tx, tenant, settlementID, d.SettlementKey, txnID); err != nil {
			return err
		} else if other != "" {
			// Banking promises one live settlement per business key; two would mean cash counted twice. Create nothing.
			h.deps.Log.Error("inbound settlement conflicts with an existing one; no receipt created",
				zap.String("settlement_id", settlementID), zap.String("owner_settlement_id", other), zap.String("event_id", eventID))
			outcome = OutConflict
			return finishEvent(ctx, tx, tenant, eventID, outcome)
		}

		state, receiptID, linked := "NOT_AR_CASH", "", false
		if d.Classification == "CUSTOMER_RECEIPT" {
			state = "RECEIPTED"
			customer := ""
			if d.Identified {
				if _, perr := uuid.Parse(d.CustomerReference); perr == nil {
					customer = strings.ToLower(d.CustomerReference)
				}
				// A reference that is not a party id is not an identification AR can use: never guess a customer.
			}
			rc, err := lockReceiptByBankTxn(ctx, tx, tenant, txnID)
			if err != nil {
				return err
			}
			if rc != nil {
				linked, receiptID = true, rc.ReceiptID
				if rc.Amount != d.Amount || !strings.EqualFold(rc.Currency, d.Currency) || !strings.EqualFold(rc.LegalEntityID, d.LegalEntityID) {
					if err := blockReceipt(ctx, tx, tenant, rc.ReceiptID, "SETTLEMENT_MISMATCH: Banking's confirmed settlement differs from this receipt's amount, currency or legal entity", now); err != nil {
						return err
					}
				}
			} else {
				receiptID = newID()
				ref := clip("BANK_SETTLEMENT:"+settlementID, 255)
				if _, err := tx.Exec(ctx, `INSERT INTO ar08_receipts (receipt_id, tenant_id, legal_entity_id, bank_transaction_id, settlement_ref, customer_party_id, currency,
						amount, applied_amount, unapplied_amount, difference_amount, value_date, payer_text, remittance_text, related_party, state, registered_by, created_at, updated_at)
					VALUES ($1,$2,$3,$4,$5,NULLIF($6,'')::uuid,$7,$8,0,$8,0,$9::date,'','',FALSE,'UNAPPLIED',$10,$11,$11)`,
					receiptID, tenant, strings.ToLower(d.LegalEntityID), txnID, ref, customer, d.Currency, d.Amount, d.ValueDate, InboundActor, now); err != nil {
					return err
				}
				if err := audit(ctx, tx, c, AggregateReceipt, receiptID, "registerFromInboundSettlement", "", "", nil,
					map[string]any{"receipt_id": receiptID, "amount": d.Amount, "currency": d.Currency, "customer_party_id": customer},
					map[string]any{"settlement_id": settlementID, "settlement_key": d.SettlementKey, "settlement_owner": "BANKING", "event_id": eventID}); err != nil {
					return err
				}
			}
			existingCustomerSet := false
			if linked {
				existingCustomerSet = rc.CustomerPartyID != ""
			} else {
				existingCustomerSet = customer != ""
			}
			if !existingCustomerSet {
				// Unidentified cash: triaged by Treasury, investigated by AR. It is never given a fictitious customer.
				if _, err := tx.Exec(ctx, `INSERT INTO ar08_unidentified_cash (tenant_id, receipt_id, legal_entity_id, settlement_id, opened_at, updated_at)
					VALUES ($1,$2,$3,$4,$5,$5) ON CONFLICT (tenant_id, receipt_id) DO NOTHING`, tenant, receiptID, strings.ToLower(d.LegalEntityID), settlementID, now); err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO ar08_inbound_settlements (tenant_id, settlement_id, legal_entity_id, settlement_key, bank_transaction_id, classification,
				amount, currency, value_date, identified, customer_reference, state, receipt_id, first_event_id, created_at, updated_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,NULLIF($9,'')::date,$10,$11,$12,NULLIF($13,'')::uuid,$14,$15,$15)`,
			tenant, settlementID, strings.ToLower(d.LegalEntityID), d.SettlementKey, txnID, d.Classification, d.Amount, d.Currency, d.ValueDate,
			d.Identified, clip(d.CustomerReference, 255), state, receiptID, eventID, now); err != nil {
			return err
		}
		switch {
		case state == "NOT_AR_CASH":
			outcome = OutNotARCash
		case linked:
			outcome = OutLinked
		default:
			outcome = OutReceipted
		}
		return finishEvent(ctx, tx, tenant, eventID, outcome)
	})
	if err != nil {
		return "", err
	}
	return outcome, nil
}

func (h *Inbound) reverse(ctx context.Context, eventID, typ, corr string, d reversedData) (string, error) {
	tenant, settlementID := strings.ToLower(d.TenantID), strings.ToLower(d.SettlementID)
	now := h.deps.Now()
	outcome := ""
	err := h.deps.DB.WithTx(ctx, tenant, func(tx pgx.Tx) error {
		fresh, err := claimEvent(ctx, tx, tenant, eventID, typ, settlementID)
		if err != nil {
			return err
		}
		if !fresh {
			outcome = OutDuplicate
			return nil
		}
		c := kit.Caller{TenantID: tenant, PrincipalID: InboundActor, CorrelationID: corr, CausationID: eventID, LegalEntityID: strings.ToLower(d.LegalEntityID)}
		row, err := lockSettlement(ctx, tx, tenant, settlementID)
		if err != nil {
			return err
		}
		reason := clip(d.Reason, 400)
		if row == nil {
			// Out of order: remember the reversal so the confirmation, when it arrives, creates no receipt.
			if other, err := keyOwnedElsewhere(ctx, tx, tenant, settlementID, d.SettlementKey, strings.ToLower(d.TransactionID)); err != nil {
				return err
			} else if other != "" {
				outcome = OutConflict
				return finishEvent(ctx, tx, tenant, eventID, outcome)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO ar08_inbound_settlements (tenant_id, settlement_id, legal_entity_id, settlement_key, bank_transaction_id, classification,
					amount, currency, state, reversal_id, reversal_reason, reversed_at, first_event_id, created_at, updated_at)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'REVERSAL_FIRST',$9,$10,$11,$12,$13,$13)`,
				tenant, settlementID, strings.ToLower(d.LegalEntityID), d.SettlementKey, strings.ToLower(d.TransactionID), d.Classification, d.Amount, d.Currency,
				d.ReversalID, reason, nullTime(d.ReversedAt), eventID, now); err != nil {
				return err
			}
			outcome = OutReversalFirst
			return finishEvent(ctx, tx, tenant, eventID, outcome)
		}
		if row.State == "REVERSED" || row.State == "REVERSAL_FIRST" {
			outcome = OutNoop
			return finishEvent(ctx, tx, tenant, eventID, outcome)
		}
		outcome = OutReversed
		if row.State == "RECEIPTED" {
			rc, err := getReceipt(ctx, tx, tenant, row.ReceiptID, true)
			if err != nil {
				return err
			}
			exception := "SETTLEMENT_REVERSED: Banking reversed the settlement (" + reason + ")"
			if rc.AppliedAmount.IsPositive() || rc.State != RcptUnapplied {
				// Cash already applied to invoices: AR cannot silently unwind it. A person with unapply authority must.
				exception = "APPLIED_RECEIPT_REVERSED: Banking reversed the settlement after the receipt was applied; unapply required (" + reason + ")"
				outcome = OutReversedApplied
			}
			if err := blockReceipt(ctx, tx, tenant, rc.ReceiptID, exception, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE ar08_unidentified_cash SET status = 'REVERSED', updated_at = $3 WHERE tenant_id = $1 AND receipt_id = $2 AND status IN ('OPEN','INVESTIGATING')`,
				tenant, rc.ReceiptID, now); err != nil {
				return err
			}
			if err := audit(ctx, tx, c, AggregateReceipt, rc.ReceiptID, "blockForReversedSettlement", "SETTLEMENT_REVERSED", d.ReversalID,
				map[string]any{"blocked": rc.Blocked, "state": rc.State}, map[string]any{"blocked": true, "outcome": outcome},
				map[string]any{"settlement_id": settlementID, "reversal_id": d.ReversalID, "event_id": eventID}); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE ar08_inbound_settlements SET state = 'REVERSED', reversal_id = $3, reversal_reason = $4, reversed_at = $5, updated_at = $6
			WHERE tenant_id = $1 AND settlement_id = $2`, tenant, settlementID, d.ReversalID, reason, nullTime(d.ReversedAt), now); err != nil {
			return err
		}
		return finishEvent(ctx, tx, tenant, eventID, outcome)
	})
	if err != nil {
		return "", err
	}
	return outcome, nil
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}
