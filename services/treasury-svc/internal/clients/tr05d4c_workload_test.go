package clients_test

// Tracker TR-05d4c (ZS-FIN-CTO-003 Q12): a return's correction reaches general-ledger-svc and
// intercompany-accounting-svc as treasury's own workload, over real mutual TLS. identity-context and the two workload
// ports are stand-ins that check what the real ones check: the client certificate, and an envelope issued for the
// tenant and the service's own audience and bound to the certificate presented with it.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"zoiko.io/identity-envelope/mtlsclient"
	"zoiko.io/treasury-svc/internal/clients"
	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/workloadid"
)

type wlPKI struct {
	key   *ecdsa.PrivateKey
	ca    *x509.Certificate
	caPEM []byte
	pool  *x509.CertPool
}

func newWLPKI(t *testing.T) *wlPKI {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "platform-ca"}, IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(der)
	p := &wlPKI{key: k, ca: ca, caPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pool: x509.NewCertPool()}
	p.pool.AddCert(ca)
	return p
}

// issue returns the certificate and key as PEM, for cn, valid for 127.0.0.1.
func (p *wlPKI) issue(t *testing.T, cn string, usage x509.ExtKeyUsage) (certPEM, keyPEM []byte) {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		ExtKeyUsage: []x509.ExtKeyUsage{usage}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.ca, &k.PublicKey, p.key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(k)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
}

