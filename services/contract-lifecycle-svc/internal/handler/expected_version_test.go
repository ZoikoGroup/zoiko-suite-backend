package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// versionedStore stands in for the row lock: SubmitReview compares the caller's
// expected_version, carried on the context, with the contract's row_version
// before changing anything, as lockContract does.
type versionedStore struct{ *stubStore }

func (s versionedStore) SubmitReview(ctx context.Context, id string, a store.Audit) (*domain.Contract, error) {
	if c, ok := s.contracts[id]; ok {
		if want, stated := store.ExpectedVersion(ctx); stated && want != c.RowVersion {
			return nil, &domain.VersionConflict{Current: c.RowVersion}
		}
	}
	c, err := s.stubStore.SubmitReview(ctx, id, a)
	if err == nil {
		c.RowVersion++
	}
	return c, err
}

func versionedRouter(t *testing.T) (*stubStore, http.Handler) {
	t.Helper()
	st := newStubStore()
	st.contracts["c-1"] = &domain.Contract{ContractID: "c-1", Status: domain.ContractStatusDraft, RowVersion: 4}
	h := newTestHandler()
	h.store = versionedStore{st}
	return st, newChiRouter(h)
}

func submit(router http.Handler, body string, header string) *httptest.ResponseRecorder {
	req := buildRequest(http.MethodPost, "/v1/contracts/c-1/submit-review", nil)
	req.Body = http.NoBody
	if body != "" {
		req.Body = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)).Body
	}
	if header != "" {
		req.Header.Set("X-Expected-Version", header)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestExpectedVersion_MatchInBodyAndHeader(t *testing.T) {
	for name, tc := range map[string]struct{ body, header string }{
		"body":   {`{"expected_version":4}`, ""},
		"header": {"", "4"},
		"both":   {`{"expected_version":4}`, "4"},
	} {
		st, router := versionedRouter(t)
		w := submit(router, tc.body, tc.header)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", name, w.Code, w.Body)
		}
		var got domain.Contract
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		if got.RowVersion != 5 || st.contracts["c-1"].Status != domain.ContractStatusReview {
			t.Fatalf("%s: row_version %d status %s", name, got.RowVersion, st.contracts["c-1"].Status)
		}
	}
}

func TestExpectedVersion_MismatchIs409AndChangesNothing(t *testing.T) {
	for name, tc := range map[string]struct{ body, header string }{
		"body":   {`{"expected_version":3}`, ""},
		"header": {"", "9"},
	} {
		st, router := versionedRouter(t)
		w := submit(router, tc.body, tc.header)
		if w.Code != http.StatusConflict {
			t.Fatalf("%s: status %d: %s", name, w.Code, w.Body)
		}
		var b map[string]interface{}
		_ = json.Unmarshal(w.Body.Bytes(), &b)
		if b["code"] != "version_conflict" || b["row_version"] != float64(4) {
			t.Fatalf("%s: body %v", name, b)
		}
		if c := st.contracts["c-1"]; c.Status != domain.ContractStatusDraft || c.RowVersion != 4 {
			t.Fatalf("%s: a refused command changed the contract: %+v", name, c)
		}
	}
}

func TestExpectedVersion_AbsentBehavesAsBefore(t *testing.T) {
	st, router := versionedRouter(t)
	for _, body := range []string{"", `{}`, `{"expected_version":null}`} {
		st.contracts["c-1"].Status = domain.ContractStatusDraft
		if w := submit(router, body, ""); w.Code != http.StatusOK {
			t.Fatalf("body %q: status %d: %s", body, w.Code, w.Body)
		}
	}
}

func TestExpectedVersion_MalformedIs400(t *testing.T) {
	for name, tc := range map[string]struct{ body, header string }{
		"zero":           {`{"expected_version":0}`, ""},
		"negative":       {`{"expected_version":-2}`, ""},
		"fraction":       {`{"expected_version":1.5}`, ""},
		"string":         {`{"expected_version":"4"}`, ""},
		"header text":    {"", "abc"},
		"header zero":    {"", "0"},
		"header differs": {`{"expected_version":4}`, "5"},
	} {
		st, router := versionedRouter(t)
		w := submit(router, tc.body, tc.header)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: status %d: %s", name, w.Code, w.Body)
		}
		if st.contracts["c-1"].Status != domain.ContractStatusDraft {
			t.Fatalf("%s: a refused request changed the contract", name)
		}
	}
}
