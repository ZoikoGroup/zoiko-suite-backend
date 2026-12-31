package store_test

// Row-level-security proof for the Legal-domain tables added by the newest migrations.
//
// Every other database test in this package connects as the Postgres superuser, and a superuser bypasses RLS entirely,
// so those tests cannot show that a policy works. This test creates a NOSUPERUSER, NOBYPASSRLS role, connects as it, and
// installs the tenant context exactly as the store does (set_config('app.tenant_id', $1, true) inside a transaction).
//
// Per table it asserts: (a) tenant A cannot read, insert, update or delete tenant B's rows, (b) with no tenant context
// (or an empty one) nothing is readable or writable, (c) append-only tables reject UPDATE and DELETE for that role,
// (d) the table has ENABLE and FORCE ROW LEVEL SECURITY and a tenant policy for every command.
//
// Like the other suites it needs TEST_DATABASE_URL and DESTROYS the schema of that database, so it refuses any database
// whose name does not contain "test". It leaves an empty public schema behind so the other suites rebuild from scratch.

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// rlsnsuTables lists the tables created by this service's newest migrations (see the file header of each migration).
// appendOnly: UPDATE and DELETE are refused by trigger. noDelete: DELETE is refused by trigger (UPDATE is a guarded transition).
var rlsnsuTables = []rlsnsuTable{
	{name: "obligation_dispute_successors", appendOnly: true},
	{name: "obligation_dispute_quarantine", appendOnly: true},
	{name: "obligation_dispute_quarantine_reconciliations", noDelete: true},
	{name: "legal_containment_switches", noDelete: true},
	{name: "legal_containment_audit", appendOnly: true},
	// L21 tenant-wide emergency containment (migration 000015).
	{name: "legal_tenant_containment", noDelete: true},
	{name: "legal_tenant_containment_audit", appendOnly: true},
	{name: "outbox_redrive_requests", appendOnly: true},
	{name: "outbox_redrive_decisions", appendOnly: true},
	// Directive 083 (migration 000017): withdrawal reviews (guarded decision, never deleted) and remedy fulfilments (append-only).
	{name: "obligation_dispute_withdrawal_reviews", noDelete: true},
	{name: "obligation_dispute_remedy_fulfilments", appendOnly: true},
}

// rlsnsuExtra are policy-less assertions on pre-existing tables touched by the same migrations (FORCE only).
var rlsnsuForceOnly = []string{"obligation_disputes", "outbox_requeues"}

const (
	rlsnsuRole = "rls_probe_nsu"
	rlsnsuPass = "rls_probe_nsu_pw"
)

type rlsnsuTable struct {
	name       string
	appendOnly bool
	noDelete   bool
}

type rlsnsuEnv struct {
	admin *pgx.Conn
	dsn   *url.URL
}

