package domain

import (
	"errors"
	"fmt"
	"sort"
	"time"
)

// LEG-03 Shareholder / Ownership Register.
//
// The ledger of share transactions is the only source of truth. Holder positions, issued capital and the cap
// table are always derived from it with ReplayLedger and never stored, so they cannot drift from it. A
// correction is a reversal transaction that supersedes the original; nothing is edited in place.

var (
	ErrShareClassNotFound  = errors.New("share class not found")
	ErrShareClassExists    = errors.New("a share class with this code already exists for the legal entity")
	ErrShareClassClosed    = errors.New("share class is closed")
	ErrShareTxnNotFound    = errors.New("share transaction not found")
	ErrShareTxnWrongStatus = errors.New("share transaction is not in a status that allows this step")
	ErrShareTxnReversed    = errors.New("share transaction has already been reversed")
	ErrSnapshotNotFound    = errors.New("ownership snapshot not found")
	// ErrShareRegisterInvariant wraps every refusal that protects the register: a negative holder position, an
	// issue past the authorised capital, or a reversal that would leave later transactions unsupported.
	ErrShareRegisterInvariant = errors.New("share register invariant violated")
	// ErrShareRegisterUnreconciled means issued capital and the sum of holder positions disagree, so a snapshot
	// cannot be certified.
	ErrShareRegisterUnreconciled = errors.New("register does not reconcile: issued capital differs from the sum of holder positions")
)

type ShareTxnType string

const (
	ShareTxnIssue    ShareTxnType = "ISSUE"
	ShareTxnTransfer ShareTxnType = "TRANSFER"
	ShareTxnCancel   ShareTxnType = "CANCEL"
)

func (t ShareTxnType) Valid() bool {
	return t == ShareTxnIssue || t == ShareTxnTransfer || t == ShareTxnCancel
}

type ShareTxnStatus string

const (
	ShareTxnProposed   ShareTxnStatus = "PROPOSED"
	ShareTxnApproved   ShareTxnStatus = "APPROVED"
	ShareTxnEffective  ShareTxnStatus = "EFFECTIVE"
	ShareTxnRegistered ShareTxnStatus = "REGISTERED"
	// ShareTxnSuperseded marks an original transaction once its reversal has taken effect.
	ShareTxnSuperseded ShareTxnStatus = "SUPERSEDED"
)

type ShareClass struct {
	ShareClassID       string    `json:"share_class_id"`
	TenantID           string    `json:"tenant_id"`
	LegalEntityID      string    `json:"legal_entity_id"`
	ClassCode          string    `json:"class_code"`
	Name               string    `json:"name"`
	NominalValue       string    `json:"nominal_value"`
	Currency           string    `json:"currency,omitempty"`
	AuthorizedQuantity int64     `json:"authorized_quantity"`
	VotingRights       bool      `json:"voting_rights"`
	Status             string    `json:"status"`
	CreatedBy          string    `json:"created_by"`
	CreatedAt          time.Time `json:"created_at"`
}

type CreateShareClassRequest struct {
	LegalEntityID      string `json:"legal_entity_id"`
	ClassCode          string `json:"class_code"`
	Name               string `json:"name"`
	NominalValue       string `json:"nominal_value,omitempty"`
	Currency           string `json:"currency,omitempty"`
	AuthorizedQuantity int64  `json:"authorized_quantity"`
	VotingRights       *bool  `json:"voting_rights,omitempty"`
}

type ShareTransaction struct {
	TxnID            string         `json:"txn_id"`
	TenantID         string         `json:"tenant_id"`
	LegalEntityID    string         `json:"legal_entity_id"`
	ShareClassID     string         `json:"share_class_id"`
	TxnType          ShareTxnType   `json:"txn_type"`
	Quantity         int64          `json:"quantity"`
	FromHolderID     string         `json:"from_holder_id,omitempty"`
	ToHolderID       string         `json:"to_holder_id,omitempty"`
	EffectiveDate    string         `json:"effective_date"`
	Status           ShareTxnStatus `json:"status"`
	ResolutionID     string         `json:"resolution_id,omitempty"`
	ConsiderationRef string         `json:"consideration_ref,omitempty"`
	InstrumentRef    string         `json:"instrument_ref,omitempty"`
	ReversesTxnID    string         `json:"reverses_txn_id,omitempty"`
	ReversalReason   string         `json:"reversal_reason,omitempty"`
	RegisterRef      string         `json:"register_ref,omitempty"`
	CreatedBy        string         `json:"created_by"`
	ApprovedBy       string         `json:"approved_by,omitempty"`
	ApprovedAt       *time.Time     `json:"approved_at,omitempty"`
	EffectedBy       string         `json:"effected_by,omitempty"`
	EffectedAt       *time.Time     `json:"effected_at,omitempty"`
	RegisteredBy     string         `json:"registered_by,omitempty"`
	RegisteredAt     *time.Time     `json:"registered_at,omitempty"`
	CreatedAt        time.Time      `json:"created_at"`
	UpdatedAt        time.Time      `json:"updated_at"`
	// RowVersion counts the changes the transaction has been through; send it back as expected_version.
	RowVersion int64 `json:"row_version"`
}

