package evidencemanifest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestNewClientUnsetIsNil(t *testing.T) {
	if NewClient("  ") != nil {
		t.Fatal("an unset URL must give a nil client")
	}
	var c *Client
	if _, err := c.Readiness(context.Background(), Query{}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("nil client: %v", err)
	}
}

func TestReadinessForwardsIdentityAndParses(t *testing.T) {
	var gotPath string
	var gotQuery map[string]string
	var gotHdr http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotHdr = r.URL.Path, r.Header
		gotQuery = map[string]string{}
		for k := range r.URL.Query() {
			gotQuery[k] = r.URL.Query().Get(k)
		}
		_, _ = w.Write([]byte(`{"ready":false,"subject_type":"CONTRACT_VERSION","subject_id":"ctr-1","purpose":"ACTION","reasons":["NO_SEALED_MANIFEST"]}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL + "/")
	got, err := c.Readiness(context.Background(), Query{
		TenantID: "t1", PrincipalID: "p1", CorrelationID: "corr", LegalEntityID: "le1",
		SubjectType: SubjectContractVersion, SubjectID: "ctr-1", Purpose: PurposeAction, SignedArtifactDigest: "ABC", RequireVerified: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Ready || len(got.Reasons) != 1 || got.Reasons[0] != "NO_SEALED_MANIFEST" {
		t.Fatalf("answer: %+v", got)
	}
	if gotPath != "/v1/legal-evidence-manifests/readiness" {
		t.Fatalf("path %s", gotPath)
	}
	if gotQuery["legal_entity_id"] != "le1" || gotQuery["subject_type"] != "CONTRACT_VERSION" || gotQuery["subject_id"] != "ctr-1" ||
		gotQuery["purpose"] != "ACTION" || gotQuery["signed_artifact_digest"] != "abc" || gotQuery["require_verified"] != "true" {
		t.Fatalf("query %v", gotQuery)
	}
	if gotHdr.Get("X-Tenant-Id") != "t1" || gotHdr.Get("X-Principal-Id") != "p1" || gotHdr.Get("X-Correlation-ID") != "corr" || gotHdr.Get("X-Legal-Entity-Id") != "le1" {
		t.Fatalf("headers %v", gotHdr)
	}
}

func TestReadinessFailsClosedOnEveryOddAnswer(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"500":     func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) },
		"403":     func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) },
		"garbage": func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("not json")) },
		"other subj": func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"ready":true,"subject_type":"X","subject_id":"y"}`))
		},
	}
	for name, h := range cases {
		srv := httptest.NewServer(h)
		_, err := NewClient(srv.URL).Readiness(context.Background(), Query{SubjectType: "LEGAL_MATTER", SubjectID: "m1"})
		srv.Close()
		if !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: want ErrUnavailable, got %v", name, err)
		}
	}
	// Unreachable.
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	if _, err := NewClient(url).Readiness(context.Background(), Query{}); !errors.Is(err, ErrUnavailable) {
		t.Errorf("unreachable: %v", err)
	}
}

func TestReadinessTimeoutIsUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := NewClient(srv.URL).Readiness(ctx, Query{SubjectType: "LEGAL_MATTER", SubjectID: "m1"}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("timeout: %v", err)
	}
}
