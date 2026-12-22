package handler_test

import (
	"context"
	"fmt"
	"time"

	"zoiko.io/treasury-svc/internal/domain"
)

// typeRegisterStub is the transfer type register as the mock store keeps it, with the real store's rules.
type typeRegisterStub struct {
	rows []*domain.TransferTypeEnablement
	keys map[string]string // request key -> enablement id
	err  error
}

func (m *mockStore) ProposeTypeEnablement(_ context.Context, p domain.ProposeTypeEnablementParams) (*domain.TransferTypeEnablement, bool, error) {
	if m.types.err != nil {
		return nil, false, m.types.err
	}
	if m.types.keys == nil {
		m.types.keys = map[string]string{}
	}
	if id, ok := m.types.keys[p.RequestKey]; ok {
		e, _ := m.GetTypeEnablement(context.Background(), p.TenantID, id)
		return e, false, nil
	}
	version := 0
	for _, e := range m.types.rows {
		if e.LegalEntityID == p.LegalEntityID && e.TransferType == p.TransferType {
			if e.Status == domain.TypeEnablementPending {
				return nil, false, domain.ErrTypeEnablementPending
			}
			version = max(version, e.Version)
		}
	}
	e := &domain.TransferTypeEnablement{EnablementID: fmt.Sprintf("en-%d", len(m.types.rows)+1), TenantID: p.TenantID, LegalEntityID: p.LegalEntityID,
		TransferType: p.TransferType, Version: version + 1, Status: domain.TypeEnablementPending, EvidenceRef: p.EvidenceRef, Reason: p.Reason,
		ProposedBy: p.ProposedBy, CreatedAt: time.Now()}
	m.types.rows = append(m.types.rows, e)
	m.types.keys[p.RequestKey] = e.EnablementID
	cp := *e
	return &cp, true, nil
}

func (m *mockStore) DecideTypeEnablement(_ context.Context, p domain.DecideTypeEnablementParams) (*domain.TransferTypeEnablement, error) {
	for _, e := range m.types.rows {
		if e.EnablementID != p.EnablementID {
			continue
		}
		switch {
		case e.Status != domain.TypeEnablementPending:
			return nil, domain.ErrTypeEnablementNotPending
		case e.ProposedBy == p.DeciderID:
			return nil, domain.ErrTypeEnablementSelfApproval
		}
		now, by := time.Now(), p.DeciderID
		e.Status, e.DecidedBy, e.DecidedAt, e.DecisionNote = domain.TypeEnablementRejected, &by, &now, p.Note
		if p.Approve {
			for _, o := range m.types.rows {
				if o.LegalEntityID == e.LegalEntityID && o.TransferType == e.TransferType && o.Status == domain.TypeEnablementActive {
					o.Status = domain.TypeEnablementRevoked
				}
			}
			e.Status = domain.TypeEnablementActive
		}
		cp := *e
		return &cp, nil
	}
	return nil, domain.ErrTypeEnablementNotFound
}

func (m *mockStore) RevokeTypeEnablement(_ context.Context, p domain.RevokeTypeEnablementParams) (*domain.TransferTypeEnablement, error) {
	for _, e := range m.types.rows {
		if e.EnablementID == p.EnablementID {
			if e.Status != domain.TypeEnablementActive {
				return nil, domain.ErrTypeEnablementNotActive
			}
			now, by := time.Now(), p.RevokedBy
			e.Status, e.RevokedBy, e.RevokedAt, e.RevokeReason = domain.TypeEnablementRevoked, &by, &now, p.Reason
			cp := *e
			return &cp, nil
		}
	}
	return nil, domain.ErrTypeEnablementNotFound
}

func (m *mockStore) GetTypeEnablement(_ context.Context, _, id string) (*domain.TransferTypeEnablement, error) {
	for _, e := range m.types.rows {
		if e.EnablementID == id {
			cp := *e
			return &cp, nil
		}
	}
	return nil, domain.ErrTypeEnablementNotFound
}

func (m *mockStore) ListTypeEnablements(_ context.Context, _, entity string) ([]domain.TransferTypeEnablement, error) {
	if m.types.err != nil {
		return nil, m.types.err
	}
	out := []domain.TransferTypeEnablement{}
	for _, e := range m.types.rows {
		if e.LegalEntityID == entity {
			out = append(out, *e)
		}
	}
	return out, nil
}

func (m *mockStore) TransferTypeEnablementsActive(_ context.Context, _ string, ids ...string) (bool, error) {
	if m.types.err != nil {
		return false, m.types.err
	}
	want, active := 0, 0
	for _, id := range ids {
		if id == "" {
			continue
		}
		want++
		for _, e := range m.types.rows {
			if e.EnablementID == id && e.Status == domain.TypeEnablementActive {
				active++
			}
		}
	}
	return want > 0 && want == active, nil
}

