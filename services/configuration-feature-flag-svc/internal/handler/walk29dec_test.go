package handler_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zoiko.io/configuration-feature-flag-svc/internal/domain"
)

// The author of a legacy write is the verified caller. A body field used to be
// recorded as-is, so any writer could record a change in someone else's name.
func TestWalk29Dec_LegacyConfigAuthorIsTheVerifiedCaller(t *testing.T) {
	s := &stubStore{configEntry: &domain.ConfigEntry{ConfigID: "c", Key: "k"}, configEntryCreated: true}
	body := `{"key":"k","value":1,"environment":"staging","created_by_principal_id":"someone-else"}`
	w := httptest.NewRecorder()
	newTestRouter(s).ServeHTTP(w, authed(httptest.NewRequest(http.MethodPost, "/v1/config", strings.NewReader(body))))
	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", w.Code, w.Body.String())
	}
	if s.gotUpsertConfig.CreatedByPrincipalID != testPrincipal {
		t.Fatalf("author = %q, want the verified caller %q", s.gotUpsertConfig.CreatedByPrincipalID, testPrincipal)
	}
}

func TestWalk29Dec_LegacyFlagAuthorIsTheVerifiedCaller(t *testing.T) {
	s := &stubStore{flag: &domain.FeatureFlag{FlagID: "f", Key: "k"}, flagCreated: true}
	body := `{"key":"k","enabled":true,"environment":"staging","created_by_principal_id":"someone-else"}`
	w := httptest.NewRecorder()
	newTestRouter(s).ServeHTTP(w, authed(httptest.NewRequest(http.MethodPost, "/v1/flags", strings.NewReader(body))))
	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", w.Code, w.Body.String())
	}
	if s.gotUpsertFlag.CreatedByPrincipalID != testPrincipal {
		t.Fatalf("author = %q, want the verified caller %q", s.gotUpsertFlag.CreatedByPrincipalID, testPrincipal)
	}
}

// The body field is optional now: omitting it is not a missing field.
func TestWalk29Dec_LegacyWriteNeedsNoBodyAuthor(t *testing.T) {
	s := &stubStore{configEntry: &domain.ConfigEntry{ConfigID: "c", Key: "k"}, configEntryCreated: true}
	w := httptest.NewRecorder()
	newTestRouter(s).ServeHTTP(w, authed(httptest.NewRequest(http.MethodPost, "/v1/config",
		strings.NewReader(`{"key":"k","value":1,"environment":"staging"}`))))
	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", w.Code, w.Body.String())
	}
}

// A duplicate declaration is a 409 the caller can act on, never a retryable 503.
func TestWalk29Dec_DuplicateDefinitionIs409(t *testing.T) {
	for name, err := range map[string]error{
		"key_already_registered": domain.ErrKeyAlreadyRegistered,
		"scope_race_conflict":    domain.ErrScopeRaceConflict,
	} {
		s := &stubStore{definitionErr: err}
		body := `{"key":"k.x","owner":"o","value_type":"INTEGER","safety_class":"S1","allowed_scopes":["ENVIRONMENT"],"fallback_policy":"SAFE_DEFAULT","sensitivity":"INTERNAL"}`
		w := httptest.NewRecorder()
		newTestRouter(s).ServeHTTP(w, authed(httptest.NewRequest(http.MethodPost, "/v1/config/definitions", strings.NewReader(body))))
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), name) {
			t.Errorf("%s: want 409 %s, got %d: %s", name, name, w.Code, w.Body.String())
		}
	}
}

// The definition read carries its concurrency token as an ETag.
func TestWalk29Dec_DefinitionReadCarriesETag(t *testing.T) {
	s := &stubStore{getDefinitionResult: &domain.ConfigDefinition{DefinitionID: "d", Key: "k.x", RecordVersion: 3}}
	w := httptest.NewRecorder()
	newTestRouter(s).ServeHTTP(w, authed(httptest.NewRequest(http.MethodGet, "/v1/config/definitions/k.x", nil)))
	if w.Code != http.StatusOK || w.Header().Get("ETag") != `"v3"` {
		t.Fatalf("want 200 ETag \"v3\", got %d ETag %q", w.Code, w.Header().Get("ETag"))
	}
}

// Evaluating a flag that has no row at the scope is a 404, not a 503.
func TestWalk29Dec_EvaluateUnknownFlagIs404(t *testing.T) {
	s := &stubStore{}
	s.evaluateErr = domain.ErrFeatureFlagNotFound
	w := httptest.NewRecorder()
	newTestRouter(s).ServeHTTP(w, authed(httptest.NewRequest(http.MethodPost, "/v1/flags/no.such/evaluate",
		strings.NewReader(`{"environment":"staging","subject_key":"u1"}`))))
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "feature_flag_not_found") {
		t.Fatalf("want 404 feature_flag_not_found, got %d: %s", w.Code, w.Body.String())
	}
}
