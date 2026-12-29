package handler_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"zoiko.io/payment-run-svc/internal/domain"
)

// Tracker ID-06: CreateRun under an Idempotency-Key. A retry after a lost response returns the run the first attempt
// created, instead of 409 "already used by another run" for the caller's own run.

type runResp struct {
	Run          domain.PaymentRun       `json:"run"`
	Instructions []domain.RunInstruction `json:"instructions"`
}

func postRun(e *env, req domain.CreateRunRequest, tenant, key string) (int, runResp, http.Header, string) {
	w := doRequestHeaders(e.router, http.MethodPost, "/ap11/runs/", req, tenant, map[string]string{"Idempotency-Key": key})
	var out runResp
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out, w.Header(), w.Body.String()
}

func createdEvents(e *env) int {
	n := 0
	for _, evs := range e.store.events {
		for _, ev := range evs {
			if ev.EventType == domain.EventRunCreated {
				n++
			}
		}
	}
	return n
}

func TestCreateRun_IdempotencyKeyRequired(t *testing.T) {
	for name, key := range map[string]string{"missing": "", "blank": "  ", "over limit": strings.Repeat("k", 256)} {
		t.Run(name, func(t *testing.T) {
			e := newEnv()
			e.add("auth-k", 100)
			if code, _, _, body := postRun(e, runRequest("auth-k"), testTenant, key); code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d: %s", code, body)
			}
			if len(e.store.runs) != 0 {
				t.Fatalf("a rejected request created a run")
			}
		})
	}
}

func TestCreateRun_RetryReturnsTheFirstRun(t *testing.T) {
	e := newEnv()
	e.addAuthorization("auth-r", testTenant, payeeLine{payee: "p1", net: 60}, payeeLine{payee: "p2", net: 40})
	code, first, hdr, body := postRun(e, runRequest("auth-r"), testTenant, "run-key-1")
	if code != http.StatusCreated || hdr.Get("Idempotent-Replay") != "" || len(first.Instructions) != 2 {
		t.Fatalf("first: expected 201 with 2 instructions, got %d: %s", code, body)
	}
	for i := 0; i < 2; i++ {
		code, again, hdr, body := postRun(e, runRequest("auth-r"), testTenant, "run-key-1")
		if code != http.StatusOK || hdr.Get("Idempotent-Replay") != "true" || again.Run.RunID != first.Run.RunID {
			t.Fatalf("retry %d: expected 200 replay of %s, got %d: %s", i, first.Run.RunID, code, body)
		}
		if len(again.Instructions) != 2 || again.Instructions[0].InstructionID != first.Instructions[0].InstructionID {
			t.Fatalf("retry %d: instructions differ from the first answer: %s", i, body)
		}
	}
	if len(e.store.runs) != 1 || createdEvents(e) != 1 {
		t.Fatalf("expected 1 run and 1 created event, got %d and %d", len(e.store.runs), createdEvents(e))
	}
}

// The replay is answered from the claim before AP-10 and AP-09 are called: they may be down, or the authorization the
// first attempt used may no longer read as eligible.
func TestCreateRun_RetryAnsweredWhileDependenciesFail(t *testing.T) {
	e := newEnv()
	e.add("auth-d", 100)
	_, first, _, _ := postRun(e, runRequest("auth-d"), testTenant, "run-key-d")
	delete(e.auth.auths, "auth-d")
	delete(e.proposals.props, "prop-auth-d")
	code, again, _, body := postRun(e, runRequest("auth-d"), testTenant, "run-key-d")
	if code != http.StatusOK || again.Run.RunID != first.Run.RunID {
		t.Fatalf("expected 200 replay of %s, got %d: %s", first.Run.RunID, code, body)
	}
}

