package notifier

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.uber.org/zap"

	"zoiko.io/workforce-console-svc/internal/domain"
	"zoiko.io/workforce-console-svc/internal/store"
)

var note = domain.Notification{
	TenantID: "T1", LegalEntityID: "E1", Kind: domain.NotifyHandoffRejected, Key: "handoff-rejected:h1:1",
	RecipientPrincipalID: "ann", Subject: "s", Body: "b", SourceRef: "h1", CorrelationID: "c1",
}

func TestSendsAnInAppNoticeAsTheServiceIdentityWithItsKey(t *testing.T) {
	var got sendBody
	var hdr http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdr = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		w.WriteHeader(201)
		_, _ = w.Write([]byte(`{"status":"SENT"}`))
	}))
	defer srv.Close()
	out, code := New(srv.URL, "workforce-console-svc", nil).Send(context.Background(), note)
	if out != store.Delivered || code != "" {
		t.Fatalf("%v %q", out, code)
	}
	if got.Channel != "IN_APP" || got.RecipientPrincipalID != "ann" || got.IdempotencyKey != note.Key || got.LegalEntityID != "E1" {
		t.Fatalf("wrong request: %+v", got)
	}
	if hdr.Get("X-Principal-Id") != "workforce-console-svc" || hdr.Get("X-Tenant-Id") != "T1" || hdr.Get("Idempotency-Key") != note.Key || hdr.Get("X-Source-Channel") != "system" {
		t.Fatalf("the send must be made as the service identity with the key: %v", hdr)
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   store.DeliveryOutcome
		code   string
	}{
		{201, `{"status":"SENT"}`, store.Delivered, ""},
		{200, `{"status":"PENDING"}`, store.Delivered, ""},
		{201, `{"status":"FAILED"}`, store.GiveUp, "DELIVERY_FAILED"},
		{403, ``, store.RetryLater, "HTTP_403"}, // a missing grant clears once someone adds it
		{401, ``, store.RetryLater, "HTTP_401"},
		{429, ``, store.RetryLater, "HTTP_429"},
		{503, ``, store.RetryLater, "HTTP_503"},
		{400, `{"error_code":"missing_fields"}`, store.GiveUp, "HTTP_400"},
		{422, ``, store.GiveUp, "HTTP_422"},
	}
	for _, c := range cases {
		if out, code := classify(c.status, []byte(c.body)); out != c.want || code != c.code {
			t.Errorf("%d %s: got %v %q want %v %q", c.status, c.body, out, code, c.want, c.code)
		}
	}
}

func TestUnreachableAndUnconfiguredAreRetriedNotLost(t *testing.T) {
	if out, code := New("http://127.0.0.1:1", "p", nil).Send(context.Background(), note); out != store.RetryLater || code != "UNREACHABLE" {
		t.Fatalf("%v %q", out, code)
	}
	if out, _ := New("", "p", nil).Send(context.Background(), note); out != store.RetryLater {
		t.Fatalf("%v", out)
	}
}

type fakeClaimer struct {
	notes []domain.Notification
	got   []store.DeliveryOutcome
}

func (f *fakeClaimer) ClaimNotifications(ctx context.Context, _ int, deliver func(context.Context, domain.Notification) (store.DeliveryOutcome, string)) (int, error) {
	n := 0
	for _, x := range f.notes {
		out, _ := deliver(ctx, x)
		f.got = append(f.got, out)
		if out == store.Delivered {
			n++
		}
	}
	return n, nil
}

type fakeSender struct{ out store.DeliveryOutcome }

func (f fakeSender) Send(context.Context, domain.Notification) (store.DeliveryOutcome, string) {
	return f.out, "X"
}

func TestRelayDrainsThroughTheSender(t *testing.T) {
	c := &fakeClaimer{notes: []domain.Notification{note, note}}
	r := &Relay{Store: c, Sender: fakeSender{store.Delivered}, Log: zap.NewNop()}
	n, err := r.DrainOnce(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("%d %v", n, err)
	}
	c = &fakeClaimer{notes: []domain.Notification{note}}
	r = &Relay{Store: c, Sender: fakeSender{store.RetryLater}, Log: zap.NewNop()}
	if n, _ := r.DrainOnce(context.Background()); n != 0 || c.got[0] != store.RetryLater {
		t.Fatalf("%d %v", n, c.got)
	}
}

func TestRunStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r := &Relay{Store: &fakeClaimer{}, Sender: fakeSender{store.Delivered}, Log: zap.NewNop(), Interval: time.Millisecond}
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run must stop when its context ends")
	}
}
