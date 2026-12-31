// Command preflight-000023 is the READ-ONLY pre-deployment inventory required by directive ZS-LEG-DEC-083 item H1.
//
// Migration 000023 restores the rule-pack requirement on a CERTIFIED licence deadline evaluation and refuses to run when
// a CERTIFIED row without a pack already exists. This tool tells a person, before the migration is deployed, which
// CERTIFIED rows have a missing or invalid pack, entity scope, source, or downstream reference, so the situation is
// handled by a reviewed procedure (see README.md) rather than discovered as a failed migration.
//
// It never writes. It opens one READ ONLY transaction (and refuses to continue if the server does not report the
// transaction read-only), it quarantines nothing, deletes nothing and invents no pack. A result of "ZERO" is only
// reported when every row was visible to the connecting role; otherwise the result is INCOMPLETE.
//
// The DSN comes from the environment (PREFLIGHT_DATABASE_URL, falling back to DATABASE_URL), never from a flag, so it
// does not land in a shell history or a process list.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ToolVersion changes whenever the set of checks changes.
const ToolVersion = "preflight-000023/1.0.0"

// Result values of a preflight run.
const (
	ResultZero       = "ZERO"       // every CERTIFIED row was visible and none violates a check
	ResultNonZero    = "NONZERO"    // at least one CERTIFIED row violates a check
	ResultIncomplete = "INCOMPLETE" // the run could not see every row (table absent, or row-level security hid rows): NOT a zero
)

// Schema states the tool can see.
const (
	SchemaTableAbsent       = "TABLE_ABSENT"
	SchemaStrictInForce     = "STRICT_PACK_CONSTRAINT_IN_FORCE" // 000021's constraint (or 000023's) is present: 000023 would change nothing
	SchemaPackRelaxed       = "PACK_CONSTRAINT_RELAXED"         // only the relaxed (withdrawn 000022 text) or no constraint: 000023 would act
	SchemaStrictNotValidate = "STRICT_PACK_CONSTRAINT_NOT_VALIDATED"
)

// Finding codes. Stable: they appear in the signed result and in the quarantine procedure.
const (
	CodePackRefMissing         = "PACK_REF_MISSING"
	CodePackVersionMissing     = "PACK_VERSION_MISSING"
	CodePackResolutionMismatch = "PACK_RESOLUTION_MISMATCH"
	CodeEntityScopeMissing     = "ENTITY_SCOPE_MISSING"
	CodeSourceMissing          = "SOURCE_MISSING"
	CodeApplicabilityMissing   = "APPLICABILITY_DECISION_MISSING"
	CodeApplicabilityOrphan    = "APPLICABILITY_DECISION_ORPHAN"
	CodePredecessorBroken      = "PREDECESSOR_CHAIN_BROKEN"
)

// Constraint is one CHECK constraint on licence_deadline_evaluations.
type Constraint struct {
	Name      string `json:"name"`
	Validated bool   `json:"validated"`
	Strict    bool   `json:"requires_pack"`
	Def       string `json:"definition"`
}

// SchemaState is what the tool saw, so the reader knows which side of 000023 the database is on.
type SchemaState struct {
	State                   string       `json:"state"`
	TablePresent            bool         `json:"table_present"`
	AppliedMigrationsTable  bool         `json:"schema_migrations_table_present"`
	AppliedMigrations       []string     `json:"applied_migrations_000021_to_000024"`
	Migration000023Recorded *bool        `json:"migration_000023_recorded,omitempty"`
	Constraints             []Constraint `json:"check_constraints"`
	NamedConstraintPresent  bool         `json:"named_constraint_ck_licence_deadline_certified_complete_present"`
	WouldRefuse000023       bool         `json:"migration_000023_would_refuse"`
	WouldRefuseExplanation  string       `json:"migration_000023_would_refuse_explanation"`
	ConnectingRole          string       `json:"connecting_role"`
	RoleBypassesRLS         bool         `json:"role_bypasses_row_level_security"`
	ServerVersion           string       `json:"server_version"`
	TransactionReadOnly     string       `json:"transaction_read_only"`
}

// CheckRun records whether a check ran.
type CheckRun struct {
	Check  string `json:"check"`
	Status string `json:"status"` // RUN | NOT_CHECKED
	Reason string `json:"reason,omitempty"`
}

// ClockRef is a downstream clock that cites an offending evaluation as its evidence.
type ClockRef struct {
	ClockID  string `json:"clock_id"`
	TenantID string `json:"tenant_id"`
}

