package handler_test

// Tracker TR-05d4c (ZS-FIN-CTO-003 Q12): how a return's correction records the identity it reached general-ledger-svc
// and intercompany-accounting-svc with, why it waits when treasury's workload identity cannot be had, and how a
// correction general-ledger-svc already holds from an earlier attempt is taken rather than refused.

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"zoiko.io/treasury-svc/internal/domain"
)

func TestTR05d4c_EachAttemptRecordsTheIdentityItWentWith(t *testing.T) {
	for _, identity := range []string{domain.CorrectionIdentityWorkload, domain.CorrectionIdentityForwarded} {
		f := tr05d3Setup(t, true)
		f.c.identity = identity
		code, out, body := f.correct(t)
		if code != http.StatusOK || out.Status != domain.ReturnReconciled {
			t.Fatalf("%s: %d %s", identity, code, body)
		}
		o := f.rs.outcomes[0]
		if o.CorrectionIdentity != identity || o.ActorPrincipalID != "controller-1" {
			t.Fatalf("%s: outcome %+v", identity, o)
		}
		// The person is still the one authorized here, whichever identity carries the calls.
		if fmt.Sprint(f.az.checks) != "[controller-1|ent-a|TREASURY_RETURN_CORRECT]" {
			t.Fatalf("%s: checks %v", identity, f.az.checks)
		}
	}
}

func TestTR05d4c_AnAttemptThatReachedNeitherServiceNamesNoIdentity(t *testing.T) {
	// A blocker stops it before any call.
	f := tr05d3Setup(t, true)
	f.c.identity = domain.CorrectionIdentityWorkload
	f.rs.ret.NetCreditedAmount, f.rs.ret.BreakdownVerifiedBy = "", nil
	if code, _, body := f.correct(t); code != http.StatusOK || len(f.c.calls) != 0 {
		t.Fatalf("blocked: %d %s %v", code, body, f.c.calls)
	}
	if o := f.rs.outcomes[0]; o.CorrectionIdentity != "" || o.PendingReason != domain.PendingBreakdownMissing {
		t.Fatalf("blocked outcome %+v", o)
	}
	// A same-entity transfer posted nothing and calls nothing.
	f = tr05d3Setup(t, true)
	f.c.identity = domain.CorrectionIdentityWorkload
	f.rs.transfer.IsCrossEntity, f.rs.transfer.SourceJournalID, f.rs.transfer.IntercompanyEntryID = false, "", ""
	f.s.bankAccounts["tgt"].LegalEntityID = "ent-a"
	f.rs.ret.FeeWithheldAmount, f.rs.ret.NetCreditedAmount, f.rs.ret.FeeBearer = "0", "400", ""
	if code, _, body := f.correct(t); code != http.StatusOK || len(f.c.calls) != 0 {
		t.Fatalf("same entity: %d %s %v", code, body, f.c.calls)
	}
	if o := f.rs.outcomes[0]; o.CorrectionIdentity != "" || o.PendingReason != "" {
		t.Fatalf("same-entity outcome %+v", o)
	}
}

func TestTR05d4c_WithoutTheWorkloadIdentityTheReturnWaits(t *testing.T) {
	refused := fmt.Errorf("%w: identity-context 400 unauthorized_client the workload is not enrolled in this tenant", domain.ErrWorkloadIdentityRefused)
	unavailable := fmt.Errorf("%w: identity-context 503 temporarily_unavailable", domain.ErrWorkloadIdentityUnavailable)
	for name, tc := range map[string]struct {
		setup         func(f *tr05d3Fixture)
		reason, calls string
		journal, icID string
		inDetail      string
	}{
		"refused reading the original": {func(f *tr05d3Fixture) { f.c.journal, f.c.journalErr = nil, refused },
			domain.PendingWorkloadIdentityRefused, "journal:j-orig", "", "", "not enrolled"},
		"unavailable reading the original": {func(f *tr05d3Fixture) { f.c.journal, f.c.journalErr = nil, unavailable },
			domain.PendingWorkloadIdentityUnavailable, "journal:j-orig", "", "", "503"},
		"refused posting": {func(f *tr05d3Fixture) { f.c.postErr = refused },
			domain.PendingWorkloadIdentityRefused, "journal:j-orig,period:2026-12-20,post", "", "", ""},
		"unavailable opening intercompany": {func(f *tr05d3Fixture) { f.c.openErr = unavailable },
			domain.PendingWorkloadIdentityUnavailable, "journal:j-orig,period:2026-12-20,post,ic-open", "j-corr", "", ""},
		"refused recording the leg": {func(f *tr05d3Fixture) { f.c.legErr = refused },
			domain.PendingWorkloadIdentityRefused, "journal:j-orig,period:2026-12-20,post,ic-open,ic-leg", "j-corr", "ic-corr", ""},
		"period closed, the lookup refused": {func(f *tr05d3Fixture) {
			f.c.periodErr, f.c.bySourceErr = domain.ErrAccountingPeriodNotOpen, refused
		}, domain.PendingWorkloadIdentityRefused, "journal:j-orig,period:2026-12-20,by-source:treasury-return:ret-1", "", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := tr05d3Setup(t, true)
			f.c.identity = domain.CorrectionIdentityWorkload
			tc.setup(f)
			code, out, body := f.correct(t)
			if code != http.StatusOK || out.Status != domain.ReturnCorrectionPending {
				t.Fatalf("%d %s", code, body)
			}
			o := f.rs.outcomes[0]
			if o.PendingReason != tc.reason || !strings.Contains(o.PendingDetail, tc.inDetail) ||
				o.CorrectionJournalID != tc.journal || o.IntercompanyCorrectionID != tc.icID || o.CorrectionIdentity != domain.CorrectionIdentityWorkload {
				t.Fatalf("outcome %+v", o)
			}
			// Nothing after the failing step: the call is not repeated under the person's principal or otherwise.
			if got := strings.Join(f.c.calls, ","); got != tc.calls {
				t.Fatalf("calls %s, want %s", got, tc.calls)
			}
		})
	}
}