func TestCreateRun_SameKeyDifferentRequestConflicts(t *testing.T) {
	changes := map[string]func(*domain.CreateRunRequest){
		"value date":      func(q *domain.CreateRunRequest) { q.ValueDate = q.ValueDate.Add(24 * time.Hour) },
		"paying account":  func(q *domain.CreateRunRequest) { q.PayingBankAccountRef = "other-acct" },
		"method":          func(q *domain.CreateRunRequest) { q.PaymentMethod = "WIRE" },
		"authorizations":  func(q *domain.CreateRunRequest) { q.AuthorizationIDs = append(q.AuthorizationIDs, "auth-c2") },
		"currency":        func(q *domain.CreateRunRequest) { q.Currency = "EUR" },
		"legal entity id": func(q *domain.CreateRunRequest) { q.LegalEntityID = "le-ap11-2" },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			e := newEnv()
			e.add("auth-c", 100)
			e.add("auth-c2", 50)
			postRun(e, runRequest("auth-c"), testTenant, "reused-key")
			req := runRequest("auth-c")
			change(&req)
			if code, _, _, body := postRun(e, req, testTenant, "reused-key"); code != http.StatusConflict {
				t.Fatalf("expected 409, got %d: %s", code, body)
			}
			if len(e.store.runs) != 1 {
				t.Fatalf("a conflict created a run: %d runs", len(e.store.runs))
			}
		})
	}
}

// The handler builds the same run from [a, b], [b, a] and [a, a, b]: they are the same request.
func TestCreateRun_AuthorizationOrderAndDuplicatesAreTheSameRequest(t *testing.T) {
	e := newEnv()
	e.add("auth-a", 10)
	e.add("auth-b", 20)
	_, first, _, _ := postRun(e, runRequest("auth-a", "auth-b"), testTenant, "order-key")
	for _, ids := range [][]string{{"auth-b", "auth-a"}, {"auth-a", "auth-a", "auth-b"}} {
		code, again, _, body := postRun(e, runRequest(ids...), testTenant, "order-key")
		if code != http.StatusOK || again.Run.RunID != first.Run.RunID {
			t.Fatalf("%v: expected 200 replay, got %d: %s", ids, code, body)
		}
	}
}

// A NEW key over an authorization already in a run is still refused: only the same key replays.
func TestCreateRun_NewKeyForAUsedAuthorizationStillConflicts(t *testing.T) {
	e := newEnv()
	e.add("auth-u", 100)
	postRun(e, runRequest("auth-u"), testTenant, "key-1")
	code, _, _, body := postRun(e, runRequest("auth-u"), testTenant, "key-2")
	if code != http.StatusConflict || !strings.Contains(body, "already used by another run") {
		t.Fatalf("expected 409 already used by another run, got %d: %s", code, body)
	}
}

func TestCreateRun_KeyIsScopedToTenant(t *testing.T) {
	e := newEnv()
	e.add("auth-t1", 100)
	e.addAuthorization("auth-t2", "tenant-ap11-2", payeeLine{payee: "p", net: 100})
	_, a, _, _ := postRun(e, runRequest("auth-t1"), testTenant, "shared-key")
	code, b, _, body := postRun(e, runRequest("auth-t2"), "tenant-ap11-2", "shared-key")
	if code != http.StatusCreated || a.Run.RunID == b.Run.RunID {
		t.Fatalf("another tenant's first use of the key must create its own run, got %d: %s", code, body)
	}
}

func TestCreateRun_NoTenantRejected(t *testing.T) {
	e := newEnv()
	e.add("auth-n", 100)
	if code, _, _, body := postRun(e, runRequest("auth-n"), "", "no-tenant-key"); code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d: %s", code, body)
	}
	if len(e.store.runs) != 0 {
		t.Fatalf("a tenantless run was created")
	}
}

func TestCreateRun_ReplayStillRequiresAuthorization(t *testing.T) {
	e := newEnv()
	e.add("auth-z", 100)
	postRun(e, runRequest("auth-z"), testTenant, "authz-key")
	e.authz.deny = true
	if code, _, _, body := postRun(e, runRequest("auth-z"), testTenant, "authz-key"); code != http.StatusForbidden {
		t.Fatalf("expected 403 for an unauthorized replay, got %d: %s", code, body)
	}
}
