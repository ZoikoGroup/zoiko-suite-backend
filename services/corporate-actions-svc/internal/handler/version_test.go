package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// The fakes below behave like the store under the row lock: a call that carries an expected_version is compared with
// the row's row_version first and changes nothing on a mismatch; a call without one just goes ahead.

type vRecords struct {
	store.CorporateRecordStore
	row     *domain.CorporateRecord
	changed int
}

func (f *vRecords) GetRecord(context.Context, string) (*domain.CorporateRecord, error) {
	return f.row, nil
}
func (f *vRecords) ApproveRecord(ctx context.Context, _, _ string) (*domain.CorporateRecord, error) {
	if err := store.CheckExpectedVersion(ctx, f.row.RowVersion); err != nil {
		return nil, err
	}
	f.changed++
	f.row.RowVersion++
	return f.row, nil
}

type vShares struct {
	store.ShareRegisterStore
	row     *domain.ShareTransaction
	changed int
}

func (f *vShares) GetShareTransaction(context.Context, string) (*domain.ShareTransaction, error) {
	return f.row, nil
}
func (f *vShares) ApproveShareTransaction(ctx context.Context, _, _ string) (*domain.ShareTransaction, error) {
	if err := store.CheckExpectedVersion(ctx, f.row.RowVersion); err != nil {
		return nil, err
	}
	f.changed++
	f.row.RowVersion++
	return f.row, nil
}

type vOfficers struct {
	store.OfficerRegisterStore
	row     *domain.OfficerAppointment
	changed int
}

func (f *vOfficers) GetAppointment(context.Context, string) (*domain.OfficerAppointment, error) {
	return f.row, nil
}
func (f *vOfficers) ApproveAppointment(ctx context.Context, _, _, _ string) (*domain.OfficerAppointment, error) {
	if err := store.CheckExpectedVersion(ctx, f.row.RowVersion); err != nil {
		return nil, err
	}
	f.changed++
	f.row.RowVersion++
	return f.row, nil
}

type vOwners struct {
	store.BeneficialOwnerStore
	row     *domain.BeneficialOwner
	changed int
}

func (f *vOwners) GetBeneficialOwner(context.Context, string) (*domain.BeneficialOwner, error) {
	return f.row, nil
}
func (f *vOwners) ConfirmBeneficialOwner(ctx context.Context, _, _, _ string) (*domain.BeneficialOwner, error) {
	if err := store.CheckExpectedVersion(ctx, f.row.RowVersion); err != nil {
		return nil, err
	}
	f.changed++
	f.row.RowVersion++
	return f.row, nil
}

type vActions struct {
	store.Store
	row     *domain.CorporateAction
	changed int
}

func (f *vActions) GetAction(context.Context, string) (*domain.CorporateAction, error) {
	return f.row, nil
}
func (f *vActions) ExecuteAction(ctx context.Context, _ string, _ *domain.ExecuteCorporateActionRequest) (*domain.CorporateAction, error) {
	if err := store.CheckExpectedVersion(ctx, f.row.RowVersion); err != nil {
		return nil, err
	}
	f.changed++
	f.row.RowVersion++
	return f.row, nil
}
func (f *vActions) UpdateAction(ctx context.Context, a *domain.CorporateAction) error {
	if err := store.CheckExpectedVersion(ctx, f.row.RowVersion); err != nil {
		return err
	}
	f.changed++
	f.row.RowVersion++
	a.RowVersion = f.row.RowVersion
	return nil
}

// versionRoute is one state-changing route of an aggregate and what it takes to reach the store.
type versionRoute struct {
	h       http.Handler
	name    string
	path    string
	method  string
	body    map[string]interface{}
	changed func() int
	current func() int64
}

