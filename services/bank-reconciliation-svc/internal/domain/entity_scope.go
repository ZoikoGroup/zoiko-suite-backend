package domain

// BR-11a (SPEC_DEVIATIONS A12): a bank account belongs to exactly one legal
// entity (Banking spec: BNK-01 owns "Bank-account identity, ownership
// evidence"; Data Model §5.3: every material execution object resolves to one
// legal entity). Lines, runs and policies for an account must all agree.
var (
	// ErrEntityScopeMismatch: the account, run or policy belongs to a
	// different legal entity than the one the action names.
	ErrEntityScopeMismatch = errorString("the bank account, run or policy belongs to a different legal entity")
	// ErrBankAccountScopeConflict: existing data ties the account to more
	// than one legal entity; it is refused until a person resolves it.
	ErrBankAccountScopeConflict = errorString("the bank account is tied to more than one legal entity; resolve it before use")
	// ErrBankAccountUnknown: BNK-01 (treasury-svc) has no such bank account.
	ErrBankAccountUnknown = errorString("treasury-svc (BNK-01) has no such bank account")
	// ErrAccountRegistryUnavailable: BNK-01 could not be asked; fail closed.
	ErrAccountRegistryUnavailable = errorString("treasury-svc (BNK-01) bank account registry unavailable")
	// ErrAccountRegistryForbidden: BNK-01 refused the principal (they need
	// TREASURY_POSITIONS_VIEW on the account's entity).
	ErrAccountRegistryForbidden = errorString("treasury-svc (BNK-01) refused the bank account read: the principal needs TREASURY_POSITIONS_VIEW on the account's legal entity")
)

// BankAccountScope is the recorded owner of a bank account in a tenant
// (migration 000021): its legal entity (nil when in conflict), how that was
// established ("BNK-01" verified against treasury-svc, "first-use" or
// "legacy-backfill" not yet verified), and whether existing data ties it to
// more than one entity.
type BankAccountScope struct {
	LegalEntityID *string
	Source        string
	Conflict      bool
}

// Verified reports whether BNK-01 has confirmed the binding.
func (s BankAccountScope) Verified() bool { return s.Source == "BNK-01" }
