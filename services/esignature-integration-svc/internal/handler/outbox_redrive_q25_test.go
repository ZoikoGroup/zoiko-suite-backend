package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"zoiko.io/esignature-integration-svc/internal/store"
)

// Q25: bulk redrive requires the (unverified) consumer-inbox attestation REDRIVE_CONSUMER_INBOX_CONFIRMED.

type policyCapture struct {
	rdFakeStore
	policies []store.RedrivePolicy
}

func (p *policyCapture) RequestRedrive(ctx context.Context, r store.RedriveRequest, pol store.RedrivePolicy) (*store.Redrive, error) {
	p.policies = append(p.policies, pol)
	return p.rdFakeStore.RequestRedrive(ctx, r, pol)
}
func (p *policyCapture) DecideRedrive(ctx context.Context, id string, a bool, d, n, c string, pol store.RedrivePolicy) (*store.Redrive, error) {
	p.policies = append(p.policies, pol)
	return p.rdFakeStore.DecideRedrive(ctx, id, a, d, n, c, pol)
}
func (p *policyCapture) RequeueOutboxEvent(ctx context.Context, id, a, b, c, d string, pol store.RedrivePolicy) (*store.OutboxRequeue, error) {
	p.policies = append(p.policies, pol)
	return p.rdFakeStore.RequeueOutboxEvent(ctx, id, a, b, c, d, pol)
}

func rdDoCfg(g *rdGrants, f outboxStoreForTest, cfg RedriveConfig, method, path, principal, body string) *httptest.ResponseRecorder {
	r := chi.NewRouter()
	RegisterOutboxRedriveRoutes(r, NewOutboxRedriveHandler(g, f, nil, cfg))
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("X-Principal-Id", principal)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

type outboxStoreForTest = store.OutboxRedriveStore

func TestRedriveConfig_ConsumerInboxFlag(t *testing.T) {
	t.Setenv("REDRIVE_CONSUMER_INBOX_CONFIRMED", "")
	c, err := RedriveConfigFromEnv()
	if err != nil || c.ConsumerInboxConfirmed {
		t.Fatalf("default must be false: %+v %v", c, err)
	}
	t.Setenv("REDRIVE_CONSUMER_INBOX_CONFIRMED", "true")
	if c, err = RedriveConfigFromEnv(); err != nil || !c.ConsumerInboxConfirmed {
		t.Fatalf("true: %+v %v", c, err)
	}
	t.Setenv("REDRIVE_CONSUMER_INBOX_CONFIRMED", "false")
	if c, err = RedriveConfigFromEnv(); err != nil || c.ConsumerInboxConfirmed {
		t.Fatalf("false: %+v %v", c, err)
	}
	for _, bad := range []string{"yes", "1", "TRUE", "True", "on", "maybe"} {
		t.Setenv("REDRIVE_CONSUMER_INBOX_CONFIRMED", bad)
		if _, err := RedriveConfigFromEnv(); err == nil {
			t.Fatalf("%q was accepted: startup must be refused", bad)
		}
	}
}

func TestRedrive_BulkRefusedMapsTo409WithCode(t *testing.T) {
	g := &rdGrants{grants: rdGrant("op", "le-1", "OUTBOX_REDRIVE_REQUEST", "OUTBOX_REDRIVE_APPROVE")}
	f := &rdFakeStore{err: store.ErrRedriveConsumerInboxNotConfirmed, redrive: &store.Redrive{LegalEntityID: "le-1", Mode: "BULK"}}
	w := rdDoCfg(g, f, DefaultRedriveConfig(), http.MethodPost, "/v1/admin/outbox/redrives", "op", `{"legal_entity_id":"le-1","reason":"r"}`)
	var got map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != http.StatusConflict || got["code"] != "consumer_inbox_not_confirmed" || got["error"] == "" {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	w = rdDoCfg(g, f, DefaultRedriveConfig(), http.MethodPost, "/v1/admin/outbox/redrives/"+rdEvent+"/approve", "op", `{}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("approve: %d %s", w.Code, w.Body.String())
	}
}

func TestRedrive_PolicyCarriesTheAttestation(t *testing.T) {
	for _, on := range []bool{false, true} {
		g := &rdGrants{grants: rdGrant("op", "le-1", "OUTBOX_REDRIVE_REQUEST", "OUTBOX_REDRIVE_APPROVE")}
		f := &policyCapture{rdFakeStore: rdFakeStore{redrive: &store.Redrive{LegalEntityID: "le-1", Mode: "DIRECT", Status: "EXECUTED"}}}
		cfg := DefaultRedriveConfig()
		cfg.ConsumerInboxConfirmed = on
		rdDoCfg(g, f, cfg, http.MethodPost, "/v1/admin/outbox/redrives", "op", `{"legal_entity_id":"le-1","reason":"r"}`)
		rdDoCfg(g, f, cfg, http.MethodPost, "/v1/admin/outbox/redrives/"+rdEvent+"/approve", "op", `{}`)
		if len(f.policies) != 2 || f.policies[0].ConsumerInboxConfirmed != on || f.policies[1].ConsumerInboxConfirmed != on {
			t.Fatalf("flag %v not carried: %+v", on, f.policies)
		}
	}
}

func TestRedrive_DryRunAndSingleRowIgnoreTheFlag(t *testing.T) {
	g := &rdGrants{grants: rdGrant("op", "le-1", "OUTBOX_REDRIVE_REQUEST", "OUTBOX_EVENT_REQUEUE")}
	f := &rdFakeStore{entity: "le-1"}
	w := rdDoCfg(g, f, DefaultRedriveConfig(), http.MethodPost, "/v1/admin/outbox/redrives", "op", `{"legal_entity_id":"le-1","dry_run":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("dry run with the flag off: %d %s", w.Code, w.Body.String())
	}
	w = rdDoCfg(g, f, DefaultRedriveConfig(), http.MethodPost, "/v1/admin/outbox/"+rdEvent+"/requeue", "op", `{"reason":"fixed"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("single-row requeue with the flag off: %d %s", w.Code, w.Body.String())
	}
}
