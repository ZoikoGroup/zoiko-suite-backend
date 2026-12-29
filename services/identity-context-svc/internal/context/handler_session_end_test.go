package context_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	identityctx "zoiko.io/identity-context-svc/internal/context"
	"zoiko.io/identity-context-svc/internal/domain"
)

// Ending a session must end the login session it came from (AU-01; IAM §3
// "Revocation … must not wait for cache/token expiry").
//
// Found live on 10 Dec 2026: an administrator ended a person's session from
// the Identity Context console (reason ADMIN_REVOKE). The session context was
// invalidated, but only a LOGOUT ended the login session, so the person's
// refresh token minted a fresh envelope 36 s later and they kept working.
// An administrative end and a risk escalation are exactly the cases where
// that must not happen.
//
// DELEGATION_REVOKED is different: the login is still legitimate, only the
// delegated authority in the envelope is gone, and the next resolve leaves it
// out. It keeps the login session.

type loginEnd struct{ tenantID, sid, reason, actor string }

func sessionEndRouter(t *testing.T, sessions *mockSessionCache, ended *[]loginEnd) chi.Router {
	t.Helper()
	f := defaultFixture()
	f.sessions = sessions
	r := chi.NewRouter()
	h := identityctx.NewHandler(f.build(), nil, sessions, f.principals, &stubAuthz{}, zap.NewNop()).
		WithLoginSessionEnder(func(_ context.Context, tenantID, sid, reason, actor, _ string) error {
			*ended = append(*ended, loginEnd{tenantID, sid, reason, actor})
			return nil
		})
	identityctx.RegisterRoutes(r, h)
	return r
}

func endSession(r chi.Router, id string, reason domain.InvalidationReason) *httptest.ResponseRecorder {
	body, _ := json.Marshal(domain.InvalidateSessionRequest{Reason: reason})
	req := httptest.NewRequest(http.MethodPost, "/v1/context/session/"+id+"/invalidate", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-Id", "tenant-a")
	req.Header.Set("X-Principal-Id", "p-admin")
	req.Header.Set("X-Correlation-ID", "test-correlation")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestInvalidateSession_EndsTheLoginSessionUnlessADelegationEnded(t *testing.T) {
	for _, tc := range []struct {
		reason  domain.InvalidationReason
		wantEnd string // "" = the login session must stay
	}{
		{domain.InvalidationReasonLogout, domain.SessionEndLogout},
		{domain.InvalidationReasonAdminRevoke, domain.SessionEndAdminRevoke},
		{domain.InvalidationReasonRiskEscalation, domain.SessionEndRiskEscalation},
		{domain.InvalidationReasonDelegationRevoked, ""},
	} {
		t.Run(string(tc.reason), func(t *testing.T) {
			sessions := newMockSessionCache()
			seedSession(sessions, "sess-a", "tenant-a", "p-a", "jwt")
			sessions.storedCtx["sess-a"].AuthSessionID = "sid-a"
			var ended []loginEnd
			r := sessionEndRouter(t, sessions, &ended)

			w := endSession(r, "sess-a", tc.reason)
			if w.Code != http.StatusNoContent {
				t.Fatalf("expected 204, got %d: %s", w.Code, w.Body.String())
			}
			if len(sessions.invalidated) != 1 {
				t.Fatalf("expected the session context to be invalidated, got %v", sessions.invalidated)
			}
			if tc.wantEnd == "" {
				if len(ended) != 0 {
					t.Fatalf("%s must keep the login session, but it was ended: %+v", tc.reason, ended)
				}
				return
			}
			want := loginEnd{"tenant-a", "sid-a", tc.wantEnd, "p-admin"}
			if len(ended) != 1 || ended[0] != want {
				t.Fatalf("%s must end the login session %+v, got %+v (a refresh token could mint a replacement envelope)", tc.reason, want, ended)
			}
		})
	}
}
