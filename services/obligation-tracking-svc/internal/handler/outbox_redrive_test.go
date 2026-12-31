package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"zoiko.io/obligation-tracking-svc/internal/authz"
	"zoiko.io/obligation-tracking-svc/internal/store"
)

// rdGrants allows only the exact (principal, legal entity, action) triples it holds and records every question.
type rdGrants struct {
	grants map[string]bool
	down   bool
	asked  []string
}

func (g *rdGrants) CheckAllowed(_ context.Context, principal, entity, action string) error {
	g.asked = append(g.asked, principal+"|"+entity+"|"+action)
	if g.down {
		return context.DeadlineExceeded
	}
	if g.grants[principal+"|"+entity+"|"+action] {
		return nil
	}
	return authz.ErrAuthorizationDenied
}

// rdFakeStore records calls and returns the scripted result.
type rdFakeStore struct {
	entity    string // entity of any event/redrive it is asked about
	err       error
	redrive   *store.Redrive
	calls     []string
	lastReq   store.RedriveRequest
	lastActor string
}

func (f *rdFakeStore) ListParkedOutboxEvents(_ context.Context, e, _ string, _, _ int) ([]store.ParkedOutboxEvent, error) {
	f.calls = append(f.calls, "list:"+e)
	return []store.ParkedOutboxEvent{}, f.err
}
func (f *rdFakeStore) OutboxEventEntity(_ context.Context, _ string) (string, error) {
	if f.err != nil && f.entity == "" {
		return "", f.err
	}
	return f.entity, nil
}
func (f *rdFakeStore) RequeueOutboxEvent(_ context.Context, id, _, _, actor, _ string, _ store.RedrivePolicy) (*store.OutboxRequeue, error) {
	f.calls = append(f.calls, "requeue:"+id)
	f.lastActor = actor
	if f.err != nil {
		return nil, f.err
	}
	return &store.OutboxRequeue{OutboxEventID: id, RequestedBy: actor}, nil
}
func (f *rdFakeStore) RequestRedrive(_ context.Context, r store.RedriveRequest, _ store.RedrivePolicy) (*store.Redrive, error) {
	f.calls = append(f.calls, "request")
	f.lastReq = r
	f.lastActor = r.Actor
	if f.err != nil {
		return nil, f.err
	}
	return f.redrive, nil
}
func (f *rdFakeStore) PreviewRedrive(_ context.Context, r store.RedriveRequest, _ store.RedrivePolicy) (*store.RedrivePreview, error) {
	f.calls = append(f.calls, "preview")
	f.lastReq = r
	if f.err != nil {
		return nil, f.err
	}
	return &store.RedrivePreview{DryRun: true, LegalEntityID: r.Scope.LegalEntityID, Mode: "BULK", WouldRequeueCount: 30}, nil
}
func (f *rdFakeStore) GetRedrive(_ context.Context, id string) (*store.Redrive, error) {
	if f.err != nil && f.redrive == nil {
		return nil, f.err
	}
	return f.redrive, nil
}
func (f *rdFakeStore) ListRedrives(_ context.Context, e, _ string, _, _ int) ([]store.Redrive, error) {
	f.calls = append(f.calls, "listredrives:"+e)
	return []store.Redrive{}, f.err
}
func (f *rdFakeStore) DecideRedrive(_ context.Context, id string, approve bool, decider, _, _ string) (*store.Redrive, error) {
	if approve {
		f.calls = append(f.calls, "approve:"+id)
	} else {
		f.calls = append(f.calls, "reject:"+id)
	}
	f.lastActor = decider
	if f.err != nil {
		return nil, f.err
	}
	return f.redrive, nil
}

const rdEvent = "11111111-1111-1111-1111-111111111111"

func rdDo(t *testing.T, g *rdGrants, f *rdFakeStore, method, path, principal, body string) *httptest.ResponseRecorder {
	t.Helper()
	cfg := DefaultRedriveConfig()
	cfg.ConsumerInboxConfirmed = true // the Q25 gate is exercised explicitly by rdDoCfg tests
	return rdDoCfg(t, cfg, g, f, method, path, principal, body)
}