func versionRoutes() []versionRoute {
	az := &recordingAuthz{}
	base := New(nil, az, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop())

	rec := &vRecords{row: &domain.CorporateRecord{RecordID: "crec-1", LegalEntityID: "le-1", CreatedBy: "maker", RowVersion: 3}}
	shr := &vShares{row: &domain.ShareTransaction{TxnID: "stx-1", LegalEntityID: "le-1", CreatedBy: "secretary", RowVersion: 3}}
	off := &vOfficers{row: &domain.OfficerAppointment{AppointmentID: "ofc-1", LegalEntityID: "le-1", CreatedBy: "secretary", RowVersion: 3}}
	own := &vOwners{row: &domain.BeneficialOwner{UboID: "ubo-1", LegalEntityID: "le-1", DeclaredBy: "secretary", RowVersion: 3}}
	act := &vActions{row: &domain.CorporateAction{ActionID: "act-1", LegalEntityID: "le-1", Status: domain.ActionStatusProposed,
		CreatedBy: "maker", RowVersion: 3}}
	actions := New(act, az, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop())
	// Execute and update each get a row of their own so one test route cannot move the other's version.
	upd := &vActions{row: &domain.CorporateAction{ActionID: "act-1", LegalEntityID: "le-1", Status: domain.ActionStatusProposed,
		CreatedBy: "maker", RowVersion: 3}}
	updRouter := chi.NewRouter()
	RegisterRoutes(updRouter, New(upd, az, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop()))

	r := chi.NewRouter()
	RegisterRoutes(r, actions)
	RegisterCorporateRecordRoutes(r, NewCorporateRecordHandler(base, rec))
	sh := NewShareRegister(base, shr)
	RegisterShareRegisterRoutes(r, sh)
	RegisterOfficerRegisterRoutes(r, NewOfficerRegister(base, off))
	RegisterBeneficialOwnerRoutes(r, NewBeneficialOwner(sh, own))

	return []versionRoute{
		{r, "corporate record approve", "/v1/corporate-records/crec-1/approve", "POST", nil, func() int { return rec.changed }, func() int64 { return rec.row.RowVersion }},
		{r, "share transaction approve", "/v1/share-transactions/stx-1/approve", "POST", nil, func() int { return shr.changed }, func() int64 { return shr.row.RowVersion }},
		{r, "officer approve", "/v1/officers/ofc-1/approve", "POST", map[string]interface{}{}, func() int { return off.changed }, func() int64 { return off.row.RowVersion }},
		{r, "beneficial owner confirm", "/v1/beneficial-owners/ubo-1/confirm", "POST", map[string]interface{}{"evidence_ref": "doc-1"}, func() int { return own.changed }, func() int64 { return own.row.RowVersion }},
		{r, "corporate action execute", "/v1/corporate-actions/act-1/execute", "POST", map[string]interface{}{"executed_by": "checker"}, func() int { return act.changed }, func() int64 { return act.row.RowVersion }},
		{updRouter, "corporate action update", "/v1/corporate-actions/act-1", "PUT", map[string]interface{}{"title": "New title"}, func() int { return upd.changed }, func() int64 { return upd.row.RowVersion }},
	}
}

func versionRequest(rt versionRoute, header string, body map[string]interface{}) *http.Request {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	r := httptest.NewRequest(rt.method, rt.path, &buf)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Tenant-Id", "tenant-test-01")
	r.Header.Set("X-Principal-Id", "principal-test-01")
	if header != "" {
		r.Header.Set("X-Expected-Version", header)
	}
	return r
}

func withExpected(body map[string]interface{}, v interface{}) map[string]interface{} {
	out := map[string]interface{}{}
	for k, val := range body {
		out[k] = val
	}
	out["expected_version"] = v
	return out
}

func serve(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, r)
	return rr
}

func TestExpectedVersion_Absent_BehavesAsBefore(t *testing.T) {
	routes := versionRoutes()
	for _, rt := range routes {
		rr := serve(rt.h, versionRequest(rt, "", rt.body))
		if rr.Code != http.StatusOK || rt.changed() != 1 || rt.current() != 4 {
			t.Errorf("%s: %d changed=%d version=%d %s", rt.name, rr.Code, rt.changed(), rt.current(), rr.Body)
		}
	}
}

func TestExpectedVersion_Match_ByHeaderAndByBody(t *testing.T) {
	routes := versionRoutes()
	for _, rt := range routes {
		if rr := serve(rt.h, versionRequest(rt, "3", rt.body)); rr.Code != http.StatusOK || rt.current() != 4 {
			t.Errorf("%s by header: %d version=%d %s", rt.name, rr.Code, rt.current(), rr.Body)
		}
	}
	routes = versionRoutes()
	for _, rt := range routes {
		if rr := serve(rt.h, versionRequest(rt, "", withExpected(rt.body, 3))); rr.Code != http.StatusOK || rt.current() != 4 {
			t.Errorf("%s by body: %d version=%d %s", rt.name, rr.Code, rt.current(), rr.Body)
		}
		// The same value in both places is fine.
	}
	routes = versionRoutes()
	for _, rt := range routes {
		if rr := serve(rt.h, versionRequest(rt, "3", withExpected(rt.body, 3))); rr.Code != http.StatusOK {
			t.Errorf("%s same value in both: %d %s", rt.name, rr.Code, rr.Body)
		}
	}
}

