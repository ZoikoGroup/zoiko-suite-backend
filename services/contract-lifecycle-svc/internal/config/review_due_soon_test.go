package config

import "testing"

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestReviewDueSoon_DefaultOffProposalWindow(t *testing.T) {
	c, err := ReviewDueSoonFromEnv(env(nil))
	if err != nil || c.Enabled || c.Window.Hours() != 24 || !c.WindowIsProposal {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestReviewDueSoon_ExplicitAndRefusals(t *testing.T) {
	c, err := ReviewDueSoonFromEnv(env(map[string]string{"CONTAINMENT_REVIEW_DUE_SOON_ENABLED": "true", "CONTAINMENT_REVIEW_DUE_SOON_WINDOW": "48h"}))
	if err != nil || !c.Enabled || c.Window.Hours() != 48 || c.WindowIsProposal {
		t.Fatalf("%+v %v", c, err)
	}
	for _, bad := range []map[string]string{
		{"CONTAINMENT_REVIEW_DUE_SOON_ENABLED": "1"},
		{"CONTAINMENT_REVIEW_DUE_SOON_WINDOW": "soon"},
		{"CONTAINMENT_REVIEW_DUE_SOON_WINDOW": "0s"},
		{"CONTAINMENT_REVIEW_DUE_SOON_WINDOW": "-1h"},
		{"CONTAINMENT_REVIEW_DUE_SOON_WINDOW": "800h"},
	} {
		if _, err := ReviewDueSoonFromEnv(env(bad)); err == nil {
			t.Fatalf("%v must refuse startup", bad)
		}
	}
}
