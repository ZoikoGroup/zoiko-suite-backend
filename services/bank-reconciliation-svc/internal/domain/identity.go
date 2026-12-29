package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// BR-04e (CTO directive D4.1/D4.2): stable financial identity.
//
// A bank line is tied to a ledger journal through THREE verified facts, never a guess:
//
//	bank line reference --(verified settlement alias, read from payment-status-svc)--> payment instruction reference
//	payment instruction reference --(ledger origin of the journal, read from general-ledger-svc)--> journal's cash leg
//
// Both are read-only inputs, frozen into an append-only IdentitySnapshot beside the run's populations. BNK-05 never
// writes either source and never manufactures payment evidence. The STABLE_IDENTITY pass reads only the snapshot, so what
// a match relied on can be shown later.

const (
	PassStableIdentity         PassKind = "STABLE_IDENTITY"
	ConfidenceVerifiedIdentity          = "VERIFIED_IDENTITY"

	// Reasons a line is set aside by the identity pass.
	EngineReasonAmbiguousIdentity = "AMBIGUOUS_IDENTITY"
	EngineReasonIdentityMismatch  = "IDENTITY_MISMATCH"

	// MaxIdentityReferences caps the distinct references one freeze looks up: past it the freeze is refused whole.
	MaxIdentityReferences = 5000
)

var (
	ErrIdentitySnapshotNotFrozen = errorString("the run has no frozen identity snapshot")
	ErrIdentityNotNeeded         = errorString("the run's pinned rules have no STABLE_IDENTITY pass: there is no identity snapshot to freeze")
	ErrIdentitySourceMissing     = errorString("the ledger or payment source cannot read identity evidence")
	ErrIdentityIntegrity         = errorString("the stored identity snapshot no longer matches its recorded hashes")
	ErrIdentityTooLarge          = errorString("the run has more distinct bank references than one identity freeze may look up")
	ErrIdentityUnavailable       = errorString("payment-status-svc identity lookup unavailable")
	ErrIdentityInconsistent      = errorString("payment-status-svc identity lookup is inconsistent")
	ErrIdentityForbidden         = errorString("payment-status-svc refused the identity lookup: the principal needs PAYMENT_STATUS_READ for this legal entity")
)

// IdentityOrigin is a journal's recorded ledger origin.
type IdentityOrigin struct {
	JournalID  string
	System     string
	ObjectType string
	ObjectID   string
}

// IdentityAlias is one SETTLED, conflict-free payment whose settlement evidence carries a bank line's reference.
type IdentityAlias struct {
	LineID          string
	Reference       string
	PaymentID       string
	SourceReference string
	EvidenceID      string
	EvidenceHash    string
	MappingVersion  string
}

// IdentitySnapshot is the copied evidence the identity pass reads.
type IdentitySnapshot struct {
	Origins []IdentityOrigin
	Aliases []IdentityAlias
}

func (s IdentitySnapshot) originsSorted() []IdentityOrigin {
	o := append([]IdentityOrigin(nil), s.Origins...)
	sort.Slice(o, func(i, j int) bool { return strings.ToLower(o[i].JournalID) < strings.ToLower(o[j].JournalID) })
	return o
}

func (s IdentitySnapshot) aliasesSorted() []IdentityAlias {
	a := append([]IdentityAlias(nil), s.Aliases...)
	sort.Slice(a, func(i, j int) bool {
		if a[i].LineID != a[j].LineID {
			return a[i].LineID < a[j].LineID
		}
		return a[i].EvidenceID < a[j].EvidenceID
	})
	return a
}

// OriginsHash and AliasesHash are the content hashes recorded with the snapshot and re-derived on every load.
func (s IdentitySnapshot) OriginsHash() string {
	var sb strings.Builder
	sb.WriteString("origins\n")
	for _, o := range s.originsSorted() {
		fmt.Fprintf(&sb, "%s|%s|%s|%s\n", strings.ToLower(o.JournalID), o.System, o.ObjectType, o.ObjectID)
	}
	sum := sha256.Sum256([]byte(sb.String()))
	return hex.EncodeToString(sum[:])
}

func (s IdentitySnapshot) AliasesHash() string {
	var sb strings.Builder
	sb.WriteString("aliases\n")
	for _, a := range s.aliasesSorted() {
		fmt.Fprintf(&sb, "%s|%s|%s|%s|%s|%s|%s\n", a.LineID, a.Reference, a.PaymentID, a.SourceReference, a.EvidenceID, a.EvidenceHash, a.MappingVersion)
	}
	sum := sha256.Sum256([]byte(sb.String()))
	return hex.EncodeToString(sum[:])
}

