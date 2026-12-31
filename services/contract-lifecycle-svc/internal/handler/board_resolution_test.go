package handler

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"zoiko.io/contract-lifecycle-svc/internal/boardresolutions"
	"zoiko.io/contract-lifecycle-svc/internal/domain"
)

// SYNTHETIC resolution ids and data (ZS-LEG-DEC-083 D11).

type fakeBoardRes struct {
	res   *boardresolutions.Resolution
	err   error
	calls int
}

func (f *fakeBoardRes) Get(_ context.Context, _, _ string) (*boardresolutions.Resolution, error) {
	f.calls++
	return f.res, f.err
}

func goodResolution() *boardresolutions.Resolution {
	r := &boardresolutions.Resolution{ResolutionID: "res-1", TenantID: "tenant-test-01", LegalEntityID: "le-001", Status: "EXECUTED", RowVersion: 9}
	vault := "vault-proof-1"
	r.Lifecycle.EffectiveState, r.Lifecycle.ExecutionVaultID, r.Lifecycle.TextVersion, r.Lifecycle.ContentDigest = "EFFECTIVE", &vault, 2, "abc"
	return r
}

func boardProfile() domain.SigningAuthorityProfile {
	p := authProfile(200000)
	p.BoardResolutionAboveMinor = hi64(50000) // the contract is 100000 minor
	return p
}

func boardRouter(t *testing.T, fe *fakeExec, fb boardresolutions.Checker, require bool) http.Handler {
	t.Helper()
	h, r := execRouter(t, fe, syntheticContractType, syntheticJurisdiction)
	h.WithAuthorityProfiles(&fakeAuthority{profiles: []domain.SigningAuthorityProfile{boardProfile()}}, true)
	h.WithBoardResolutions(fb, require)
	return r
}

func boardBody() map[string]interface{} {
	b := ownSigned(director("a", "2099-01-01"))
	b["board_resolution_ref"] = "res-1"
	return b
}

func TestBoardResolution_ShadowModeRecordsAndStillAccepts(t *testing.T) {
	cases := []struct {
		name string
		fb   *fakeBoardRes
		want string
	}{
		{"verified", &fakeBoardRes{res: goodResolution()}, domain.BoardResolutionVerified},
		{"not found", &fakeBoardRes{err: boardresolutions.ErrNotFound}, domain.BoardResolutionUnverified},
		{"peer down", &fakeBoardRes{err: boardresolutions.ErrUnavailable}, domain.BoardResolutionNotConnected},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fe := newFakeExec(syntheticWetInkPolicy())
			w := do(boardRouter(t, fe, tc.fb, false), http.MethodPost, evURL, boardBody(), "")
			if w.Code != http.StatusCreated {
				t.Fatalf("shadow mode must still accept the stated reference: %d %s", w.Code, w.Body.String())
			}
			ev := fe.lastSubmitted.AuthorityEvaluation
			if ev == nil || ev.BoardResolutionCheck == nil || ev.BoardResolutionCheck.Result != tc.want || ev.BoardResolutionEnforced {
				t.Fatalf("result must be recorded as %s: %+v", tc.want, ev)
			}
			if tc.want == domain.BoardResolutionVerified && (ev.BoardResolutionCheck.RowVersion == nil || *ev.BoardResolutionCheck.RowVersion != 9) {
				t.Fatalf("the revision seen must be recorded: %+v", ev.BoardResolutionCheck)
			}
		})
	}
}

