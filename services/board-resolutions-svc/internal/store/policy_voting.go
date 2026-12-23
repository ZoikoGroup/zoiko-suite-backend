package store

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"zoiko.io/board-resolutions-svc/internal/domain"
)

// PolicyVotingStore is the resolution-side half of Q10. PgStore implements it.
type PolicyVotingStore interface {
	CreateEntitlementSnapshot(ctx context.Context, resolutionID, actorID string, req domain.CreateEntitlementSnapshotRequest) (*domain.EntitlementSnapshot, error)
	GetEntitlementSnapshot(ctx context.Context, resolutionID, snapshotID string) (*domain.EntitlementSnapshot, error)
	ListEntitlementSnapshots(ctx context.Context, resolutionID string) ([]domain.EntitlementSnapshot, error)
	// PreviewEntitlementSnapshot is the roster preview: allowed with no approved policy, never opens anything.
	PreviewEntitlementSnapshot(ctx context.Context, resolutionID, snapshotID, policyID string) (*domain.SnapshotPreview, error)

	RecordProxyDelegation(ctx context.Context, resolutionID, actorID string, req domain.RecordProxyDelegationRequest) (*domain.ProxyDelegation, error)
	VerifyProxyDelegation(ctx context.Context, resolutionID, delegationID, actorID string) (*domain.ProxyDelegation, error)
	RevokeProxyDelegation(ctx context.Context, resolutionID, delegationID, actorID string, req domain.RevokeProxyDelegationRequest) (*domain.ProxyDelegation, error)
	ListProxyDelegations(ctx context.Context, resolutionID string) ([]domain.ProxyDelegation, error)
	DeclareEntitlementConflict(ctx context.Context, resolutionID, actorID string, req domain.DeclareEntitlementConflictRequest) (*domain.EntitlementConflict, error)
	ListEntitlementConflicts(ctx context.Context, resolutionID string) ([]domain.EntitlementConflict, error)

	// OpenPolicyVoting opens voting under an APPROVED policy and a frozen entitlement snapshot. It fails closed with
	// a coded error (voting_policy_required, identity_binding_unverified, ...) when anything is missing.
	OpenPolicyVoting(ctx context.Context, id, actorID, policyID, snapshotID string) (*domain.BoardResolution, error)
	// CastBallot records one ballot for one entitlement. Rejected ballots are preserved in the rejection ledger.
	CastBallot(ctx context.Context, id, actorID string, req domain.CastBallotRequest, viaConsent bool) (*domain.Ballot, error)
	ListBallots(ctx context.Context, id string) (*domain.BallotLedger, error)
	PolicyTally(ctx context.Context, id string) (*domain.TallyReport, error)
	// CertifyVoting rechecks authority and material changes, computes the authoritative tally and resolves the
	// resolution PASSED or FAILED. The certifier must differ from the principal who opened voting.
	CertifyVoting(ctx context.Context, id, certifierID string, req *domain.CloseVotingRequest) (*domain.BoardResolution, *domain.Certification, error)
	GetCertification(ctx context.Context, id string) (*domain.Certification, error)
	// RestartVoting is the controlled restart after a material change: ballots of the round are kept but void, the
	// frozen policy and population are released and the resolution returns to PROPOSED.
	RestartVoting(ctx context.Context, id, actorID string, req domain.RestartVotingRequest) (*domain.BoardResolution, *domain.VotingRestart, error)
	GetPolicyVotingEvidence(ctx context.Context, id string) (*domain.PolicyVotingEvidence, error)

	RecordExternalAdoption(ctx context.Context, id, actorID string, req domain.RecordExternalAdoptionRequest) (*domain.ExternalAdoption, error)
	VerifyExternalAdoption(ctx context.Context, id, actorID string, req domain.VerifyExternalAdoptionRequest) (*domain.BoardResolution, *domain.ExternalAdoption, error)
	GetExternalAdoption(ctx context.Context, id string) (*domain.ExternalAdoption, error)
}

// ---------------------------------------------------------------- loaders

