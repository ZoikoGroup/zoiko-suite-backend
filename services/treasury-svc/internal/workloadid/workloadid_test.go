package workloadid

// Tracker TR-05d4c: treasury's envelopes from identity-context: what is asked, how long one is kept, one request per
// tenant and audience at a time, and how each answer is classified.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type tokenServer struct {
	srv      *httptest.Server
	requests atomic.Int32
	mu       sync.Mutex
	forms    []map[string]string
	answer   func(n int32, form map[string]string) (int, string)
	gate     chan struct{} // when set, each request waits for it
}

func newTokenServer(t *testing.T) *tokenServer {
	t.Helper()
	ts := &tokenServer{answer: func(n int32, f map[string]string) (int, string) {
		return http.StatusOK, fmt.Sprintf(`{"access_token":"tok-%s-%s-%d","token_type":"Bearer","expires_in":300}`, f["tenant_id"], f["audience"], n)
	}}
	ts.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := ts.requests.Add(1)
		if ts.gate != nil {
			<-ts.gate
		}
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
			t.Errorf("request %s %s", r.Method, r.Header.Get("Content-Type"))
		}
		_ = r.ParseForm()
		form := map[string]string{}
		for k := range r.PostForm {
			form[k] = r.PostForm.Get(k)
		}
		ts.mu.Lock()
		ts.forms = append(ts.forms, form)
		ts.mu.Unlock()
		status, body := ts.answer(n, form)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(ts.srv.Close)
	return ts
}

func (ts *tokenServer) source() *Source {
	return New(ts.srv.URL+"/oauth2/token", "treasury-svc", ts.srv.Client())
}

func TestTR05d4c_AnEnvelopeIsAskedForOneTenantAndAudience(t *testing.T) {
	ts := newTokenServer(t)
	s := ts.source()
	tok, err := s.Token(context.Background(), " tenant-a ", "general-ledger-svc")
	if err != nil || tok != "tok-tenant-a-general-ledger-svc-1" {
		t.Fatalf("%q %v", tok, err)
	}
	f := ts.forms[0]
	if len(f) != 4 || f["grant_type"] != "client_credentials" || f["client_id"] != "treasury-svc" || f["tenant_id"] != "tenant-a" ||
		f["audience"] != "general-ledger-svc" {
		t.Fatalf("form %v", f)
	}
}

func TestTR05d4c_AnEnvelopeIsKeptUntilAFifthOfItsLifeIsLeft(t *testing.T) {
	ts := newTokenServer(t)
	s := ts.source()
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	ctx := context.Background()
	first, _ := s.Token(ctx, "t1", "general-ledger-svc")
	now = now.Add(239 * time.Second) // 300 s envelope: kept for 240 s
	if again, _ := s.Token(ctx, "t1", "general-ledger-svc"); again != first || ts.requests.Load() != 1 {
		t.Fatalf("within its life: %q, %d requests", again, ts.requests.Load())
	}
	now = now.Add(time.Second)
	if renewed, _ := s.Token(ctx, "t1", "general-ledger-svc"); renewed == first || ts.requests.Load() != 2 {
		t.Fatalf("at four fifths: %q, %d requests", renewed, ts.requests.Load())
	}
	// Each tenant and each audience has its own envelope: one is never sent for another.
	a, _ := s.Token(ctx, "t2", "general-ledger-svc")
	b, _ := s.Token(ctx, "t1", "intercompany-accounting-svc")
	if a != "tok-t2-general-ledger-svc-3" || b != "tok-t1-intercompany-accounting-svc-4" {
		t.Fatalf("separate envelopes %q %q", a, b)
	}
}

func TestTR05d4c_AShortLivedEnvelopeIsNotKept(t *testing.T) {
	ts := newTokenServer(t)
	ts.answer = func(n int32, _ map[string]string) (int, string) {
		return http.StatusOK, fmt.Sprintf(`{"access_token":"tok-%d","expires_in":1}`, n)
	}
	s := ts.source()
	ctx := context.Background()
	if tok, err := s.Token(ctx, "t1", "a"); err != nil || tok != "tok-1" {
		t.Fatalf("%q %v", tok, err)
	}
	// 1 s less a fifth is still kept for 800 ms; a later clock asks again.
	s.now = func() time.Time { return time.Now().Add(time.Second) }
	if tok, _ := s.Token(ctx, "t1", "a"); tok != "tok-2" {
		t.Fatalf("expired kept: %q", tok)
	}
}

func TestTR05d4c_OneRequestPerTenantAndAudienceAtATime(t *testing.T) {
	ts := newTokenServer(t)
	ts.gate = make(chan struct{})
	s := ts.source()
	const callers = 20
	var wg sync.WaitGroup
	got := make([]string, callers)
	errs := make([]error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got[i], errs[i] = s.Token(context.Background(), "t1", "general-ledger-svc")
		}(i)
	}
	// Let the one request in flight finish once every caller is waiting on it.
	deadline := time.Now().Add(5 * time.Second)
	for ts.requests.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	close(ts.gate)
	wg.Wait()
	if n := ts.requests.Load(); n != 1 {
		t.Fatalf("%d requests for one tenant and audience", n)
	}
	for i := range got {
		if errs[i] != nil || got[i] != "tok-t1-general-ledger-svc-1" {
			t.Fatalf("caller %d: %q %v", i, got[i], errs[i])
		}
	}
}