// Row identifies one offending CERTIFIED row. Nothing from the row beyond identifiers is copied.
type Row struct {
	EvaluationID string     `json:"evaluation_id"`
	TenantID     string     `json:"tenant_id"`
	PermitID     string     `json:"permit_id"`
	Sequence     int        `json:"sequence"`
	CreatedAt    time.Time  `json:"created_at"`
	Codes        []string   `json:"codes"`
	ClockRefs    []ClockRef `json:"downstream_clock_references,omitempty"`
}

// Report is the machine-readable result.
type Report struct {
	ToolVersion     string         `json:"tool_version"`
	GeneratedAt     time.Time      `json:"generated_at"`
	Result          string         `json:"preflight_result"`
	ResultReason    string         `json:"preflight_result_reason"`
	Schema          SchemaState    `json:"schema_state_seen"`
	Checks          []CheckRun     `json:"checks"`
	CertifiedRows   int64          `json:"certified_rows_seen"`
	OffendingRows   int            `json:"offending_rows"`
	CountsByCode    map[string]int `json:"counts_by_code"`
	Rows            []Row          `json:"rows"`
	RowsTruncated   bool           `json:"rows_truncated"`
	ContentSHA256   string         `json:"content_sha256"`
	ReadOnly        bool           `json:"read_only"`
	WritesPerformed int            `json:"writes_performed"`
}

type options struct {
	maxRows int
}

// openReadOnly begins the one transaction the whole run uses.
func openReadOnly(ctx context.Context, pool *pgxpool.Pool) (pgx.Tx, error) {
	return pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.RepeatableRead})
}

