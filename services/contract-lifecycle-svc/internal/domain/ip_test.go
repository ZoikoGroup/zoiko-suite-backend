package domain

import "testing"

func TestIPAsset_DeriveExpiry(t *testing.T) {
	cases := []struct {
		status   IPStatus
		expires  string
		want     string
		wantDays int
		hasDays  bool
	}{
		{IPRegistered, "2026-06-10", "REGISTERED", 9, true},
		{IPRegistered, "2026-06-01", "REGISTERED", 0, true}, // expires today is still live
		{IPRegistered, "2026-05-31", "EXPIRED", -1, true},
		{IPPending, "2020-01-01", "PENDING", 0, false}, // only a registered asset expires
		{IPRegistered, "", "REGISTERED", 0, false},     // no expiry recorded: never derived expired
		{IPAbandoned, "2020-01-01", "ABANDONED", 0, false},
	}
	for _, c := range cases {
		a := IPAsset{Status: c.status, ExpiresOn: c.expires}
		a.Derive("2026-06-01")
		if a.EffectiveStatus != c.want || (a.DaysToExpiry != nil) != c.hasDays || (c.hasDays && *a.DaysToExpiry != c.wantDays) {
			t.Errorf("%s exp=%q: %s days=%v", c.status, c.expires, a.EffectiveStatus, a.DaysToExpiry)
		}
		if a.RegistryVerified {
			t.Error("an asset must never claim to be verified against a registry")
		}
	}
}

func TestIPLicence_DeriveAndOverlap(t *testing.T) {
	cases := []struct {
		l    IPLicence
		want string
	}{
		{IPLicence{StartsOn: "2026-07-01"}, "SCHEDULED"},
		{IPLicence{StartsOn: "2026-01-01"}, "ACTIVE"}, // perpetual
		{IPLicence{StartsOn: "2026-01-01", EndsOn: "2026-05-31"}, "EXPIRED"},
		{IPLicence{StartsOn: "2026-01-01", EndsOn: "2026-06-01"}, "ACTIVE"},
		{IPLicence{StartsOn: "2026-01-01", TerminatedOn: "2026-05-01"}, "TERMINATED"},
	}
	for _, c := range cases {
		c.l.Derive("2026-06-01")
		if c.l.EffectiveStatus != c.want {
			t.Errorf("%+v: %s, want %s", c.l, c.l.EffectiveStatus, c.want)
		}
	}
	a := IPLicence{StartsOn: "2026-01-01", EndsOn: "2026-12-31"}
	for _, o := range []struct {
		l    IPLicence
		want bool
	}{
		{IPLicence{StartsOn: "2026-12-31"}, true},
		{IPLicence{StartsOn: "2027-01-01"}, false},
		{IPLicence{StartsOn: "2025-01-01", EndsOn: "2025-12-31"}, false},
		{IPLicence{StartsOn: "2025-01-01"}, true}, // perpetual from before
		{IPLicence{StartsOn: "2027-01-01", TerminatedOn: "2027-06-01"}, false},
	} {
		if got := a.Overlaps(o.l); got != o.want || o.l.Overlaps(a) != o.want {
			t.Errorf("overlap with %+v = %v, want %v", o.l, got, o.want)
		}
	}
	early := IPLicence{StartsOn: "2026-01-01", TerminatedOn: "2026-03-01"} // ended early, so it frees the rest of the year
	if early.Overlaps(IPLicence{StartsOn: "2026-04-01"}) {
		t.Error("a terminated licence still blocks the period after termination")
	}
}

func TestCreateIPAssetRequest(t *testing.T) {
	ok := func(r CreateIPAssetRequest) CreateIPAssetRequest { return r }
	base := CreateIPAssetRequest{LegalEntityID: "le", IPType: "TRADEMARK", Title: "ZOIKO"}
	if s := (&base).InitialStatus(); s != IPUnregistered {
		t.Errorf("no filing: %s", s)
	}
	pend := ok(base)
	pend.ApplicationNo = "A-1"
	if pend.InitialStatus() != IPPending {
		t.Error("application only should be PENDING")
	}
	reg := ok(base)
	reg.RegistrationNo, reg.RegisteredOn, reg.ExpiresOn, reg.EvidenceRef = "R-1", "2025-01-01", "2035-01-01", "cert-1"
	if err := reg.Validate(); err != nil || reg.InitialStatus() != IPRegistered {
		t.Errorf("registered: %v", err)
	}
	for name, r := range map[string]CreateIPAssetRequest{
		"number without date":    {LegalEntityID: "le", IPType: "PATENT", Title: "t", RegistrationNo: "R"},
		"date without number":    {LegalEntityID: "le", IPType: "PATENT", Title: "t", RegisteredOn: "2025-01-01"},
		"expiry before grant":    {LegalEntityID: "le", IPType: "PATENT", Title: "t", RegistrationNo: "R", RegisteredOn: "2025-01-01", ExpiresOn: "2024-01-01"},
		"expiry on unregistered": {LegalEntityID: "le", IPType: "PATENT", Title: "t", ExpiresOn: "2030-01-01"},
		"bad type":               {LegalEntityID: "le", IPType: "SECRET_SAUCE", Title: "t"},
		"no entity":              {IPType: "PATENT", Title: "t"},
		"bad date":               {LegalEntityID: "le", IPType: "PATENT", Title: "t", FiledOn: "soon"},
	} {
		if err := r.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestIPRequests(t *testing.T) {
	if err := (&CompleteIPDeadlineRequest{}).Validate("2026-01-01"); err == nil {
		t.Error("deadline completed without evidence")
	}
	if err := (&AddIPDeadlineRequest{Kind: "NOPE", Title: "t", DueDate: "2026-01-01", Basis: "b"}).Validate(); err == nil {
		t.Error("unknown deadline kind")
	}
	if err := (&AddLicenceRequest{Direction: "OUT", CounterpartyName: "c", Territory: "EU", StartsOn: "2026-02-01", EndsOn: "2026-01-01"}).Validate(); err == nil {
		t.Error("licence ending before it starts")
	}
	if err := (&AssignIPAssetRequest{Assignee: "x", AssignedOn: "2026-01-01"}).Validate(); err == nil {
		t.Error("assignment without the deed reference")
	}
	if err := (&AbandonIPAssetRequest{}).Validate("2026-01-01"); err == nil {
		t.Error("abandon without a reason")
	}
	tr := TerminateLicenceRequest{Reason: "breach"}
	if err := tr.Validate("2026-01-01"); err != nil || tr.TerminatedOn != "2026-01-01" {
		t.Errorf("terminate default date: %v %q", err, tr.TerminatedOn)
	}
}