func rdDoCfg(t *testing.T, cfg RedriveConfig, g *rdGrants, f *rdFakeStore, method, path, principal, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := chi.NewRouter()
	RegisterOutboxRedriveRoutes(r, NewOutboxRedriveHandler(g, f, nil, cfg))
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	if principal != "" {
		req.Header.Set("X-Principal-Id", principal)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func rdGrant(principal, entity string, actions ...string) map[string]bool {
	m := map[string]bool{}
	for _, a := range actions {
		m[principal+"|"+entity+"|"+a] = true
	}
	return m
}

func rdCode(t *testing.T, w *httptest.ResponseRecorder, want int) {
	t.Helper()
	if w.Code != want {
		t.Fatalf("status %d, want %d: %s", w.Code, want, w.Body.String())
	}
}

func TestRedriveRoutes_Authorization(t *testing.T) {
	cases := []struct {
		name, method, path, body, action string
	}{
		{"list", "GET", "/v1/admin/outbox/parked?legal_entity_id=le-1", "", "OUTBOX_PARKED_READ"},
		{"single requeue", "POST", "/v1/admin/outbox/" + rdEvent + "/requeue", `{"reason":"fixed"}`, "OUTBOX_EVENT_REQUEUE"},
		{"scoped request", "POST", "/v1/admin/outbox/redrives", `{"legal_entity_id":"le-1","reason":"fixed"}`, "OUTBOX_REDRIVE_REQUEST"},
		{"read one", "GET", "/v1/admin/outbox/redrives/" + rdEvent, "", "OUTBOX_REDRIVE_READ"},
		{"list redrives", "GET", "/v1/admin/outbox/redrives?legal_entity_id=le-1", "", "OUTBOX_REDRIVE_READ"},
		{"approve", "POST", "/v1/admin/outbox/redrives/" + rdEvent + "/approve", `{}`, "OUTBOX_REDRIVE_APPROVE"},
		{"reject", "POST", "/v1/admin/outbox/redrives/" + rdEvent + "/reject", `{"note":"no"}`, "OUTBOX_REDRIVE_APPROVE"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			newStore := func() *rdFakeStore {
				return &rdFakeStore{entity: "le-1", redrive: &store.Redrive{RedriveID: rdEvent, LegalEntityID: "le-1", Status: "EXECUTED"}}
			}
			// no principal -> 401, store untouched
			f := newStore()
			rdCode(t, rdDo(t, &rdGrants{}, f, c.method, c.path, "", c.body), http.StatusUnauthorized)
			// principal without the grant -> 403 and the store is never asked to act
			f = newStore()
			g := &rdGrants{grants: rdGrant("op", "le-1", "SOME_OTHER_ACTION")}
			rdCode(t, rdDo(t, g, f, c.method, c.path, "op", c.body), http.StatusForbidden)
			for _, call := range f.calls {
				if !strings.HasPrefix(call, "list") {
					t.Fatalf("an unauthorized call reached the store: %v", f.calls)
				}
			}
			if len(f.calls) != 0 {
				t.Fatalf("an unauthorized call reached the store: %v", f.calls)
			}
			// the grant on ANOTHER legal entity does not help
			f = newStore()
			g = &rdGrants{grants: rdGrant("op", "le-2", c.action)}
			rdCode(t, rdDo(t, g, f, c.method, c.path, "op", c.body), http.StatusForbidden)
			// authorization-svc down fails closed
			f = newStore()
			rdCode(t, rdDo(t, &rdGrants{down: true}, f, c.method, c.path, "op", c.body), http.StatusServiceUnavailable)
			// the exact grant on the right entity is the action named in the route table
			f = newStore()
			g = &rdGrants{grants: rdGrant("op", "le-1", c.action)}
			w := rdDo(t, g, f, c.method, c.path, "op", c.body)
			if w.Code >= 400 {
				t.Fatalf("authorized call refused: %d %s (asked %v)", w.Code, w.Body.String(), g.asked)
			}
			last := g.asked[len(g.asked)-1]
			if last != "op|le-1|"+c.action {
				t.Fatalf("asked %q, want action %s on le-1", last, c.action)
			}
		})
	}
}

// Each duty is its own action: holding one never opens another.
func TestRedriveRoutes_DutiesAreSeparate(t *testing.T) {
	f := &rdFakeStore{entity: "le-1", redrive: &store.Redrive{RedriveID: rdEvent, LegalEntityID: "le-1", Status: "PENDING_APPROVAL", Mode: "BULK"}}
	requester := &rdGrants{grants: rdGrant("maker", "le-1", "OUTBOX_REDRIVE_REQUEST", "OUTBOX_REDRIVE_READ", "OUTBOX_PARKED_READ")}
	rdCode(t, rdDo(t, requester, f, "POST", "/v1/admin/outbox/redrives/"+rdEvent+"/approve", "maker", `{}`), http.StatusForbidden)
	rdCode(t, rdDo(t, requester, f, "POST", "/v1/admin/outbox/"+rdEvent+"/requeue", "maker", `{"reason":"r"}`), http.StatusForbidden)
	approver := &rdGrants{grants: rdGrant("checker", "le-1", "OUTBOX_REDRIVE_APPROVE", "OUTBOX_REDRIVE_READ")}
	rdCode(t, rdDo(t, approver, f, "POST", "/v1/admin/outbox/redrives", "checker", `{"legal_entity_id":"le-1","reason":"r"}`), http.StatusForbidden)
	if len(f.calls) != 0 {
		t.Fatalf("store reached: %v", f.calls)
	}
}

func TestRedriveRoutes_StatusMapping(t *testing.T) {
	grants := func() *rdGrants {
		return &rdGrants{grants: rdGrant("op", "le-1", "OUTBOX_PARKED_READ", "OUTBOX_EVENT_REQUEUE", "OUTBOX_REDRIVE_REQUEST", "OUTBOX_REDRIVE_APPROVE", "OUTBOX_REDRIVE_READ")}
	}
	pending := &store.Redrive{RedriveID: rdEvent, LegalEntityID: "le-1", Status: "PENDING_APPROVAL", Mode: "BULK"}
	done := &store.Redrive{RedriveID: rdEvent, LegalEntityID: "le-1", Status: "EXECUTED", Mode: "DIRECT"}

	// direct executes at once (200), bulk is accepted and waits (202)
	f := &rdFakeStore{redrive: done}
	rdCode(t, rdDo(t, grants(), f, "POST", "/v1/admin/outbox/redrives", "op", `{"legal_entity_id":"le-1","event_type":"x.y","reason":"fixed","older_than_seconds":60}`), http.StatusOK)
	if f.lastReq.Scope.EventType != "x.y" || f.lastReq.Scope.OlderThanSeconds != 60 || f.lastActor != "op" || f.lastReq.Scope.LegalEntityID != "le-1" {
		t.Fatalf("request passed to the store: %+v actor %s", f.lastReq, f.lastActor)
	}
	f = &rdFakeStore{redrive: pending}
	rdCode(t, rdDo(t, grants(), f, "POST", "/v1/admin/outbox/redrives", "op", `{"legal_entity_id":"le-1","reason":"fixed"}`), http.StatusAccepted)

	for _, c := range []struct {
		err  error
		want int
	}{
		{store.ErrRedriveNothingEligible, 409},
		{store.ErrRedriveTooLarge, 422},
		{store.ErrRedriveInvalid, 400},
	} {
		f = &rdFakeStore{err: c.err}
		rdCode(t, rdDo(t, grants(), f, "POST", "/v1/admin/outbox/redrives", "op", `{"legal_entity_id":"le-1","reason":"fixed"}`), c.want)
	}
	rdCode(t, rdDo(t, grants(), &rdFakeStore{}, "POST", "/v1/admin/outbox/redrives", "op", `{"legal_entity_id":"le-1"}`), http.StatusBadRequest)
	rdCode(t, rdDo(t, grants(), &rdFakeStore{}, "POST", "/v1/admin/outbox/redrives", "op", `{"reason":"r"}`), http.StatusBadRequest)
	rdCode(t, rdDo(t, grants(), &rdFakeStore{}, "POST", "/v1/admin/outbox/redrives", "op", `not json`), http.StatusBadRequest)

	// single requeue
	rdCode(t, rdDo(t, grants(), &rdFakeStore{entity: "le-1"}, "POST", "/v1/admin/outbox/"+rdEvent+"/requeue", "op", `{"reason":"  "}`), http.StatusBadRequest)
	for _, c := range []struct {
		entity string
		err    error
		want   int
	}{
		{"le-1", nil, 200},
		{"le-1", store.ErrOutboxEventNotParked, 409},
		{"", store.ErrOutboxEventNotFound, 404},
		{"", store.ErrOutboxEventNoEntity, 422},
	} {
		f = &rdFakeStore{entity: c.entity, err: c.err}
		rdCode(t, rdDo(t, grants(), f, "POST", "/v1/admin/outbox/"+rdEvent+"/requeue", "op", `{"reason":"fixed"}`), c.want)
	}

	// decisions: same actor 403, expired 410, decided 409, not found 404; a rejection needs a note
	for _, c := range []struct {
		err  error
		want int
	}{
		{nil, 200}, {store.ErrRedriveSameActor, 403}, {store.ErrRedriveExpired, 410}, {store.ErrRedriveAlreadyDecided, 409}, {store.ErrRedriveNotBulk, 409},
	} {
		f = &rdFakeStore{redrive: pending, err: c.err}
		rdCode(t, rdDo(t, grants(), f, "POST", "/v1/admin/outbox/redrives/"+rdEvent+"/approve", "op", `{}`), c.want)
		if f.lastActor != "op" {
			t.Fatalf("decider %q is not the authenticated principal", f.lastActor)
		}
	}
	rdCode(t, rdDo(t, grants(), &rdFakeStore{redrive: pending}, "POST", "/v1/admin/outbox/redrives/"+rdEvent+"/reject", "op", `{}`), http.StatusBadRequest)
	rdCode(t, rdDo(t, grants(), &rdFakeStore{redrive: pending}, "POST", "/v1/admin/outbox/redrives/"+rdEvent+"/reject", "op", `{"note":"thin evidence"}`), http.StatusOK)
	rdCode(t, rdDo(t, grants(), &rdFakeStore{err: store.ErrRedriveNotFound}, "GET", "/v1/admin/outbox/redrives/"+rdEvent, "op", ""), http.StatusNotFound)
	rdCode(t, rdDo(t, grants(), &rdFakeStore{}, "GET", "/v1/admin/outbox/parked", "op", ""), http.StatusBadRequest)

	// the response body of a request is the redrive
	w := rdDo(t, grants(), &rdFakeStore{redrive: pending}, "POST", "/v1/admin/outbox/redrives", "op", `{"legal_entity_id":"le-1","reason":"fixed"}`)
	var got store.Redrive
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.RedriveID != rdEvent || got.Status != "PENDING_APPROVAL" {
		t.Fatalf("body %s (%v)", w.Body.String(), err)
	}
}

func TestRedriveConfigFromEnv(t *testing.T) {
	for _, k := range []string{"OUTBOX_REDRIVE_DIRECT_LIMIT", "OUTBOX_REDRIVE_APPROVAL_TTL", "OUTBOX_REDRIVE_MAX_ROWS"} {
		t.Setenv(k, "")
	}
	c, err := RedriveConfigFromEnv()
	if err != nil || c.DirectLimit != 25 || c.ApprovalTTL != 24*time.Hour || c.MaxRows != 500 {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	t.Setenv("OUTBOX_REDRIVE_DIRECT_LIMIT", "10")
	t.Setenv("OUTBOX_REDRIVE_APPROVAL_TTL", "2h")
	t.Setenv("OUTBOX_REDRIVE_MAX_ROWS", "100")
	if c, err = RedriveConfigFromEnv(); err != nil || c.DirectLimit != 10 || c.ApprovalTTL != 2*time.Hour || c.MaxRows != 100 {
		t.Fatalf("configured: %+v %v", c, err)
	}
	for k, v := range map[string]string{
		"OUTBOX_REDRIVE_DIRECT_LIMIT": "0", "OUTBOX_REDRIVE_APPROVAL_TTL": "1m", "OUTBOX_REDRIVE_MAX_ROWS": "5",
	} {
		t.Run(k, func(t *testing.T) {
			t.Setenv("OUTBOX_REDRIVE_DIRECT_LIMIT", "10")
			t.Setenv("OUTBOX_REDRIVE_APPROVAL_TTL", "2h")
			t.Setenv("OUTBOX_REDRIVE_MAX_ROWS", "100")
			t.Setenv(k, v)
			if _, err := RedriveConfigFromEnv(); err == nil {
				t.Fatalf("%s=%s was accepted", k, v)
			}
		})
	}
	t.Setenv("OUTBOX_REDRIVE_DIRECT_LIMIT", "abc")
	if _, err := RedriveConfigFromEnv(); err == nil {
		t.Fatal("a non-numeric limit was accepted")
	}
}

func TestRedriveRoutes_DryRunAndRateLimit(t *testing.T) {
	g := &rdGrants{grants: rdGrant("op", "le-1", "OUTBOX_REDRIVE_REQUEST")}
	// a dry run needs no reason, calls only the preview, and is authorized as a redrive request
	f := &rdFakeStore{}
	w := rdDo(t, g, f, "POST", "/v1/admin/outbox/redrives", "op", `{"legal_entity_id":"le-1","dry_run":true}`)
	rdCode(t, w, http.StatusOK)
	if len(f.calls) != 1 || f.calls[0] != "preview" || f.lastReq.Actor != "op" {
		t.Fatalf("calls %v", f.calls)
	}
	var pv store.RedrivePreview
	if err := json.Unmarshal(w.Body.Bytes(), &pv); err != nil || !pv.DryRun || pv.WouldRequeueCount != 30 {
		t.Fatalf("body %s (%v)", w.Body.String(), err)
	}
	// without the grant a dry run is refused like the real request
	f = &rdFakeStore{}
	rdCode(t, rdDo(t, &rdGrants{grants: map[string]bool{}}, f, "POST", "/v1/admin/outbox/redrives", "op", `{"legal_entity_id":"le-1","dry_run":true}`), http.StatusForbidden)
	if len(f.calls) != 0 {
		t.Fatal("an unauthorized dry run reached the store")
	}
	// a real request still needs a reason
	rdCode(t, rdDo(t, g, &rdFakeStore{}, "POST", "/v1/admin/outbox/redrives", "op", `{"legal_entity_id":"le-1"}`), http.StatusBadRequest)
	// rate limit maps to 429, for both the request and the single requeue
	rdCode(t, rdDo(t, g, &rdFakeStore{err: store.ErrRedriveRateLimited}, "POST", "/v1/admin/outbox/redrives", "op", `{"legal_entity_id":"le-1","reason":"r"}`), http.StatusTooManyRequests)
	g2 := &rdGrants{grants: rdGrant("op", "le-1", "OUTBOX_EVENT_REQUEUE")}
	rdCode(t, rdDo(t, g2, &rdFakeStore{entity: "le-1", err: store.ErrRedriveRateLimited}, "POST", "/v1/admin/outbox/"+rdEvent+"/requeue", "op", `{"reason":"r"}`), http.StatusTooManyRequests)
}

func TestRedriveConfigFromEnv_CeilingsAndRateLimit(t *testing.T) {
	for _, k := range []string{"OUTBOX_REDRIVE_DIRECT_LIMIT", "OUTBOX_REDRIVE_APPROVAL_TTL", "OUTBOX_REDRIVE_MAX_ROWS", "OUTBOX_REDRIVE_RATE_LIMIT", "OUTBOX_REDRIVE_RATE_WINDOW"} {
		t.Setenv(k, "")
	}
	c, err := RedriveConfigFromEnv()
	if err != nil || c.RateLimit != 10 || c.RateWindow != time.Hour {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	for k, v := range map[string]string{
		"OUTBOX_REDRIVE_DIRECT_LIMIT": "26", "OUTBOX_REDRIVE_APPROVAL_TTL": "25h", "OUTBOX_REDRIVE_MAX_ROWS": "501",
		"OUTBOX_REDRIVE_RATE_LIMIT": "0", "OUTBOX_REDRIVE_RATE_WINDOW": "10s",
	} {
		t.Run(k, func(t *testing.T) {
			t.Setenv(k, v)
			if _, err := RedriveConfigFromEnv(); err == nil {
				t.Fatalf("%s=%s was accepted", k, v)
			}
		})
	}
	t.Setenv("OUTBOX_REDRIVE_RATE_LIMIT", "3")
	t.Setenv("OUTBOX_REDRIVE_RATE_WINDOW", "30m")
	if c, err = RedriveConfigFromEnv(); err != nil || c.RateLimit != 3 || c.RateWindow != 30*time.Minute {
		t.Fatalf("configured: %+v %v", c, err)
	}
}

// Q25: a bulk redrive is refused (409 consumer_inbox_not_confirmed) unless REDRIVE_CONSUMER_INBOX_CONFIRMED=true.
func TestRedriveRoutes_Q25_BulkGate(t *testing.T) {
	grants := func() *rdGrants {
		return &rdGrants{grants: rdGrant("op", "le-1", "OUTBOX_REDRIVE_REQUEST", "OUTBOX_REDRIVE_APPROVE")}
	}
	pending := &store.Redrive{RedriveID: rdEvent, LegalEntityID: "le-1", Status: "PENDING_APPROVAL", Mode: "BULK"}
	direct := &store.Redrive{RedriveID: rdEvent, LegalEntityID: "le-1", Status: "EXECUTED", Mode: "DIRECT"}
	off := DefaultRedriveConfig()
	on := off
	on.ConsumerInboxConfirmed = true
	if off.ConsumerInboxConfirmed {
		t.Fatal("the attestation must default to false")
	}
	body := `{"legal_entity_id":"le-1","reason":"fixed"}`

	// request: the store refuses a bulk redrive when the policy carries no attestation; the handler passes the config through
	f := &rdFakeStore{err: store.ErrRedriveConsumerInboxNotConfirmed}
	w := rdDoCfg(t, off, grants(), f, "POST", "/v1/admin/outbox/redrives", "op", body)
	rdCode(t, w, http.StatusConflict)
	if !strings.Contains(w.Body.String(), `"code":"consumer_inbox_not_confirmed"`) || !strings.Contains(w.Body.String(), "unverified operator attestation") {
		t.Fatalf("body %s", w.Body.String())
	}
	f = &rdFakeStore{redrive: pending}
	rdCode(t, rdDoCfg(t, on, grants(), f, "POST", "/v1/admin/outbox/redrives", "op", body), http.StatusAccepted)
	// direct and dry run are served with the flag off
	rdCode(t, rdDoCfg(t, off, grants(), &rdFakeStore{redrive: direct}, "POST", "/v1/admin/outbox/redrives", "op", body), http.StatusOK)
	rdCode(t, rdDoCfg(t, off, grants(), &rdFakeStore{}, "POST", "/v1/admin/outbox/redrives", "op", `{"legal_entity_id":"le-1","dry_run":true}`), http.StatusOK)

	// approval of a bulk redrive is refused with the flag off (never reaches the store); reject is not
	f = &rdFakeStore{redrive: pending}
	w = rdDoCfg(t, off, grants(), f, "POST", "/v1/admin/outbox/redrives/"+rdEvent+"/approve", "op", `{}`)
	rdCode(t, w, http.StatusConflict)
	if !strings.Contains(w.Body.String(), "consumer_inbox_not_confirmed") {
		t.Fatalf("body %s", w.Body.String())
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "approve:") {
			t.Fatal("a refused approval reached the store")
		}
	}
	rdCode(t, rdDoCfg(t, off, grants(), &rdFakeStore{redrive: pending}, "POST", "/v1/admin/outbox/redrives/"+rdEvent+"/reject", "op", `{"note":"no"}`), http.StatusOK)
	rdCode(t, rdDoCfg(t, on, grants(), &rdFakeStore{redrive: pending}, "POST", "/v1/admin/outbox/redrives/"+rdEvent+"/approve", "op", `{}`), http.StatusOK)

	// single-row requeue is unaffected
	rdCode(t, rdDoCfg(t, off, &rdGrants{grants: rdGrant("op", "le-1", "OUTBOX_EVENT_REQUEUE")}, &rdFakeStore{entity: "le-1"}, "POST", "/v1/admin/outbox/"+rdEvent+"/requeue", "op", `{"reason":"fixed"}`), http.StatusOK)
}

func TestRedriveConfigFromEnv_Q25_ConsumerInboxConfirmed(t *testing.T) {
	t.Setenv("REDRIVE_CONSUMER_INBOX_CONFIRMED", "")
	if c, err := RedriveConfigFromEnv(); err != nil || c.ConsumerInboxConfirmed {
		t.Fatalf("default: %+v %v", c, err)
	}
	for v, want := range map[string]bool{"true": true, "false": false} {
		t.Setenv("REDRIVE_CONSUMER_INBOX_CONFIRMED", v)
		if c, err := RedriveConfigFromEnv(); err != nil || c.ConsumerInboxConfirmed != want {
			t.Fatalf("%s: %+v %v", v, c, err)
		}
	}
	for _, v := range []string{"TRUE", "1", "yes", "True", "on"} {
		t.Setenv("REDRIVE_CONSUMER_INBOX_CONFIRMED", v)
		if _, err := RedriveConfigFromEnv(); err == nil {
			t.Fatalf("REDRIVE_CONSUMER_INBOX_CONFIRMED=%q was accepted", v)
		}
	}
}