// Run produces the report. It performs no write.
func Run(ctx context.Context, pool *pgxpool.Pool, now time.Time, opt options) (*Report, error) {
	tx, err := openReadOnly(ctx, pool)
	if err != nil {
		return nil, fmt.Errorf("begin read-only transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // a read-only transaction has nothing to commit

	rep := &Report{ToolVersion: ToolVersion, GeneratedAt: now.UTC(), CountsByCode: map[string]int{}, Rows: []Row{}, ReadOnly: true}
	st := &rep.Schema
	if err := tx.QueryRow(ctx, `SHOW transaction_read_only`).Scan(&st.TransactionReadOnly); err != nil {
		return nil, err
	}
	if st.TransactionReadOnly != "on" {
		return nil, errors.New("refusing to continue: the server does not report this transaction as read-only")
	}
	if err := tx.QueryRow(ctx, `SELECT current_user::text, version(),
		(SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user)`).Scan(&st.ConnectingRole, &st.ServerVersion, &st.RoleBypassesRLS); err != nil {
		return nil, err
	}

	if err := readSchema(ctx, tx, st); err != nil {
		return nil, err
	}

	var rowsFound []Row
	if st.TablePresent {
		rowsFound, err = findOffenders(ctx, tx, rep)
		if err != nil {
			return nil, err
		}
		if err := attachClockRefs(ctx, tx, rep, rowsFound); err != nil {
			return nil, err
		}
	} else {
		for _, c := range []string{"pack", "entity_scope", "source", "downstream_references"} {
			rep.Checks = append(rep.Checks, CheckRun{Check: c, Status: "NOT_CHECKED", Reason: "table licence_deadline_evaluations does not exist (migration 000021 not applied)"})
		}
	}

	rep.OffendingRows = len(rowsFound)
	rep.RowsTruncated = opt.maxRows > 0 && len(rowsFound) > opt.maxRows
	if rep.RowsTruncated {
		rowsFound = rowsFound[:opt.maxRows]
	}
	if rowsFound != nil {
		rep.Rows = rowsFound
	}

	// 000023 refuses on exactly this: relaxed schema and at least one CERTIFIED row with a blank pack_ref/pack_version.
	packOffenders := rep.CountsByCode[CodePackRefMissing] + rep.CountsByCode[CodePackVersionMissing]
	st.WouldRefuse000023 = st.State == SchemaPackRelaxed && packOffenders > 0
	switch {
	case st.State == SchemaPackRelaxed && packOffenders > 0:
		st.WouldRefuseExplanation = "the pack constraint is relaxed and CERTIFIED rows without a pack exist: 000023 would raise and stop"
	case st.State == SchemaStrictInForce:
		st.WouldRefuseExplanation = "a strict pack constraint is already in force: 000023 would not stop (and no pack violation can exist unless the constraint was added NOT VALID)"
	case st.State == SchemaTableAbsent:
		st.WouldRefuseExplanation = "the table does not exist"
	default:
		st.WouldRefuseExplanation = "no CERTIFIED row without a pack was found: 000023 would not stop"
	}

	switch {
	case !st.TablePresent:
		rep.Result, rep.ResultReason = ResultIncomplete, "licence_deadline_evaluations does not exist; nothing could be inventoried"
	case rep.OffendingRows > 0:
		rep.Result, rep.ResultReason = ResultNonZero, fmt.Sprintf("%d CERTIFIED row(s) violate at least one check", rep.OffendingRows)
	case !st.RoleBypassesRLS:
		rep.Result, rep.ResultReason = ResultIncomplete, "the connecting role is subject to row-level security, so rows of other tenants were not visible: this is NOT a zero. Re-run as the table owner / a role with BYPASSRLS granted for the audit"
	default:
		rep.Result, rep.ResultReason = ResultZero, "every CERTIFIED row was visible and none violates a check"
	}

	rep.ContentSHA256 = contentHash(rep)
	return rep, nil
}

func readSchema(ctx context.Context, tx pgx.Tx, st *SchemaState) error {
	st.AppliedMigrations = []string{}
	st.Constraints = []Constraint{}
	var present bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('public.licence_deadline_evaluations') IS NOT NULL`).Scan(&present); err != nil {
		return err
	}
	st.TablePresent = present
	if err := tx.QueryRow(ctx, `SELECT to_regclass('public.schema_migrations') IS NOT NULL`).Scan(&st.AppliedMigrationsTable); err != nil {
		return err
	}
	if st.AppliedMigrationsTable {
		rows, err := tx.Query(ctx, `SELECT filename FROM schema_migrations WHERE filename >= '000021' AND filename < '000025' ORDER BY filename`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var f string
			if err := rows.Scan(&f); err != nil {
				rows.Close()
				return err
			}
			st.AppliedMigrations = append(st.AppliedMigrations, f)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		rec := false
		for _, f := range st.AppliedMigrations {
			if strings.HasPrefix(f, "000023") {
				rec = true
			}
		}
		st.Migration000023Recorded = &rec
	}
	if !present {
		st.State = SchemaTableAbsent
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT conname, convalidated, pg_get_constraintdef(oid) FROM pg_constraint
		WHERE conrelid = 'public.licence_deadline_evaluations'::regclass AND contype = 'c' ORDER BY conname`)
	if err != nil {
		return err
	}
	defer rows.Close()
	strictValidated, strictAny := false, false
	for rows.Next() {
		var c Constraint
		if err := rows.Scan(&c.Name, &c.Validated, &c.Def); err != nil {
			return err
		}
		c.Strict = strings.Contains(c.Def, "pack_ref IS NOT NULL")
		if c.Name == "ck_licence_deadline_certified_complete" {
			st.NamedConstraintPresent = true
		}
		// 000023 first drops its own named constraint, then asks whether any other constraint still requires a pack.
		if c.Strict && c.Name != "ck_licence_deadline_certified_complete" {
			strictAny = true
			if c.Validated {
				strictValidated = true
			}
		}
		st.Constraints = append(st.Constraints, c)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	switch {
	case strictValidated:
		st.State = SchemaStrictInForce
	case strictAny:
		st.State = SchemaStrictNotValidate
	default:
		st.State = SchemaPackRelaxed
	}
	return nil
}

func tableExists(ctx context.Context, tx pgx.Tx, name string) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, "public."+name).Scan(&ok)
	return ok, err
}

