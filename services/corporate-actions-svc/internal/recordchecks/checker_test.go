package recordchecks

import (
	"context"
	"testing"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/retention"
	"zoiko.io/corporate-actions-svc/internal/vault"
)

const ref = "vault://document-versions/6f1c1c58-6a64-4b0e-9d5c-2f9a3f9c1a11"

type fakeVault struct {
	v   *vault.Version
	err error
	got string
}

func (f *fakeVault) GetVersion(_ context.Context, _ vault.Caller, id string) (*vault.Version, error) {
	f.got = id
	return f.v, f.err
}

type fakeRetention struct {
	r    *retention.Resolution
	err  error
	args []string
}

func (f *fakeRetention) Resolve(_ context.Context, _ retention.Caller, class, entity string) (*retention.Resolution, error) {
	f.args = []string{class, entity}
	return f.r, f.err
}

func TestDocument_ComparesTheDigestWithTheVaultsHash(t *testing.T) {
	hash := "ab" + "cd"
	v := &fakeVault{v: &vault.Version{ContentHash: hash, CommitStatus: "COMMITTED"}}
	c := New(v, nil)
	cases := []struct {
		name, ref, digest string
		vault             *fakeVault
		result, reason    string
	}{
		{"equal (case-insensitive)", ref, "ABCD", v, domain.CheckVerified, ""},
		{"different", ref, "ffff", v, domain.CheckMismatch, ""},
		{"nothing to compare is not a pass", ref, "", v, domain.CheckNotChecked, domain.ReasonNoDigest},
		{"not a vault reference", "https://example.com/articles.pdf", "abcd", v, domain.CheckNotChecked, domain.ReasonNotVaultRef},
		{"vault has no such version", ref, "abcd", &fakeVault{err: vault.ErrNotFound}, domain.CheckNotFound, ""},
		{"vault refused the caller", ref, "abcd", &fakeVault{err: vault.ErrAccessDenied}, domain.CheckNotChecked, domain.ReasonAccessDenied},
		{"vault down", ref, "abcd", &fakeVault{err: vault.ErrUnavailable}, domain.CheckNotChecked, domain.ReasonUnavailable},
		{"vault not configured", ref, "abcd", &fakeVault{err: vault.ErrNotConfigured}, domain.CheckNotChecked, domain.ReasonNotConfigured},
		{"version not committed", ref, "abcd", &fakeVault{v: &vault.Version{ContentHash: hash, CommitStatus: "PENDING"}}, domain.CheckNotChecked, domain.ReasonNotCommitted},
	}
	for _, tc := range cases {
		got := New(tc.vault, nil).Document(context.Background(), Caller{}, tc.ref, tc.digest)
		if got.Result != tc.result || got.Reason != tc.reason {
			t.Errorf("%s: got %s/%s, want %s/%s", tc.name, got.Result, got.Reason, tc.result, tc.reason)
		}
	}
	if v.got != "6f1c1c58-6a64-4b0e-9d5c-2f9a3f9c1a11" {
		t.Fatalf("the vault was asked for %q; the version id is the last segment of the reference", v.got)
	}
	if got := c.Document(context.Background(), Caller{}, ref, "abcd"); got.Detail["vault_content_hash"] != hash {
		t.Fatalf("the vault's hash must be shown beside the verdict: %v", got.Detail)
	}
	if got := New(nil, nil).Document(context.Background(), Caller{}, ref, "abcd"); got.Result != domain.CheckNotChecked || got.Reason != domain.ReasonNotConfigured {
		t.Fatalf("no vault: %+v", got)
	}
}

func TestLegalHold_OnlyAnActiveHoldBlocksAndNoAnswerIsNeverClear(t *testing.T) {
	hold := &retention.Hold{ID: "hold-1", Authority: "High Court", Status: "ACTIVE"}
	cases := []struct {
		name           string
		r              *fakeRetention
		result, reason string
	}{
		{"clear", &fakeRetention{r: &retention.Resolution{}}, domain.CheckClear, ""},
		{"blocked", &fakeRetention{r: &retention.Resolution{Blocked: true, Hold: hold}}, domain.CheckBlocked, ""},
		{"down", &fakeRetention{err: retention.ErrUnavailable}, domain.CheckNotChecked, domain.ReasonUnavailable},
		{"refused", &fakeRetention{err: retention.ErrRefused}, domain.CheckNotChecked, domain.ReasonRegistryRefused},
		{"not configured", &fakeRetention{err: retention.ErrNotConfigured}, domain.CheckNotChecked, domain.ReasonNotConfigured},
	}
	for _, tc := range cases {
		got := New(nil, tc.r).LegalHold(context.Background(), Caller{}, "le-1")
		if got.Result != tc.result || got.Reason != tc.reason {
			t.Errorf("%s: got %s/%s, want %s/%s", tc.name, got.Result, got.Reason, tc.result, tc.reason)
		}
		if len(tc.r.args) != 2 || tc.r.args[0] != "CORPORATE_RECORD" || tc.r.args[1] != "le-1" {
			t.Errorf("%s: asked %v; want the vault's CORPORATE_RECORD class for the legal entity", tc.name, tc.r.args)
		}
	}
	got := New(nil, &fakeRetention{r: &retention.Resolution{Blocked: true, Hold: hold}}).LegalHold(context.Background(), Caller{}, "le-1")
	if got.Detail["legal_hold_id"] != "hold-1" || got.Detail["authority"] != "High Court" {
		t.Fatalf("the blocking hold must be named: %v", got.Detail)
	}
	if got := New(nil, nil).LegalHold(context.Background(), Caller{}, "le-1"); got.Result != domain.CheckNotChecked || got.Reason != domain.ReasonNotConfigured {
		t.Fatalf("no registry: %+v", got)
	}
}