func TestTR05d4c_ACorrectionGeneralLedgerAlreadyHoldsIsTaken(t *testing.T) {
	conflict := fmt.Errorf("%w: %w: a different request", domain.ErrLedgerRefused, domain.ErrLedgerSourceEventConflict)
	// An earlier attempt's posting landed but its answer never came back; this attempt (another person, or the workload
	// instead of forwarding) sends a request that differs only in its accountable actor.
	f := tr05d3Setup(t, true)
	f.c.identity = domain.CorrectionIdentityWorkload
	f.c.postErr, f.c.bySourceAfterPost = conflict, "j-earlier"
	code, out, body := f.correct(t)
	if code != http.StatusOK || out.Status != domain.ReturnReconciled || out.CorrectionJournalID != "j-earlier" || out.IntercompanyCorrectionID != "ic-corr" {
		t.Fatalf("%d %s", code, body)
	}
	if got := strings.Join(f.c.calls, ","); got != "journal:j-orig,period:2026-12-20,post,by-source:treasury-return:ret-1,ic-open,ic-leg" {
		t.Fatalf("calls %s", got)
	}
	if fmt.Sprint(f.c.legs) != "[ic-corr j-earlier stmt-7]" {
		t.Fatalf("legs %v", f.c.legs)
	}

	// Nothing committed under the return's identity: the conflict stands and the return waits (never posted twice).
	f = tr05d3Setup(t, true)
	f.c.postErr = conflict
	if code, out, body := f.correct(t); code != http.StatusOK || out.Status != domain.ReturnCorrectionPending {
		t.Fatalf("no journal: %d %s", code, body)
	}
	if o := f.rs.outcomes[0]; o.PendingReason != domain.PendingGLRefused || o.CorrectionJournalID != "" {
		t.Fatalf("no journal outcome %+v", o)
	}
	if got := strings.Join(f.c.calls, ","); got != "journal:j-orig,period:2026-12-20,post,by-source:treasury-return:ret-1" {
		t.Fatalf("no journal calls %s", got)
	}

	// The lookup itself fails: its failure is the reason.
	f = tr05d3Setup(t, true)
	f.c.postErr, f.c.bySourceErr = conflict, domain.ErrGLServiceUnavailable
	if _, out, _ := f.correct(t); out.Status != domain.ReturnCorrectionPending || f.rs.outcomes[0].PendingReason != domain.PendingGLUnavailable {
		t.Fatalf("lookup down: %+v", f.rs.outcomes[0])
	}

	// Any other refusal is not looked up.
	f = tr05d3Setup(t, true)
	f.c.postErr = fmt.Errorf("%w: 422 x", domain.ErrLedgerRefused)
	if _, _, _ = f.correct(t); strings.Contains(strings.Join(f.c.calls, ","), "by-source") {
		t.Fatalf("plain refusal looked up: %v", f.c.calls)
	}
}

func TestTR05d4c_EveryWorkloadFailureHasItsReason(t *testing.T) {
	for err, want := range map[error]string{
		domain.ErrWorkloadIdentityRefused:                                                  domain.PendingWorkloadIdentityRefused,
		fmt.Errorf("x: %w", domain.ErrWorkloadIdentityUnavailable):                         domain.PendingWorkloadIdentityUnavailable,
		fmt.Errorf("%w: %w", domain.ErrLedgerRefused, domain.ErrLedgerSourceEventConflict): domain.PendingGLRefused,
	} {
		if got := domain.PendingReasonFor(err); got != want {
			t.Errorf("%v: %s, want %s", err, got, want)
		}
	}
}
