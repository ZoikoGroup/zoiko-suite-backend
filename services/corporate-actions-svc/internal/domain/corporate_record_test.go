package domain

import (
	"strings"
	"testing"
)

func TestCreateRecordRequest_Validate(t *testing.T) {
	good := func() CreateRecordRequest {
		return CreateRecordRequest{LegalEntityID: "le-1", RecordType: RecordRegistryParticulars, Title: "Particulars",
			DocumentRef: "vault://cert-of-inc", Particulars: map[string]interface{}{
				"registered_name": "Acme Ltd", "registration_number": "123", "incorporation_date": "2020-01-31"}}
	}
	r := good()
	if err := r.Validate(); err != nil || r.SeriesKey != "registry-particulars" {
		t.Fatalf("good: %v %q", err, r.SeriesKey)
	}
	cases := map[string]func(*CreateRecordRequest){
		"no evidence":        func(r *CreateRecordRequest) { r.DocumentRef = " " },
		"no registered name": func(r *CreateRecordRequest) { delete(r.Particulars, "registered_name") },
		"bad date":           func(r *CreateRecordRequest) { r.Particulars["incorporation_date"] = "31/01/2020" },
		"unknown particular": func(r *CreateRecordRequest) { r.Particulars["tax_id"] = "x" },
		"bad digest":         func(r *CreateRecordRequest) { r.DigestSHA256 = "abc" },
		"bad type":           func(r *CreateRecordRequest) { r.RecordType = "OTHER" },
	}
	for name, mut := range cases {
		r := good()
		mut(&r)
		if err := r.Validate(); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	cert := CreateRecordRequest{LegalEntityID: "le-1", RecordType: RecordCertificate, Title: "c", DocumentRef: "d"}
	if err := cert.Validate(); err == nil || !strings.Contains(err.Error(), "parent_record_id") {
		t.Fatalf("certificate without parent: %v", err)
	}
	art := CreateRecordRequest{LegalEntityID: "le-1", RecordType: RecordConstitutional, Title: "Articles", DocumentRef: "d"}
	if err := art.Validate(); err == nil {
		t.Fatal("constitutional document needs a series_key")
	}
	note := CreateRecordRequest{LegalEntityID: "le-1", RecordType: RecordBookEntry, Title: "n", DocumentRef: "d",
		Particulars: map[string]interface{}{"registered_name": "x"}}
	if err := note.Validate(); err == nil {
		t.Fatal("particulars only belong on registry particulars")
	}
}

func TestFilingRequests_Validate(t *testing.T) {
	if err := (&FileRecordRequest{SubmittedOn: "2026-01-01", Outcome: FilingPending}).Validate(); err == nil {
		t.Fatal("a pending submission needs its reason")
	}
	f := FileRecordRequest{SubmittedOn: "2026-01-01"}
	if err := f.Validate(); err != nil || f.Outcome != FilingSubmitted {
		t.Fatalf("default outcome: %v %q", err, f.Outcome)
	}
	if err := (&AcknowledgeRecordRequest{Outcome: FilingRejected, RegistryRef: "r", DecidedOn: "2026-01-02"}).Validate(); err == nil {
		t.Fatal("a rejection needs its reason")
	}
	if err := (&AcknowledgeRecordRequest{Outcome: "MAYBE", RegistryRef: "r", DecidedOn: "2026-01-02"}).Validate(); err == nil {
		t.Fatal("outcome must be ACCEPTED or REJECTED")
	}
}
