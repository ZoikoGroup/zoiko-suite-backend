package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
)

type fakeScanner struct{ calls int }

func (s *fakeScanner) Scan(_ context.Context, _ string) (domain.ScanResult, error) {
	s.calls++
	return domain.ScanResultClean, nil
}

// importVID/importHash are the vault version and content hash profileHandler's fake vault holds.
const importVID = "11111111-2222-4333-8444-555555555555"

var importHash = strings.Repeat("ab", 32)

func importReq(r *domain.CreateContractRequest) {
	r.ImportedExecutedInstrument, r.ImportSourceReference, r.ImportSourceSHA256 = true, "vault://documents/"+importVID, importHash
}

// An import is created DRAFT, IMPORTED_UNVERIFIED, scan_status NOT_CONFIGURED when no scanner is configured, and
// NOT_SCANNED when one is declared. Nothing is scanned or verified at creation, and a native contract has no scan status.
func TestImport_CreatedUnverifiedAndQuarantined(t *testing.T) {
	h, st, _ := profileHandler(true)
	w := createWith(h, importReq)
	b := decodeJSON(t, w)
	if w.Code != http.StatusCreated || b["provenance"] != "IMPORTED_UNVERIFIED" || b["scan_status"] != "NOT_CONFIGURED" || b["status"] != "DRAFT" {
		t.Fatalf("import without scanner: %d %s", w.Code, w.Body)
	}
	for id, c := range st.contracts {
		if c.Status != domain.ContractStatusDraft || c.JurisdictionProfile.ScanStatus != domain.ScanNotConfigured {
			t.Fatalf("%s stored as %s / %s", id, c.Status, c.JurisdictionProfile.ScanStatus)
		}
	}

	sc := &fakeScanner{}
	h, _, _ = profileHandler(true)
	h.WithImportScanner(sc)
	b = decodeJSON(t, createWith(h, importReq))
	if b["scan_status"] != "NOT_SCANNED" || b["provenance"] != "IMPORTED_UNVERIFIED" || sc.calls != 0 {
		t.Fatalf("import with a scanner declared: %v (scan calls %d)", b, sc.calls)
	}

	h, _, _ = profileHandler(true)
	w = createWith(h, func(r *domain.CreateContractRequest) {})
	if b = decodeJSON(t, w); w.Code != http.StatusCreated || b["provenance"] != "NATIVE" {
		t.Fatalf("native: %d %s", w.Code, w.Body)
	} else if _, has := b["scan_status"]; has || strings.Contains(w.Body.String(), "scan_status") {
		t.Fatalf("a native contract must carry no scan status: %s", w.Body)
	}
}

// Whatever the scan status (including CLEAN), an import can never be approved, sent, executed or certified: the
// gate refuses with the stable unverified_import_not_activatable code and names the scan state while it is not CLEAN.
func TestImport_NeverVerified_WhateverTheScanStatus(t *testing.T) {
	for _, scan := range []string{"", domain.ScanNotScanned, domain.ScanNotConfigured, domain.ScanClean, domain.ScanInfected, domain.ScanError} {
		p := domain.JurisdictionProfile{JurisdictionGate: "ENFORCED", JurisdictionReview: "CERTIFIED",
			Provenance: domain.ProvenanceImportedUnverified, ScanStatus: scan}
		for _, a := range []string{domain.ActionApprove, domain.ActionSendForSignature, domain.ActionExecute,
			domain.ActionRegulatorySubmission, domain.ActionLegalDeadlineCertified} {
			b := domain.EvaluateJurisdictionGate(p, a, false)
			if b == nil || b.Code != domain.CodeUnverifiedImport {
				t.Fatalf("scan %q action %s: %+v", scan, a, b)
			}
			if scan != domain.ScanClean && !strings.Contains(b.Reason, "scan status") {
				t.Fatalf("scan %q: reason does not name the scan state: %q", scan, b.Reason)
			}
		}
	}
	if !domain.ImportScanBlocks("") || !domain.ImportScanBlocks("SOMETHING_NEW") || domain.ImportScanBlocks(domain.ScanClean) {
		t.Fatal("only CLEAN lifts the scan block; unknown and empty values fail closed")
	}
}