type ProposeShareTransactionRequest struct {
	LegalEntityID    string       `json:"legal_entity_id"`
	ShareClassID     string       `json:"share_class_id"`
	TxnType          ShareTxnType `json:"txn_type"`
	Quantity         int64        `json:"quantity"`
	FromHolderID     string       `json:"from_holder_id,omitempty"`
	ToHolderID       string       `json:"to_holder_id,omitempty"`
	EffectiveDate    string       `json:"effective_date"`
	ResolutionID     string       `json:"resolution_id,omitempty"`
	ConsiderationRef string       `json:"consideration_ref,omitempty"`
	InstrumentRef    string       `json:"instrument_ref,omitempty"`
}

type ReverseShareTransactionRequest struct {
	Reason string `json:"reason"`
}

type RegisterShareTransactionRequest struct {
	RegisterRef string `json:"register_ref"`
}

// Validate checks the shape of a proposal. Holder identity is carried as an opaque id: the organisation party
// service is not integrated, so it is not checked here.
func (r *ProposeShareTransactionRequest) Validate() error {
	if r.LegalEntityID == "" || r.ShareClassID == "" {
		return errors.New("legal_entity_id and share_class_id are required")
	}
	if !r.TxnType.Valid() {
		return errors.New("txn_type must be ISSUE, TRANSFER or CANCEL")
	}
	if r.Quantity <= 0 {
		return errors.New("quantity must be greater than zero")
	}
	if _, err := time.Parse("2006-01-02", r.EffectiveDate); err != nil {
		return errors.New("effective_date must be a date (YYYY-MM-DD)")
	}
	switch r.TxnType {
	case ShareTxnIssue:
		if r.ToHolderID == "" || r.FromHolderID != "" {
			return errors.New("an issue needs to_holder_id and no from_holder_id")
		}
		// An issue changes issued capital: it needs the board approval behind it.
		if r.ResolutionID == "" {
			return errors.New("an issue needs a resolution_id (a passed board or shareholder resolution)")
		}
	case ShareTxnTransfer:
		if r.FromHolderID == "" || r.ToHolderID == "" || r.FromHolderID == r.ToHolderID {
			return errors.New("a transfer needs different from_holder_id and to_holder_id")
		}
		if r.InstrumentRef == "" {
			return errors.New("a transfer needs an instrument_ref (the transfer instrument)")
		}
	case ShareTxnCancel:
		if r.FromHolderID == "" || r.ToHolderID != "" {
			return errors.New("a cancellation needs from_holder_id and no to_holder_id")
		}
		if r.ResolutionID == "" {
			return errors.New("a cancellation needs a resolution_id (a passed board or shareholder resolution)")
		}
	}
	return nil
}

// Counts reports whether a transaction currently affects positions: it has taken effect, it is not a
// reversal record, and it has not been superseded.
func (t ShareTransaction) Counts() bool {
	return t.ReversesTxnID == "" && (t.Status == ShareTxnEffective || t.Status == ShareTxnRegistered)
}

func sortLedger(txns []ShareTransaction) {
	sort.SliceStable(txns, func(i, j int) bool {
		if txns[i].EffectiveDate != txns[j].EffectiveDate {
			return txns[i].EffectiveDate < txns[j].EffectiveDate
		}
		return txns[i].CreatedAt.Before(txns[j].CreatedAt)
	})
}

// ReplayLedger applies the transactions in effective-date order and returns issued capital and each holder's
// position. It fails at the first point where a holder would go negative or issued capital would pass the
// authorised quantity, so the result is valid at every date, not only at the end.
func ReplayLedger(txns []ShareTransaction, authorized int64) (issued int64, positions map[string]int64, err error) {
	ordered := append([]ShareTransaction(nil), txns...)
	sortLedger(ordered)
	positions = map[string]int64{}
	for _, t := range ordered {
		switch t.TxnType {
		case ShareTxnIssue:
			positions[t.ToHolderID] += t.Quantity
			issued += t.Quantity
			if issued > authorized {
				return 0, nil, fmt.Errorf("%w: issued capital %d would exceed the authorised quantity %d on %s",
					ErrShareRegisterInvariant, issued, authorized, t.EffectiveDate)
			}
		case ShareTxnTransfer:
			positions[t.FromHolderID] -= t.Quantity
			positions[t.ToHolderID] += t.Quantity
			if positions[t.FromHolderID] < 0 {
				return 0, nil, negativeErr(t.FromHolderID, positions[t.FromHolderID], t.EffectiveDate)
			}
		case ShareTxnCancel:
			positions[t.FromHolderID] -= t.Quantity
			issued -= t.Quantity
			if positions[t.FromHolderID] < 0 {
				return 0, nil, negativeErr(t.FromHolderID, positions[t.FromHolderID], t.EffectiveDate)
			}
		}
	}
	for h, q := range positions {
		if q == 0 {
			delete(positions, h)
		}
	}
	return issued, positions, nil
}

