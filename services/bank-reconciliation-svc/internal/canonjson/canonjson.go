// Package canonjson serialises values as RFC 8785 (JSON Canonicalization Scheme) text. It is used for two things that
// need the same bytes for the same content: the certificate manifest (BR-17e, integers only, money as strings) and
// the request fingerprint of an idempotent command (BR-13, JSON numbers normalised to one decimal text).
package canonjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Marshal serialises v as RFC 8785 (JSON Canonicalization Scheme) text: object keys sorted by UTF-16 code
// units, no insignificant whitespace, strings escaped minimally (only quote, backslash and control characters),
// every other character written as UTF-8. Two equal values always serialise to the same bytes, so the SHA-256 of
// the text identifies the content.
//
// Only what a certificate manifest needs is accepted: null, booleans, strings, integers (int, int64, json.Number
// without a fraction or exponent), arrays and objects. Floating-point numbers are REFUSED: money and rates are
// carried as decimal strings, never as numbers, because RFC 8785 would serialise a float through ECMAScript's
// number formatting and the digest would then depend on binary rounding.
func Marshal(v any, opts ...Option) ([]byte, error) {
	var o options
	for _, f := range opts {
		f(&o)
	}
	var b bytes.Buffer
	if err := writeCanonical(&b, v, o); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// Option changes what Marshal accepts.
type Option func(*options)

type options struct{ normalizeNumbers bool }

// WithNormalizedNumbers lets json.Number carry any JSON number and writes it as one canonical decimal text
// (5000, 5000.0 and 5e3 all become 5000), so two requests that say the same amount hash the same. It is for request
// fingerprints; the certificate manifest does not use it (it refuses numbers that are not integers).
func WithNormalizedNumbers() Option { return func(o *options) { o.normalizeNumbers = true } }

func normalizeNumber(lit string) (string, error) {
	r, ok := new(big.Rat).SetString(lit)
	if !ok {
		return "", fmt.Errorf("canonical json: %q is not a number", lit)
	}
	if r.IsInt() {
		return r.Num().String(), nil
	}
	text := r.FloatString(30)
	text = strings.TrimRight(text, "0")
	return strings.TrimSuffix(text, "."), nil
}

var integerLiteral = regexp.MustCompile(`^(0|-?[1-9][0-9]*)$`)

func writeCanonical(b *bytes.Buffer, v any, o options) error {
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		b.WriteString(strconv.FormatBool(x))
	case string:
		return writeCanonicalString(b, x)
	case int:
		b.WriteString(strconv.FormatInt(int64(x), 10))
	case int32:
		b.WriteString(strconv.FormatInt(int64(x), 10))
	case int64:
		b.WriteString(strconv.FormatInt(x, 10))
	case json.Number:
		if o.normalizeNumbers {
			text, err := normalizeNumber(string(x))
			if err != nil {
				return err
			}
			b.WriteString(text)
			break
		}
		if !integerLiteral.MatchString(string(x)) {
			return fmt.Errorf("canonical json: %q is not an integer (money and rates must be decimal strings)", string(x))
		}
		b.WriteString(string(x))
	case float32, float64:
		return errors.New("canonical json: floating-point numbers are not allowed (use a decimal string)")
	case []any:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeCanonical(b, e, o); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case []string:
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeCanonicalString(b, e); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			if !utf8.ValidString(k) {
				return errors.New("canonical json: an object key is not valid UTF-8")
			}
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return lessUTF16(keys[i], keys[j]) })
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := writeCanonicalString(b, k); err != nil {
				return err
			}
			b.WriteByte(':')
			if err := writeCanonical(b, x[k], o); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	default:
		return fmt.Errorf("canonical json: unsupported type %T", v)
	}
	return nil
}

// lessUTF16 orders strings by their UTF-16 code units, as RFC 8785 §3.2.3 requires. It differs from byte or
// code-point order for characters outside the BMP (a surrogate pair sorts before U+E000..U+FFFF).
func lessUTF16(a, b string) bool {
	ua, ub := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < len(ua) && i < len(ub); i++ {
		if ua[i] != ub[i] {
			return ua[i] < ub[i]
		}
	}
	return len(ua) < len(ub)
}

const hexDigits = "0123456789abcdef"

func writeCanonicalString(b *bytes.Buffer, s string) error {
	if !utf8.ValidString(s) {
		return errors.New("canonical json: a string is not valid UTF-8")
	}
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\f':
			b.WriteString(`\f`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20:
			b.WriteString(`\u00`)
			b.WriteByte(hexDigits[r>>4])
			b.WriteByte(hexDigits[r&0xf])
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return nil
}
