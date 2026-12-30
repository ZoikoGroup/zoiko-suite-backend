package config

import "testing"

// Tracker PC-05b: the deployment-wide gate settings only ever raise a close gate to ENFORCE. Unset and "off" raise
// nothing (the per-entity modes decide); "enforce", any other value and a typo raise (fail closed).
func TestRaisesToEnforce(t *testing.T) {
	for raw, want := range map[string]bool{"": false, "off": false, " OFF ": false, "enforce": true, "ENFORCE": true, "observe": true, "enforc": true} {
		if got := raisesToEnforce(raw); got != want {
			t.Errorf("raisesToEnforce(%q) = %v, want %v", raw, got, want)
		}
	}
}