func negativeErr(holder string, q int64, date string) error {
	return fmt.Errorf("%w: holder %s would hold %d shares on %s", ErrShareRegisterInvariant, holder, q, date)
}

// CheckLedgerWith validates the ledger as it would be after one change: candidate is added (a transaction taking
// effect) and the transaction named by removeID is taken out (a reversal taking effect). Either may be empty.
func CheckLedgerWith(counted []ShareTransaction, candidate *ShareTransaction, removeID string, authorized int64) error {
	next := make([]ShareTransaction, 0, len(counted)+1)
	for _, t := range counted {
		if t.TxnID != removeID {
			next = append(next, t)
		}
	}
	if candidate != nil {
		next = append(next, *candidate)
	}
	// The replay proves no position goes negative at any date; the reconciliation proves the quantities agree, so a
	// change can never leave an unexplained capital delta.
	_, err := ReconcileLedger(next, authorized)
	return err
}

// PositionsAsOf replays only the transactions dated on or before asOf.
func PositionsAsOf(counted []ShareTransaction, asOf string, authorized int64) (int64, map[string]int64, error) {
	var upTo []ShareTransaction
	for _, t := range counted {
		if t.EffectiveDate <= asOf {
			upTo = append(upTo, t)
		}
	}
	return ReplayLedger(upTo, authorized)
}

type HolderPosition struct {
	HolderID string `json:"holder_id"`
	Quantity int64  `json:"quantity"`
	// Percent of issued capital in the class, to four decimal places.
	Percent float64 `json:"percent"`
}

type ClassCapTable struct {
	ShareClassID       string           `json:"share_class_id"`
	ClassCode          string           `json:"class_code"`
	Name               string           `json:"name"`
	VotingRights       bool             `json:"voting_rights"`
	AuthorizedQuantity int64            `json:"authorized_quantity"`
	IssuedQuantity     int64            `json:"issued_quantity"`
	Holders            []HolderPosition `json:"holders"`
	// Reconciled is true when issued capital equals the sum of the holder positions.
	Reconciled bool `json:"reconciled"`
}

type CapTable struct {
	LegalEntityID string          `json:"legal_entity_id"`
	AsOf          string          `json:"as_of"`
	Classes       []ClassCapTable `json:"classes"`
	Reconciled    bool            `json:"reconciled"`
	// HolderIdentity is always UNVERIFIED: holder ids are carried as given. The organisation party service that
	// would confirm them is not integrated.
	HolderIdentity string `json:"holder_identity"`
}

// BuildClassCapTable turns one class's counted ledger into its cap table at asOf.
func BuildClassCapTable(c ShareClass, counted []ShareTransaction, asOf string) (ClassCapTable, error) {
	issued, positions, err := PositionsAsOf(counted, asOf, c.AuthorizedQuantity)
	if err != nil {
		return ClassCapTable{}, err
	}
	out := ClassCapTable{
		ShareClassID: c.ShareClassID, ClassCode: c.ClassCode, Name: c.Name, VotingRights: c.VotingRights,
		AuthorizedQuantity: c.AuthorizedQuantity, IssuedQuantity: issued, Holders: []HolderPosition{},
	}
	var sum int64
	for h, q := range positions {
		pct := 0.0
		if issued > 0 {
			pct = float64(q) * 100 / float64(issued)
			pct = float64(int64(pct*10000+0.5)) / 10000
		}
		out.Holders = append(out.Holders, HolderPosition{HolderID: h, Quantity: q, Percent: pct})
		sum += q
	}
	sort.Slice(out.Holders, func(i, j int) bool {
		if out.Holders[i].Quantity != out.Holders[j].Quantity {
			return out.Holders[i].Quantity > out.Holders[j].Quantity
		}
		return out.Holders[i].HolderID < out.Holders[j].HolderID
	})
	out.Reconciled = sum == issued
	return out, nil
}