func loadEntitlementsTx(ctx context.Context, tx pgx.Tx, tenantID, snapshotID string) ([]domain.Entitlement, error) {
	rows, err := tx.Query(ctx, `
		SELECT entitlement_id::text, party_id, joint_party_ids, capacity_kind, COALESCE(seat_id,''), COALESCE(holding_id,''),
		       COALESCE(share_class_id,''), voting_rights, weight_num::text, weight_den::text, restrictions, excluded,
		       COALESCE(exclusion_reason,'')
		  FROM board_resolution_entitlements WHERE snapshot_id=$1::uuid AND tenant_id=$2
		 ORDER BY party_id, capacity_kind, COALESCE(seat_id, holding_id), entitlement_id`, snapshotID, tenantID)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()
	out := []domain.Entitlement{}
	for rows.Next() {
		var e domain.Entitlement
		var restr []byte
		if err := rows.Scan(&e.EntitlementID, &e.PartyID, &e.JointPartyIDs, &e.CapacityKind, &e.SeatID, &e.HoldingID,
			&e.ShareClassID, &e.VotingRights, &e.Weight.Numerator, &e.Weight.Denominator, &restr, &e.Excluded,
			&e.ExclusionReason); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(restr, &e.Restrictions); err != nil {
			return nil, err
		}
		if len(e.JointPartyIDs) == 0 {
			e.JointPartyIDs = nil
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

const snapshotColumns = `snapshot_id::text, resolution_id, legal_entity_id, policy_id::text, TO_CHAR(record_date,'YYYY-MM-DD'),
	source_register_version, COALESCE(source_register_ref,''), roster_snapshot_id::text, register_basis, entitlement_hash,
	created_by, created_at`

func scanSnapshot(row pgx.Row) (*domain.EntitlementSnapshot, error) {
	var sn domain.EntitlementSnapshot
	if err := row.Scan(&sn.SnapshotID, &sn.ResolutionID, &sn.LegalEntityID, &sn.PolicyID, &sn.RecordDate,
		&sn.SourceRegisterVersion, &sn.SourceRegisterRef, &sn.RosterSnapshotID, &sn.RegisterBasis, &sn.EntitlementHash,
		&sn.CreatedBy, &sn.CreatedAt); err != nil {
		return nil, err
	}
	sn.EntriesCrossChecked = domain.MarkerNotChecked
	return &sn, nil
}

func loadSnapshotTx(ctx context.Context, tx pgx.Tx, tenantID, resolutionID, snapshotID string) (*domain.EntitlementSnapshot, error) {
	if _, err := uuid.Parse(snapshotID); err != nil {
		return nil, domain.ErrEntitlementSnapshotRequired
	}
	sn, err := scanSnapshot(tx.QueryRow(ctx, `SELECT `+snapshotColumns+` FROM board_resolution_entitlement_snapshots
		WHERE snapshot_id=$1::uuid AND resolution_id=$2 AND tenant_id=$3`, snapshotID, resolutionID, tenantID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrEntitlementSnapshotRequired
	}
	if err != nil {
		return nil, mapPgError(err)
	}
	if sn.Entitlements, err = loadEntitlementsTx(ctx, tx, tenantID, snapshotID); err != nil {
		return nil, err
	}
	return sn, nil
}

func conflictedSetTx(ctx context.Context, tx pgx.Tx, tenantID, resolutionID string) (map[string]bool, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT entitlement_id::text FROM board_resolution_entitlement_conflicts
		WHERE resolution_id=$1 AND tenant_id=$2`, resolutionID, tenantID)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func bindingsForPartiesTx(ctx context.Context, tx pgx.Tx, tenantID, entityID string, parties []string) (map[string][]domain.IdentityBinding, error) {
	out := map[string][]domain.IdentityBinding{}
	if len(parties) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `SELECT `+bindingColumns+` FROM board_identity_bindings
		WHERE tenant_id=$1 AND legal_entity_id=$2 AND party_id = ANY($3) ORDER BY recorded_at, binding_id`, tenantID, entityID, parties)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()
	for rows.Next() {
		b, err := scanBinding(rows)
		if err != nil {
			return nil, err
		}
		out[b.PartyID] = append(out[b.PartyID], *b)
	}
	return out, rows.Err()
}

func loadProxiesTx(ctx context.Context, tx pgx.Tx, tenantID, resolutionID string) ([]domain.ProxyDelegation, error) {
	rows, err := tx.Query(ctx, proxySelect+` WHERE resolution_id=$1 AND tenant_id=$2 ORDER BY recorded_at, delegation_id`, resolutionID, tenantID)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()
	out := []domain.ProxyDelegation{}
	for rows.Next() {
		p, err := scanProxy(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// The revocation is read with scalar subqueries, not a join, so the same select can be used with FOR UPDATE / FOR SHARE.
const proxySelect = `SELECT delegation_id::text, resolution_id, entitlement_id::text, proxy_party_id, instruction,
	instrument_evidence_ref, valid_from, valid_to, recorded_by, recorded_at, verified_by, verified_at,
	(SELECT x.revoked_at FROM board_resolution_proxy_revocations x WHERE x.delegation_id = board_resolution_proxy_delegations.delegation_id AND x.tenant_id = board_resolution_proxy_delegations.tenant_id),
	(SELECT x.revoked_by FROM board_resolution_proxy_revocations x WHERE x.delegation_id = board_resolution_proxy_delegations.delegation_id AND x.tenant_id = board_resolution_proxy_delegations.tenant_id),
	(SELECT x.reason FROM board_resolution_proxy_revocations x WHERE x.delegation_id = board_resolution_proxy_delegations.delegation_id AND x.tenant_id = board_resolution_proxy_delegations.tenant_id)
	FROM board_resolution_proxy_delegations`

func scanProxy(row pgx.Row) (*domain.ProxyDelegation, error) {
	var p domain.ProxyDelegation
	if err := row.Scan(&p.DelegationID, &p.ResolutionID, &p.EntitlementID, &p.ProxyPartyID, &p.Instruction,
		&p.InstrumentEvidenceRef, &p.ValidFrom, &p.ValidTo, &p.RecordedBy, &p.RecordedAt, &p.VerifiedBy, &p.VerifiedAt,
		&p.RevokedAt, &p.RevokedBy, &p.RevocationReason); err != nil {
		return nil, err
	}
	return &p, nil
}

func bindingStatus(bs []domain.IdentityBinding, now time.Time) (string, []string) {
	if len(bs) == 0 {
		return "NOT_BOUND", nil
	}
	var principals []string
	best := ""
	rank := map[string]int{"VERIFIED": 5, "NOT_YET_VALID": 4, "EXPIRED": 3, "REVOKED": 2, "UNVERIFIED": 1}
	for _, b := range bs {
		ok, reason := b.ValidAt(now)
		st := "VERIFIED"
		if !ok {
			st = strings.ToUpper(reason)
		}
		if ok {
			principals = append(principals, b.PrincipalID)
		}
		if rank[st] > rank[best] {
			best = st
		}
	}
	return best, principals
}

// evaluateOpenReadiness is the one place that decides whether voting may open. It is used by the roster preview (which
// reports every blocker) and by open-voting (which refuses on the first). pol may be nil.
func (s *PgStore) evaluateOpenReadiness(ctx context.Context, tx pgx.Tx, tenantID string, r *domain.BoardResolution,
	pol *domain.VotingPolicy, sn *domain.EntitlementSnapshot, now time.Time) ([]domain.Blocker, []domain.PreviewEntitlement, error) {

	var blockers []domain.Blocker
	var rules *domain.PolicyRules
	today := now.UTC().Format("2006-01-02")
	switch {
	case pol == nil:
		blockers = append(blockers, domain.Blocker{Code: domain.CodeVotingPolicyRequired, Detail: domain.ErrVotingPolicyRequired.Msg})
	case pol.Status != domain.PolicyStatusApproved:
		blockers = append(blockers, domain.Blocker{Code: domain.CodeVotingPolicyNotApproved, Detail: "the voting policy is " + pol.Status + ", not APPROVED"})
	default:
		rules = &pol.Rules
		if err := rules.Validate(); err != nil {
			return nil, nil, err
		}
		switch {
		case pol.LegalEntityID != r.LegalEntityID:
			blockers = append(blockers, domain.Blocker{Code: domain.CodeVotingPolicyNotApplicable, Detail: "the policy belongs to another legal entity"})
		case !domain.DecisionTypeAllowedForMode(pol.DecisionType, r.Lifecycle.Mode):
			blockers = append(blockers, domain.Blocker{Code: domain.CodeVotingPolicyNotApplicable, Detail: "the policy decision_type " + pol.DecisionType + " does not fit a " + r.Lifecycle.Mode + " resolution"})
		case !pol.EffectiveOn(today):
			blockers = append(blockers, domain.Blocker{Code: domain.CodeVotingPolicyNotApplicable, Detail: "the policy is not effective on " + today})
		case pol.ComputeContentHash() != pol.ContentHash:
			blockers = append(blockers, domain.Blocker{Code: domain.CodeVotingPolicyChanged, Detail: "the policy content does not match its recorded hash"})
		}
	}
	if sn.PolicyID != nil && pol != nil && *sn.PolicyID != pol.PolicyID {
		blockers = append(blockers, domain.Blocker{Code: domain.CodeVotingPolicyNotApplicable, Detail: "the entitlement snapshot was prepared for another policy"})
	}
	if domain.HashEntitlements(sn.Entitlements) != sn.EntitlementHash {
		blockers = append(blockers, domain.Blocker{Code: domain.CodeEntitlementSnapshotChanged, Detail: domain.ErrEntitlementSnapshotChanged.Msg})
	}
	if sn.RegisterBasis == domain.RegisterBasisReferenced && sn.RosterSnapshotID != nil {
		rs, err := getRosterSnapshotTx(ctx, tx, r.ResolutionID, tenantID, *sn.RosterSnapshotID)
		switch {
		case err != nil:
			blockers = append(blockers, domain.Blocker{Code: domain.CodeStaleRegister, Detail: "the referenced register snapshot cannot be read"})
		case rs.Status != domain.RosterStatusRegister || rs.LegalEntityID != r.LegalEntityID:
			blockers = append(blockers, domain.Blocker{Code: domain.CodeStaleRegister, Detail: "the referenced register snapshot is not a successful read of this entity"})
		case now.Sub(rs.FetchedAt) > domain.MaxRosterSnapshotAge:
			blockers = append(blockers, domain.Blocker{Code: domain.CodeStaleRegister, Detail: "the referenced register snapshot is older than " + domain.MaxRosterSnapshotAge.String()})
		default:
			// A readable, fresh register read: every entitlement must be backed by it and it by them (Round 2 Q6(a)).
			if disc := domain.ReconcileWithRegister(sn.Entitlements, rs); len(disc) > 0 {
				sn.EntriesCrossChecked = domain.ReconciliationDiscrepant
				blockers = append(blockers, domain.Blocker{Code: domain.CodeRegisterDiscrepancy,
					Detail: "unexplained difference from the register read: " + domain.SummarizeDiscrepancies(disc) + " (resolve with an independent person and prepare a fresh snapshot)"})
			} else {
				sn.EntriesCrossChecked = domain.ReconciliationMatched
			}
		}
	}
	// L19: a deployment that says its entities have registers refuses a snapshot a caller merely asserted. The register
	// read the snapshot names is validated just above (successful read, same legal entity, fresh, entries reconciled);
	// what this service cannot verify is the register's own content, which stays the register's to attest.
	if domain.RequireRegisterReferencedEntitlement() && sn.RegisterBasis != domain.RegisterBasisReferenced {
		blockers = append(blockers, domain.Blocker{Code: domain.CodeRegisterSnapshotRequired, Detail: domain.ErrRegisterSnapshotRequired.Msg})
	}
	if rules != nil && *rules.RequireRegisterSourced && sn.RegisterBasis != domain.RegisterBasisReferenced {
		blockers = append(blockers, domain.Blocker{Code: domain.CodeRegisterNotVerified, Detail: domain.ErrRegisterNotVerified.Msg})
	}

	conflicted, err := conflictedSetTx(ctx, tx, tenantID, r.ResolutionID)
	if err != nil {
		return nil, nil, err
	}
	proxies, err := loadProxiesTx(ctx, tx, tenantID, r.ResolutionID)
	if err != nil {
		return nil, nil, err
	}
	partySet := map[string]bool{}
	for _, e := range sn.Entitlements {
		partySet[e.PartyID] = true
		for _, j := range e.JointPartyIDs {
			partySet[j] = true
		}
	}
	for _, p := range proxies {
		partySet[p.ProxyPartyID] = true
	}
	parties := make([]string, 0, len(partySet))
	for p := range partySet {
		parties = append(parties, p)
	}
	sort.Strings(parties)
	bindings, err := bindingsForPartiesTx(ctx, tx, tenantID, r.LegalEntityID, parties)
	if err != nil {
		return nil, nil, err
	}

	preview := make([]domain.PreviewEntitlement, 0, len(sn.Entitlements))
	var unbound []string
	eligible := 0
	castingSeatFound := false
	for _, e := range sn.Entitlements {
		pe := domain.PreviewEntitlement{Entitlement: e, Eligibility: "NOT_EVALUATED", ConflictDeclared: conflicted[e.EntitlementID], BoundPrincipalIDs: []string{}}
		isEligible := false
		if rules != nil {
			isEligible, pe.IneligibleReason = e.Eligibility(rules)
			pe.Eligibility = map[bool]string{true: "ELIGIBLE", false: "INELIGIBLE"}[isEligible]
			if isEligible {
				eligible++
				if rules.Tie.Mode == domain.TieCastingVote && e.SeatID == rules.Tie.CastingVoteSeatID {
					castingSeatFound = true
				}
			}
		}
		allowed := []string{e.PartyID}
		if rules != nil {
			allowed = e.PartiesAllowedToVote(rules)
		} else {
			allowed = append(allowed, e.JointPartyIDs...)
		}
		var all []domain.IdentityBinding
		for _, p := range allowed {
			all = append(all, bindings[p]...)
		}
		st, principals := bindingStatus(all, now)
		pe.BindingStatus, pe.BoundPrincipalIDs = st, principals
		if st != "VERIFIED" && rules != nil && *rules.ProxiesAllowed {
			for _, p := range proxies {
				if p.EntitlementID != e.EntitlementID {
					continue
				}
				if ok, _ := p.ValidAt(now); !ok {
					continue
				}
				if pst, pp := bindingStatus(bindings[p.ProxyPartyID], now); pst == "VERIFIED" {
					pe.BindingStatus, pe.BoundPrincipalIDs = "PROXY_VERIFIED", append(pe.BoundPrincipalIDs, pp...)
					break
				}
			}
		}
		if isEligible && pe.BindingStatus != "VERIFIED" && pe.BindingStatus != "PROXY_VERIFIED" {
			unbound = append(unbound, e.EntitlementID)
		}
		preview = append(preview, pe)
	}
	if rules != nil {
		if eligible == 0 {
			blockers = append(blockers, domain.Blocker{Code: domain.CodeEntitlementNotEligible, Detail: "the snapshot has no eligible entitlement under the policy"})
		}
		if rules.Tie.Mode == domain.TieCastingVote && !castingSeatFound {
			blockers = append(blockers, domain.Blocker{Code: domain.CodeVotingPolicyNotApplicable, Detail: "the policy's casting-vote seat has no eligible entitlement in the snapshot"})
		}
		if len(unbound) > 0 {
			blockers = append(blockers, domain.Blocker{Code: domain.CodeIdentityBindingUnverified,
				Detail: "eligible entitlements have no verified, currently valid identity binding", EntitlementIDs: unbound})
		}
	}
	return blockers, preview, nil
}

// ---------------------------------------------------------------- entitlement snapshots

func (s *PgStore) CreateEntitlementSnapshot(ctx context.Context, resolutionID, actorID string, req domain.CreateEntitlementSnapshotRequest) (*domain.EntitlementSnapshot, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	r, err := scanResolution(ctx, tx, resolutionID, tenantID, false)
	if err != nil {
		return nil, err
	}
	if r.Status != domain.ResolutionStatusDraft && r.Status != domain.ResolutionStatusProposed {
		return nil, domain.ErrInvalidState.WithDetail("an entitlement snapshot can only be prepared before voting opens")
	}
	if req.RecordDate > time.Now().UTC().Format("2006-01-02") {
		return nil, domain.ErrInvalidField
	}
	var policyID *string
	if req.PolicyID != "" {
		p, err := getPolicyTx(ctx, tx, tenantID, req.PolicyID, false)
		if err != nil {
			return nil, err
		}
		if p.LegalEntityID != r.LegalEntityID {
			return nil, domain.ErrVotingPolicyNotApplicable.WithDetail("the policy belongs to another legal entity")
		}
		policyID = &p.PolicyID
	}
	basis := domain.RegisterBasisAsserted
	var rosterID *string
	if req.RosterSnapshotID != "" {
		rs, err := getRosterSnapshotTx(ctx, tx, resolutionID, tenantID, req.RosterSnapshotID)
		if err != nil {
			return nil, err
		}
		if rs.Status != domain.RosterStatusRegister || rs.LegalEntityID != r.LegalEntityID {
			return nil, domain.ErrRosterSnapshotUnusable
		}
		// The named register read must be the read of the stated date and (when the register sent one) version.
		if rs.AsOf != req.RecordDate {
			return nil, domain.ErrStaleRegister.WithDetail("record_date differs from the register snapshot's as_of date " + rs.AsOf)
		}
		if rs.SourceVersion != "" && rs.SourceVersion != req.SourceRegisterVersion {
			return nil, domain.ErrStaleRegister.WithDetail("source_register_version differs from the register snapshot's version")
		}
		basis, rosterID = domain.RegisterBasisReferenced, &req.RosterSnapshotID
	}

	sn := &domain.EntitlementSnapshot{
		SnapshotID: uuid.NewString(), ResolutionID: resolutionID, LegalEntityID: r.LegalEntityID, PolicyID: policyID,
		RecordDate: req.RecordDate, SourceRegisterVersion: strings.TrimSpace(req.SourceRegisterVersion),
		SourceRegisterRef: strings.TrimSpace(req.SourceRegisterRef), RosterSnapshotID: rosterID, RegisterBasis: basis,
		CreatedBy: actorID, CreatedAt: time.Now().UTC(), EntriesCrossChecked: domain.MarkerNotChecked,
	}
	seen := map[string]bool{}
	for _, in := range req.Entitlements {
		key := in.CapacityKind + "|" + in.SeatID + "|" + in.HoldingID + "|" + in.ShareClassID
		if seen[key] {
			// The same seat or holding twice would count one entitlement twice.
			return nil, domain.ErrInvalidEntitlement.WithDetail("the same seat or holding appears twice: " + key)
		}
		seen[key] = true
		sn.Entitlements = append(sn.Entitlements, domain.Entitlement{EntitlementID: uuid.NewString(), EntitlementInput: in})
	}
	sn.EntitlementHash = domain.HashEntitlements(sn.Entitlements)

	if _, err := tx.Exec(ctx, `
		INSERT INTO board_resolution_entitlement_snapshots (snapshot_id, tenant_id, resolution_id, legal_entity_id, policy_id, record_date,
		  source_register_version, source_register_ref, roster_snapshot_id, register_basis, entitlement_hash, created_by, created_at)
		VALUES ($1::uuid,$2,$3,$4,$5::uuid,$6::date,$7,$8,$9::uuid,$10,$11,$12,$13)`,
		sn.SnapshotID, tenantID, resolutionID, r.LegalEntityID, policyID, sn.RecordDate, sn.SourceRegisterVersion,
		nullableText(sn.SourceRegisterRef), rosterID, basis, sn.EntitlementHash, actorID, sn.CreatedAt); err != nil {
		return nil, mapPgError(err)
	}
	for i := range sn.Entitlements {
		e := &sn.Entitlements[i]
		restr := e.Restrictions
		if restr == nil {
			restr = []domain.Restriction{}
		}
		rb, _ := json.Marshal(restr)
		rat, _ := e.Weight.Rat()
		den := rat.Denom().String()
		num := rat.Num().String()
		// Store the weight exactly as supplied (not reduced), so the record reads as the register read.
		if e.Weight.Denominator != "" {
			num, den = strings.TrimSpace(e.Weight.Numerator), strings.TrimSpace(e.Weight.Denominator)
		} else {
			num, den = strings.TrimSpace(e.Weight.Numerator), "1"
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO board_resolution_entitlements (entitlement_id, snapshot_id, tenant_id, resolution_id, party_id, joint_party_ids,
			  capacity_kind, seat_id, holding_id, share_class_id, voting_rights, weight_num, weight_den, restrictions, excluded, exclusion_reason)
			VALUES ($1::uuid,$2::uuid,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12::numeric,$13::numeric,$14::jsonb,$15,$16)`,
			e.EntitlementID, sn.SnapshotID, tenantID, resolutionID, e.PartyID, orEmpty(e.JointPartyIDs), e.CapacityKind,
			nullableText(e.SeatID), nullableText(e.HoldingID), nullableText(e.ShareClassID), e.VotingRights, num, den,
			string(rb), e.Excluded, nullableText(e.ExclusionReason)); err != nil {
			return nil, mapPgError(err)
		}
		e.Weight = domain.Weight{Numerator: num, Denominator: den}
	}
	if err := s.commit(ctx, tx, sn); err != nil {
		return nil, err
	}
	return sn, nil
}

func orEmpty(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func (s *PgStore) GetEntitlementSnapshot(ctx context.Context, resolutionID, snapshotID string) (*domain.EntitlementSnapshot, error) {
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := scanResolution(ctx, tx, resolutionID, tenantID, false); err != nil {
		return nil, err
	}
	sn, err := loadSnapshotTx(ctx, tx, tenantID, resolutionID, snapshotID)
	if errors.Is(err, domain.ErrEntitlementSnapshotRequired) {
		return nil, domain.ErrNotFound.WithDetail("entitlement snapshot")
	}
	return sn, err
}

func (s *PgStore) ListEntitlementSnapshots(ctx context.Context, resolutionID string) ([]domain.EntitlementSnapshot, error) {
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := scanResolution(ctx, tx, resolutionID, tenantID, false); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT snapshot_id::text FROM board_resolution_entitlement_snapshots
		WHERE resolution_id=$1 AND tenant_id=$2 ORDER BY created_at, snapshot_id`, resolutionID, tenantID)
	if err != nil {
		return nil, mapPgError(err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	out := []domain.EntitlementSnapshot{}
	for _, id := range ids {
		sn, err := loadSnapshotTx(ctx, tx, tenantID, resolutionID, id)
		if err != nil {
			return nil, err
		}
		out = append(out, *sn)
	}
	return out, nil
}

func (s *PgStore) PreviewEntitlementSnapshot(ctx context.Context, resolutionID, snapshotID, policyID string) (*domain.SnapshotPreview, error) {
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	r, err := scanResolution(ctx, tx, resolutionID, tenantID, false)
	if err != nil {
		return nil, err
	}
	sn, err := loadSnapshotTx(ctx, tx, tenantID, resolutionID, snapshotID)
	if errors.Is(err, domain.ErrEntitlementSnapshotRequired) {
		return nil, domain.ErrNotFound.WithDetail("entitlement snapshot")
	}
	if err != nil {
		return nil, err
	}
	var pol *domain.VotingPolicy
	switch {
	case policyID != "":
		pol, err = getPolicyTx(ctx, tx, tenantID, policyID, false)
	case sn.PolicyID != nil:
		pol, err = getPolicyTx(ctx, tx, tenantID, *sn.PolicyID, false)
	}
	if err != nil {
		return nil, err
	}
	blockers, ents, err := s.evaluateOpenReadiness(ctx, tx, tenantID, r, pol, sn, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	pv := &domain.SnapshotPreview{
		EntriesCrossChecked: sn.EntriesCrossChecked,
		Preview: true, ResolutionID: resolutionID, SnapshotID: snapshotID, PolicyStatus: domain.MarkerNotConfigured,
		RegisterBasis: sn.RegisterBasis, Entitlements: ents, Blockers: blockers, OpenReady: len(blockers) == 0,
	}
	if blockers == nil {
		pv.Blockers = []domain.Blocker{}
	}
	if pol != nil {
		pv.PolicyID, pv.PolicyStatus = pol.PolicyID, pol.Status
		if tes, err := domain.TallyEntitlements(sn.Entitlements, &pol.Rules, nil); err == nil && pol.Rules.Validate() == nil {
			if t, err := domain.ComputeTally(&pol.Rules, tes, nil); err == nil {
				pv.QuorumPopulation, pv.EligibleEntitlements = t.QuorumPopulation, t.EligibleEntitlements
			}
		}
	}
	return pv, nil
}

// ---------------------------------------------------------------- proxies and conflicts

func entitlementOfResolutionTx(ctx context.Context, tx pgx.Tx, tenantID, resolutionID, entitlementID string) (*domain.Entitlement, string, error) {
	if _, err := uuid.Parse(entitlementID); err != nil {
		return nil, "", domain.ErrEntitlementNotFound
	}
	var snapshotID string
	if err := tx.QueryRow(ctx, `SELECT snapshot_id::text FROM board_resolution_entitlements
		WHERE entitlement_id=$1::uuid AND resolution_id=$2 AND tenant_id=$3`, entitlementID, resolutionID, tenantID).Scan(&snapshotID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", domain.ErrEntitlementNotFound
		}
		return nil, "", mapPgError(err)
	}
	ents, err := loadEntitlementsTx(ctx, tx, tenantID, snapshotID)
	if err != nil {
		return nil, "", err
	}
	for i := range ents {
		if ents[i].EntitlementID == entitlementID {
			return &ents[i], snapshotID, nil
		}
	}
	return nil, "", domain.ErrEntitlementNotFound
}

// principalBoundTo reports whether the principal holds any binding (verified or not) to the party, used to stop a
// recorder from also being the proxy.
func principalBoundToPartyTx(ctx context.Context, tx pgx.Tx, tenantID, entityID, partyID, principalID string) (bool, error) {
	var n int
	err := tx.QueryRow(ctx, `SELECT count(*) FROM board_identity_bindings WHERE tenant_id=$1 AND legal_entity_id=$2 AND party_id=$3 AND principal_id=$4`,
		tenantID, entityID, partyID, principalID).Scan(&n)
	return n > 0, mapPgError(err)
}

func (s *PgStore) RecordProxyDelegation(ctx context.Context, resolutionID, actorID string, req domain.RecordProxyDelegationRequest) (*domain.ProxyDelegation, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	r, err := scanResolution(ctx, tx, resolutionID, tenantID, false)
	if err != nil {
		return nil, err
	}
	if r.Status != domain.ResolutionStatusDraft && r.Status != domain.ResolutionStatusProposed && r.Status != domain.ResolutionStatusOpen {
		return nil, domain.ErrInvalidState
	}
	ent, snapID, err := entitlementOfResolutionTx(ctx, tx, tenantID, resolutionID, req.EntitlementID)
	if err != nil {
		return nil, err
	}
	if r.Lifecycle.EntitlementSnapshotID != nil && *r.Lifecycle.EntitlementSnapshotID != snapID {
		return nil, domain.ErrEntitlementNotFound
	}
	// A secretary cannot appoint themselves proxy and then vote.
	if self, err := principalBoundToPartyTx(ctx, tx, tenantID, r.LegalEntityID, req.ProxyPartyID, actorID); err != nil {
		return nil, err
	} else if self {
		return nil, domain.ErrNotIndependent.WithDetail("the recorder may not be the principal bound to the proxy party")
	}
	_ = ent
	id := uuid.NewString()
	var instr *string
	if req.Instruction != "" {
		instr = &req.Instruction
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO board_resolution_proxy_delegations (delegation_id, tenant_id, resolution_id, entitlement_id, proxy_party_id, instruction,
		  instrument_evidence_ref, valid_from, valid_to, recorded_by)
		VALUES ($1::uuid,$2,$3,$4::uuid,$5,$6,$7,$8,$9,$10)`,
		id, tenantID, resolutionID, req.EntitlementID, req.ProxyPartyID, instr, strings.TrimSpace(req.InstrumentEvidenceRef),
		req.ValidFrom.UTC(), nullableTime(req.ValidTo), actorID); err != nil {
		return nil, mapPgError(err)
	}
	p, err := scanProxy(tx.QueryRow(ctx, proxySelect+` WHERE delegation_id=$1::uuid AND tenant_id=$2`, id, tenantID))
	if err != nil {
		return nil, err
	}
	if err := s.commit(ctx, tx, p); err != nil {
		return nil, err
	}
	return p, nil
}

func (s *PgStore) VerifyProxyDelegation(ctx context.Context, resolutionID, delegationID, actorID string) (*domain.ProxyDelegation, error) {
	if _, err := uuid.Parse(delegationID); err != nil {
		return nil, domain.ErrNotFound.WithDetail("proxy delegation")
	}
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	r, err := scanResolution(ctx, tx, resolutionID, tenantID, false)
	if err != nil {
		return nil, err
	}
	p, err := scanProxy(tx.QueryRow(ctx, proxySelect+` WHERE delegation_id=$1::uuid AND resolution_id=$2 AND tenant_id=$3 FOR UPDATE`, delegationID, resolutionID, tenantID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrNotFound.WithDetail("proxy delegation")
	}
	if err != nil {
		return nil, mapPgError(err)
	}
	if p.VerifiedBy != nil {
		return nil, domain.ErrInvalidState.WithDetail("the delegation is already verified")
	}
	if actorID == p.RecordedBy {
		return nil, domain.ErrSelfApprovalNotAllowed
	}
	if self, err := principalBoundToPartyTx(ctx, tx, tenantID, r.LegalEntityID, p.ProxyPartyID, actorID); err != nil {
		return nil, err
	} else if self {
		return nil, domain.ErrNotIndependent.WithDetail("the verifier may not be the principal bound to the proxy party")
	}
	now := time.Now().UTC()
	if _, err := tx.Exec(ctx, `UPDATE board_resolution_proxy_delegations SET verified_by=$1, verified_at=$2
		WHERE delegation_id=$3::uuid AND tenant_id=$4`, actorID, now, delegationID, tenantID); err != nil {
		return nil, mapPgError(err)
	}
	p.VerifiedBy, p.VerifiedAt = &actorID, &now
	if err := s.commit(ctx, tx, p); err != nil {
		return nil, err
	}
	return p, nil
}

// RevokeProxyDelegation revokes a delegation from now on. The row is locked, so a vote and a revocation are serialized;
// the revocation is appended (never an update), and a ballot already cast under the delegation is untouched.
func (s *PgStore) RevokeProxyDelegation(ctx context.Context, resolutionID, delegationID, actorID string, req domain.RevokeProxyDelegationRequest) (*domain.ProxyDelegation, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if _, err := uuid.Parse(delegationID); err != nil {
		return nil, domain.ErrNotFound.WithDetail("proxy delegation")
	}
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	r, err := scanResolution(ctx, tx, resolutionID, tenantID, false)
	if err != nil {
		return nil, err
	}
	if r.Status != domain.ResolutionStatusDraft && r.Status != domain.ResolutionStatusProposed && r.Status != domain.ResolutionStatusOpen {
		return nil, domain.ErrInvalidState
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM board_resolution_proxy_delegations WHERE delegation_id=$1::uuid AND resolution_id=$2 AND tenant_id=$3 FOR UPDATE`,
		delegationID, resolutionID, tenantID); err != nil {
		return nil, mapPgError(err)
	}
	p, err := scanProxy(tx.QueryRow(ctx, proxySelect+` WHERE delegation_id=$1::uuid AND resolution_id=$2 AND tenant_id=$3`, delegationID, resolutionID, tenantID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrNotFound.WithDetail("proxy delegation")
	}
	if err != nil {
		return nil, mapPgError(err)
	}
	if p.RevokedAt != nil {
		return nil, domain.ErrInvalidState.WithDetail("the delegation is already revoked")
	}
	var ev *string
	if e := strings.TrimSpace(req.EvidenceRef); e != "" {
		ev = &e
	}
	if _, err := tx.Exec(ctx, `INSERT INTO board_resolution_proxy_revocations (revocation_id, tenant_id, delegation_id, resolution_id, revoked_by, reason, evidence_ref)
		VALUES ($1::uuid,$2,$3::uuid,$4,$5,$6,$7)`, uuid.NewString(), tenantID, delegationID, resolutionID, actorID, strings.TrimSpace(req.Reason), ev); err != nil {
		return nil, mapPgError(err)
	}
	p, err = scanProxy(tx.QueryRow(ctx, proxySelect+` WHERE delegation_id=$1::uuid AND resolution_id=$2 AND tenant_id=$3`, delegationID, resolutionID, tenantID))
	if err != nil {
		return nil, mapPgError(err)
	}
	if err := s.commit(ctx, tx, p); err != nil {
		return nil, err
	}
	return p, nil
}

func (s *PgStore) ListProxyDelegations(ctx context.Context, resolutionID string) ([]domain.ProxyDelegation, error) {
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := scanResolution(ctx, tx, resolutionID, tenantID, false); err != nil {
		return nil, err
	}
	return loadProxiesTx(ctx, tx, tenantID, resolutionID)
}

func (s *PgStore) DeclareEntitlementConflict(ctx context.Context, resolutionID, actorID string, req domain.DeclareEntitlementConflictRequest) (*domain.EntitlementConflict, error) {
	if strings.TrimSpace(req.Nature) == "" {
		return nil, domain.ErrReasonRequired
	}
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	r, err := scanResolution(ctx, tx, resolutionID, tenantID, false)
	if err != nil {
		return nil, err
	}
	if r.Status != domain.ResolutionStatusProposed && r.Status != domain.ResolutionStatusOpen {
		return nil, domain.ErrInvalidState.WithDetail("a conflict can be recorded while the resolution is PROPOSED or OPEN")
	}
	ent, snapID, err := entitlementOfResolutionTx(ctx, tx, tenantID, resolutionID, req.EntitlementID)
	if err != nil {
		return nil, err
	}
	if r.Lifecycle.EntitlementSnapshotID != nil && *r.Lifecycle.EntitlementSnapshotID != snapID {
		return nil, domain.ErrEntitlementNotFound
	}
	// Self-declared when the caller is bound to a party that holds the entitlement; otherwise evidence is required.
	self := false
	for _, p := range append([]string{ent.PartyID}, ent.JointPartyIDs...) {
		if ok, err := principalBoundToPartyTx(ctx, tx, tenantID, r.LegalEntityID, p, actorID); err != nil {
			return nil, err
		} else if ok {
			self = true
		}
	}
	if !self && strings.TrimSpace(req.EvidenceRef) == "" {
		return nil, domain.ErrInvalidField
	}
	c := &domain.EntitlementConflict{
		ConflictID: uuid.NewString(), ResolutionID: resolutionID, EntitlementID: req.EntitlementID, Nature: strings.TrimSpace(req.Nature),
		EvidenceRef: strings.TrimSpace(req.EvidenceRef), SelfDeclared: self, DeclaredBy: actorID, DeclaredAt: time.Now().UTC(),
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO board_resolution_entitlement_conflicts (conflict_id, tenant_id, resolution_id, entitlement_id, nature, evidence_ref, self_declared, declared_by, declared_at)
		VALUES ($1::uuid,$2,$3,$4::uuid,$5,$6,$7,$8,$9)`,
		c.ConflictID, tenantID, resolutionID, c.EntitlementID, c.Nature, nullableText(c.EvidenceRef), self, actorID, c.DeclaredAt); err != nil {
		return nil, mapPgError(err)
	}
	if err := s.commit(ctx, tx, c); err != nil {
		return nil, err
	}
	return c, nil
}

func (s *PgStore) ListEntitlementConflicts(ctx context.Context, resolutionID string) ([]domain.EntitlementConflict, error) {
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := scanResolution(ctx, tx, resolutionID, tenantID, false); err != nil {
		return nil, err
	}
	return listConflictsTx(ctx, tx, tenantID, resolutionID)
}

func listConflictsTx(ctx context.Context, tx pgx.Tx, tenantID, resolutionID string) ([]domain.EntitlementConflict, error) {
	rows, err := tx.Query(ctx, `SELECT conflict_id::text, resolution_id, entitlement_id::text, nature, COALESCE(evidence_ref,''), self_declared, declared_by, declared_at
		FROM board_resolution_entitlement_conflicts WHERE resolution_id=$1 AND tenant_id=$2 ORDER BY declared_at, conflict_id`, resolutionID, tenantID)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()
	out := []domain.EntitlementConflict{}
	for rows.Next() {
		var c domain.EntitlementConflict
		if err := rows.Scan(&c.ConflictID, &c.ResolutionID, &c.EntitlementID, &c.Nature, &c.EvidenceRef, &c.SelfDeclared, &c.DeclaredBy, &c.DeclaredAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------- opening

func (s *PgStore) OpenPolicyVoting(ctx context.Context, id, actorID, policyID, snapshotID string) (*domain.BoardResolution, error) {
	if policyID == "" {
		return nil, domain.ErrVotingPolicyRequired
	}
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	r, err := scanResolution(ctx, tx, id, tenantID, true)
	if err != nil {
		return nil, err
	}
	if r.Status != domain.ResolutionStatusProposed {
		if r.Status.IsFinal() {
			return nil, domain.ErrResolutionAlreadyFinalized
		}
		return nil, domain.ErrResolutionNotOpen
	}
	pol, err := getPolicyTx(ctx, tx, tenantID, policyID, false)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, domain.ErrVotingPolicyRequired
	}
	if err != nil {
		return nil, err
	}
	sn, err := loadSnapshotTx(ctx, tx, tenantID, id, snapshotID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	blockers, _, err := s.evaluateOpenReadiness(ctx, tx, tenantID, r, pol, sn, now)
	if err != nil {
		return nil, err
	}
	if len(blockers) > 0 {
		return nil, blockers[0].Err()
	}
	digest := domain.ContentDigest(r.Content)
	if r.Lifecycle.ContentDigest != "" && digest != r.Lifecycle.ContentDigest {
		return nil, domain.ErrTextChanged
	}
	verification := domain.MarkerUnverified
	var rosterID *string
	if sn.RegisterBasis == domain.RegisterBasisReferenced {
		verification, rosterID = domain.MarkerRegisterSourced, sn.RosterSnapshotID
	}
	if _, err := tx.Exec(ctx, `
		UPDATE board_resolutions
		   SET status='OPEN', voting_opened_at=$1, updated_at=$1, voting_opened_by=$2, voting_policy_id=$3::uuid,
		       entitlement_snapshot_id=$4::uuid, opened_content_digest=$5, opened_policy_hash=$6, opened_entitlement_hash=$7,
		       roster_as_of=$8::date, roster_verification=$9, roster_snapshot_id=$10::uuid
		 WHERE resolution_id=$11 AND tenant_id=$12`,
		now, actorID, pol.PolicyID, sn.SnapshotID, digest, pol.ContentHash, sn.EntitlementHash, sn.RecordDate, verification, rosterID,
		id, tenantID); err != nil {
		return nil, mapPgError(err)
	}
	if r, err = scanResolution(ctx, tx, id, tenantID, false); err != nil {
		return nil, err
	}
	if err := s.commit(ctx, tx, r); err != nil {
		return nil, err
	}
	return r, nil
}

// ---------------------------------------------------------------- ballots

type castState struct {
	round    int
	bound    bool
	entID    *string
	resolved bool
}

func (s *PgStore) CastBallot(ctx context.Context, id, actorID string, req domain.CastBallotRequest, viaConsent bool) (*domain.Ballot, error) {
	var st castState
	var tenantID string
	b, err := s.castBallotTx(ctx, id, actorID, req, viaConsent, &st, &tenantID)
	if err == nil {
		return b, nil
	}
	// A refused ballot is preserved, not discarded: a late or invalid ballot is evidence too.
	var ce *domain.CodedError
	if st.resolved && st.bound && errors.As(err, &ce) {
		if rerr := s.recordRejection(ctx, tenantID, id, st.round, st.entID, string(req.Vote), actorID, ce.Code, ce.Msg); rerr != nil {
			return nil, rerr
		}
	}
	return nil, err
}

func (s *PgStore) recordRejection(ctx context.Context, tenantID, resolutionID string, round int, entID *string, vote, actorID, code, detail string) error {
	tx, _, err := s.tenantTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var v *string
	if vote != "" {
		v = &vote
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO board_resolution_ballot_rejections (rejection_id, tenant_id, resolution_id, voting_round, entitlement_id, vote, attempted_by, rejection_code, detail)
		VALUES ($1::uuid,$2,$3,$4,$5::uuid,$6,$7,$8,$9)`,
		uuid.NewString(), tenantID, resolutionID, round, entID, v, actorID, code, detail); err != nil {
		return mapPgError(err)
	}
	return tx.Commit(ctx)
}

func (s *PgStore) castBallotTx(ctx context.Context, id, actorID string, req domain.CastBallotRequest, viaConsent bool,
	st *castState, tenantOut *string) (*domain.Ballot, error) {
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	*tenantOut = tenantID
	r, err := scanResolution(ctx, tx, id, tenantID, true)
	if err != nil {
		return nil, err
	}
	if r.Lifecycle.VotingPolicyID == nil {
		return nil, domain.ErrVotingPolicyRequired
	}
	st.round, st.bound, st.resolved = r.Lifecycle.VotingRound, true, true
	if strings.TrimSpace(req.EntitlementID) == "" {
		return nil, domain.ErrEntitlementRequired
	}
	if _, perr := uuid.Parse(req.EntitlementID); perr == nil {
		eid := req.EntitlementID
		st.entID = &eid
	}
	if r.Status != domain.ResolutionStatusOpen {
		return nil, domain.ErrVotingNotOpen.WithDetail("late ballot: the resolution is " + string(r.Status))
	}
	if viaConsent != (r.Lifecycle.Mode == domain.ModeWrittenConsent) {
		return nil, domain.ErrWrongMode
	}
	pol, err := getPolicyTx(ctx, tx, tenantID, *r.Lifecycle.VotingPolicyID, false)
	if err != nil {
		return nil, err
	}
	if pol.Status != domain.PolicyStatusApproved {
		return nil, domain.ErrVotingPolicyNotApproved
	}
	if pol.ComputeContentHash() != pol.ContentHash || r.Lifecycle.OpenedPolicyHash == nil || pol.ContentHash != *r.Lifecycle.OpenedPolicyHash {
		return nil, domain.ErrVotingPolicyChanged
	}
	digest := domain.ContentDigest(r.Content)
	if r.Lifecycle.OpenedContentDigest == nil || digest != *r.Lifecycle.OpenedContentDigest {
		return nil, domain.ErrProposalTextChanged
	}
	rules := &pol.Rules

	ent, snapID, err := entitlementOfResolutionTx(ctx, tx, tenantID, id, req.EntitlementID)
	if err != nil || snapID != *r.Lifecycle.EntitlementSnapshotID {
		return nil, domain.ErrEntitlementNotFound
	}
	if ok, why := ent.Eligibility(rules); !ok {
		return nil, domain.ErrEntitlementNotEligible.WithDetail(why)
	}
	conflicted, err := conflictedSetTx(ctx, tx, tenantID, id)
	if err != nil {
		return nil, err
	}
	if conflicted[ent.EntitlementID] && rules.ConflictedVoters == domain.ConflictBlockVote {
		return nil, domain.ErrConflictedVoterBlocked
	}

	now := time.Now().UTC()
	// Authority: the caller's own verified, currently valid bindings; never the register person id.
	rows, err := tx.Query(ctx, `SELECT `+bindingColumns+` FROM board_identity_bindings
		WHERE tenant_id=$1 AND legal_entity_id=$2 AND principal_id=$3 ORDER BY recorded_at, binding_id`, tenantID, r.LegalEntityID, actorID)
	if err != nil {
		return nil, mapPgError(err)
	}
	var valid []domain.IdentityBinding
	reasons := []string{}
	for rows.Next() {
		b, err := scanBinding(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		if ok, why := b.ValidAt(now); ok {
			valid = append(valid, *b)
		} else {
			reasons = append(reasons, why)
		}
	}
	rows.Close()
	if len(valid) == 0 {
		detail := "the caller has no identity binding"
		if len(reasons) > 0 {
			detail = "the caller's identity binding is " + strings.Join(reasons, ", ")
		}
		return nil, domain.ErrIdentityBindingUnverified.WithDetail(detail)
	}

	var chosen *domain.IdentityBinding
	basis := domain.CapacityDirect
	var delegationID *string
	if req.ProxyDelegationID == "" {
		allowed := map[string]bool{}
		for _, p := range ent.PartiesAllowedToVote(rules) {
			allowed[p] = true
		}
		for i := range valid {
			if allowed[valid[i].PartyID] {
				chosen = &valid[i]
				break
			}
		}
		if chosen == nil {
			return nil, domain.ErrProxyNotAuthorized.WithDetail("the caller is not bound to a party entitled to cast this entitlement")
		}
		if chosen.BindingKind == domain.BindingRepresentative {
			basis = domain.CapacityRepresentative
		}
	} else {
		if !*rules.ProxiesAllowed {
			return nil, domain.ErrProxiesNotPermitted
		}
		if _, perr := uuid.Parse(req.ProxyDelegationID); perr != nil {
			return nil, domain.ErrProxyNotAuthorized.WithDetail("unknown proxy delegation")
		}
		// Take a share lock first, then read in a new statement: a revocation that is committing at this moment is
		// either seen here or waits for this vote, so a ballot is never counted under a delegation revoked before it.
		if _, lerr := tx.Exec(ctx, `SELECT 1 FROM board_resolution_proxy_delegations
			WHERE delegation_id=$1::uuid AND resolution_id=$2 AND entitlement_id=$3::uuid AND tenant_id=$4 FOR SHARE`,
			req.ProxyDelegationID, id, req.EntitlementID, tenantID); lerr != nil {
			return nil, mapPgError(lerr)
		}
		d, err := scanProxy(tx.QueryRow(ctx, proxySelect+` WHERE delegation_id=$1::uuid AND resolution_id=$2 AND entitlement_id=$3::uuid AND tenant_id=$4`,
			req.ProxyDelegationID, id, req.EntitlementID, tenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrProxyNotAuthorized.WithDetail("no such proxy delegation for this entitlement")
		}
		if err != nil {
			return nil, mapPgError(err)
		}
		if ok, why := d.ValidAt(now); !ok {
			return nil, domain.ErrProxyNotAuthorized.WithDetail("the proxy delegation is " + why)
		}
		for i := range valid {
			if valid[i].PartyID == d.ProxyPartyID {
				chosen = &valid[i]
				break
			}
		}
		if chosen == nil {
			return nil, domain.ErrProxyNotAuthorized.WithDetail("the caller is not bound to the proxy party")
		}
		if d.Instruction != nil && *d.Instruction != string(req.Vote) {
			return nil, domain.ErrProxyNotAuthorized.WithDetail("the vote differs from the instruction in the proxy")
		}
		basis, delegationID = domain.CapacityProxy, &d.DelegationID
	}

	var dup bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM board_resolution_ballots
		WHERE tenant_id=$1 AND resolution_id=$2 AND voting_round=$3 AND entitlement_id=$4::uuid)`,
		tenantID, id, r.Lifecycle.VotingRound, req.EntitlementID).Scan(&dup); err != nil {
		return nil, mapPgError(err)
	}
	if dup {
		return nil, domain.ErrDuplicateBallot
	}
	b := &domain.Ballot{
		BallotID: uuid.NewString(), ResolutionID: id, VotingRound: r.Lifecycle.VotingRound, EntitlementID: req.EntitlementID,
		Vote: req.Vote, CastBy: actorID, CastPartyID: chosen.PartyID, BindingID: chosen.BindingID, CapacityBasis: basis,
		ProxyDelegationID: delegationID, PolicyID: pol.PolicyID, TextDigest: digest, CastAt: now,
		ConflictDeclared: conflicted[ent.EntitlementID],
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO board_resolution_ballots (ballot_id, tenant_id, resolution_id, voting_round, entitlement_id, vote, cast_by, cast_party_id,
		  binding_id, capacity_basis, proxy_delegation_id, policy_id, text_digest, cast_at)
		VALUES ($1::uuid,$2,$3,$4,$5::uuid,$6,$7,$8,$9::uuid,$10,$11::uuid,$12::uuid,$13,$14)`,
		b.BallotID, tenantID, id, b.VotingRound, b.EntitlementID, string(b.Vote), actorID, b.CastPartyID, b.BindingID, basis,
		delegationID, pol.PolicyID, digest, now); err != nil {
		if isUniqueViolation(err) {
			return nil, domain.ErrDuplicateBallot
		}
		return nil, mapPgError(err)
	}
	if err := s.commit(ctx, tx, b); err != nil {
		return nil, err
	}
	return b, nil
}

const ballotSelect = `SELECT b.ballot_id::text, b.resolution_id, b.voting_round, b.entitlement_id::text, b.vote, b.cast_by, b.cast_party_id,
	b.binding_id::text, b.capacity_basis, b.proxy_delegation_id::text, b.policy_id::text, b.text_digest, b.cast_at,
	EXISTS (SELECT 1 FROM board_resolution_entitlement_conflicts c WHERE c.tenant_id=b.tenant_id AND c.resolution_id=b.resolution_id AND c.entitlement_id=b.entitlement_id)
	FROM board_resolution_ballots b`

func loadBallotsTx(ctx context.Context, tx pgx.Tx, tenantID, resolutionID string, round *int) ([]domain.Ballot, error) {
	q := ballotSelect + ` WHERE b.resolution_id=$1 AND b.tenant_id=$2`
	args := []any{resolutionID, tenantID}
	if round != nil {
		q += ` AND b.voting_round=$3`
		args = append(args, *round)
	}
	q += ` ORDER BY b.voting_round, b.cast_at, b.ballot_id`
	rows, err := tx.Query(ctx, q, args...)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()
	out := []domain.Ballot{}
	for rows.Next() {
		var b domain.Ballot
		var v string
		if err := rows.Scan(&b.BallotID, &b.ResolutionID, &b.VotingRound, &b.EntitlementID, &v, &b.CastBy, &b.CastPartyID,
			&b.BindingID, &b.CapacityBasis, &b.ProxyDelegationID, &b.PolicyID, &b.TextDigest, &b.CastAt, &b.ConflictDeclared); err != nil {
			return nil, err
		}
		b.Vote = domain.Vote(v)
		out = append(out, b)
	}
	return out, rows.Err()
}

func loadRejectionsRestartsTx(ctx context.Context, tx pgx.Tx, tenantID, resolutionID string) ([]domain.BallotRejection, []domain.VotingRestart, error) {
	rows, err := tx.Query(ctx, `SELECT rejection_id::text, resolution_id, voting_round, entitlement_id::text, vote, attempted_by, rejection_code,
		COALESCE(detail,''), attempted_at FROM board_resolution_ballot_rejections WHERE resolution_id=$1 AND tenant_id=$2 ORDER BY attempted_at, rejection_id`,
		resolutionID, tenantID)
	if err != nil {
		return nil, nil, mapPgError(err)
	}
	rej := []domain.BallotRejection{}
	for rows.Next() {
		var x domain.BallotRejection
		if err := rows.Scan(&x.RejectionID, &x.ResolutionID, &x.VotingRound, &x.EntitlementID, &x.Vote, &x.AttemptedBy, &x.RejectionCode, &x.Detail, &x.AttemptedAt); err != nil {
			rows.Close()
			return nil, nil, err
		}
		rej = append(rej, x)
	}
	rows.Close()
	rrows, err := tx.Query(ctx, `SELECT restart_id::text, resolution_id, from_round, reason, restarted_by, restarted_at, ballots_invalidated,
		COALESCE(prior_policy_id::text,''), COALESCE(prior_snapshot_id::text,''), COALESCE(prior_text_digest,'')
		FROM board_resolution_voting_restarts WHERE resolution_id=$1 AND tenant_id=$2 ORDER BY restarted_at, restart_id`, resolutionID, tenantID)
	if err != nil {
		return nil, nil, mapPgError(err)
	}
	defer rrows.Close()
	rs := []domain.VotingRestart{}
	for rrows.Next() {
		var x domain.VotingRestart
		if err := rrows.Scan(&x.RestartID, &x.ResolutionID, &x.FromRound, &x.Reason, &x.RestartedBy, &x.RestartedAt, &x.BallotsInvalidated,
			&x.PriorPolicyID, &x.PriorSnapshotID, &x.PriorTextDigest); err != nil {
			return nil, nil, err
		}
		rs = append(rs, x)
	}
	return rej, rs, rrows.Err()
}

func (s *PgStore) ListBallots(ctx context.Context, id string) (*domain.BallotLedger, error) {
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := scanResolution(ctx, tx, id, tenantID, false); err != nil {
		return nil, err
	}
	return ledgerTx(ctx, tx, tenantID, id)
}

func ledgerTx(ctx context.Context, tx pgx.Tx, tenantID, id string) (*domain.BallotLedger, error) {
	ballots, err := loadBallotsTx(ctx, tx, tenantID, id, nil)
	if err != nil {
		return nil, err
	}
	rej, rs, err := loadRejectionsRestartsTx(ctx, tx, tenantID, id)
	if err != nil {
		return nil, err
	}
	return &domain.BallotLedger{Ballots: ballots, Rejections: rej, Restarts: rs}, nil
}

// ---------------------------------------------------------------- tally and certification

type votingFrame struct {
	r       *domain.BoardResolution
	pol     *domain.VotingPolicy
	snap    *domain.EntitlementSnapshot
	ballots []domain.Ballot
	tally   *domain.Tally
}

func (s *PgStore) loadFrame(ctx context.Context, tx pgx.Tx, tenantID string, r *domain.BoardResolution) (*votingFrame, error) {
	if r.Lifecycle.VotingPolicyID == nil || r.Lifecycle.EntitlementSnapshotID == nil {
		return nil, domain.ErrVotingPolicyRequired
	}
	pol, err := getPolicyTx(ctx, tx, tenantID, *r.Lifecycle.VotingPolicyID, false)
	if err != nil {
		return nil, err
	}
	sn, err := loadSnapshotTx(ctx, tx, tenantID, r.ResolutionID, *r.Lifecycle.EntitlementSnapshotID)
	if err != nil {
		return nil, err
	}
	round := r.Lifecycle.VotingRound
	ballots, err := loadBallotsTx(ctx, tx, tenantID, r.ResolutionID, &round)
	if err != nil {
		return nil, err
	}
	conflicted, err := conflictedSetTx(ctx, tx, tenantID, r.ResolutionID)
	if err != nil {
		return nil, err
	}
	tes, err := domain.TallyEntitlements(sn.Entitlements, &pol.Rules, conflicted)
	if err != nil {
		return nil, err
	}
	tbs := make([]domain.TallyBallot, 0, len(ballots))
	for _, b := range ballots {
		tbs = append(tbs, domain.TallyBallot{EntitlementID: b.EntitlementID, Vote: b.Vote})
	}
	t, err := domain.ComputeTally(&pol.Rules, tes, tbs)
	if err != nil {
		return nil, err
	}
	return &votingFrame{r: r, pol: pol, snap: sn, ballots: ballots, tally: t}, nil
}

func (s *PgStore) PolicyTally(ctx context.Context, id string) (*domain.TallyReport, error) {
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	r, err := scanResolution(ctx, tx, id, tenantID, false)
	if err != nil {
		return nil, err
	}
	f, err := s.loadFrame(ctx, tx, tenantID, r)
	if err != nil {
		return nil, err
	}
	var rej int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM board_resolution_ballot_rejections WHERE resolution_id=$1 AND tenant_id=$2 AND voting_round=$3`,
		id, tenantID, r.Lifecycle.VotingRound).Scan(&rej); err != nil {
		return nil, mapPgError(err)
	}
	var certified bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM board_resolution_certifications WHERE resolution_id=$1 AND tenant_id=$2 AND voting_round=$3)`,
		id, tenantID, r.Lifecycle.VotingRound).Scan(&certified); err != nil {
		return nil, mapPgError(err)
	}
	return &domain.TallyReport{
		ResolutionID: id, VotingRound: r.Lifecycle.VotingRound, PolicyID: f.pol.PolicyID, SnapshotID: f.snap.SnapshotID,
		Certified: certified, Authoritative: certified, Tally: f.tally, LedgerHash: domain.HashLedger(f.ballots),
		TallyHash: f.tally.Hash(), Rejections: rej,
	}, nil
}

func (s *PgStore) CertifyVoting(ctx context.Context, id, certifierID string, req *domain.CloseVotingRequest) (*domain.BoardResolution, *domain.Certification, error) {
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	r, err := scanResolution(ctx, tx, id, tenantID, true)
	if err != nil {
		return nil, nil, err
	}
	if r.Lifecycle.VotingPolicyID == nil {
		return nil, nil, domain.ErrVotingPolicyRequired
	}
	if r.Status != domain.ResolutionStatusOpen {
		return nil, nil, domain.ErrResolutionNotOpen
	}
	opener := derefStr(r.Lifecycle.VotingOpenedBy)
	if certifierID == opener {
		return nil, nil, domain.ErrNotIndependent.WithDetail("the principal who opened voting cannot certify it")
	}
	if certifierID == r.CreatedBy {
		return nil, nil, domain.ErrSelfApprovalNotAllowed
	}

	// Recheck material changes before certifying.
	digest := domain.ContentDigest(r.Content)
	if r.Lifecycle.OpenedContentDigest == nil || digest != *r.Lifecycle.OpenedContentDigest {
		return nil, nil, domain.ErrProposalTextChanged
	}
	f, err := s.loadFrameForCertify(ctx, tx, tenantID, r)
	if err != nil {
		return nil, nil, err
	}
	// Recheck authority: every accepted ballot must rest on a binding that was verified and valid when it was cast
	// and has not since been revoked back to before that moment.
	bindingIDs := map[string]bool{}
	for _, b := range f.ballots {
		bindingIDs[b.BindingID] = true
	}
	if len(bindingIDs) > 0 {
		ids := make([]string, 0, len(bindingIDs))
		for k := range bindingIDs {
			ids = append(ids, k)
		}
		rows, err := tx.Query(ctx, `SELECT `+bindingColumns+` FROM board_identity_bindings WHERE tenant_id=$1 AND binding_id = ANY($2::uuid[])`, tenantID, ids)
		if err != nil {
			return nil, nil, mapPgError(err)
		}
		byID := map[string]domain.IdentityBinding{}
		for rows.Next() {
			b, err := scanBinding(rows)
			if err != nil {
				rows.Close()
				return nil, nil, err
			}
			byID[b.BindingID] = *b
		}
		rows.Close()
		var bad []string
		for _, b := range f.ballots {
			bd, ok := byID[b.BindingID]
			if !ok {
				bad = append(bad, b.EntitlementID+":missing")
				continue
			}
			if okv, why := bd.ValidAt(b.CastAt); !okv || bd.PrincipalID != b.CastBy {
				bad = append(bad, b.EntitlementID+":"+why)
			}
			if b.TextDigest != digest || b.PolicyID != f.pol.PolicyID {
				bad = append(bad, b.EntitlementID+":ballot_not_on_current_text_or_policy")
			}
		}
		if len(bad) > 0 {
			return nil, nil, domain.ErrIdentityBindingUnverified.WithDetail("ballots rest on invalid bindings (controlled restart required): " + strings.Join(bad, ", "))
		}
	}

	// The frozen population must still agree with the register read it names. It is the same deterministic check as at
	// opening, so a difference now means the snapshot or the read was altered since (or the population was never
	// reconcilable and was opened before this check existed): certification stops until it is resolved.
	if f.snap.RegisterBasis == domain.RegisterBasisReferenced && f.snap.RosterSnapshotID != nil {
		rs, rerr := getRosterSnapshotTx(ctx, tx, id, tenantID, *f.snap.RosterSnapshotID)
		if rerr != nil || rs.Status != domain.RosterStatusRegister {
			return nil, nil, domain.ErrStaleRegister.WithDetail("the register read the entitlement snapshot names cannot be read (certification blocked)")
		}
		if disc := domain.ReconcileWithRegister(f.snap.Entitlements, rs); len(disc) > 0 {
			return nil, nil, domain.ErrRegisterDiscrepancy.WithDetail("certification blocked: " + domain.SummarizeDiscrepancies(disc))
		}
	}

	// Proxy ballots: the delegation must exist, be verified, and have been usable when the ballot was cast. A revocation
	// recorded after the ballot does not touch it (prospective); a ballot whose delegation cannot be found or was not
	// usable at its cast time blocks certification (Round 2 Q6(b): unknown or conflicting status blocks it).
	var proxyBallots []domain.Ballot
	for _, b := range f.ballots {
		if b.ProxyDelegationID != nil {
			proxyBallots = append(proxyBallots, b)
		}
	}
	if len(proxyBallots) > 0 {
		dels, err := loadProxiesTx(ctx, tx, tenantID, id)
		if err != nil {
			return nil, nil, err
		}
		byDel := map[string]domain.ProxyDelegation{}
		for _, d := range dels {
			byDel[d.DelegationID] = d
		}
		var badProxy []string
		for _, b := range proxyBallots {
			d, ok := byDel[*b.ProxyDelegationID]
			switch {
			case !ok:
				badProxy = append(badProxy, b.EntitlementID+":proxy_missing")
			case d.EntitlementID != b.EntitlementID:
				badProxy = append(badProxy, b.EntitlementID+":proxy_for_another_entitlement")
			default:
				if okv, why := d.ValidAt(b.CastAt); !okv {
					badProxy = append(badProxy, b.EntitlementID+":proxy_"+why)
				}
			}
		}
		if len(badProxy) > 0 {
			return nil, nil, domain.ErrProxyNotAuthorized.WithDetail("ballots rest on proxy delegations that were not usable when cast (certification blocked): " + strings.Join(badProxy, ", "))
		}
	}

	now := time.Now().UTC()
	t := f.tally
	tallyRaw := domain.RawTally(t)
	cert := &domain.Certification{
		CertificationID: uuid.NewString(), ResolutionID: id, VotingRound: r.Lifecycle.VotingRound, Outcome: t.Outcome,
		PolicyID: f.pol.PolicyID, PolicyHash: f.pol.ContentHash, SnapshotID: f.snap.SnapshotID, EntitlementHash: f.snap.EntitlementHash,
		TextDigest: digest, LedgerHash: domain.HashLedger(f.ballots), Tally: tallyRaw, TallyHash: t.Hash(),
		OpenedBy: opener, CertifiedBy: certifierID, CertifiedAt: now, AuthorityEvidenceOnly: true,
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO board_resolution_certifications (certification_id, tenant_id, resolution_id, voting_round, outcome, policy_id, policy_hash,
		  snapshot_id, entitlement_hash, text_digest, ledger_hash, tally, tally_hash, opened_by, certified_by, certified_at)
		VALUES ($1::uuid,$2,$3,$4,$5,$6::uuid,$7,$8::uuid,$9,$10,$11,$12::jsonb,$13,$14,$15,$16)`,
		cert.CertificationID, tenantID, id, cert.VotingRound, cert.Outcome, cert.PolicyID, cert.PolicyHash, cert.SnapshotID,
		cert.EntitlementHash, cert.TextDigest, cert.LedgerHash, string(tallyRaw), cert.TallyHash, opener, certifierID, now); err != nil {
		return nil, nil, mapPgError(err)
	}
	passedBy, passedAt := (*string)(nil), (*time.Time)(nil)
	var docID *string
	if t.Outcome == "PASSED" {
		passedBy, passedAt, docID = &certifierID, &now, req.DocumentVaultID
	}
	var quorumAt *time.Time
	if t.QuorumMet {
		quorumAt = &now
	}
	if _, err := tx.Exec(ctx, `
		UPDATE board_resolutions
		   SET status=$1, votes_for=$2, votes_against=$3, abstentions=$4, voting_closed_at=$5, passed_by=$6, passed_at=$7,
		       document_vault_id=$8, updated_at=$5, quorum_met_at=$9
		 WHERE resolution_id=$10 AND tenant_id=$11`,
		t.Outcome, t.ForCount, t.AgainstCount, t.AbstainCount, now, passedBy, passedAt, docID, quorumAt, id, tenantID); err != nil {
		return nil, nil, mapPgError(err)
	}
	if r, err = scanResolution(ctx, tx, id, tenantID, false); err != nil {
		return nil, nil, err
	}
	if err := s.commit(ctx, tx, []any{r, cert}); err != nil {
		return nil, nil, err
	}
	return r, cert, nil
}

// loadFrameForCertify is loadFrame plus the integrity rechecks: the policy and population must be exactly what
// voting opened under, and the policy must still be APPROVED.
func (s *PgStore) loadFrameForCertify(ctx context.Context, tx pgx.Tx, tenantID string, r *domain.BoardResolution) (*votingFrame, error) {
	f, err := s.loadFrame(ctx, tx, tenantID, r)
	if err != nil {
		return nil, err
	}
	if f.pol.Status != domain.PolicyStatusApproved {
		return nil, domain.ErrVotingPolicyNotApproved.WithDetail("the policy is " + f.pol.Status + " (controlled restart required)")
	}
	if r.Lifecycle.OpenedPolicyHash == nil || f.pol.ComputeContentHash() != f.pol.ContentHash || f.pol.ContentHash != *r.Lifecycle.OpenedPolicyHash {
		return nil, domain.ErrVotingPolicyChanged
	}
	if r.Lifecycle.OpenedEntitlementHash == nil || domain.HashEntitlements(f.snap.Entitlements) != *r.Lifecycle.OpenedEntitlementHash ||
		f.snap.EntitlementHash != *r.Lifecycle.OpenedEntitlementHash {
		return nil, domain.ErrEntitlementSnapshotChanged
	}
	return f, nil
}

func (s *PgStore) GetCertification(ctx context.Context, id string) (*domain.Certification, error) {
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := scanResolution(ctx, tx, id, tenantID, false); err != nil {
		return nil, err
	}
	return latestCertificationTx(ctx, tx, tenantID, id)
}

func latestCertificationTx(ctx context.Context, tx pgx.Tx, tenantID, id string) (*domain.Certification, error) {
	var c domain.Certification
	var tally []byte
	err := tx.QueryRow(ctx, `SELECT certification_id::text, resolution_id, voting_round, outcome, policy_id::text, policy_hash, snapshot_id::text,
		entitlement_hash, text_digest, ledger_hash, tally, tally_hash, opened_by, certified_by, certified_at
		FROM board_resolution_certifications WHERE resolution_id=$1 AND tenant_id=$2 ORDER BY voting_round DESC LIMIT 1`, id, tenantID).Scan(
		&c.CertificationID, &c.ResolutionID, &c.VotingRound, &c.Outcome, &c.PolicyID, &c.PolicyHash, &c.SnapshotID, &c.EntitlementHash,
		&c.TextDigest, &c.LedgerHash, &tally, &c.TallyHash, &c.OpenedBy, &c.CertifiedBy, &c.CertifiedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrNotFound.WithDetail("certification")
	}
	if err != nil {
		return nil, mapPgError(err)
	}
	c.Tally, c.AuthorityEvidenceOnly = tally, true
	return &c, nil
}

// ---------------------------------------------------------------- restart

func (s *PgStore) RestartVoting(ctx context.Context, id, actorID string, req domain.RestartVotingRequest) (*domain.BoardResolution, *domain.VotingRestart, error) {
	if strings.TrimSpace(req.Reason) == "" {
		return nil, nil, domain.ErrReasonRequired
	}
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	r, err := scanResolution(ctx, tx, id, tenantID, true)
	if err != nil {
		return nil, nil, err
	}
	if r.Lifecycle.VotingPolicyID == nil {
		return nil, nil, domain.ErrVotingPolicyRequired
	}
	if r.Status != domain.ResolutionStatusOpen {
		return nil, nil, domain.ErrResolutionNotOpen
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM board_resolution_ballots WHERE resolution_id=$1 AND tenant_id=$2 AND voting_round=$3`,
		id, tenantID, r.Lifecycle.VotingRound).Scan(&n); err != nil {
		return nil, nil, mapPgError(err)
	}
	rs := &domain.VotingRestart{
		RestartID: uuid.NewString(), ResolutionID: id, FromRound: r.Lifecycle.VotingRound, Reason: strings.TrimSpace(req.Reason),
		RestartedBy: actorID, RestartedAt: time.Now().UTC(), BallotsInvalidated: n, PriorPolicyID: *r.Lifecycle.VotingPolicyID,
		PriorSnapshotID: derefStr(r.Lifecycle.EntitlementSnapshotID), PriorTextDigest: derefStr(r.Lifecycle.OpenedContentDigest),
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO board_resolution_voting_restarts (restart_id, tenant_id, resolution_id, from_round, reason, restarted_by, restarted_at,
		  ballots_invalidated, prior_policy_id, prior_snapshot_id, prior_text_digest)
		VALUES ($1::uuid,$2,$3,$4,$5,$6,$7,$8,$9::uuid,$10::uuid,$11)`,
		rs.RestartID, tenantID, id, rs.FromRound, rs.Reason, actorID, rs.RestartedAt, n, rs.PriorPolicyID,
		nullableText(rs.PriorSnapshotID), nullableText(rs.PriorTextDigest)); err != nil {
		return nil, nil, mapPgError(err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE board_resolutions
		   SET status='PROPOSED', voting_round=voting_round+1, voting_policy_id=NULL, entitlement_snapshot_id=NULL,
		       voting_opened_at=NULL, voting_opened_by=NULL, opened_content_digest=NULL, opened_policy_hash=NULL,
		       opened_entitlement_hash=NULL, quorum_met_at=NULL, roster_as_of=NULL, roster_verification=NULL, roster_snapshot_id=NULL,
		       updated_at=$1
		 WHERE resolution_id=$2 AND tenant_id=$3`, rs.RestartedAt, id, tenantID); err != nil {
		return nil, nil, mapPgError(err)
	}
	if r, err = scanResolution(ctx, tx, id, tenantID, false); err != nil {
		return nil, nil, err
	}
	if err := s.commit(ctx, tx, []any{r, rs}); err != nil {
		return nil, nil, err
	}
	return r, rs, nil
}

// ---------------------------------------------------------------- evidence

func (s *PgStore) GetPolicyVotingEvidence(ctx context.Context, id string) (*domain.PolicyVotingEvidence, error) {
	tx, tenantID, err := s.tenantTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	r, err := scanResolution(ctx, tx, id, tenantID, false)
	if err != nil {
		return nil, err
	}
	ev := &domain.PolicyVotingEvidence{IdentityBinding: domain.MarkerNotChecked}
	if r.Lifecycle.VotingPolicyID != nil {
		if ev.Policy, err = getPolicyTx(ctx, tx, tenantID, *r.Lifecycle.VotingPolicyID, false); err != nil {
			return nil, err
		}
		if r.Lifecycle.EntitlementSnapshotID != nil {
			if ev.Snapshot, err = loadSnapshotTx(ctx, tx, tenantID, id, *r.Lifecycle.EntitlementSnapshotID); err != nil {
				return nil, err
			}
		}
		ev.IdentityBinding = "VERIFIED_BY_INDEPENDENT_ATTESTATION_IAM_NOT_CHECKED"
	}
	led, err := ledgerTx(ctx, tx, tenantID, id)
	if err != nil {
		return nil, err
	}
	ev.Ledger = *led
	if ev.Conflicts, err = listConflictsTx(ctx, tx, tenantID, id); err != nil {
		return nil, err
	}
	if ev.Proxies, err = loadProxiesTx(ctx, tx, tenantID, id); err != nil {
		return nil, err
	}
	if c, err := latestCertificationTx(ctx, tx, tenantID, id); err == nil {
		ev.Certification = c
	} else if !errors.Is(err, domain.ErrNotFound) {
		return nil, err
	}
	if a, err := getAdoptionTx(ctx, tx, tenantID, id); err == nil {
		ev.ExternalAdoption = a
	} else if !errors.Is(err, domain.ErrNotFound) {
		return nil, err
	}
	return ev, nil
}
