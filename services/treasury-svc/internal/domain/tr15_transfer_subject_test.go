package domain

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// TR-15 (A26): a transfer's value date and purpose are required inputs
// (ZS-SVC-E-001 BNK-09) and part of what its approval binds (§2 invariant 21).

func TestTR15_ValidateTransferSubject(t *testing.T) {
	// 23:30 UTC on 2026-12-17 is already 2026-12-18 in UTC+1: "today" is
	// the UTC date, whatever zone the clock is read in.
	now := time.Date(2026, 12, 18, 0, 30, 0, 0, time.FixedZone("UTC+1", 3600))
	ok := []struct {
		date, purpose, wantDate, wantPurpose string
	}{
		{"2026-12-17", "payroll funding", "2026-12-17", "payroll funding"}, // today (UTC)
		{"2099-12-31", "far future", "2099-12-31", "far future"},
		{" 2027-01-04 ", "  sweep to operating account \n", "2027-01-04", "sweep to operating account"},
		{"2028-02-29", "leap day", "2028-02-29", "leap day"},
		{"2027-01-04", strings.Repeat("é", MaxTransferPurposeLength), "2027-01-04", strings.Repeat("é", MaxTransferPurposeLength)}, // 500 runes, 1000 bytes
		{"2027-01-04", "a|b|c", "2027-01-04", "a|b|c"},
	}
	for _, c := range ok {
		d, p, err := ValidateTransferSubject(c.date, c.purpose, now)
		if err != nil || d != c.wantDate || p != c.wantPurpose {
			t.Errorf("(%q, %q) = (%q, %q, %v), want (%q, %q)", c.date, c.purpose, d, p, err, c.wantDate, c.wantPurpose)
		}
	}
	bad := []struct {
		date, purpose string
		want          error
	}{
		{"", "x", ErrValueDateInvalid},
		{"2026-12-16", "x", ErrValueDatePassed}, // yesterday (UTC)
		{"1999-01-01", "x", ErrValueDatePassed},
		{"2027-1-4", "x", ErrValueDateInvalid},
		{"2027-02-29", "x", ErrValueDateInvalid}, // not a leap year
		{"2027-13-01", "x", ErrValueDateInvalid},
		{"04/01/2027", "x", ErrValueDateInvalid},
		{"2027-01-04T00:00:00Z", "x", ErrValueDateInvalid},
		{"2027-01-04", "", ErrPurposeRequired},
		{"2027-01-04", " \t\n ", ErrPurposeRequired},
		{"2027-01-04", strings.Repeat("x", MaxTransferPurposeLength+1), ErrPurposeRequired},
		{"not-a-date", "", ErrValueDateInvalid}, // the date is reported first
	}
	for _, c := range bad {
		if _, _, err := ValidateTransferSubject(c.date, c.purpose, now); !errors.Is(err, c.want) {
			t.Errorf("(%q, %d-char purpose): err = %v, want %v", c.date, len(c.purpose), err, c.want)
		}
	}
}

func TestTR15_ValueDatePassed(t *testing.T) {
	now := time.Date(2026, 12, 17, 23, 59, 59, 0, time.UTC)
	for date, want := range map[string]bool{
		"":           false, // a transfer from before TR-15 has none to pass
		"2026-12-17": false, // today, to the last second
		"2026-12-18": false,
		"2026-12-16": true,
		"garbage":    true, // unreadable is not executable
	} {
		if got := ValueDatePassed(date, now); got != want {
			t.Errorf("ValueDatePassed(%q) = %v, want %v", date, got, want)
		}
	}
	if !ValueDatePassed("2026-12-17", now.Add(time.Second)) {
		t.Error("at 00:00 UTC on 2026-12-18 the value date 2026-12-17 has passed")
	}
}

// The fingerprint BNK-06 re-derives must change when the value date or the
// purpose does: they are part of what was approved.
func TestTR15_TransferFingerprintBindsValueDateAndPurpose(t *testing.T) {
	base := TreasuryTransfer{TransferID: "tr-1", Status: TransferApproved, Amount: "100", CurrencyCode: "USD",
		SourceBankAccountID: "src", TargetBankAccountID: "tgt", CheckerPrincipalID: "checker", ValueDate: "2027-01-04", Purpose: "sweep"}
	fp := TransferFingerprint(&base)
	for name, change := range map[string]func(*TreasuryTransfer){
		"value date":    func(t *TreasuryTransfer) { t.ValueDate = "2027-01-05" },
		"no value date": func(t *TreasuryTransfer) { t.ValueDate = "" },
		"purpose":       func(t *TreasuryTransfer) { t.Purpose = "sweep!" },
		"no purpose":    func(t *TreasuryTransfer) { t.Purpose = "" },
	} {
		changed := base
		change(&changed)
		if TransferFingerprint(&changed) == fp {
			t.Errorf("changing the %s left the fingerprint unchanged", name)
		}
	}
	same := base
	if TransferFingerprint(&same) != fp {
		t.Error("the fingerprint is not deterministic")
	}
}