func (p *wlPKI) server(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	c, k := p.issue(t, "127.0.0.1", x509.ExtKeyUsageServerAuth)
	pair, err := tls.X509KeyPair(c, k)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, ClientCAs: p.pool, ClientAuth: tls.RequireAndVerifyClientCert, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func thumb(c *x509.Certificate) string {
	s := sha256.Sum256(c.Raw)
	return hex.EncodeToString(s[:8])
}

type wlRequest struct {
	method, path, auth, principal, tenant, correlation string
	body                                               map[string]any
}

type wlRig struct {
	t        *testing.T
	pki      *wlPKI
	identity *mtlsclient.Identity
	hc       *http.Client
	tc       *clients.TransferClients
	enrolled map[string]bool
	mu       sync.Mutex
	tokens   int
	gl, ic   []wlRequest
	plain    []wlRequest // forwarded to general-ledger-svc's plaintext port
	plainIC  []wlRequest // forwarded to intercompany-accounting-svc's
	glCloses bool        // general-ledger-svc's port closes every connection after answering
	glAnswer func(r wlRequest) (int, string)
	icAnswer func(r wlRequest) (int, string) // intercompany-accounting-svc's workload port (TR-05b2)
	idSrv    *httptest.Server
}

func record(r *http.Request) wlRequest {
	q := wlRequest{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization"), principal: r.Header.Get("X-Principal-Id"),
		tenant: r.Header.Get("X-Tenant-Id"), correlation: r.Header.Get("X-Correlation-ID")}
	if b, _ := io.ReadAll(r.Body); len(b) > 0 {
		d := json.NewDecoder(strings.NewReader(string(b)))
		d.UseNumber()
		_ = d.Decode(&q.body)
	}
	return q
}

// newWLRig: treasury's certificate (CN treasury-svc) is loaded; identity-context issues "tok|tenant|audience|thumb|n"
// to treasury-svc for an enrolled tenant; each workload port admits only an envelope for its audience, the request's
// tenant and the certificate presented, else 401 invalid_dpop_proof (as the identity gate answers a binding mismatch).
func newWLRig(t *testing.T, forward ...string) *wlRig {
	t.Helper()
	rg := &wlRig{t: t, pki: newWLPKI(t), enrolled: map[string]bool{"t1": true, "t2": true}}
	rg.identity = mtlsclient.New(mtlsclient.Options{ServiceName: "treasury-svc"}, zap.NewNop())
	rg.load()
	rg.hc = rg.identity.HTTPClient(5 * time.Second)

	rg.idSrv = rg.pki.server(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer := r.TLS.PeerCertificates[0]
		_ = r.ParseForm()
		rg.mu.Lock()
		rg.tokens++
		n := rg.tokens
		rg.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		tenant := r.PostForm.Get("tenant_id")
		switch {
		case peer.Subject.CommonName != "treasury-svc" || r.PostForm.Get("client_id") != "treasury-svc":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
		case tenant == "down":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"temporarily_unavailable"}`))
		case !rg.enrolled[tenant]:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"unauthorized_client","error_description":"the workload is not enrolled in this tenant"}`))
		default:
			tok := strings.Join([]string{tenant, r.PostForm.Get("audience"), thumb(peer), fmt.Sprint(n)}, "|")
			_, _ = fmt.Fprintf(w, `{"access_token":%q,"token_type":"Bearer","expires_in":300}`, tok)
		}
	}))
	port := func(audience string, seen *[]wlRequest, answer func(wlRequest) (int, string)) *httptest.Server {
		return rg.pki.server(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := record(r)
			rg.mu.Lock()
			*seen = append(*seen, q)
			rg.mu.Unlock()
			parts := strings.Split(strings.TrimPrefix(q.auth, "Bearer "), "|")
			w.Header().Set("Content-Type", "application/json")
			if audience == clients.AudienceLedger && rg.glCloses {
				w.Header().Set("Connection", "close")
			}
			if len(parts) != 4 || parts[0] != q.tenant || parts[1] != audience || parts[2] != thumb(r.TLS.PeerCertificates[0]) || q.principal != "" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"invalid_dpop_proof"}`))
				return
			}
			status, body := answer(q)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
	}
	gl := port(clients.AudienceLedger, &rg.gl, func(q wlRequest) (int, string) {
		if rg.glAnswer != nil {
			return rg.glAnswer(q)
		}
		switch {
		case strings.HasPrefix(q.path, "/v1/journals/"):
			return 200, `{"journal_id":"j-orig","tenant_id":"t1","legal_entity_id":"ent-a","status":"FINALIZED","currency_code":"USD","lines":[]}`
		default:
			return 200, `{"journal_id":"j-corr","status":"COMMITTED"}`
		}
	})
	ic := port(clients.AudienceIntercompany, &rg.ic, func(q wlRequest) (int, string) {
		switch {
		case rg.icAnswer != nil:
			return rg.icAnswer(q)
		case q.path == "/v1/intercompany/entries":
			return 201, `{"intercompany_entry_id":"ic-pair"}`
		}
		return 201, `{"correction_id":"ic-corr"}`
	})
	plainServer := func(seen *[]wlRequest) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := record(r)
			rg.mu.Lock()
			*seen = append(*seen, q)
			rg.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasPrefix(q.path, "/v1/journals/"):
				_, _ = w.Write([]byte(`{"journal_id":"j-orig","lines":[]}`))
			case q.path == "/v1/intercompany/entries":
				_, _ = w.Write([]byte(`{"intercompany_entry_id":"ic-pair"}`))
			case strings.HasPrefix(q.path, "/v1/intercompany/"):
				_, _ = w.Write([]byte(`{"correction_id":"ic-corr"}`))
			default:
				_, _ = w.Write([]byte(`{"journal_id":"j-corr","status":"COMMITTED"}`))
			}
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	plain, plainIC := plainServer(&rg.plain), plainServer(&rg.plainIC)
	rg.tc = clients.NewTransferClients(plain.URL, plain.URL, plainIC.URL, plain.URL, zap.NewNop()).WithWorkloadIdentity(clients.WorkloadIdentity{
		Tokens: workloadid.New(rg.idSrv.URL+"/oauth2/token", "treasury-svc", rg.hc), HTTP: rg.hc,
		LedgerURL: gl.URL + "/", IntercompanyURL: ic.URL, ForwardTenants: forward,
	})
	return rg
}

func (rg *wlRig) load() {
	c, k := rg.pki.issue(rg.t, "treasury-svc", x509.ExtKeyUsageClientAuth)
	if err := rg.identity.Load(c, k, rg.pki.caPEM); err != nil {
		rg.t.Fatal(err)
	}
}

// correct runs every call of a correction for tenant, as the person ops-1.
func (rg *wlRig) correct(tenant string) error {
	ctx := context.Background()
	if _, err := rg.tc.GetLedgerJournal(ctx, tenant, "ops-1", "corr-1", "j-orig"); err != nil {
		return err
	}
	if _, _, err := rg.tc.FindReturnCorrectionJournal(ctx, tenant, "ops-1", "corr-1", "treasury-return:ret-1"); err != nil {
		return err
	}
	if _, err := rg.tc.PostReturnCorrection(ctx, tenant, "ops-1", "corr-1", tr05d3Posting()); err != nil {
		return err
	}
	if _, err := rg.tc.OpenIntercompanyCorrection(ctx, tenant, "ops-1", "corr-1", "ic-1", "treasury-return:ret-1", "400", "returned", "stmt-7"); err != nil {
		return err
	}
	return rg.tc.RecordIntercompanySourceLeg(ctx, tenant, "ops-1", "corr-1", "ic-corr", "j-corr", "stmt-7")
}

func TestTR05d4c_TreasuryCorrectsAsItsOwnWorkload(t *testing.T) {
	rg := newWLRig(t)
	if err := rg.correct("t1"); err != nil {
		t.Fatal(err)
	}
	if rg.tc.ReturnCorrectionIdentity("t1") != domain.CorrectionIdentityWorkload {
		t.Fatal("identity")
	}
	if len(rg.plain)+len(rg.plainIC) != 0 {
		t.Fatalf("forwarded calls %+v %+v", rg.plain, rg.plainIC)
	}
	paths := []string{}
	for _, q := range append(append([]wlRequest{}, rg.gl...), rg.ic...) {
		paths = append(paths, q.method+" "+q.path)
		// No person's principal: the envelope's principal is treasury's; the tenant is the envelope's own.
		if q.principal != "" || q.tenant != "t1" || q.correlation != "corr-1" || !strings.HasPrefix(q.auth, "Bearer t1|") {
			t.Fatalf("request %+v", q)
		}
	}
	if got := strings.Join(paths, ","); got != "GET /v1/journals/j-orig,GET /v1/postings/by-source,POST /v1/postings/events,"+
		"POST /v1/intercompany/entries/ic-1/corrections,POST /v1/intercompany/corrections/ic-corr/legs" {
		t.Fatalf("paths %s", got)
	}
	// The person who ran it is named as the accountable actor on every write.
	if corr := rg.gl[2].body["correction"].(map[string]any); corr["accountable_actor_id"] != "ops-1" {
		t.Fatalf("GL correction %+v", corr)
	}
	if rg.ic[0].body["accountable_actor_id"] != "ops-1" || rg.ic[1].body["accountable_actor_id"] != "ops-1" {
		t.Fatalf("IC bodies %+v %+v", rg.ic[0].body, rg.ic[1].body)
	}
	// One envelope per audience, reused across the calls.
	if rg.tokens != 2 {
		t.Fatalf("%d envelopes", rg.tokens)
	}
	// Another tenant gets its own envelopes: one tenant's is never presented for another.
	if err := rg.correct("t2"); err != nil {
		t.Fatal(err)
	}
	if rg.tokens != 4 || !strings.HasPrefix(rg.gl[len(rg.gl)-1].auth, "Bearer t2|") {
		t.Fatalf("t2: %d envelopes, %q", rg.tokens, rg.gl[len(rg.gl)-1].auth)
	}
}

func TestTR05d4c_AListedTenantStillForwardsAsBefore(t *testing.T) {
	rg := newWLRig(t, "t-legacy", " ")
	if err := rg.correct("t-legacy"); err != nil {
		t.Fatal(err)
	}
	if rg.tc.ReturnCorrectionIdentity("t-legacy") != domain.CorrectionIdentityForwarded || rg.tc.ReturnCorrectionIdentity("t1") != domain.CorrectionIdentityWorkload {
		t.Fatal("identity")
	}
	if len(rg.gl)+len(rg.ic) != 0 || rg.tokens != 0 || len(rg.plain) != 3 || len(rg.plainIC) != 2 {
		t.Fatalf("workload %d/%d, envelopes %d, plain %d/%d", len(rg.gl), len(rg.ic), rg.tokens, len(rg.plain), len(rg.plainIC))
	}
	for _, q := range append(append([]wlRequest{}, rg.plain...), rg.plainIC...) {
		// The interim request, unchanged: the person's principal, no envelope, no accountable actor.
		if q.principal != "ops-1" || q.auth != "" || q.tenant != "t-legacy" {
			t.Fatalf("forwarded %+v", q)
		}
		if q.body != nil && q.body["accountable_actor_id"] != nil {
			t.Fatalf("forwarded body names an actor %+v", q.body)
		}
		if c, ok := q.body["correction"].(map[string]any); ok && c["accountable_actor_id"] != nil {
			t.Fatalf("forwarded correction names an actor %+v", c)
		}
	}
	// Without a workload configured at all, everything forwards.
	plainOnly := clients.NewTransferClients("http://x", "http://x", "http://x", "http://x", zap.NewNop())
	if plainOnly.ReturnCorrectionIdentity("t1") != domain.CorrectionIdentityForwarded {
		t.Fatal("unconfigured")
	}
}

func TestTR05d4c_WithoutAnEnvelopeNothingIsSentAndNothingForwarded(t *testing.T) {
	for name, tc := range map[string]struct {
		tenant string
		setup  func(rg *wlRig)
		want   error
	}{
		"tenant not enrolled":          {"t-new", nil, domain.ErrWorkloadIdentityRefused},
		"enrolment unreadable":         {"down", nil, domain.ErrWorkloadIdentityUnavailable},
		"identity-context unreachable": {"t1", func(rg *wlRig) { rg.idSrv.Close() }, domain.ErrWorkloadIdentityUnavailable},
		"certificate not issued yet": {"t1", func(rg *wlRig) {
			rg.identity = mtlsclient.New(mtlsclient.Options{ServiceName: "treasury-svc"}, zap.NewNop())
			hc := rg.identity.HTTPClient(5 * time.Second)
			rg.tc.WithWorkloadIdentity(clients.WorkloadIdentity{Tokens: workloadid.New(rg.idSrv.URL+"/oauth2/token", "treasury-svc", hc), HTTP: hc,
				LedgerURL: "https://127.0.0.1:1", IntercompanyURL: "https://127.0.0.1:1"})
		}, domain.ErrWorkloadIdentityUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			rg := newWLRig(t)
			if tc.setup != nil {
				tc.setup(rg)
			}
			ctx := context.Background()
			calls := map[string]error{}
			_, calls["journal"] = rg.tc.GetLedgerJournal(ctx, tc.tenant, "ops-1", "c", "j-orig")
			_, _, calls["by-source"] = rg.tc.FindReturnCorrectionJournal(ctx, tc.tenant, "ops-1", "c", "treasury-return:ret-1")
			_, calls["post"] = rg.tc.PostReturnCorrection(ctx, tc.tenant, "ops-1", "c", tr05d3Posting())
			_, calls["open"] = rg.tc.OpenIntercompanyCorrection(ctx, tc.tenant, "ops-1", "c", "ic-1", "r", "1", "x", "y")
			calls["leg"] = rg.tc.RecordIntercompanySourceLeg(ctx, tc.tenant, "ops-1", "c", "ic", "j", "y")
			for call, err := range calls {
				if !errors.Is(err, tc.want) {
					t.Errorf("%s: %v, want %v", call, err, tc.want)
				}
				if errors.Is(err, domain.ErrLedgerRefused) || errors.Is(err, domain.ErrGLServiceUnavailable) ||
					errors.Is(err, domain.ErrIntercompanyRefused) || errors.Is(err, domain.ErrIntercompanyServiceUnavailable) {
					t.Errorf("%s: an identity failure reported as the receiving service's: %v", call, err)
				}
			}
			if len(rg.gl)+len(rg.ic)+len(rg.plain)+len(rg.plainIC) != 0 {
				t.Fatalf("sent: workload %d/%d, forwarded %d/%d", len(rg.gl), len(rg.ic), len(rg.plain), len(rg.plainIC))
			}
		})
	}
}

func TestTR05d4c_ARenewedCertificateGetsANewEnvelope(t *testing.T) {
	rg := newWLRig(t)
	ctx := context.Background()
	if _, err := rg.tc.GetLedgerJournal(ctx, "t1", "ops-1", "c", "j-orig"); err != nil {
		t.Fatal(err)
	}
	// The certificate is renewed and the pooled connections are gone: the cached envelope is bound to the old one.
	rg.load()
	rg.hc.CloseIdleConnections()
	if _, err := rg.tc.GetLedgerJournal(ctx, "t1", "ops-1", "c", "j-orig"); err != nil {
		t.Fatalf("after renewal: %v", err)
	}
	if len(rg.gl) != 3 || rg.tokens != 2 || rg.gl[1].auth == rg.gl[2].auth {
		t.Fatalf("%d GL requests, %d envelopes", len(rg.gl), rg.tokens)
	}

	// Renewed while a connection to identity-context is still pooled with the old certificate (the receiving port
	// opens a new connection every time): the refused envelope's replacement must not be asked over that connection,
	// or it would be bound to the old certificate too.
	rg = newWLRig(t)
	rg.glCloses = true
	if _, err := rg.tc.GetLedgerJournal(ctx, "t1", "ops-1", "c", "j-orig"); err != nil {
		t.Fatal(err)
	}
	rg.load()
	if _, err := rg.tc.GetLedgerJournal(ctx, "t1", "ops-1", "c", "j-orig"); err != nil {
		t.Fatalf("renewal with a pooled identity-context connection: %v", err)
	}
	if len(rg.gl) != 3 || rg.tokens != 2 {
		t.Fatalf("pooled: %d GL requests, %d envelopes", len(rg.gl), rg.tokens)
	}
}

func TestTR05d4c_AnEnvelopeRefusedTwiceIsTheServicesRefusal(t *testing.T) {
	rg := newWLRig(t)
	rg.glAnswer = func(wlRequest) (int, string) { return http.StatusUnauthorized, `{"error":"invalid_token"}` }
	_, err := rg.tc.PostReturnCorrection(context.Background(), "t1", "ops-1", "c", tr05d3Posting())
	if !errors.Is(err, domain.ErrLedgerRefused) || !strings.Contains(err.Error(), "invalid_token") {
		t.Fatalf("%v", err)
	}
	// Tried once more with a new envelope, then given up: never a loop, never forwarded.
	if len(rg.gl) != 2 || rg.tokens != 2 || len(rg.plain)+len(rg.plainIC) != 0 {
		t.Fatalf("%d GL requests, %d envelopes, %d forwarded", len(rg.gl), rg.tokens, len(rg.plain)+len(rg.plainIC))
	}
	// Any other refusal is not retried.
	rg = newWLRig(t)
	rg.glAnswer = func(wlRequest) (int, string) { return http.StatusForbidden, `{"error":"workload_scope"}` }
	if _, err := rg.tc.PostReturnCorrection(context.Background(), "t1", "ops-1", "c", tr05d3Posting()); !errors.Is(err, domain.ErrLedgerRefused) || len(rg.gl) != 1 {
		t.Fatalf("403: %v after %d requests", err, len(rg.gl))
	}
}

func TestTR05d4c_AConflictUnderTheReturnsSourceEventIsToldApart(t *testing.T) {
	rg := newWLRig(t)
	rg.glAnswer = func(wlRequest) (int, string) {
		return http.StatusConflict, `{"error":"source_event_conflict","message":"different"}`
	}
	_, err := rg.tc.PostReturnCorrection(context.Background(), "t1", "ops-1", "c", tr05d3Posting())
	if !errors.Is(err, domain.ErrLedgerSourceEventConflict) || !errors.Is(err, domain.ErrLedgerRefused) {
		t.Fatalf("%v", err)
	}
	rg.glAnswer = func(wlRequest) (int, string) { return http.StatusConflict, `{"error":"idempotency_conflict"}` }
	if _, err := rg.tc.PostReturnCorrection(context.Background(), "t1", "ops-1", "c", tr05d3Posting()); errors.Is(err, domain.ErrLedgerSourceEventConflict) || !errors.Is(err, domain.ErrLedgerRefused) {
		t.Fatalf("another 409: %v", err)
	}
}

func TestTR05d4c_TheCorrectionsJournalIsLookedUpAsTheWorkload(t *testing.T) {
	rg := newWLRig(t)
	for name, tc := range map[string]struct {
		status  int
		body    string
		id      string
		found   bool
		wantErr error
	}{
		"committed":   {200, `{"journal_id":"j-corr","status":"COMMITTED"}`, "j-corr", true, nil},
		"failed":      {200, `{"journal_id":"j-failed","status":"FAILED"}`, "", false, nil},
		"no journal":  {200, `{"journal_id":null,"status":"COMMITTED"}`, "", false, nil},
		"none":        {404, `{"error":"not_found"}`, "", false, nil},
		"refused":     {403, `{"error":"workload_scope"}`, "", false, domain.ErrLedgerRefused},
		"unavailable": {503, `{"error":"identity_status_unavailable"}`, "", false, domain.ErrGLServiceUnavailable},
	} {
		rg.glAnswer = func(wlRequest) (int, string) { return tc.status, tc.body }
		id, found, err := rg.tc.FindReturnCorrectionJournal(context.Background(), "t1", "ops-1", "c", "treasury-return:ret-1")
		if id != tc.id || found != tc.found || !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
			t.Errorf("%s: %q %v %v", name, id, found, err)
		}
	}
	if q := rg.gl[0]; q.path != "/v1/postings/by-source" {
		t.Fatalf("%+v", q)
	}
}
