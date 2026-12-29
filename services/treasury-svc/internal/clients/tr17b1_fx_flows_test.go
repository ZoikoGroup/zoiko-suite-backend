package clients

// TR-17b1 (B56): FX exposure reads open receivables and payables only. Obligations carry no amount and no currency
// and are listed as not integrated, so obligations-svc is not asked and its outage does not stop an exposure.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
)

func TestFXExposureFlows_ReceivablesAndPayablesOnly(t *testing.T) {
	var obligationsAsked int32
	ob := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&obligationsAsked, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(ob.Close)
	serve := func(body string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	c := New(serve(apBody), serve(arBody), ob.URL, zap.NewNop())
	in, out, err := c.GetFXExposureFlows(context.Background(), "t", "le", "EUR")
	if err != nil {
		t.Fatal(err)
	}
	// The EUR receivable and payable only: not the USD receivable, and no OBLIGATION.
	if len(in) != 1 || in[0].Category != "RECEIVABLE" || in[0].Amount != "100" || len(out) != 1 || out[0].Category != "PAYABLE" {
		t.Fatalf("inflows %+v outflows %+v", in, out)
	}
	if obligationsAsked != 0 {
		t.Fatalf("obligations-svc asked %d times", obligationsAsked)
	}
	// The liquidity forecast still reads obligations, and still fails closed on them.
	if _, _, err := c.GetLiquidityForecastData(context.Background(), "t", "le", "EUR"); !errors.Is(err, domain.ErrObligationsUnavailable) {
		t.Fatalf("liquidity forecast with obligations down: %v", err)
	}
}

// AR and AP still fail closed for an exposure.
func TestFXExposureFlows_UnavailableSourceIsAnError(t *testing.T) {
	for name, set := range map[string]func(ar, ap *source){
		"AR 503":         func(ar, _ *source) { ar.status = 503 },
		"AP 500":         func(_, ap *source) { ap.status = 500 },
		"AR undecodable": func(ar, _ *source) { ar.body = `{` },
	} {
		ar, ap := source{body: arBody}, source{body: apBody}
		set(&ar, &ap)
		in, out, err := liquidityServers(t, ar, ap, source{status: 503}).GetFXExposureFlows(context.Background(), "t", "le", "EUR")
		if err == nil || in != nil || out != nil {
			t.Errorf("%s: %v %v %v", name, in, out, err)
		}
	}
}