func TestBoardResolution_ShadowModeNotConfigured(t *testing.T) {
	fe := newFakeExec(syntheticWetInkPolicy())
	w := do(boardRouter(t, fe, nil, false), http.MethodPost, evURL, boardBody(), "")
	if w.Code != http.StatusCreated || fe.lastSubmitted.AuthorityEvaluation.BoardResolutionCheck.Result != domain.BoardResolutionNotConfigured {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

func TestBoardResolution_EnforcedModeRefusesAnythingButVerified(t *testing.T) {
	mut := func(f func(r *boardresolutions.Resolution)) *fakeBoardRes {
		r := goodResolution()
		f(r)
		return &fakeBoardRes{res: r}
	}
	sup := "res-2"
	cases := []struct {
		name   string
		fb     boardresolutions.Checker
		result string
		reason string
	}{
		{"not configured", nil, domain.BoardResolutionNotConfigured, "board_resolutions_not_configured"},
		{"peer down", &fakeBoardRes{err: errors.New("boom")}, domain.BoardResolutionNotConnected, "board_resolutions_unavailable"},
		{"not found", &fakeBoardRes{err: boardresolutions.ErrNotFound}, domain.BoardResolutionUnverified, "resolution_not_found"},
		{"other tenant", mut(func(r *boardresolutions.Resolution) { r.TenantID = "tenant-other" }), domain.BoardResolutionUnverified, "tenant_mismatch"},
		{"other entity", mut(func(r *boardresolutions.Resolution) { r.LegalEntityID = "le-999" }), domain.BoardResolutionUnverified, "legal_entity_mismatch"},
		{"superseded", mut(func(r *boardresolutions.Resolution) { r.Status, r.SupersededBy = "SUPERSEDED", &sup }), domain.BoardResolutionUnverified, "resolution_superseded"},
		{"superseded flag on executed", mut(func(r *boardresolutions.Resolution) { r.SupersededBy = &sup }), domain.BoardResolutionUnverified, "resolution_superseded"},
		{"archived", mut(func(r *boardresolutions.Resolution) { r.Status = "ARCHIVED" }), domain.BoardResolutionUnverified, "resolution_archived"},
		{"only passed", mut(func(r *boardresolutions.Resolution) { r.Status = "PASSED" }), domain.BoardResolutionUnverified, "resolution_not_executed"},
		{"not yet effective", mut(func(r *boardresolutions.Resolution) { r.Lifecycle.EffectiveState = "PENDING" }), domain.BoardResolutionUnverified, "resolution_not_effective"},
		{"expired", mut(func(r *boardresolutions.Resolution) { r.Lifecycle.EffectiveState = "EXPIRED" }), domain.BoardResolutionUnverified, "resolution_not_effective"},
		{"no proof", mut(func(r *boardresolutions.Resolution) { r.Lifecycle.ExecutionVaultID = nil }), domain.BoardResolutionUnverified, "execution_proof_missing"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fe := newFakeExec(syntheticWetInkPolicy())
			w := do(boardRouter(t, fe, tc.fb, true), http.MethodPost, evURL, boardBody(), "")
			m := execJSON(t, w.Body.String())
			if w.Code != http.StatusUnprocessableEntity || m["code"] != domain.CodeBoardResolutionUnverified || fe.submitCalls != 0 {
				t.Fatalf("want 422 board_resolution_unverified and nothing written: %d %s", w.Code, w.Body.String())
			}
			ev, _ := m["authority_evaluation"].(map[string]interface{})
			chk, _ := ev["board_resolution_check"].(map[string]interface{})
			if chk == nil || chk["result"] != tc.result || !containsReason(chk["reasons"], tc.reason) || ev["board_resolution_enforced"] != true {
				t.Fatalf("want %s with reason %s: %s", tc.result, tc.reason, w.Body.String())
			}
		})
	}
}

func TestBoardResolution_EnforcedModeAcceptsVerified(t *testing.T) {
	fe := newFakeExec(syntheticWetInkPolicy())
	w := do(boardRouter(t, fe, &fakeBoardRes{res: goodResolution()}, true), http.MethodPost, evURL, boardBody(), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	ev := fe.lastSubmitted.AuthorityEvaluation
	if ev.Status != domain.AuthoritySufficient || ev.BoardResolutionCheck.Result != domain.BoardResolutionVerified || !ev.BoardResolutionEnforced {
		t.Fatalf("%+v", ev)
	}
}

func TestBoardResolution_NotAskedWhenTheProfileDoesNotNeedOne(t *testing.T) {
	fb := &fakeBoardRes{res: goodResolution()}
	fe := newFakeExec(syntheticWetInkPolicy())
	h, r := execRouter(t, fe, syntheticContractType, syntheticJurisdiction)
	h.WithAuthorityProfiles(&fakeAuthority{profiles: []domain.SigningAuthorityProfile{authProfile(200000)}}, true)
	h.WithBoardResolutions(fb, true)
	w := do(r, http.MethodPost, evURL, ownSigned(director("a", "2099-01-01")), "")
	if w.Code != http.StatusCreated || fb.calls != 0 || fe.lastSubmitted.AuthorityEvaluation.BoardResolutionCheck != nil {
		t.Fatalf("%d calls=%d", w.Code, fb.calls)
	}
}

func TestBoardResolution_UnstatedReferenceStaysInsufficient(t *testing.T) {
	fb := &fakeBoardRes{res: goodResolution()}
	fe := newFakeExec(syntheticWetInkPolicy())
	w := do(boardRouter(t, fe, fb, false), http.MethodPost, evURL, ownSigned(director("a", "2099-01-01")), "")
	if w.Code != http.StatusUnprocessableEntity || execJSON(t, w.Body.String())["code"] != domain.CodeAuthorityInsufficient || fb.calls != 0 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

// D10: a verified board resolution is not an approved signing profile, and import or callback paths do not create one.
func TestBoardResolution_D10_NoProfileIsRefusedEvenWithAVerifiedResolution(t *testing.T) {
	fb := &fakeBoardRes{res: goodResolution()}
	fe := newFakeExec(syntheticWetInkPolicy())
	h, r := execRouter(t, fe, syntheticContractType, syntheticJurisdiction)
	h.WithAuthorityProfiles(&fakeAuthority{}, true)
	h.WithBoardResolutions(fb, false)
	w := do(r, http.MethodPost, evURL, boardBody(), "")
	if w.Code != http.StatusUnprocessableEntity || execJSON(t, w.Body.String())["code"] != domain.CodeAuthorityProfileRequired || fe.submitCalls != 0 || fb.calls != 0 {
		t.Fatalf("evidence path: %d %s", w.Code, w.Body.String())
	}
	// The provider (callback) path: record-execution is refused with no profile, and the gate cannot pass.
	w = do(r, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
	if w.Code == http.StatusOK || w.Code == http.StatusCreated {
		t.Fatalf("record-execution must not succeed with no approved signing profile: %d %s", w.Code, w.Body.String())
	}
	if o := h.evaluateExecutionAuthority(context.Background(), &domain.Contract{ContractID: "c", LegalEntityID: "le-001", ContractType: syntheticContractType}, nil, "res-1", "2026-01-01"); !o.refused() || o.Code != domain.CodeAuthorityProfileRequired {
		t.Fatalf("%+v", o)
	}
}