type OwnershipSnapshot struct {
	SnapshotID    string    `json:"snapshot_id"`
	TenantID      string    `json:"tenant_id"`
	LegalEntityID string    `json:"legal_entity_id"`
	AsOf          string    `json:"as_of"`
	CapTable      CapTable  `json:"cap_table"`
	ContentHash   string    `json:"content_hash"`
	CertifiedBy   string    `json:"certified_by"`
	CertifiedAt   time.Time `json:"certified_at"`
	// Current is derived on every read, never stored: false when the register has since changed for this date, so
	// the certification no longer describes it. Drift says how. A snapshot that is not current must be certified
	// again before anything relies on it.
	Current bool     `json:"current"`
	Drift   []string `json:"drift,omitempty"`
}

type CertifySnapshotRequest struct {
	LegalEntityID string `json:"legal_entity_id"`
	AsOf          string `json:"as_of"`
}

type ShareTransactionFilter struct {
	LegalEntityID string
	ShareClassID  string
	HolderID      string
	Status        string
	TxnType       string
}

// SnapshotDrift lists how the register now differs from a certified cap table for the same date. An empty result
// means the certification still describes the register. Only ownership positions count: the authorised quantity of
// a class, or a new class with nothing issued as of the date, change no one's holding and are not drift.
//
// A certified snapshot is immutable, so it cannot be "edited" to follow the register. When the register changes for
// a date a snapshot covers (a back-dated transaction, a reversal), the snapshot stays as certified but is no longer
// current, and anything that relied on it must be certified again (spec T08).
func SnapshotDrift(certified, current CapTable) []string {
	var out []string
	now := map[string]ClassCapTable{}
	for _, c := range current.Classes {
		now[c.ShareClassID] = c
	}
	seen := map[string]bool{}
	for _, c := range certified.Classes {
		seen[c.ShareClassID] = true
		cur, ok := now[c.ShareClassID]
		if !ok {
			out = append(out, fmt.Sprintf("%s: the class is no longer in the register", c.ClassCode))
			continue
		}
		if cur.IssuedQuantity != c.IssuedQuantity {
			out = append(out, fmt.Sprintf("%s: %d issued when certified, %d now", c.ClassCode, c.IssuedQuantity, cur.IssuedQuantity))
		}
		was := map[string]int64{}
		for _, h := range c.Holders {
			was[h.HolderID] = h.Quantity
		}
		is := map[string]int64{}
		for _, h := range cur.Holders {
			is[h.HolderID] = h.Quantity
		}
		holders := make([]string, 0, len(was)+len(is))
		for h := range was {
			holders = append(holders, h)
		}
		for h := range is {
			if _, ok := was[h]; !ok {
				holders = append(holders, h)
			}
		}
		sort.Strings(holders)
		for _, h := range holders {
			if was[h] != is[h] {
				out = append(out, fmt.Sprintf("%s: %s held %d when certified, %d now", c.ClassCode, h, was[h], is[h]))
			}
		}
	}
	for _, c := range current.Classes {
		if !seen[c.ShareClassID] && c.IssuedQuantity > 0 {
			out = append(out, fmt.Sprintf("%s: %d shares are issued as of this date in a class the certification does not show", c.ClassCode, c.IssuedQuantity))
		}
	}
	return out
}

// LedgerReconciliation is the quantity trail of one class's counted ledger: where issued capital came from and where
// every share is held. Delta is issued capital less what the ledger explains (issues less cancellations); anything
// but zero is an unexplained capital delta.
type LedgerReconciliation struct {
	Issued, Cancelled, HeldTotal, Delta int64
}

// ReconcileLedger replays the ledger and proves its quantities agree with each other: no holder is negative at any
// date, issued capital equals issues less cancellations, and the holder positions add up to issued capital. It
// returns ErrShareRegisterInvariant for a negative position or an over-issue and ErrShareRegisterUnreconciled for an
// unexplained capital delta.
func ReconcileLedger(txns []ShareTransaction, authorized int64) (LedgerReconciliation, error) {
	issued, positions, err := ReplayLedger(txns, authorized)
	if err != nil {
		return LedgerReconciliation{}, err
	}
	var rec LedgerReconciliation
	var issues int64
	for _, t := range txns {
		switch t.TxnType {
		case ShareTxnIssue:
			issues += t.Quantity
		case ShareTxnCancel:
			rec.Cancelled += t.Quantity
		}
	}
	rec.Issued = issued
	for h, q := range positions {
		if q < 0 {
			return LedgerReconciliation{}, negativeErr(h, q, "the ledger's end")
		}
		rec.HeldTotal += q
	}
	rec.Delta = issued - (issues - rec.Cancelled)
	if rec.Delta != 0 || rec.HeldTotal != issued {
		return rec, fmt.Errorf("%w: issued %d, issues less cancellations %d, held %d",
			ErrShareRegisterUnreconciled, issued, issues-rec.Cancelled, rec.HeldTotal)
	}
	return rec, nil
}
