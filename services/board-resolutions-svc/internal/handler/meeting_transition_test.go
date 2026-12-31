package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/board-resolutions-svc/internal/authz"
	"zoiko.io/board-resolutions-svc/internal/domain"
)

// stubStore's transition methods: it applies the real state machine, so the handler tests exercise the real rules.
func (s *stubStore) TransitionMeeting(_ context.Context, id string, action domain.MeetingAction, _ string, req domain.MeetingTransitionRequest) (*domain.BoardMeeting, error) {
	if err := req.Validate(action); err != nil {
		return nil, err
	}
	m, ok := s.meetings[id]
	if !ok {
		return nil, domain.ErrMeetingNotFound
	}
	to, err := action.Next(m.Status)
	if err != nil {
		return nil, err
	}
	m.Status = to
	return m, nil
}

func (s *stubStore) ListMeetingTransitions(_ context.Context, id string) ([]domain.MeetingTransition, error) {
	if _, ok := s.meetings[id]; !ok {
		return nil, domain.ErrMeetingNotFound
	}
	return nil, nil
}

func doMeeting(r http.Handler, path string, body interface{}) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, buildRequest(http.MethodPost, path, body))
	return w
}

func TestMeetingTransitions_HappyPathAndEvents(t *testing.T) {
	s := newStubStore()
	pub := &stubPublisher{}
	az := &stubAuthz{}
	r := newTestRouter(s, pub, az, &stubEvidenceReq{})
	s.meetings["m1"] = &domain.BoardMeeting{MeetingID: "m1", LegalEntityID: "le-1", Status: domain.MeetingStatusScheduled}

	steps := []struct {
		path string
		body interface{}
		want domain.MeetingStatus
	}{
		{"start", nil, domain.MeetingStatusInProgress},
		{"adjourn", map[string]string{"reason": "quorum lost"}, domain.MeetingStatusAdjourned},
		{"resume", nil, domain.MeetingStatusInProgress},
		{"complete", map[string]string{"minutes_summary": "approved budget"}, domain.MeetingStatusCompleted},
	}
	for _, st := range steps {
		w := doMeeting(r, "/v1/meetings/m1/"+st.path, st.body)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status %d body %s", st.path, w.Code, w.Body.String())
		}
		if s.meetings["m1"].Status != st.want {
			t.Fatalf("%s: status %s, want %s", st.path, s.meetings["m1"].Status, st.want)
		}
	}
	wantPerms := []string{"MEETING_START", "MEETING_ADJOURN", "MEETING_RESUME", "MEETING_COMPLETE"}
	if len(az.calls) != len(wantPerms) {
		t.Fatalf("authz calls %v", az.calls)
	}
	for i, p := range wantPerms {
		if az.calls[i] != p {
			t.Fatalf("authz call %d = %s, want %s", i, az.calls[i], p)
		}
	}
}

func TestMeetingTransitions_IllegalMoveIs409(t *testing.T) {
	s := newStubStore()
	r := newTestRouter(s, &stubPublisher{}, &stubAuthz{}, &stubEvidenceReq{})
	s.meetings["m1"] = &domain.BoardMeeting{MeetingID: "m1", LegalEntityID: "le-1", Status: domain.MeetingStatusScheduled}

	for _, path := range []string{"adjourn", "resume", "complete"} {
		if w := doMeeting(r, "/v1/meetings/m1/"+path, nil); w.Code != http.StatusConflict {
			t.Fatalf("%s from SCHEDULED: status %d, want 409", path, w.Code)
		}
	}
	// Terminal states take nothing.
	s.meetings["m1"].Status = domain.MeetingStatusCompleted
	for _, path := range []string{"start", "cancel", "adjourn"} {
		if w := doMeeting(r, "/v1/meetings/m1/"+path, map[string]string{"reason": "x"}); w.Code != http.StatusConflict {
			t.Fatalf("%s from COMPLETED: status %d, want 409", path, w.Code)
		}
	}
}

func TestMeetingTransitions_CancelNeedsReason(t *testing.T) {
	s := newStubStore()
	r := newTestRouter(s, &stubPublisher{}, &stubAuthz{}, &stubEvidenceReq{})
	s.meetings["m1"] = &domain.BoardMeeting{MeetingID: "m1", LegalEntityID: "le-1", Status: domain.MeetingStatusScheduled}

	if w := doMeeting(r, "/v1/meetings/m1/cancel", nil); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("cancel with no reason: %d, want 422", w.Code)
	}
	if w := doMeeting(r, "/v1/meetings/m1/cancel", map[string]string{"reason": "   "}); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("cancel with blank reason: %d, want 422", w.Code)
	}
	if w := doMeeting(r, "/v1/meetings/m1/cancel", map[string]string{"reason": "chair unavailable"}); w.Code != http.StatusOK {
		t.Fatalf("cancel with reason: %d", w.Code)
	}
	if s.meetings["m1"].Status != domain.MeetingStatusCancelled {
		t.Fatalf("status %s", s.meetings["m1"].Status)
	}
}

func TestMeetingTransitions_DeniedAndMissing(t *testing.T) {
	s := newStubStore()
	az := &stubAuthz{}
	r := newTestRouter(s, &stubPublisher{}, az, &stubEvidenceReq{})
	s.meetings["m1"] = &domain.BoardMeeting{MeetingID: "m1", LegalEntityID: "le-1", Status: domain.MeetingStatusScheduled}

	if w := doMeeting(r, "/v1/meetings/none/start", nil); w.Code != http.StatusNotFound {
		t.Fatalf("missing meeting: %d, want 404", w.Code)
	}
	az.err = authz.ErrAuthorizationDenied
	if w := doMeeting(r, "/v1/meetings/m1/start", nil); w.Code != http.StatusForbidden {
		t.Fatalf("denied: %d, want 403", w.Code)
	}
	if s.meetings["m1"].Status != domain.MeetingStatusScheduled {
		t.Fatalf("a denied start changed the status to %s", s.meetings["m1"].Status)
	}
}