// IdentitySnapshotSummary is the stored snapshot's header.
type IdentitySnapshotSummary struct {
	SnapshotID        string    `json:"snapshot_id"`
	RunID             string    `json:"run_id"`
	PopulationID      string    `json:"population_id"`
	OriginCount       int       `json:"origin_count"`
	AliasCount        int       `json:"alias_count"`
	ReferencesChecked int       `json:"references_checked"`
	OriginsHash       string    `json:"origins_hash"`
	AliasesHash       string    `json:"aliases_hash"`
	OriginSource      string    `json:"origin_source"`
	AliasSource       string    `json:"alias_source"`
	FrozenBy          string    `json:"frozen_by"`
	FrozenAt          time.Time `json:"frozen_at"`
}

// IdentitySpec says what a freeze needs to read: the book side's query, and the references to look up.
type IdentitySpec struct {
	RunID           string
	LegalEntityID   string
	CashAccountCode string
	StatementDate   string
	References      []IdentityReference // distinct references of the run's UNMATCHED lines
	Journals        []IdentityJournal   // the journals of the frozen book population
}

// IdentityReference is a bank reference and the lines that carry it.
type IdentityReference struct {
	Reference string
	LineIDs   []string
}

// IdentityJournal is a frozen book journal, netted, so an origin can be tied to exactly what was frozen.
type IdentityJournal struct {
	JournalID string
	RecordIDs []string
}

// IdentityLink is the exact evidence a VERIFIED_IDENTITY match relied on.
type IdentityLink struct {
	LineID          string
	JournalID       string
	PaymentID       string
	SourceReference string
	EvidenceID      string
	EvidenceHash    string
	OriginSystem    string
	OriginType      string
	OriginID        string
}

// ResolveIdentityLink verifies the link between one line and one journal against the snapshot, and returns it. It is the
// ONLY test the recording path applies: the line's aliases must name exactly one payment (one instruction reference), the
// journal must have a recorded origin, and that origin's object id must equal the instruction reference. Anything less is
// not identity.
func ResolveIdentityLink(s IdentitySnapshot, lineID, journalID string) (IdentityLink, bool) {
	journalID = strings.ToLower(strings.TrimSpace(journalID))
	var first *IdentityAlias
	payments := map[string]bool{}
	for i := range s.Aliases {
		a := s.Aliases[i]
		if a.LineID != lineID {
			continue
		}
		if strings.TrimSpace(a.SourceReference) == "" {
			return IdentityLink{}, false
		}
		payments[a.PaymentID] = true
		if first == nil || a.EvidenceID < first.EvidenceID {
			c := a
			first = &c
		}
	}
	if first == nil || len(payments) != 1 {
		return IdentityLink{}, false
	}
	for _, o := range s.Origins {
		if strings.ToLower(o.JournalID) == journalID && strings.TrimSpace(o.ObjectID) != "" && o.ObjectID == first.SourceReference {
			return IdentityLink{LineID: lineID, JournalID: journalID, PaymentID: first.PaymentID, SourceReference: first.SourceReference,
				EvidenceID: first.EvidenceID, EvidenceHash: first.EvidenceHash,
				OriginSystem: o.System, OriginType: o.ObjectType, OriginID: o.ObjectID}, true
		}
	}
	return IdentityLink{}, false
}

