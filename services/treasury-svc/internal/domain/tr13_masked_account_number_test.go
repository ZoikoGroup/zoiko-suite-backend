package domain

// Tracker TR-13 (treasury A3): the masked account number is in the masked
// form, and a value stored before TR-13 is masked when read.

import "testing"

func TestTR13_IsMaskedAccountNumber(t *testing.T) {
	for in, want := range map[string]bool{
		"****1234":  true,
		"*":         true,
		"****":      true,
		"*1234":     true,
		"****ÄÖÜß":  true, // 4 characters, 8 bytes
		"****AB":    true,
		"":          false,
		"1234":      false, // no mask at all
		"12345678":  false,
		"****12345": false, // 5 visible
		"**1*3":     false, // mask inside the visible part
		"*1*":       false,
		"**12*34":   false, // mask inside the visible part
		"XXXX1234":  false, // only "*" masks
		" ****1234": false,
		"****1234 ": false, // the space is a fifth visible character
		"****ÄÖÜßx": false,
		"****-1234": false,
	} {
		if got := IsMaskedAccountNumber(in); got != want {
			t.Errorf("IsMaskedAccountNumber(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestTR13_DisplayMaskedAccountNumber(t *testing.T) {
	for in, want := range map[string]string{
		"":                       "",
		"****1234":               "****1234", // already masked: as stored
		"****":                   "****",
		"**12":                   "**12", // masked, kept even though MaskAccountNumber would hide all of it
		"12345678":               "****5678",
		"GB29NWBK60161331926819": "******************6819",
		"1234":                   "****",
		" 12345678 ":             "****5678",
		"****LEGACY":             "******GACY",
	} {
		if got := DisplayMaskedAccountNumber(in); got != want {
			t.Errorf("DisplayMaskedAccountNumber(%q) = %q, want %q", in, got, want)
		}
	}
}
