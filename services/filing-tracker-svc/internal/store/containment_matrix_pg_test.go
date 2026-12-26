package store_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"zoiko.io/filing-tracker-svc/internal/containment"
)

// H6: the two classes added by 000020 can be proposed, engaged and checked per entity; a tenant-wide switch refuses them
// too; and 000020 up / down / up is safe (the down is refused while such a switch exists, because switch history is
// append-only and cannot be removed).
func TestPgContainment_Migration000020_NewClassesAndUpDownUp(t *testing.T) {
	s, pool := containmentStore(t)
	ctx := ctxTenant("tenant-a")
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "../../deployments/migrations")
	read := func(n string) string {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	up, down := read("000020_containment_gated_command_classes.up.sql"), read("000020_containment_gated_command_classes.down.sql")
	bg := context.Background()

	for _, class := range []containment.CommandClass{containment.ClassPermitChangeApproval, containment.ClassPermitRenewalAuthorization} {
		if err := s.Check(ctx, "le-1", class); err != nil {
			t.Fatalf("%s must be open before engagement: %v", class, err)
		}
		ctEngage(t, s, ctx, "le-1", class)
		if err := s.Check(ctx, "le-1", class); !ctIsContained(err) {
			t.Fatalf("%s: engaged switch must contain: %v", class, err)
		}
		if err := s.Check(ctx, "le-2", class); err != nil {
			t.Fatalf("%s: another entity must stay open: %v", class, err)
		}
	}
	// the other classes are untouched by those switches
	if err := s.Check(ctx, "le-1", containment.ClassPermitEvidenceVerification); err != nil {
		t.Fatalf("an unrelated class was contained: %v", err)
	}
	// down refused while history of the new classes exists
	if _, err := pool.Exec(bg, down); err == nil || !strings.Contains(err.Error(), "000020 down refused") {
		t.Fatalf("down must be refused while switches of the new classes exist: %v", err)
	}
	if err := s.Check(ctx, "le-1", containment.ClassPermitChangeApproval); !ctIsContained(err) {
		t.Fatalf("a refused down released the containment: %v", err)
	}
	// up is idempotent
	if _, err := pool.Exec(bg, up); err != nil {
		t.Fatalf("up again: %v", err)
	}
}

func TestPgContainment_Migration000020_DownWhenNoNewClassSwitchExists(t *testing.T) {
	s, pool := containmentStore(t)
	ctx := ctxTenant("tenant-a")
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "../../deployments/migrations")
	read := func(n string) string {
		b, _ := os.ReadFile(filepath.Join(dir, n))
		return string(b)
	}
	up, down := read("000020_containment_gated_command_classes.up.sql"), read("000020_containment_gated_command_classes.down.sql")
	bg := context.Background()
	ctEngage(t, s, ctx, "le-1", containment.ClassPermitEvidenceVerification)
	if _, err := pool.Exec(bg, down); err != nil {
		t.Fatalf("down: %v", err)
	}
	// narrowed: the new class is refused by the table
	if _, err := pool.Exec(bg, `INSERT INTO legal_containment_switches (switch_id, tenant_id, legal_entity_id, command_class, status, purpose, requested_by, expires_at)
		VALUES ('x','tenant-a','le-9','PERMIT_RENEWAL_AUTHORIZATION','PROPOSED','long enough purpose','a', now() + interval '1 day')`); err == nil {
		t.Fatal("after down the table still accepts the new class")
	}
	// the existing engaged switch survived
	if err := s.Check(ctx, "le-1", containment.ClassPermitEvidenceVerification); !ctIsContained(err) {
		t.Fatalf("down released an existing containment: %v", err)
	}
	if _, err := pool.Exec(bg, up); err != nil {
		t.Fatalf("up: %v", err)
	}
	ctEngage(t, s, ctx, "le-1", containment.ClassPermitRenewalAuthorization)
}