// planIdentityPass matches, among what is still live, every payment instruction reference held by exactly one bank line
// and exactly one journal. Ambiguity (several lines, several journals, a line whose aliases name several payments) sets
// the lines aside and withdraws the journals, like the key passes. A unique link whose amount, currency or date does not
// agree is a mismatch a human must look at: partial payments and wrong-amount postings are never auto-matched.
func planIdentityPass(plan *EnginePlan, p MatchingPass, snap *IdentitySnapshot, bankLive map[string]EngineBankLine, bookLive map[string]EngineBookJournal) {
	if snap == nil {
		plan.SkippedPasses = append(plan.SkippedPasses, p.ID+": no identity snapshot is frozen for this run (freeze it first)")
		return
	}
	class, _ := ConfidenceClassFor(p.Kind)

	// The one instruction reference of each live line, or the line is ambiguous.
	lineSource := map[string]string{}
	payments := map[string]map[string]bool{}
	sources := map[string]string{}
	for _, a := range snap.aliasesSorted() {
		if _, live := bankLive[a.LineID]; !live {
			continue
		}
		if payments[a.LineID] == nil {
			payments[a.LineID] = map[string]bool{}
		}
		payments[a.LineID][a.PaymentID] = true
		sources[a.LineID] = a.SourceReference
	}
	for _, id := range sortedBankIDs(bankLive) {
		ps, ok := payments[id]
		if !ok {
			continue
		}
		if len(ps) > 1 || strings.TrimSpace(sources[id]) == "" {
			plan.Exceptions = append(plan.Exceptions, EngineException{LineID: id, PassID: p.ID, Code: EngineReasonAmbiguousIdentity,
				Detail: fmt.Sprintf("the line's reference resolves to %d settled payments", len(ps))})
			delete(bankLive, id)
			continue
		}
		lineSource[id] = sources[id]
	}

	linesBy := map[string][]string{}
	for _, id := range sortedBankIDs(bankLive) {
		if s, ok := lineSource[id]; ok {
			linesBy[s] = append(linesBy[s], id)
		}
	}
	journalsBy := map[string][]string{}
	for _, o := range snap.originsSorted() {
		jid := strings.ToLower(o.JournalID)
		if _, live := bookLive[jid]; live && strings.TrimSpace(o.ObjectID) != "" {
			journalsBy[o.ObjectID] = append(journalsBy[o.ObjectID], jid)
		}
	}
	for _, src := range sortedKeys(linesBy) {
		lines, journals := linesBy[src], journalsBy[src]
		switch {
		case len(journals) == 0:
			// A verified payment with no ledger posting yet: stays unmatched (an outstanding item).
		case len(lines) == 1 && len(journals) == 1:
			b, j := bankLive[lines[0]], bookLive[journals[0]]
			if why := identityDisagreement(b, j); why != "" {
				plan.Exceptions = append(plan.Exceptions, EngineException{LineID: b.ID, PassID: p.ID, Code: EngineReasonIdentityMismatch, Detail: why})
				delete(bankLive, b.ID)
				delete(bookLive, j.JournalID)
				continue
			}
			plan.Matches = append(plan.Matches, EnginePlannedMatch{PassID: p.ID, Kind: p.Kind, Confidence: class,
				LineID: b.ID, JournalID: j.JournalID, Amount: j.Amount})
			delete(bankLive, b.ID)
			delete(bookLive, j.JournalID)
		default:
			for _, id := range lines {
				plan.Exceptions = append(plan.Exceptions, EngineException{LineID: id, PassID: p.ID, Code: EngineReasonAmbiguousIdentity,
					Detail: fmt.Sprintf("%d bank lines and %d journals share one verified payment reference", len(lines), len(journals))})
				delete(bankLive, id)
			}
			for _, id := range journals {
				delete(bookLive, id)
			}
		}
	}
}

// identityDisagreement says why a uniquely linked line and journal still do not agree ("" when they do): exact signed
// amount (so direction), currency, and a journal date that is known and not after the bank line's.
func identityDisagreement(b EngineBankLine, j EngineBookJournal) string {
	switch {
	case b.Amount.Rat().Cmp(j.Amount.Rat()) != 0:
		return fmt.Sprintf("the verified payment's journal posts %s, the bank line is %s", canonicalAmount(j.Amount), canonicalAmount(b.Amount))
	case b.Currency != j.Currency:
		return fmt.Sprintf("the verified payment's journal is in %s, the bank line in %s", j.Currency, b.Currency)
	case j.Date == "":
		return "the journal's cash postings disagree on their date"
	case j.Date > b.Date:
		return fmt.Sprintf("the journal is dated %s, after the bank line's %s", j.Date, b.Date)
	}
	return ""
}

// IdentityOriginInput is one ledger posting as read, with its recorded origin, offered to the freeze. The store keeps it
// only if it agrees with what the run froze (same record, journal, amount, currency).
type IdentityOriginInput struct {
	RecordID   string
	JournalID  string
	Amount     exact.Decimal
	Currency   string
	System     string
	ObjectType string
	ObjectID   string
}

// IdentityFreeze is everything a freeze is given.
type IdentityFreeze struct {
	Origins           []IdentityOriginInput
	OriginSource      string
	Aliases           []IdentityAlias
	AliasSource       string
	ReferencesChecked int
}
