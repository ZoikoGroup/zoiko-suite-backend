package handler_test

// Tracker PC-03f (ACC-16): each snapshot store write that publishes a fact receives the caller's X-Correlation-ID,
// trimmed, and the acting principal; a supersession's two writes (the new snapshot's created and the prior's
// superseded) share one id, minted when the caller sent none.

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"zoiko.io/financial-close-svc/internal/domain"
)

func TestPC03f_SnapshotWritesCarryTheCorrelationAndTheActor(t *testing.T) {
	s := newStubStore()
	r := newRouter(s, &stubAuthZ{}, &stubClients{})
	rr := pc03bReq(r, "/v1/financial-snapshots/", domain.CreateFinancialSnapshotRequest{
		LegalEntityID: "le-1", Purpose: "statutory_filing", Content: `{"accounts":[]}`,
	}, "preparer-1", "pc03f-create", "", " corr-create ")
	if rr.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}
	var id string
	for k := range s.snapshots {
		id = k
	}
	if rr := pc03bReq(r, "/v1/financial-snapshots/"+id+"/seal", struct{}{}, "sealer-1", "", "", "corr-seal"); rr.Code != http.StatusOK {
		t.Fatalf("seal: %d %s", rr.Code, rr.Body.String())
	}
	if rr := pc03bReq(r, "/v1/financial-snapshots/"+id+"/certify", domain.CertifySnapshotRequest{Reason: "approved"}, "certifier-1", "", "", "corr-certify"); rr.Code != http.StatusOK {
		t.Fatalf("certify: %d %s", rr.Code, rr.Body.String())
	}
	if rr := pc03bReq(r, "/v1/financial-snapshots/"+id+"/supersede", domain.CreateFinancialSnapshotRequest{
		Purpose: "statutory_filing", Content: `{"accounts":[1]}`,
	}, "preparer-2", "pc03f-supersede", "", "corr-supersede"); rr.Code != http.StatusCreated {
		t.Fatalf("supersede: %d %s", rr.Code, rr.Body.String())
	}
	want := "[created:corr-create:preparer-1 sealed:corr-seal:sealer-1 certified:corr-certify:certifier-1 " +
		"created:corr-supersede:preparer-2 superseded:corr-supersede:preparer-2]"
	if got := fmt.Sprint(s.snapshotEvents); got != want {
		t.Fatalf("snapshot events\n got %s\nwant %s", got, want)
	}

	t.Run("a supersession without a caller id shares one minted id", func(t *testing.T) {
		var sealedID string
		for k, v := range s.snapshots {
			if v.Status == domain.SnapshotStatusDraft {
				sealedID = k
			}
		}
		if rr := pc03bReq(r, "/v1/financial-snapshots/"+sealedID+"/seal", struct{}{}, "sealer-1", "", "", ""); rr.Code != http.StatusOK {
			t.Fatalf("seal: %d %s", rr.Code, rr.Body.String())
		}
		s.snapshotEvents = nil
		if rr := pc03bReq(r, "/v1/financial-snapshots/"+sealedID+"/supersede", domain.CreateFinancialSnapshotRequest{
			Purpose: "statutory_filing", Content: `{"accounts":[2]}`,
		}, "preparer-3", "pc03f-supersede-2", "", ""); rr.Code != http.StatusCreated {
			t.Fatalf("supersede: %d %s", rr.Code, rr.Body.String())
		}
		if len(s.snapshotEvents) != 2 {
			t.Fatalf("events %q", s.snapshotEvents)
		}
		created, superseded := strings.Split(s.snapshotEvents[0], ":"), strings.Split(s.snapshotEvents[1], ":")
		if created[0] != "created" || superseded[0] != "superseded" || created[1] == "" || created[1] != superseded[1] {
			t.Fatalf("one minted id for both writes: %q", s.snapshotEvents)
		}
	})
}