// feeRegisterStub is the fee policy register as the mock store keeps it, with the real store's rules.
type feeRegisterStub struct {
	rows []*domain.FeePolicy
	keys map[string]string
	err  error
}

func (m *mockStore) ProposeFeePolicy(_ context.Context, p domain.ProposeFeePolicyParams) (*domain.FeePolicy, bool, error) {
	if m.fees.err != nil {
		return nil, false, m.fees.err
	}
	if m.fees.keys == nil {
		m.fees.keys = map[string]string{}
	}
	if id, ok := m.fees.keys[p.RequestKey]; ok {
		e, _ := m.GetFeePolicy(context.Background(), p.TenantID, id)
		return e, false, nil
	}
	e := &domain.FeePolicy{PolicyID: fmt.Sprintf("fp-%d", len(m.fees.rows)+1), TenantID: p.TenantID, LegalEntityID: p.LegalEntityID, SourceBankID: p.SourceBankID,
		CurrencyCode: p.CurrencyCode, FeeCurrency: p.FeeCurrency, AmountMin: p.AmountMin, AmountMax: p.AmountMax, ChargeBearer: p.ChargeBearer,
		FeeMethod: p.FeeMethod, MaxFee: p.MaxFee, EffectiveFrom: p.EffectiveFrom, EffectiveTo: p.EffectiveTo, EvidenceRef: p.EvidenceRef,
		ContractRef: p.ContractRef, CoveredFeeTypes: p.CoveredFeeTypes, Reason: p.Reason, Status: domain.FeePolicyPending, ProposedBy: p.ProposedBy, CreatedAt: time.Now()}
	m.fees.rows = append(m.fees.rows, e)
	m.fees.keys[p.RequestKey] = e.PolicyID
	cp := *e
	return &cp, true, nil
}

func (m *mockStore) DecideFeePolicy(_ context.Context, p domain.DecideFeePolicyParams) (*domain.FeePolicy, error) {
	for _, e := range m.fees.rows {
		if e.PolicyID != p.PolicyID {
			continue
		}
		switch {
		case e.Status != domain.FeePolicyPending:
			return nil, domain.ErrFeePolicyNotPending
		case e.ProposedBy == p.DeciderID:
			return nil, domain.ErrFeePolicySelfApproval
		}
		e.Status = domain.FeePolicyRejected
		if p.Approve {
			for _, o := range m.fees.rows {
				if o != e && o.Status == domain.FeePolicyActive && o.LegalEntityID == e.LegalEntityID && o.SourceBankID == e.SourceBankID &&
					o.CurrencyCode == e.CurrencyCode && o.ChargeBearer == e.ChargeBearer {
					return nil, domain.ErrFeePolicyOverlap
				}
			}
			e.Status = domain.FeePolicyActive
		}
		by := p.DeciderID
		e.DecidedBy, e.DecisionNote = &by, p.Note
		cp := *e
		return &cp, nil
	}
	return nil, domain.ErrFeePolicyNotFound
}

func (m *mockStore) RevokeFeePolicy(_ context.Context, p domain.RevokeFeePolicyParams) (*domain.FeePolicy, error) {
	for _, e := range m.fees.rows {
		if e.PolicyID == p.PolicyID {
			if e.Status != domain.FeePolicyActive {
				return nil, domain.ErrFeePolicyNotRevocable
			}
			by := p.RevokedBy
			e.Status, e.RevokedBy, e.RevokeReason = domain.FeePolicyRevoked, &by, p.Reason
			cp := *e
			return &cp, nil
		}
	}
	return nil, domain.ErrFeePolicyNotFound
}

func (m *mockStore) GetFeePolicy(_ context.Context, _, id string) (*domain.FeePolicy, error) {
	for _, e := range m.fees.rows {
		if e.PolicyID == id {
			cp := *e
			return &cp, nil
		}
	}
	return nil, domain.ErrFeePolicyNotFound
}

func (m *mockStore) ListFeePolicies(_ context.Context, _, entity string) ([]domain.FeePolicy, error) {
	if m.fees.err != nil {
		return nil, m.fees.err
	}
	out := []domain.FeePolicy{}
	for _, e := range m.fees.rows {
		if e.LegalEntityID == entity {
			out = append(out, *e)
		}
	}
	return out, nil
}

func (m *mockStore) TransferFeePolicyValid(_ context.Context, _, id string, now time.Time) (bool, error) {
	if m.fees.err != nil {
		return false, m.fees.err
	}
	for _, e := range m.fees.rows {
		if e.PolicyID == id {
			d := now.UTC().Format(time.DateOnly)
			return e.Status == domain.FeePolicyActive && e.EffectiveFrom <= d && d <= e.EffectiveTo, nil
		}
	}
	return false, nil
}
