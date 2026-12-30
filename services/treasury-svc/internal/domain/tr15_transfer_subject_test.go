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
	// 23:30 UTC on 2026-12-17, read in UTC+1. TR-15b4c: a date is refused
	// only once it is past in every time zone (UTC-12 is at 11:30 on the
	// 17th), whatever zone the clock is read in.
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
		{"2026-12-16", "x", ErrValueDatePassed}, // past in every time zone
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

// TR-15b4c: yesterday by the UTC day is still a value date while it is today somewhere (a draft asks no calendar;
// approval asks the rail's).
func TestTR15b4c_ValidateTransferSubjectKeepsADateStillTodaySomewhere(t *testing.T) {
	for _, c := range []struct {
		now  time.Time
		want error
	}{
		{time.Date(2026, 12, 18, 5, 0, 0, 0, time.UTC), nil},                                     // 17:00 on the 17th at UTC-12
		{time.Date(2026, 12, 18, 11, 59, 59, 0, time.UTC), nil},                                  // its last second there
		{time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC), ErrValueDatePassed},                     // past everywhere
		{time.Date(2026, 12, 19, 0, 0, 0, 0, time.FixedZone("X", -12*3600)), ErrValueDatePassed}, // 12:00 UTC on the 19th
	} {
		if _, _, err := ValidateTransferSubject("2026-12-17", "p", c.now); !errors.Is(err, c.want) {
			t.Errorf("at %s: %v, want %v", c.now.UTC().Format(time.RFC3339), err, c.want)
		}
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
