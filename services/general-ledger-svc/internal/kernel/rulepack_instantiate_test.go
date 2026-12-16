package kernel

import (
	"errors"
	"testing"
	"time"
)

// sameRuleSet decides whether a stored rule set is the one a pack would create under its name and version (tracker ID-11).
func TestSameRuleSetComparesWhatTheRuleSetIsNotWhereItIsInItsLifecycle(t *testing.T) {
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	wanted := RuleSet{RuleSetID: "new-id", Name: "ap-invoice-approved", Version: "1.0.0", Domain: "AP", EventType: "AP.INVOICE_APPROVED",
		BookType: "PRIMARY_STATUTORY", FrameworkID: "IFRS", TestPackID: "pack-ap-standard-1.0.0", EffectiveFrom: from, ContentHash: "h1",
		Status: RuleDraft, CreatedBy: "builder", RowVersion: 1}

	// a retry after the draft was tested, approved and activated by others is still the same rule set
	approvedAt := from.Add(48 * time.Hour)
	stored := wanted
	stored.RuleSetID, stored.Status, stored.CreatedBy, stored.RowVersion = "old-id", "ACTIVE", "someone-else", 4
	stored.ApprovedBy, stored.ApprovedAt, stored.ActivatedBy, stored.ActivatedAt, stored.TestsPassedHash = "approver", &approvedAt, "activator", &approvedAt, "h1"
	stored.EffectiveFrom = from.Add(0) // read back from a DATE column: the same day
	if err := sameRuleSet(&stored, &wanted); err != nil {
		t.Fatalf("lifecycle fields must not be compared: %v", err)
	}

	to := from.AddDate(1, 0, 0)
	for field, change := range map[string]func(*RuleSet){
		"content":                 func(r *RuleSet) { r.ContentHash = "h2" },
		"domain":                  func(r *RuleSet) { r.Domain = "AR" },
		"event_type":              func(r *RuleSet) { r.EventType = "AP.CREDIT_NOTE_RECEIVED" },
		"book_type":               func(r *RuleSet) { r.BookType = "MANAGEMENT" },
		"accounting_framework_id": func(r *RuleSet) { r.FrameworkID = "US_GAAP" },
		"jurisdiction":            func(r *RuleSet) { r.Jurisdiction = "DE" },
		"test_pack_id":            func(r *RuleSet) { r.TestPackID = "pack-ap-standard-2.0.0" },
		"effective_from":          func(r *RuleSet) { r.EffectiveFrom = from.AddDate(0, 0, 1) },
		"effective_to":            func(r *RuleSet) { r.EffectiveTo = &to },
	} {
		other := wanted
		change(&other)
		err := sameRuleSet(&other, &wanted)
		var ex *Exception
		if !errors.As(err, &ex) || ex.Family != FamDup || ex.Code != "RULE_SET_VERSION_CONFLICT" || ex.Facts["field"] != field {
			t.Errorf("%s differs: expected AK-DUP RULE_SET_VERSION_CONFLICT naming %s, got %v", field, field, err)
		}
	}
}
