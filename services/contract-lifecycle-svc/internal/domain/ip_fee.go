package domain

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// LEG-11 IP fee tracking. A fee is something owed to an IP office or agent. The register records what is owed,
// when, and that it was paid against a reference. It moves no money and does not check a payment with the office
// or a bank, so PaymentVerified is always false.

var (
	ErrIPFeeNotFound = errors.New("IP fee not found")
	ErrIPFeeSettled  = errors.New("IP fee is already paid or waived")
)

var currencyRe = regexp.MustCompile(`^[A-Z]{3}$`)

type IPFee struct {
	FeeID       string `json:"fee_id"`
	AssetID     string `json:"asset_id"`
	FeeType     string `json:"fee_type"`
	Description string `json:"description"`
	// Amount is a decimal string with two places, never a float.
	Amount     string `json:"amount"`
	Currency   string `json:"currency"`
	DueDate    string `json:"due_date"`
	DeadlineID string `json:"deadline_id,omitempty"`
	Status     string `json:"status"`
	// EffectiveStatus is DUE, OVERDUE, PAID or WAIVED, derived from the date.
	EffectiveStatus string `json:"effective_status"`
	PaidOn          string `json:"paid_on,omitempty"`
	PaidBy          string `json:"paid_by,omitempty"`
	PaymentRef      string `json:"payment_ref,omitempty"`
	// PaymentVerified is always false: the payment reference is carried as given.
	PaymentVerified bool      `json:"payment_verified"`
	WaivedBy        string    `json:"waived_by,omitempty"`
	WaiveReason     string    `json:"waive_reason,omitempty"`
	CreatedBy       string    `json:"created_by"`
	CreatedAt       time.Time `json:"created_at"`
	// AssetTitle is filled on the register-wide fee list.
	AssetTitle string `json:"asset_title,omitempty"`
}

func (f *IPFee) Derive(today string) {
	f.PaymentVerified = false
	if f.Status == "DUE" && f.DueDate < today {
		f.EffectiveStatus = "OVERDUE"
		return
	}
	f.EffectiveStatus = f.Status
}

type AddIPFeeRequest struct {
	FeeType     string `json:"fee_type"`
	Description string `json:"description"`
	Amount      string `json:"amount"`
	Currency    string `json:"currency"`
	DueDate     string `json:"due_date"`
	DeadlineID  string `json:"deadline_id,omitempty"`
}

type PayIPFeeRequest struct {
	PaidOn     string `json:"paid_on,omitempty"`
	PaymentRef string `json:"payment_ref"`
}

type WaiveIPFeeRequest struct {
	Reason string `json:"reason"`
}

var ipFeeTypes = map[string]bool{"FILING": true, "REGISTRATION": true, "RENEWAL": true, "MAINTENANCE": true, "ANNUITY": true, "OTHER": true}

// parseAmount accepts a positive decimal with at most two places and returns it normalised to two places.
func parseAmount(s string) (string, bool) {
	s = strings.TrimSpace(s)
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f <= 0 || f > 999999999999999 {
		return "", false
	}
	if i := strings.IndexByte(s, '.'); i >= 0 && len(s)-i-1 > 2 {
		return "", false
	}
	return strconv.FormatFloat(f, 'f', 2, 64), true
}

func (r *AddIPFeeRequest) Validate() error {
	r.Description, r.Currency = strings.TrimSpace(r.Description), strings.ToUpper(strings.TrimSpace(r.Currency))
	if !ipFeeTypes[r.FeeType] {
		return errors.New("fee_type must be FILING, REGISTRATION, RENEWAL, MAINTENANCE, ANNUITY or OTHER")
	}
	if r.Description == "" {
		return errors.New("description is required: a fee names what it is paid for")
	}
	amount, ok := parseAmount(r.Amount)
	if !ok {
		return errors.New("amount must be a positive number with at most two decimal places")
	}
	r.Amount = amount
	if !currencyRe.MatchString(r.Currency) {
		return errors.New("currency must be a three-letter code such as GBP")
	}
	if !isDate(r.DueDate) {
		return errors.New("due_date must be a date (YYYY-MM-DD)")
	}
	return nil
}

func (r *PayIPFeeRequest) Validate(today string) error {
	r.PaymentRef = strings.TrimSpace(r.PaymentRef)
	if r.PaymentRef == "" {
		return errors.New("payment_ref is required: recording a payment needs its receipt or reference, not a tick")
	}
	if r.PaidOn == "" {
		r.PaidOn = today
	}
	if !isDate(r.PaidOn) {
		return errors.New("paid_on must be a date (YYYY-MM-DD)")
	}
	if r.PaidOn > today {
		return errors.New("paid_on cannot be in the future")
	}
	return nil
}

func (r *WaiveIPFeeRequest) Validate() error {
	r.Reason = strings.TrimSpace(r.Reason)
	if r.Reason == "" {
		return errors.New("reason is required: a fee is waived for a stated reason")
	}
	return nil
}

// OutstandingByCurrency totals the fees still owed (DUE or OVERDUE), per currency. Currencies are never added
// together: no exchange rate is applied. Amounts are summed in minor units so no float rounding enters.
func OutstandingByCurrency(fees []IPFee) map[string]string {
	cents := map[string]int64{}
	for _, f := range fees {
		if f.Status != "DUE" {
			continue
		}
		v, err := strconv.ParseFloat(f.Amount, 64)
		if err != nil {
			continue
		}
		cents[f.Currency] += int64(v*100 + 0.5)
	}
	out := map[string]string{}
	for c, n := range cents {
		out[c] = strconv.FormatInt(n/100, 10) + "." + pad2(n%100)
	}
	return out
}

func pad2(n int64) string {
	if n < 10 {
		return "0" + strconv.FormatInt(n, 10)
	}
	return strconv.FormatInt(n, 10)
}
