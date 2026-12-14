package exact_test

import (
	"encoding/json"
	"errors"
	"testing"

	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

func TestParse_CanonicalAndExact(t *testing.T) {
	for in, want := range map[string]string{
		"1.234":              "1.234",
		"100.50":             "100.5",
		"100.00":             "100",
		"-42.07":             "-42.07",
		"0.000":              "0",
		"-0":                 "0",
		"1e3":                "1000",
		"98765432109876.53":  "98765432109876.53",
		"0.000000000001":     "0.000000000001",
		"  12.5  ":           "12.5",
		"-98765432109876.54": "-98765432109876.54",
	} {
		got, err := exact.Parse(in)
		if err != nil {
			t.Fatalf("Parse(%q): %v", in, err)
		}
		if got.String() != want {
			t.Errorf("Parse(%q) = %q, want %q", in, got.String(), want)
		}
	}
}

func TestParse_RefusesRatherThanRounds(t *testing.T) {
	for _, in := range []string{
		"1.0000000000001",             // 13 decimals
		"100000000000000000000000000", // 27 integer digits
		"1/3", "NaN", "inf", "-Infinity", "abc", "1e100000000", "1.2.3",
	} {
		if _, err := exact.Parse(in); !errors.Is(err, exact.ErrInvalid) {
			t.Errorf("Parse(%q) err = %v, want ErrInvalid", in, err)
		}
	}
}

// The defects BR-01 exists to fix, at the type level.
func TestCmp_IsExactWhereFloat64IsNot(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.234", "1.231", 1},                          // 3-decimal currency difference
		{"98765432109876.53", "98765432109876.54", -1}, // one cent at 1e14
		{"0.3", "0.30", 0},                             // equal values, different text
	}
	for _, c := range cases {
		if got := exact.Must(c.a).Cmp(exact.Must(c.b)); got != c.want {
			t.Errorf("Cmp(%s, %s) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
	// 0.1 + 0.2 is exactly 0.3.
	if exact.Sum(exact.Must("0.1"), exact.Must("0.2")).Cmp(exact.Must("0.3").Rat()) != 0 {
		t.Error("0.1 + 0.2 must equal 0.3 exactly")
	}
}

func TestCents_ExactOrRefused(t *testing.T) {
	for in, want := range map[string]int64{"98765432109876.53": 9876543210987653, "-42.07": -4207, "80": 8000} {
		got, ok := exact.Must(in).Cents()
		if !ok || got != want {
			t.Errorf("Cents(%s) = %d,%v want %d,true", in, got, ok, want)
		}
	}
	if _, ok := exact.Must("1.234").Cents(); ok {
		t.Error("a 3-decimal amount has no exact cents value; Cents must refuse, not round")
	}
}

func TestJSON_NumberInNumberOut_NeverThroughFloat(t *testing.T) {
	var v struct {
		A exact.Decimal `json:"a"`
		B exact.Decimal `json:"b"`
	}
	if err := json.Unmarshal([]byte(`{"a":98765432109876.53,"b":"1.234"}`), &v); err != nil {
		t.Fatal(err)
	}
	if v.A.String() != "98765432109876.53" || v.B.String() != "1.234" {
		t.Fatalf("decoded %s, %s", v.A, v.B)
	}
	out, _ := json.Marshal(v)
	if string(out) != `{"a":98765432109876.53,"b":1.234}` {
		t.Fatalf("encoded %s: must be JSON numbers with every digit", out)
	}
	if err := json.Unmarshal([]byte(`{"a":1.0000000000001}`), &v); !errors.Is(err, exact.ErrInvalid) {
		t.Fatalf("13 decimals must be refused, got %v", err)
	}
}

func TestScanValue_RoundTrip(t *testing.T) {
	var d exact.Decimal
	for _, src := range []any{"100.50", []byte("100.50")} {
		if err := d.Scan(src); err != nil || d.String() != "100.5" {
			t.Fatalf("Scan(%v) = %s, %v", src, d, err)
		}
	}
	if err := d.Scan(nil); err != nil || !d.IsZero() {
		t.Fatalf("Scan(nil) = %s, %v", d, err)
	}
	if err := d.Scan(1.5); err == nil {
		t.Fatal("a float64 source must be refused")
	}
	v, _ := exact.Must("1.234").Value()
	if v != "1.234" {
		t.Fatalf("Value = %v", v)
	}
}