func TestTR05d4c_AWaitingCallerGivesUpWithItsContext(t *testing.T) {
	ts := newTokenServer(t)
	ts.gate = make(chan struct{})
	defer close(ts.gate)
	s := ts.source()
	go func() { _, _ = s.Token(context.Background(), "t1", "a") }()
	deadline := time.Now().Add(5 * time.Second)
	for ts.requests.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := s.Token(ctx, "t1", "a"); !errors.Is(err, ErrUnavailable) || time.Since(start) > 2*time.Second {
		t.Fatalf("waiting caller: %v after %s", err, time.Since(start))
	}
}

func TestTR05d4c_InvalidateDropsOnlyTheRefusedEnvelope(t *testing.T) {
	ts := newTokenServer(t)
	s := ts.source()
	ctx := context.Background()
	first, _ := s.Token(ctx, "t1", "a")
	s.Invalidate("t1", "a", "some-older-token")
	if again, _ := s.Token(ctx, "t1", "a"); again != first {
		t.Fatalf("a newer envelope was dropped: %q", again)
	}
	s.Invalidate("t1", "a", first)
	if renewed, _ := s.Token(ctx, "t1", "a"); renewed == first || ts.requests.Load() != 2 {
		t.Fatalf("refused envelope kept: %q", renewed)
	}
	s.Invalidate("unknown", "a", first) // nothing cached: no effect, no panic
}

func TestTR05d4c_EveryAnswerIsClassified(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		want   error
		detail string
	}{
		"not enrolled":      {400, `{"error":"unauthorized_client","error_description":"the workload is not enrolled in this tenant"}`, ErrRefused, "not enrolled"},
		"without its cert":  {401, `{"error":"invalid_client"}`, ErrRefused, "invalid_client"},
		"audience not its":  {400, `{"error":"invalid_target"}`, ErrRefused, "invalid_target"},
		"forbidden":         {403, ``, ErrRefused, "403"},
		"enrolment outage":  {503, `{"error":"temporarily_unavailable"}`, ErrUnavailable, "temporarily_unavailable"},
		"server error":      {500, ``, ErrUnavailable, "500"},
		"rate limited":      {429, ``, ErrUnavailable, "429"},
		"timeout":           {408, ``, ErrUnavailable, "408"},
		"no envelope":       {200, `{"expires_in":300}`, ErrUnavailable, "without an envelope"},
		"no lifetime":       {200, `{"access_token":"x"}`, ErrUnavailable, "without an envelope"},
		"negative lifetime": {200, `{"access_token":"x","expires_in":-5}`, ErrUnavailable, "without an envelope"},
		"not json":          {200, `<html>`, ErrUnavailable, "without an envelope"},
	} {
		t.Run(name, func(t *testing.T) {
			ts := newTokenServer(t)
			ts.answer = func(int32, map[string]string) (int, string) { return tc.status, tc.body }
			tok, err := ts.source().Token(context.Background(), "t1", "a")
			if tok != "" || !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.detail) {
				t.Fatalf("%q %v", tok, err)
			}
		})
	}
	// No answer at all.
	if _, err := New("http://127.0.0.1:1/oauth2/token", "treasury-svc", &http.Client{Timeout: time.Second}).Token(context.Background(), "t1", "a"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unreachable: %v", err)
	}
	// A refusal is not kept: the next call asks again.
	ts := newTokenServer(t)
	ts.answer = func(n int32, f map[string]string) (int, string) {
		if n == 1 {
			return 400, `{"error":"unauthorized_client"}`
		}
		return http.StatusOK, `{"access_token":"ok","expires_in":300}`
	}
	s := ts.source()
	if _, err := s.Token(context.Background(), "t1", "a"); !errors.Is(err, ErrRefused) {
		t.Fatal(err)
	}
	if tok, err := s.Token(context.Background(), "t1", "a"); err != nil || tok != "ok" {
		t.Fatalf("after enrolment: %q %v", tok, err)
	}
}

func TestTR05d4c_ATenantAndAnAudienceAreRequired(t *testing.T) {
	ts := newTokenServer(t)
	s := ts.source()
	for _, c := range [][2]string{{"", "a"}, {"  ", "a"}, {"t1", ""}} {
		if _, err := s.Token(context.Background(), c[0], c[1]); !errors.Is(err, ErrRefused) {
			t.Fatalf("%q: %v", c, err)
		}
	}
	if ts.requests.Load() != 0 {
		t.Fatalf("asked identity-context without a tenant or audience")
	}
}

func TestTR05d4c_TheCacheIsBounded(t *testing.T) {
	ts := newTokenServer(t)
	ts.answer = func(n int32, _ map[string]string) (int, string) {
		return http.StatusOK, fmt.Sprintf(`{"access_token":"tok-%d","expires_in":300}`, n)
	}
	s := ts.source()
	now := time.Now()
	s.now = func() time.Time { return now }
	for i := 0; i < maxEntries; i++ {
		s.entries[fmt.Sprintf("old-%d\x00a", i)] = &entry{sem: make(chan struct{}, 1), token: "x", until: now.Add(-time.Second)}
	}
	s.entries["live\x00a"] = &entry{sem: make(chan struct{}, 1), token: "live", until: now.Add(time.Minute)}
	if _, err := s.Token(context.Background(), "t1", "a"); err != nil {
		t.Fatal(err)
	}
	if len(s.entries) != 2 || s.entries["live\x00a"] == nil {
		t.Fatalf("%d entries after pruning", len(s.entries))
	}
}