func TestExpectedVersion_Mismatch_Is409AndNothingChanges(t *testing.T) {
	for _, via := range []string{"header", "body"} {
		routes := versionRoutes()
		for _, rt := range routes {
			var rr *httptest.ResponseRecorder
			if via == "header" {
				rr = serve(rt.h, versionRequest(rt, "2", rt.body))
			} else {
				rr = serve(rt.h, versionRequest(rt, "", withExpected(rt.body, 2)))
			}
			var got struct {
				Error      string `json:"error"`
				Code       string `json:"code"`
				RowVersion int64  `json:"row_version"`
			}
			_ = json.Unmarshal(rr.Body.Bytes(), &got)
			if rr.Code != http.StatusConflict || got.Code != "version_conflict" || got.Error != "version_conflict" || got.RowVersion != 3 {
				t.Errorf("%s via %s: %d %s", rt.name, via, rr.Code, rr.Body)
			}
			if rt.changed() != 0 || rt.current() != 3 {
				t.Errorf("%s via %s: a refused request changed the row (changed=%d version=%d)", rt.name, via, rt.changed(), rt.current())
			}
		}
	}
}

func TestExpectedVersion_StoreConflictIsAlso409(t *testing.T) {
	// The row moved between the handler's read and the store's locked read: the store's answer is the one that counts.
	rec := &vRecords{row: &domain.CorporateRecord{RecordID: "crec-1", LegalEntityID: "le-1", CreatedBy: "maker", RowVersion: 3}}
	base := New(nil, &recordingAuthz{}, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop())
	r := chi.NewRouter()
	RegisterCorporateRecordRoutes(r, NewCorporateRecordHandler(base, &movingRecords{vRecords: rec}))
	req := versionRequest(versionRoute{method: "POST", path: "/v1/corporate-records/crec-1/approve"}, "3", nil)
	rr := serve(r, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("%d %s", rr.Code, rr.Body)
	}
	var got map[string]interface{}
	_ = json.Unmarshal(rr.Body.Bytes(), &got)
	if got["code"] != "version_conflict" || got["row_version"] != float64(4) {
		t.Fatalf("body: %s", rr.Body)
	}
}

// movingRecords reads version 3 and then finds 4 under the lock, as if another caller had got in between.
type movingRecords struct{ *vRecords }

func (m *movingRecords) ApproveRecord(ctx context.Context, _, _ string) (*domain.CorporateRecord, error) {
	return nil, &domain.VersionConflict{Expected: 3, Current: 4}
}

func TestExpectedVersion_Malformed_Is400(t *testing.T) {
	headers := []string{"0", "-1", "abc", "1.5", "1e2", "99999999999999999999"}
	bodies := []interface{}{0, -4, 1.5, "2", true, []int{1}, map[string]int{"v": 1}}
	routes := versionRoutes()
	for _, rt := range routes {
		for _, v := range headers {
			if rr := serve(rt.h, versionRequest(rt, v, rt.body)); rr.Code != http.StatusBadRequest {
				t.Errorf("%s header %q: %d %s", rt.name, v, rr.Code, rr.Body)
			}
		}
		for _, v := range bodies {
			if rr := serve(rt.h, versionRequest(rt, "", withExpected(rt.body, v))); rr.Code != http.StatusBadRequest {
				t.Errorf("%s body %v: %d %s", rt.name, v, rr.Code, rr.Body)
			}
		}
		if rr := serve(rt.h, versionRequest(rt, "2", withExpected(rt.body, 3))); rr.Code != http.StatusBadRequest {
			t.Errorf("%s header and body disagree: %d %s", rt.name, rr.Code, rr.Body)
		}
		if rt.changed() != 0 {
			t.Errorf("%s: a malformed request reached the store", rt.name)
		}
	}
}

func TestExpectedVersion_NullInBodyIsAbsent(t *testing.T) {
	routes := versionRoutes()
	rt := routes[0]
	if rr := serve(rt.h, versionRequest(rt, "", withExpected(rt.body, nil))); rr.Code != http.StatusOK {
		t.Fatalf("null expected_version: %d %s", rr.Code, rr.Body)
	}
}

func TestRowVersion_IsReturnedOnReads(t *testing.T) {
	h := versionRoutes()[0].h
	for path, key := range map[string]string{
		"/v1/share-transactions/stx-1": "row_version", "/v1/officers/ofc-1": "row_version",
		"/v1/beneficial-owners/ubo-1": "row_version", "/v1/corporate-actions/act-1": "row_version",
	} {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("X-Tenant-Id", "tenant-test-01")
		r.Header.Set("X-Principal-Id", "principal-test-01")
		rr := serve(h, r)
		var got map[string]interface{}
		_ = json.Unmarshal(rr.Body.Bytes(), &got)
		if rr.Code != http.StatusOK || got[key] != float64(3) {
			t.Errorf("%s: %d %s", path, rr.Code, rr.Body)
		}
	}
}
