package store

import (
	"testing"

	"zoiko.io/employee-master-svc/internal/domain"
)

// An employee created without a gender must be stored as NULL: employees_gender_check
// allows NULL or a listed value, never the empty string.
func TestGenderParamWritesAnUnsetGenderAsNull(t *testing.T) {
	if got := genderParam(""); got != nil {
		t.Fatalf("genderParam(\"\") = %v, want nil", got)
	}
	if got := genderParam(domain.GenderFemale); got != "FEMALE" {
		t.Fatalf("genderParam(FEMALE) = %v", got)
	}
}
