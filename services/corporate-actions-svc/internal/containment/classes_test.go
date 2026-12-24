package containment

import "testing"

func TestClasses_IncludeOwnershipSnapshotCertification(t *testing.T) {
	if !ValidClass(ClassOwnershipSnapshotCertification) || !ValidClass(ClassShareFilingCertification) || ValidClass("RESOLUTION_CERTIFICATION") {
		t.Fatal("the class list is closed: share filing and ownership snapshot certification only")
	}
	if ClassList() != "SHARE_FILING_CERTIFICATION, OWNERSHIP_SNAPSHOT_CERTIFICATION" {
		t.Fatalf("class list: %s", ClassList())
	}
}