func columnExists(ctx context.Context, tx pgx.Tx, table, col string) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = 'public' AND table_name = $1 AND column_name = $2)`, table, col).Scan(&ok)
	return ok, err
}

func findOffenders(ctx context.Context, tx pgx.Tx, rep *Report) ([]Row, error) {
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM licence_deadline_evaluations WHERE result = 'CERTIFIED'`).Scan(&rep.CertifiedRows); err != nil {
		return nil, err
	}
	hasDecisions, err := tableExists(ctx, tx, "applicability_decisions")
	if err != nil {
		return nil, err
	}
	orphanExpr := `NULL::text`
	if hasDecisions {
		orphanExpr = `CASE WHEN e.applicability_decision_id IS NOT NULL AND NOT EXISTS
			(SELECT 1 FROM applicability_decisions a WHERE a.applicability_decision_id = e.applicability_decision_id) THEN 'APPLICABILITY_DECISION_ORPHAN' END`
		rep.Checks = append(rep.Checks, CheckRun{Check: "downstream_applicability_decision_exists", Status: "RUN"})
	} else {
		rep.Checks = append(rep.Checks, CheckRun{Check: "downstream_applicability_decision_exists", Status: "NOT_CHECKED", Reason: "table applicability_decisions does not exist"})
	}
	rep.Checks = append(rep.Checks,
		CheckRun{Check: "pack", Status: "RUN"}, CheckRun{Check: "entity_scope", Status: "RUN"},
		CheckRun{Check: "source", Status: "RUN"}, CheckRun{Check: "downstream_predecessor_chain", Status: "RUN"})

	q := `SELECT evaluation_id::text, tenant_id::text, permit_id::text, sequence, created_at, array_remove(codes, NULL) FROM (
		SELECT e.evaluation_id, e.tenant_id, e.permit_id, e.sequence, e.created_at, ARRAY[
			CASE WHEN e.pack_ref IS NULL OR btrim(e.pack_ref) = '' THEN 'PACK_REF_MISSING' END,
			CASE WHEN e.pack_version IS NULL OR btrim(e.pack_version) = '' THEN 'PACK_VERSION_MISSING' END,
			CASE WHEN e.pack_ref IS NOT NULL AND btrim(e.pack_ref) <> '' AND e.resolution IS NOT NULL
			      AND e.resolution ? 'pack_ref' AND e.resolution->>'pack_ref' <> e.pack_ref THEN 'PACK_RESOLUTION_MISMATCH' END,
			CASE WHEN e.legal_entity_id IS NULL OR e.legal_entity_id = '00000000-0000-0000-0000-000000000000'::uuid
			      OR e.tenant_id = '00000000-0000-0000-0000-000000000000'::uuid THEN 'ENTITY_SCOPE_MISSING' END,
			CASE WHEN e.source_citation IS NULL OR btrim(e.source_citation) = '' OR e.anchor_source IS NULL OR btrim(e.anchor_source) = ''
			      OR e.approver IS NULL OR btrim(e.approver) = '' THEN 'SOURCE_MISSING' END,
			CASE WHEN e.applicability_decision_id IS NULL THEN 'APPLICABILITY_DECISION_MISSING' END,
			` + orphanExpr + `,
			CASE WHEN e.sequence > 1 AND (e.predecessor_evaluation_id IS NULL OR NOT EXISTS
			      (SELECT 1 FROM licence_deadline_evaluations p WHERE p.evaluation_id = e.predecessor_evaluation_id
			         AND p.tenant_id = e.tenant_id AND p.permit_id = e.permit_id AND p.sequence = e.sequence - 1)) THEN 'PREDECESSOR_CHAIN_BROKEN' END
		] AS codes FROM licence_deadline_evaluations e WHERE e.result = 'CERTIFIED') x
		WHERE cardinality(array_remove(codes, NULL)) > 0 ORDER BY created_at, evaluation_id`
	rows, err := tx.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Row
	for rows.Next() {
		var r Row
		if err := rows.Scan(&r.EvaluationID, &r.TenantID, &r.PermitID, &r.Sequence, &r.CreatedAt, &r.Codes); err != nil {
			return nil, err
		}
		r.CreatedAt = r.CreatedAt.UTC()
		for _, c := range r.Codes {
			rep.CountsByCode[c]++
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// attachClockRefs lists clocks that cite an offending evaluation as their evidence: reliance a quarantine must also cover.
func attachClockRefs(ctx context.Context, tx pgx.Tx, rep *Report, found []Row) error {
	const check = "downstream_clock_evidence_references"
	t, err := tableExists(ctx, tx, "obligation_clocks")
	if err != nil {
		return err
	}
	c := false
	if t {
		if c, err = columnExists(ctx, tx, "obligation_clocks", "evidence_evaluation_id"); err != nil {
			return err
		}
	}
	if !t || !c {
		rep.Checks = append(rep.Checks, CheckRun{Check: check, Status: "NOT_CHECKED", Reason: "obligation_clocks.evidence_evaluation_id does not exist"})
		return nil
	}
	rep.Checks = append(rep.Checks, CheckRun{Check: check, Status: "RUN"})
	if len(found) == 0 {
		return nil
	}
	ids := make([]string, len(found))
	idx := map[string]int{}
	for i, r := range found {
		ids[i] = r.EvaluationID
		idx[r.EvaluationID] = i
	}
	rows, err := tx.Query(ctx, `SELECT evidence_evaluation_id, clock_id::text, tenant_id::text FROM obligation_clocks
		WHERE evidence_evaluation_id = ANY($1) ORDER BY clock_id`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ev string
		var ref ClockRef
		if err := rows.Scan(&ev, &ref.ClockID, &ref.TenantID); err != nil {
			return err
		}
		found[idx[ev]].ClockRefs = append(found[idx[ev]].ClockRefs, ref)
	}
	return rows.Err()
}

// contentHash is a digest over the findings (not the timestamp), so two runs over the same data give the same digest and a
// signer can tell the summary they sign is the JSON that was produced.
func contentHash(r *Report) string {
	c := *r
	c.ContentSHA256, c.GeneratedAt = "", time.Time{}
	b, _ := json.Marshal(c)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Summary renders the human-readable result, including the block a person signs.
func Summary(r *Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "MIGRATION 000023 PREFLIGHT (READ ONLY)\n\n")
	fmt.Fprintf(&b, "Certified deadline rows seen : %d\n", r.CertifiedRows)
	fmt.Fprintf(&b, "Offending CERTIFIED rows     : %d\n", r.OffendingRows)
	for _, code := range []string{CodePackRefMissing, CodePackVersionMissing, CodePackResolutionMismatch, CodeEntityScopeMissing, CodeSourceMissing,
		CodeApplicabilityMissing, CodeApplicabilityOrphan, CodePredecessorBroken} {
		if n := r.CountsByCode[code]; n > 0 {
			fmt.Fprintf(&b, "  %-34s %d\n", code, n)
		}
	}
	for _, c := range r.Checks {
		if c.Status != "RUN" {
			fmt.Fprintf(&b, "NOT CHECKED: %s (%s)\n", c.Check, c.Reason)
		}
	}
	fmt.Fprintf(&b, "\nSchema state seen            : %s\n", r.Schema.State)
	fmt.Fprintf(&b, "000023 would refuse          : %v (%s)\n", r.Schema.WouldRefuse000023, r.Schema.WouldRefuseExplanation)
	b.WriteString("\n=== PREFLIGHT RESULT (to be signed by a person) ===\n")
	fmt.Fprintf(&b, "Tool version   : %s\n", r.ToolVersion)
	fmt.Fprintf(&b, "Generated at   : %s\n", r.GeneratedAt.Format(time.RFC3339))
	fmt.Fprintf(&b, "Schema state   : %s (connected as %s, bypasses RLS: %v)\n", r.Schema.State, r.Schema.ConnectingRole, r.Schema.RoleBypassesRLS)
	fmt.Fprintf(&b, "Result         : %s\n", r.Result)
	fmt.Fprintf(&b, "Zero/non-zero  : %s\n", zeroWord(r))
	fmt.Fprintf(&b, "Reason         : %s\n", r.ResultReason)
	fmt.Fprintf(&b, "Report SHA-256 : %s\n", r.ContentSHA256)
	b.WriteString("Writes made    : 0 (read-only transaction)\n")
	b.WriteString("Signed by (name, role): ______________________  Date: __________\n")
	b.WriteString("Independent reviewer  : ______________________  Date: __________\n")
	b.WriteString("=== END PREFLIGHT RESULT ===\n")
	return b.String()
}

func zeroWord(r *Report) string {
	switch r.Result {
	case ResultZero:
		return "ZERO"
	case ResultNonZero:
		return "NON-ZERO"
	}
	return "NOT DETERMINED"
}

func exitCode(r *Report) int {
	switch r.Result {
	case ResultZero:
		return 0
	case ResultNonZero:
		return 3
	}
	return 4
}

func main() {
	maxRows := flag.Int("max-rows", 0, "list at most this many offending rows (0 = all); counts are always complete")
	jsonOut := flag.String("json-out", "", "write the JSON report to this file (default: stdout)")
	flag.Parse()
	os.Exit(realMain(*maxRows, *jsonOut, os.Stdout, os.Stderr))
}

func realMain(maxRows int, jsonOut string, stdout, stderr io.Writer) int {
	dsn := os.Getenv("PREFLIGHT_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("DATABASE_URL")
	}
	if dsn == "" {
		fmt.Fprintln(stderr, "PREFLIGHT_DATABASE_URL (or DATABASE_URL) is required")
		return 1
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		fmt.Fprintln(stderr, "connect:", err)
		return 1
	}
	defer pool.Close()
	rep, err := Run(ctx, pool, time.Now(), options{maxRows: maxRows})
	if err != nil {
		fmt.Fprintln(stderr, "preflight failed:", err)
		return 1
	}
	raw, _ := json.MarshalIndent(rep, "", "  ")
	if jsonOut != "" {
		if err := os.WriteFile(jsonOut, raw, 0o600); err != nil {
			fmt.Fprintln(stderr, "write json:", err)
			return 1
		}
	} else {
		fmt.Fprintln(stdout, string(raw))
	}
	fmt.Fprintln(stderr, Summary(rep))
	return exitCode(rep)
}
