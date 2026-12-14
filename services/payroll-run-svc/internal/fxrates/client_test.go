package fxrates

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func serve(status int, body string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

var q = Query{Base: "GBP", Quote: "USD", RateType: "CLOSING", MarketDate: "2026-12-28"}

const good = `{"base_currency":"GBP","quote_currency":"USD","rate_type":"CLOSING","market_date":"2026-12-28","rate":"1.25","method":"DIRECT","components":[{"observation_id":"o"}]}`

func explain(s *httptest.Server) error {
	_, err := NewClient(s.URL, nil).Explain(context.Background(), "t", "p", "le", "Bearer x", q)
	return err
}

func TestExplainOK(t *testing.T) {
	s := serve(200, good)
	defer s.Close()
	if err := explain(s); err != nil {
		t.Fatal(err)
	}
}

func TestExplainErrorsAreDistinct(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   error
	}{
		{404, `{"code":"FX_RATE_MISSING"}`, ErrRateMissing},
		{404, `{"code":"NOT_FOUND"}`, ErrUnavailable},
		{404, `not json`, ErrUnavailable},
		{403, `{}`, ErrForbidden},
		{401, `{}`, ErrForbidden},
		{500, `{}`, ErrUnavailable},
		{200, `{}`, ErrUnavailable},
		{200, `{"base_currency":"GBP","quote_currency":"EUR","rate_type":"CLOSING","market_date":"2026-12-28","rate":"1","components":[{}]}`, ErrUnavailable},
		{200, `{"base_currency":"GBP","quote_currency":"USD","rate_type":"CLOSING","market_date":"2026-12-20","rate":"1","components":[{}]}`, ErrUnavailable},
		{200, `{"base_currency":"GBP","quote_currency":"USD","rate_type":"CLOSING","market_date":"2026-12-28","rate":"1","components":[]}`, ErrUnavailable},
	}
	for i, c := range cases {
		s := serve(c.status, c.body)
		if err := explain(s); !errors.Is(err, c.want) {
			t.Errorf("case %d: got %v want %v", i, err, c.want)
		}
		s.Close()
	}
}

func TestExplainUnreachable(t *testing.T) {
	s := serve(200, good)
	s.Close()
	if err := explain(s); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}
