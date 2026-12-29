package canonjson

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCanonicalJSON_RFC8785(t *testing.T) {
	t.Run("keys are sorted by UTF-16 code unit, not by code point", func(t *testing.T) {
		// U+20AC (euro) is one code unit 0x20AC; U+1F600 is the pair D83D DE00, which sorts BEFORE 0xE000..0xFFFF
		// in UTF-16 order, although its code point is larger.
		got, err := Marshal(map[string]any{"\u20ac": 1, "\U0001F600": 2, "\r": 3, "1": 4, "\u0080": 5, "\ufb33": 6})
		if err != nil {
			t.Fatal(err)
		}
		want := "{\"\\r\":3,\"1\":4,\"\u0080\":5,\"\u20ac\":1,\"\U0001F600\":2,\"\ufb33\":6}"
		if string(got) != want {
			t.Fatalf("got  %q\nwant %q", got, want)
		}
	})
	t.Run("RFC 8785 appendix A string escaping", func(t *testing.T) {
		got, err := Marshal("\u20ac$\u000F\u000aA'\u0042\u0022\u005c\\\"/")
		if err != nil {
			t.Fatal(err)
		}
		want := `"€$\u000f\nA'B\"\\\\\"/"`
		if string(got) != want {
			t.Fatalf("got  %s\nwant %s", got, want)
		}
	})
	t.Run("no HTML escaping, no whitespace, DEL and U+2028 literal", func(t *testing.T) {
		got, err := Marshal(map[string]any{"a": "<&>\u007f\u2028", "b": []any{true, false, nil}})
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "{\"a\":\"<&>\u007f\u2028\",\"b\":[true,false,null]}" {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("map order never changes the bytes", func(t *testing.T) {
		first, _ := Marshal(map[string]any{"z": "1", "a": map[string]any{"y": 2, "b": []any{"x", "w"}}, "m": nil})
		for i := 0; i < 50; i++ {
			again, _ := Marshal(map[string]any{"m": nil, "a": map[string]any{"b": []any{"x", "w"}, "y": 2}, "z": "1"})
			if string(again) != string(first) {
				t.Fatalf("iteration %d: %s != %s", i, again, first)
			}
		}
	})
	t.Run("integers only: json.Number integers pass, floats and exponents are refused", func(t *testing.T) {
		for _, ok := range []json.Number{"0", "7", "-12", "9007199254740993"} {
			if got, err := Marshal(ok); err != nil || string(got) != string(ok) {
				t.Fatalf("%s: %s %v", ok, got, err)
			}
		}
		for _, bad := range []any{json.Number("1.0"), json.Number("1e3"), json.Number("-0"), json.Number("01"), json.Number("+1"), 1.5, float32(2), json.Number("")} {
			if _, err := Marshal(bad); err == nil {
				t.Fatalf("%v (%T) must be refused", bad, bad)
			}
		}
	})
	t.Run("invalid UTF-8 and unsupported types are refused", func(t *testing.T) {
		if _, err := Marshal("bad \xff byte"); err == nil {
			t.Fatal("invalid UTF-8 string accepted")
		}
		if _, err := Marshal(map[string]any{"bad\xff": 1}); err == nil {
			t.Fatal("invalid UTF-8 key accepted")
		}
		if _, err := Marshal(struct{}{}); err == nil {
			t.Fatal("a struct was accepted")
		}
	})
	t.Run("a document parsed with UseNumber re-serialises canonically and idempotently", func(t *testing.T) {
		in := `{ "b" : [ 3 , "x" , {"z":null,"a":true} ],
		  "a":"\u00e9\u000a", "c": 10 }`
		dec := json.NewDecoder(strings.NewReader(in))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			t.Fatal(err)
		}
		first, err := Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if string(first) != `{"a":"é\n","b":[3,"x",{"a":true,"z":null}],"c":10}` {
			t.Fatalf("got %s", first)
		}
		dec = json.NewDecoder(strings.NewReader(string(first)))
		dec.UseNumber()
		var v2 any
		_ = dec.Decode(&v2)
		second, _ := Marshal(v2)
		if string(second) != string(first) {
			t.Fatalf("not idempotent: %s vs %s", second, first)
		}
	})
}

func TestMarshal_NormalizedNumbers(t *testing.T) {
	for in, want := range map[string]string{"5000": "5000", "5000.0": "5000", "5e3": "5000", "-0": "0", "0.50": "0.5", "1.250": "1.25", "0": "0", "1E-2": "0.01"} {
		got, err := Marshal(json.Number(in), WithNormalizedNumbers())
		if err != nil || string(got) != want {
			t.Fatalf("%s: got %s %v, want %s", in, got, err, want)
		}
	}
	if _, err := Marshal(json.Number("abc"), WithNormalizedNumbers()); err == nil {
		t.Fatal("a non-number was accepted")
	}
	if _, err := Marshal(json.Number("1.5")); err == nil {
		t.Fatal("without the option a fraction must still be refused")
	}
}