func rlsnsuSetup(t *testing.T) *rlsnsuEnv {
	t.Helper()
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("Skipping Postgres integration test: TEST_DATABASE_URL not set")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("TEST_DATABASE_URL not parseable: %v", err)
	}
	if !strings.Contains(strings.ToLower(strings.TrimPrefix(u.Path, "/")), "test") {
		t.Fatalf("refusing to run: database %q is not recognisably disposable (this test drops the public schema)", u.Path)
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, raw)
	if err != nil {
		t.Fatalf("connect admin: %v", err)
	}
	t.Cleanup(func() {
		c := context.Background()
		_, _ = admin.Exec(c, `DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public; GRANT ALL ON SCHEMA public TO PUBLIC`)
		admin.Close(c)
	})
	var super bool
	if err := admin.QueryRow(ctx, `SELECT rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&super); err != nil || !super {
		t.Skip("TEST_DATABASE_URL user is not a superuser; cannot create the probe role")
	}

	if _, err := admin.Exec(ctx, `DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public; GRANT ALL ON SCHEMA public TO PUBLIC`); err != nil {
		t.Fatalf("reset schema: %v", err)
	}
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "../../deployments/migrations")
	ups, err := filepath.Glob(filepath.Join(dir, "*.up.sql"))
	if err != nil || len(ups) == 0 {
		t.Fatalf("no up migrations found in %s (%v)", dir, err)
	}
	sort.Strings(ups)
	for _, f := range ups {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		if _, err := admin.Exec(ctx, string(b)); err != nil {
			t.Fatalf("apply %s: %v", filepath.Base(f), err)
		}
	}
	if _, err := admin.Exec(ctx, fmt.Sprintf(`DO $$ BEGIN
		IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '%[1]s') THEN
			CREATE ROLE %[1]s LOGIN PASSWORD '%[2]s' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
		END IF; END $$;
		ALTER ROLE %[1]s NOSUPERUSER NOBYPASSRLS;
		GRANT USAGE ON SCHEMA public TO %[1]s;
		GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO %[1]s;
		GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO %[1]s;`, rlsnsuRole, rlsnsuPass)); err != nil {
		t.Fatalf("create probe role: %v", err)
	}
	return &rlsnsuEnv{admin: admin, dsn: u}
}

func (e *rlsnsuEnv) appConn(t *testing.T) *pgx.Conn {
	t.Helper()
	u := *e.dsn
	u.User = url.UserPassword(rlsnsuRole, rlsnsuPass)
	c, err := pgx.Connect(context.Background(), u.String())
	if err != nil {
		t.Fatalf("connect as %s: %v", rlsnsuRole, err)
	}
	t.Cleanup(func() { c.Close(context.Background()) })
	var super, bypass bool
	if err := c.QueryRow(context.Background(), `SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`).Scan(&super, &bypass); err != nil {
		t.Fatal(err)
	}
	if super || bypass {
		t.Fatalf("probe role must be non-superuser and non-BYPASSRLS (super=%v bypass=%v)", super, bypass)
	}
	return c
}

// insertSQL builds a text-literal value for every NOT NULL column without a default, so a row can be seeded without
// knowing the table. Values are unique per call (n) so primary and unique keys never collide.
func (e *rlsnsuEnv) insertSQL(t *testing.T, table, tenant string, n int) (string, []any) {
	t.Helper()
	rows, err := e.admin.Query(context.Background(), `
		SELECT a.attname, format_type(a.atttypid, a.atttypmod),
		       CASE WHEN ty.typtype = 'd' THEN (SELECT bt.typname FROM pg_type bt WHERE bt.oid = ty.typbasetype) ELSE ty.typname END,
		       ty.typtype::text, ty.typcategory::text, ty.oid
		  FROM pg_attribute a JOIN pg_type ty ON ty.oid = a.atttypid
		 WHERE a.attrelid = $1::regclass AND a.attnum > 0 AND NOT a.attisdropped AND a.attgenerated = ''
		   AND (a.attname = 'tenant_id' OR (a.attnotnull AND NOT a.atthasdef AND a.attidentity = ''))
		 ORDER BY a.attnum`, table)
	if err != nil {
		t.Fatalf("columns of %s: %v", table, err)
	}
	type col struct {
		name, typ, base, kind, cat string
		oid                        uint32
	}
	var cols []col
	for rows.Next() {
		var c col
		if err := rows.Scan(&c.name, &c.typ, &c.base, &c.kind, &c.cat, &c.oid); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, c)
	}
	rows.Close()
	var names, ph []string
	var args []any
	for i, c := range cols {
		var v string
		switch {
		case c.name == "tenant_id":
			v = tenant
		case c.kind == "e":
			if err := e.admin.QueryRow(context.Background(), `SELECT enumlabel FROM pg_enum WHERE enumtypid = $1 ORDER BY enumsortorder LIMIT 1`, c.oid).Scan(&v); err != nil {
				t.Fatalf("enum for %s.%s: %v", table, c.name, err)
			}
		case c.cat == "A":
			v = "{}"
		default:
			switch c.base {
			case "text", "varchar", "bpchar", "name", "citext":
				v = fmt.Sprintf("v%d", n)
			case "uuid":
				v = fmt.Sprintf("00000000-0000-4000-8000-%012d", n)
			case "int2", "int4", "int8", "numeric", "float4", "float8":
				v = fmt.Sprintf("%d", n)
			case "bool":
				v = "false"
			case "timestamptz", "timestamp":
				v = "2026-01-01 00:00:00+00"
			case "date":
				v = "2026-01-01"
			case "time":
				v = "00:00:00"
			case "interval":
				v = "1 day"
			case "json", "jsonb":
				v = "{}"
			case "bytea":
				v = fmt.Sprintf("\\x%02x", n)
			default:
				t.Fatalf("rls seed generator does not know column %s.%s of type %s", table, c.name, c.typ)
			}
		}
		names = append(names, `"`+c.name+`"`)
		ph = append(ph, fmt.Sprintf("$%d::%s", i+1, c.typ))
		args = append(args, v)
	}
	return fmt.Sprintf(`INSERT INTO %s (%s) VALUES (%s)`, table, strings.Join(names, ","), strings.Join(ph, ",")), args
}

// scoped runs fn in a transaction that is always rolled back. tenant == nil installs no tenant context at all.
func rlsnsuScoped(t *testing.T, c *pgx.Conn, tenant *string, fn func(tx pgx.Tx)) {
	t.Helper()
	ctx := context.Background()
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if tenant != nil {
		if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", *tenant); err != nil {
			t.Fatal(err)
		}
	}
	fn(tx)
}

func rlsnsuSQLState(err error) string {
	var pe *pgconn.PgError
	if err != nil && errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

func TestRLS_NonSuperuser_NewLegalTables(t *testing.T) {
	env := rlsnsuSetup(t)
	ctx := context.Background()
	app := env.appConn(t)
	tenantA, tenantB, empty := "tenant-rls-a", "tenant-rls-b", ""

	for _, tbl := range rlsnsuTables {
		tbl := tbl
		t.Run(tbl.name, func(t *testing.T) {
			// (d) RLS is enabled and forced, with a tenant policy covering every command.
			var enabled, forced bool
			if err := env.admin.QueryRow(ctx, `SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE oid = $1::regclass`, tbl.name).Scan(&enabled, &forced); err != nil {
				t.Fatal(err)
			}
			if !enabled || !forced {
				t.Fatalf("%s: relrowsecurity=%v relforcerowsecurity=%v, want both true", tbl.name, enabled, forced)
			}
			var tenantPolicies int
			if err := env.admin.QueryRow(ctx, `SELECT count(*) FROM pg_policies WHERE tablename = $1 AND cmd = 'ALL'
				AND qual LIKE '%tenant_id%app.tenant_id%' AND with_check LIKE '%tenant_id%app.tenant_id%'`, tbl.name).Scan(&tenantPolicies); err != nil {
				t.Fatal(err)
			}
			if tenantPolicies == 0 {
				t.Fatalf("%s: no FOR ALL policy with a tenant USING and WITH CHECK", tbl.name)
			}

			// Seed one row per tenant as the superuser. Triggers and CHECK/FK constraints are lifted only for seeding and
			// the cross-tenant probes: this test proves RLS, and the domain rules have their own tests.
			if _, err := env.admin.Exec(ctx, `ALTER TABLE `+tbl.name+` DISABLE TRIGGER USER`); err != nil {
				t.Fatal(err)
			}
			if _, err := env.admin.Exec(ctx, `DO $$ DECLARE r RECORD; BEGIN
				FOR r IN SELECT conname FROM pg_constraint WHERE conrelid = '`+tbl.name+`'::regclass AND contype IN ('c','f') LOOP
					EXECUTE format('ALTER TABLE `+tbl.name+` DROP CONSTRAINT %I', r.conname);
				END LOOP; END $$`); err != nil {
				t.Fatal(err)
			}
			// The seed rows take column defaults (status PROPOSED), so the one-open-switch-per-tenant index would refuse the
			// probe's second own-tenant row. It is a domain rule with its own test, not part of what this proves.
			if tbl.name == "legal_tenant_containment" {
				if _, err := env.admin.Exec(ctx, `DROP INDEX IF EXISTS uq_tenant_containment_open`); err != nil {
					t.Fatal(err)
				}
			}
			n := 1
			for _, ten := range []string{tenantA, tenantB} {
				q, args := env.insertSQL(t, tbl.name, ten, n)
				n++
				if _, err := env.admin.Exec(ctx, q, args...); err != nil {
					t.Fatalf("seed %s for %s: %v", tbl.name, ten, err)
				}
			}
			count := func(tx pgx.Tx) int {
				var c int
				if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+tbl.name).Scan(&c); err != nil {
					t.Fatal(err)
				}
				return c
			}

			// (a) read: each tenant sees exactly its own row.
			for _, ten := range []string{tenantA, tenantB} {
				ten := ten
				rlsnsuScoped(t, app, &ten, func(tx pgx.Tx) {
					if got := count(tx); got != 1 {
						t.Fatalf("%s sees %d rows of %s, want exactly its own 1", ten, got, tbl.name)
					}
					var other int
					if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+tbl.name+` WHERE tenant_id <> $1`, ten).Scan(&other); err != nil || other != 0 {
						t.Fatalf("%s sees %d foreign rows of %s (err %v)", ten, other, tbl.name, err)
					}
				})
			}
			// (b) no context, or an empty one: nothing readable.
			rlsnsuScoped(t, app, nil, func(tx pgx.Tx) {
				if got := count(tx); got != 0 {
					t.Fatalf("no tenant context sees %d rows of %s, want 0", got, tbl.name)
				}
			})
			rlsnsuScoped(t, app, &empty, func(tx pgx.Tx) {
				if got := count(tx); got != 0 {
					t.Fatalf("empty tenant context sees %d rows of %s, want 0", got, tbl.name)
				}
			})
			// (a)+(b) insert: own tenant allowed (proves the probe row is valid); foreign tenant, no context and empty refused by RLS.
			insertAs := func(ctxTenant *string, rowTenant string) error {
				var err error
				rlsnsuScoped(t, app, ctxTenant, func(tx pgx.Tx) {
					q, args := env.insertSQL(t, tbl.name, rowTenant, 100)
					_, err = tx.Exec(ctx, q, args...)
				})
				return err
			}
			if err := insertAs(&tenantA, tenantA); err != nil {
				t.Fatalf("own-tenant insert into %s refused: %v", tbl.name, err)
			}
			for name, c := range map[string]struct {
				ctxTenant *string
				row       string
			}{"foreign tenant": {&tenantA, tenantB}, "no context": {nil, tenantA}, "empty context": {&empty, tenantA}} {
				if err := insertAs(c.ctxTenant, c.row); rlsnsuSQLState(err) != "42501" {
					t.Fatalf("%s insert into %s: want RLS violation 42501, got %v", name, tbl.name, err)
				}
			}
			// (a) update/delete across tenants touch nothing; the same statements on own rows do (control).
			rlsnsuScoped(t, app, &tenantA, func(tx pgx.Tx) {
				tag, err := tx.Exec(ctx, `UPDATE `+tbl.name+` SET tenant_id = tenant_id WHERE tenant_id = $1`, tenantB)
				if err != nil || tag.RowsAffected() != 0 {
					t.Fatalf("tenant A updated %d of tenant B's %s rows (err %v)", tag.RowsAffected(), tbl.name, err)
				}
				tag, err = tx.Exec(ctx, `DELETE FROM `+tbl.name+` WHERE tenant_id = $1`, tenantB)
				if err != nil || tag.RowsAffected() != 0 {
					t.Fatalf("tenant A deleted %d of tenant B's %s rows (err %v)", tag.RowsAffected(), tbl.name, err)
				}
				if tag, err = tx.Exec(ctx, `UPDATE `+tbl.name+` SET tenant_id = tenant_id`); err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("control: tenant A should update its own 1 row of %s, got %d (err %v)", tbl.name, tag.RowsAffected(), err)
				}
			})
			rlsnsuScoped(t, app, nil, func(tx pgx.Tx) {
				if tag, err := tx.Exec(ctx, `UPDATE `+tbl.name+` SET tenant_id = tenant_id`); err != nil || tag.RowsAffected() != 0 {
					t.Fatalf("no-context update touched %d rows of %s (err %v)", tag.RowsAffected(), tbl.name, err)
				}
				if tag, err := tx.Exec(ctx, `DELETE FROM `+tbl.name); err != nil || tag.RowsAffected() != 0 {
					t.Fatalf("no-context delete touched %d rows of %s (err %v)", tag.RowsAffected(), tbl.name, err)
				}
			})
			// moving a row to another tenant is refused (WITH CHECK on UPDATE).
			rlsnsuScoped(t, app, &tenantA, func(tx pgx.Tx) {
				if _, err := tx.Exec(ctx, `UPDATE `+tbl.name+` SET tenant_id = $1`, tenantB); rlsnsuSQLState(err) != "42501" {
					t.Fatalf("re-tenanting a %s row: want 42501, got %v", tbl.name, err)
				}
			})

			// (c) the guard triggers are back on: append-only / no-delete tables refuse the role's own-tenant writes.
			if _, err := env.admin.Exec(ctx, `ALTER TABLE `+tbl.name+` ENABLE TRIGGER USER`); err != nil {
				t.Fatal(err)
			}
			if tbl.appendOnly {
				rlsnsuScoped(t, app, &tenantA, func(tx pgx.Tx) {
					if tag, err := tx.Exec(ctx, `UPDATE `+tbl.name+` SET tenant_id = tenant_id`); err == nil {
						t.Fatalf("%s is append-only but the role updated %d rows", tbl.name, tag.RowsAffected())
					}
				})
			}
			if tbl.appendOnly || tbl.noDelete {
				rlsnsuScoped(t, app, &tenantA, func(tx pgx.Tx) {
					if tag, err := tx.Exec(ctx, `DELETE FROM `+tbl.name); err == nil {
						t.Fatalf("%s refuses deletes but the role deleted %d rows", tbl.name, tag.RowsAffected())
					}
				})
			}
		})
	}

	for _, name := range rlsnsuForceOnly {
		var enabled, forced bool
		if err := env.admin.QueryRow(ctx, `SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE oid = $1::regclass`, name).Scan(&enabled, &forced); err != nil {
			t.Fatal(err)
		}
		if !enabled || !forced {
			t.Errorf("%s: relrowsecurity=%v relforcerowsecurity=%v, want both true", name, enabled, forced)
		}
	}
}

// F6: the review-overdue sweep scans engaged switches of every tenant through SELECT-only policies that name themselves with
// app.containment_overdue_scan. Without the setting nothing leaks; with it rows can be read but never written.
func TestRLS_NonSuperuser_ContainmentOverdueScanIsGatedAndSelectOnly(t *testing.T) {
	env := rlsnsuSetup(t)
	ctx := context.Background()
	app := env.appConn(t)
	for _, tbl := range []string{"legal_containment_switches", "legal_tenant_containment"} {
		if _, err := env.admin.Exec(ctx, `ALTER TABLE `+tbl+` DISABLE TRIGGER USER`); err != nil {
			t.Fatal(err)
		}
		if _, err := env.admin.Exec(ctx, `DO $$ DECLARE r RECORD; BEGIN
			FOR r IN SELECT conname FROM pg_constraint WHERE conrelid = '`+tbl+`'::regclass AND contype IN ('c','f') LOOP
				EXECUTE format('ALTER TABLE `+tbl+` DROP CONSTRAINT %I', r.conname);
			END LOOP; END $$`); err != nil {
			t.Fatal(err)
		}
		if _, err := env.admin.Exec(ctx, `DROP INDEX IF EXISTS uq_tenant_containment_open, uq_containment_open`); err != nil {
			t.Fatal(err)
		}
		for i, ten := range []string{"tenant-scan-a", "tenant-scan-b"} {
			q, args := env.insertSQL(t, tbl, ten, i+1)
			if _, err := env.admin.Exec(ctx, q, args...); err != nil {
				t.Fatalf("seed %s: %v", tbl, err)
			}
		}
		count := func(tx pgx.Tx) int {
			var c int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+tbl).Scan(&c); err != nil {
				t.Fatal(err)
			}
			return c
		}
		rlsnsuScoped(t, app, nil, func(tx pgx.Tx) {
			if n := count(tx); n != 0 {
				t.Fatalf("%s: no setting and no tenant sees %d rows", tbl, n)
			}
			if _, err := tx.Exec(ctx, "SELECT set_config('app.containment_overdue_scan', 'false', true)"); err != nil {
				t.Fatal(err)
			}
			if n := count(tx); n != 0 {
				t.Fatalf("%s: scan=false sees %d rows", tbl, n)
			}
		})
		rlsnsuScoped(t, app, nil, func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, "SELECT set_config('app.containment_overdue_scan', 'true', true)"); err != nil {
				t.Fatal(err)
			}
			if n := count(tx); n != 2 {
				t.Fatalf("%s: the scan sees %d rows, want both tenants' 2", tbl, n)
			}
			if tag, err := tx.Exec(ctx, `UPDATE `+tbl+` SET tenant_id = tenant_id`); err != nil || tag.RowsAffected() != 0 {
				t.Fatalf("%s: the scan setting allowed an update of %d rows (err %v)", tbl, tag.RowsAffected(), err)
			}
			if tag, err := tx.Exec(ctx, `DELETE FROM `+tbl); err != nil || tag.RowsAffected() != 0 {
				t.Fatalf("%s: the scan setting allowed a delete of %d rows (err %v)", tbl, tag.RowsAffected(), err)
			}
			q, args := env.insertSQL(t, tbl, "tenant-scan-a", 50)
			if _, err := tx.Exec(ctx, q, args...); rlsnsuSQLState(err) != "42501" {
				t.Fatalf("%s: the scan setting allowed an insert: %v", tbl, err)
			}
		})
	}
}

// Q6 (migration 000018): the six void_* / voided_* columns added to obligation_dispute_withdrawal_reviews are covered by the
// table's tenant policy like every other column. As the NOBYPASSRLS role, tenant B can neither read tenant A's voided review
// nor void a pending one of tenant A's nor edit the void columns of a voided one; tenant A (control) can do each on its own.
// Triggers and CHECK/FK constraints are lifted only for seeding and the probes, as in the test above: this proves RLS, and the
// domain rules for voiding have their own tests (dispute_q6_pg_test.go).
func TestRLS_NonSuperuser_VoidedWithdrawalReviewColumns(t *testing.T) {
	env := rlsnsuSetup(t)
	ctx := context.Background()
	app := env.appConn(t)
	const tbl = "obligation_dispute_withdrawal_reviews"
	tenantA, tenantB := "tenant-rls-q6-a", "tenant-rls-q6-b"

	if _, err := env.admin.Exec(ctx, `ALTER TABLE `+tbl+` DISABLE TRIGGER USER`); err != nil {
		t.Fatal(err)
	}
	if _, err := env.admin.Exec(ctx, `DO $$ DECLARE r RECORD; BEGIN
		FOR r IN SELECT conname FROM pg_constraint WHERE conrelid = '`+tbl+`'::regclass AND contype IN ('c','f') LOOP
			EXECUTE format('ALTER TABLE `+tbl+` DROP CONSTRAINT %I', r.conname);
		END LOOP; END $$`); err != nil {
		t.Fatal(err)
	}
	// The six columns exist (migration 000018 was applied by setup).
	var cols int
	if err := env.admin.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_name = $1
		AND column_name IN ('voided_at','void_reason_code','void_outcome_code','voided_by','voided_subject','void_correlation_id')`, tbl).Scan(&cols); err != nil || cols != 6 {
		t.Fatalf("void columns present = %d (err %v), want 6", cols, err)
	}
	// Per tenant: one VOIDED review (v) and one PENDING review (p).
	ids := map[string][2]string{}
	n := 1
	for _, ten := range []string{tenantA, tenantB} {
		var id [2]string
		for i, status := range []string{"VOIDED", "PENDING"} {
			q, args := env.insertSQL(t, tbl, ten, n)
			n++
			if _, err := env.admin.Exec(ctx, q, args...); err != nil {
				t.Fatalf("seed: %v", err)
			}
			if err := env.admin.QueryRow(ctx, `UPDATE `+tbl+` SET status = $2 WHERE tenant_id = $1 AND withdrawal_reason = $3 RETURNING review_id::text`, ten, status, fmt.Sprintf("v%d", n-1)).Scan(&id[i]); err != nil {
				t.Fatalf("set status %s: %v", status, err)
			}
		}
		ids[ten] = id
	}
	// stamp the void columns on each tenant's VOIDED row
	if _, err := env.admin.Exec(ctx, `UPDATE `+tbl+` SET voided_at = now(), void_reason_code = 'DISPUTE_RESOLVED_BEFORE_REVIEW', void_outcome_code = 'REJECTED',
		voided_by = 'resolver', voided_subject = 'subject-resolver', void_correlation_id = 'corr-void' WHERE status = 'VOIDED'`); err != nil {
		t.Fatal(err)
	}
	voidedA, pendingA := ids[tenantA][0], ids[tenantA][1]
	voidedB := ids[tenantB][0]

	// read: B cannot see A's voided review or any of its void columns; B sees its own.
	rlsnsuScoped(t, app, &tenantB, func(tx pgx.Tx) {
		var c int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+tbl+` WHERE review_id::text = $1 OR review_id::text = $2`, voidedA, pendingA).Scan(&c); err != nil || c != 0 {
			t.Fatalf("tenant B reads %d of tenant A's reviews (err %v)", c, err)
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+tbl+` WHERE void_reason_code IS NOT NULL OR voided_at IS NOT NULL OR voided_by IS NOT NULL OR void_correlation_id IS NOT NULL`).Scan(&c); err != nil || c != 1 {
			t.Fatalf("tenant B sees %d voided rows, want only its own 1 (err %v)", c, err)
		}
		var reason string
		if err := tx.QueryRow(ctx, `SELECT void_reason_code FROM `+tbl+` WHERE review_id::text = $1`, voidedB).Scan(&reason); err != nil || reason != "DISPUTE_RESOLVED_BEFORE_REVIEW" {
			t.Fatalf("tenant B cannot read its own void reason: %q %v", reason, err)
		}
	})
	// no context: no void column is readable.
	rlsnsuScoped(t, app, nil, func(tx pgx.Tx) {
		var c int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+tbl+` WHERE void_reason_code IS NOT NULL`).Scan(&c); err != nil || c != 0 {
			t.Fatalf("no tenant context reads %d voided rows (err %v)", c, err)
		}
	})
	// write: B cannot void A's pending review, nor edit or clear A's void columns, nor stamp them.
	rlsnsuScoped(t, app, &tenantB, func(tx pgx.Tx) {
		for name, q := range map[string]string{
			"void A's pending review": `UPDATE ` + tbl + ` SET status='VOIDED', voided_at=now(), void_reason_code='DISPUTE_RESOLVED_BEFORE_REVIEW', void_outcome_code='REJECTED', voided_by='x', voided_subject='x', void_correlation_id='x' WHERE review_id::text = '` + pendingA + `'`,
			"edit A's void columns":   `UPDATE ` + tbl + ` SET void_reason_code='TAMPERED', voided_by='x', void_outcome_code='x', void_correlation_id='x' WHERE review_id::text = '` + voidedA + `'`,
			"clear A's void columns":  `UPDATE ` + tbl + ` SET voided_at=NULL, void_reason_code=NULL, voided_subject=NULL WHERE tenant_id = '` + tenantA + `'`,
			"unvoid A's review":       `UPDATE ` + tbl + ` SET status='PENDING' WHERE review_id::text = '` + voidedA + `'`,
		} {
			tag, err := tx.Exec(ctx, q)
			if err != nil || tag.RowsAffected() != 0 {
				t.Fatalf("tenant B %s: %d rows affected (err %v), want 0", name, tag.RowsAffected(), err)
			}
		}
		// re-tenanting its own voided row into A is refused by WITH CHECK
		if _, err := tx.Exec(ctx, `UPDATE `+tbl+` SET tenant_id = $1 WHERE review_id::text = $2`, tenantA, voidedB); rlsnsuSQLState(err) != "42501" {
			t.Fatalf("moving B's voided review to tenant A: want 42501, got %v", err)
		}
	})
	// control: A can void its own pending review and edit its own void columns, so the probes above were meaningful.
	rlsnsuScoped(t, app, &tenantA, func(tx pgx.Tx) {
		if tag, err := tx.Exec(ctx, `UPDATE `+tbl+` SET status='VOIDED', voided_at=now(), void_reason_code='DISPUTE_RESOLVED_BEFORE_REVIEW', void_outcome_code='REJECTED', voided_by='a', voided_subject='a', void_correlation_id='a' WHERE review_id::text = $1`, pendingA); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("control: A voids its own pending review: %d rows (err %v)", tag.RowsAffected(), err)
		}
		if tag, err := tx.Exec(ctx, `UPDATE `+tbl+` SET voided_by='a2' WHERE review_id::text = $1`, voidedA); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("control: A edits its own void columns: %d rows (err %v)", tag.RowsAffected(), err)
		}
	})
	// and the superuser still sees B's void columns untouched (every probe runs in a rolled-back transaction).
	var by, reason string
	if err := env.admin.QueryRow(ctx, `SELECT voided_by, void_reason_code FROM `+tbl+` WHERE review_id::text = $1`, voidedB).Scan(&by, &reason); err != nil || by != "resolver" || reason != "DISPUTE_RESOLVED_BEFORE_REVIEW" {
		t.Fatalf("tenant B's void columns changed: %q %q (err %v)", by, reason, err)
	}
}
