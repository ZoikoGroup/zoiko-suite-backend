package domain

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestAmount_ExactFromJSONNumbersAndStrings(t *testing.T) {
	for in, want := range map[string]Amount{
		`100`: "100", `100.00`: "100", `"100.50"`: "100.5", `0.1`: "0.1", `1e2`: "100", `"0"`: "", `0`: "", `null`: "",
		// Past float64's exact range: 2^53 + 1 survives exactly.
		`9007199254740993`: "9007199254740993", `"99999999999999999999999999.999999999999"`: "99999999999999999999999999.999999999999", `"100.125"`: "100.125",
	} {
		var a Amount
		if err := json.Unmarshal([]byte(in), &a); err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		if a != want {
			t.Errorf("%s -> %q, want %q", in, a, want)
		}
	}
}

func TestAmount_Refused(t *testing.T) {
	for _, in := range []string{`-1`, `"abc"`, `"1/3"`, `"NaN"`, `"Inf"`, `"0.0000000000001"`, `true`, `{}`,
		`1e400`, `1e100000000`, `"100000000000000000000000000"`, `"` + strings.Repeat("9", 70) + `"`} {
		var a Amount
		err := json.Unmarshal([]byte(in), &a)
		if err == nil {
			t.Errorf("%s accepted as %q", in, a)
			continue
		}
		if !errors.Is(err, ErrAmountInvalid) {
			t.Errorf("%s: want ErrAmountInvalid, got %v", in, err)
		}
	}
}

// 0.1 + 0.2 is exactly 0.3; with float64 it is not.
func TestAmount_SumsExactly(t *testing.T) {
	if SumAmounts(MustAmount("0.1"), MustAmount("0.2")).Cmp(MustAmount("0.3").Rat()) != 0 {
		t.Fatal("0.1 + 0.2 != 0.3")
	}
}

func TestAmount_JSONOutIsANumber(t *testing.T) {
	b, _ := json.Marshal(struct {
		D Amount `json:"d"`
		C Amount `json:"c"`
		O Amount `json:"o,omitempty"`
	}{D: MustAmount("100.50"), C: ""})
	if string(b) != `{"d":100.5,"c":0}` {
		t.Fatalf("got %s", b)
	}
}

// The approval fingerprint must stay byte-identical for existing 2-decimal amounts.
func TestAmount_FixedKeepsTwoDecimals(t *testing.T) {
	for in, want := range map[string]string{"100": "100.00", "100.5": "100.50", "0": "0.00", "1234.56": "1234.56"} {
		if got := MustAmount(in).Fixed(2); got != want {
			t.Errorf("%s -> %s, want %s", in, got, want)
		}
	}
}

func TestAmount_ScanCanonicalises(t *testing.T) {
	for _, c := range []struct {
		src  any
		want Amount
	}{{"100.00", "100"}, {"0.00", ""}, {[]byte("12.30"), "12.3"}, {nil, ""}} {
		var a Amount = "junk"
		if err := a.Scan(c.src); err != nil || a != c.want {
			t.Errorf("%v -> %q %v, want %q", c.src, a, err, c.want)
		}
	}
	var a Amount
	if err := a.Scan(12.5); err == nil {
		t.Error("a float source must be refused, never converted")
	}
}

func TestAmount_Scale(t *testing.T) {
	for in, want := range map[string]int{"100": 0, "100.5": 1, "100.25": 2, "0": 0} {
		if got := MustAmount(in).Scale(); got != want {
			t.Errorf("%s -> %d, want %d", in, got, want)
		}
	}
}
