package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Env  string
	Port int

	DB DBConfig

	Kafka KafkaConfig

	AuthZServiceURL string
	// AuthzMTLSEnabled turns on the mTLS pilot for calls to authorization-svc.
	// OFF by default — when false, nothing about the existing authz call
	// changes.
	AuthzMTLSEnabled bool
	// AuthzMTLSURL is authorization-svc's mTLS listener, used only when
	// AuthzMTLSEnabled is true.
	AuthzMTLSURL string
	// MTLSManagementServiceURL is where this service provisions its own
	// client-side mTLS identity, used only when AuthzMTLSEnabled is true.
	MTLSManagementServiceURL string
	LedgerServiceURL         string
	APServiceURL             string
	ARServiceURL             string
	VaultServiceURL          string
	// EvidenceRequirementsURL is the base URL of evidence-requirements-svc.
	// Period close is a finalization path and must not skip required evidence.
	EvidenceRequirementsURL string
	// AssetServiceURL is asset-management-svc — ACC-06's own third
	// subledger source (ASSETS), satisfying the AST/INV/PRJ domain
	// spec's own §9 "Assets → GL" reconciliation assertion.
	AssetServiceURL string
	// InventoryServiceURL is inventory-management-svc — ACC-06's own
	// INVENTORY_QUANTITY source, satisfying the AST/INV/PRJ domain
	// spec's own §9 "Inventory quantity" assertion.
	InventoryServiceURL string
	// ProjectServiceURL is project-accounting-svc — ACC-06's own
	// PROJECT_REVENUE source, satisfying the AST/INV/PRJ domain spec's
	// own §9 "Project revenue/WIP → GL" assertion.
	ProjectServiceURL string
	// FinancialControlServiceURL is financial-control-svc, whose close gate
	// (ZS-CONTROL-001 s22 Period-End Close Certification) period close can
	// depend on.
	FinancialControlServiceURL string
	// CloseGateMode is "off" (default: the gate is never consulted) or
	// "enforce" (close fails closed unless the gate is open). Any unrecognised
	// FINCTRL_CLOSE_GATE_MODE value is treated as "enforce" so a typo cannot
	// silently disable a control; CloseGateModeInvalid records that it happened.
	CloseGateMode        string
	CloseGateModeInvalid bool

	// KernelCloseGateMode (KERNEL_CLOSE_GATE_MODE, "off" by default) makes the accounting kernel's close evidence a readiness input;
	// KernelPeriodSealMode (KERNEL_PERIOD_SEAL_MODE, "enforce" by default) makes a close seal the period in the kernel and a reopen
	// lift the seal. The seal is the only fence between a hard close and a posting already in flight (ACC-15 negative path "posting
	// races close transition"): GL's posting transaction holds the period lock shared, the seal takes it exclusively, so a posting
	// either commits before the close's watermark or is refused. "off" is an explicit opt-out that reopens the race; it is refused
	// when REF-05 is authoritative (PERIOD_SERVICE_MIRROR=authoritative). An unrecognised value is read as "enforce" (fail closed) and recorded, as for the other gates. KernelRequiredReconciliations
	// (KERNEL_REQUIRED_RECONCILIATIONS, e.g. "AR_GL,AP_GL,BANK_GL,EVENT_POSTING") names the reconciliations that must have been run.
	KernelCloseGateMode           string
	KernelPeriodSealMode          string
	KernelModeInvalid             bool
	KernelRequiredReconciliations []string

	// SubledgerControlGateMode is "enforce" (the default) or "off". Enforced,
	// a period closes only when its latest AR and AP subledger-to-GL control
	// runs MATCHED (ACC-06). "off" is for an environment whose control-account
	// mappings are not configured yet. Unlike FINCTRL_CLOSE_GATE_MODE this
	// defaults ON: it needs no external service, and an unchecked subledger is
	// exactly what a close must not certify. Any value other than "off" is
	// treated as enforce; SubledgerControlGateModeInvalid records a typo.
	SubledgerControlGateMode        string
	SubledgerControlGateModeInvalid bool

	// Bank reconciliation close gate (ACC-14 "bank recon"; ZS-CONTROL-001
	// §22). TreasuryServiceURL lists the entity's bank accounts;
	// BankReconciliationServiceURL says which are reconciled.
	TreasuryServiceURL           string
	BankReconciliationServiceURL string
	// BankReconGateMode is "enforce" (default) or "off" — off only where no
	// bank feed exists yet. Any other value enforces and sets the Invalid flag.
	BankReconGateMode        string
	BankReconGateModeInvalid bool
	// BankReconCutoffDays: the certified reconciliation that proves a period
	// must be for a statement dated no more than this many days before period
	// end (BNK-05 "bank cut-off"). Covers a weekend month end; stops a close
	// passing on a week-old reconciliation while the last statement is late.
	BankReconCutoffDays int

	// ReperformGrants is FINCLOSE_REPERFORM_GRANTS (ACC-14 / BNK-05 BR-17h, CTO directive D3): turns on the period reperform
	// grant routes. Default false until the owners authorize D3.
	ReperformGrants bool

	// ExceptionReperformFrom is FINCLOSE_EXCEPTION_REPERFORM_FROM (YYYY-MM-DD; CTO directive ZS-FIN-CTO-003 Q15): from this
	// date an ACC-06 EXCEPTION run is not certified, it is reperformed. Zero (unset) keeps today's rule until the
	// approved cut-over is set; an unreadable value stops the service.
	ExceptionReperformFrom time.Time

	// AssetEventsTopic/InventoryEventsTopic/ProjectEventsTopic are the
	// three Kafka topics this service's own ACC-18 lineage consumer
	// subscribes to — asset-management-svc's, inventory-management-svc's
	// and project-accounting-svc's own events topics, NOT this service's
	// own (Kafka.Topic, zoiko.close.events). Satisfies the AST/INV/PRJ
	// domain spec's own §9 "source-to-report" assertion.
	AssetEventsTopic     string
	InventoryEventsTopic string
	ProjectEventsTopic   string

	// CloseSigningKey is the HMAC secret the close evidence signature is
	// computed with. There is deliberately NO default: the signature used to be
	// keyed with the tenant ID, which is a public identifier, so every
	// signature this service had ever produced was forgeable by anyone who had
	// seen a request. A fallback here would reintroduce exactly that — a
	// signature that looks like a guarantee and is not — so an unset key is a
	// startup failure instead.
	CloseSigningKey string
	// CloseSigningKeyID (CLOSE_SIGNING_KEY_ID, default "legacy") names CloseSigningKey in the key ring: evidence
	// recorded before signing key ids were stored verifies under it.
	CloseSigningKeyID string

	// Evidence signing key ring (internal/signing). CloseSigningKeys (CLOSE_SIGNING_KEYS, "kid=source,...") are ECDSA
	// P-256 private keys, a PEM file path or gcpkms://<key version>; CloseSigningActiveKid (CLOSE_SIGNING_ACTIVE_KID)
	// picks the signer; CloseVerifyKeys (CLOSE_VERIFY_KEYS, "kid=public PEM path") are retired keys that still verify.
	// With an asymmetric key configured, CloseSigningKey only verifies; without one it signs only with ENV=local.
	CloseSigningKeys      string
	CloseSigningActiveKid string
	CloseVerifyKeys       string
	// CloseRevokedKeys (CLOSE_REVOKED_KEYS, "kid,kid"): compromised or withdrawn keys; what they signed no longer
	// verifies and none of them signs.
	CloseRevokedKeys string

	// EventResidencyRegion is the residency region (e.g. "eu-west", "uk")
	// stamped on every outbox event for data-residency compliance (ZS-EVENT-001 §4).
	// Required at startup; no default.
	EventResidencyRegion string

	// REF-05 cutover, phase 1. financial-close-svc stays authoritative; these
	// flags only govern (a) the best-effort dual-write mirror into
	// accounting-period-svc and (b) who may call the workflow-ref provenance
	// endpoint. Every default is the safe/off state.
	//
	// PeriodMirrorEnabled is PERIOD_SERVICE_MIRROR=on. Anything other than
	// exactly "on" (case-insensitive) is off, so a typo can never switch on an
	// outbound write path; PeriodMirrorModeInvalid records that it happened.
	PeriodMirrorEnabled     bool
	PeriodMirrorModeInvalid bool
	// PeriodAuthoritative is PERIOD_SERVICE_MIRROR=authoritative: REF-05 decides period state and
	// every close step is refused unless accounting-period-svc accepts it first.
	PeriodAuthoritative bool
	// AccountingPeriodURL is accounting-period-svc (REF-05).
	AccountingPeriodURL string
	// PeriodMirrorReopenWindow is how long a mirrored AUTHORIZE_REOPEN stays
	// valid in REF-05. Default 24h; capped at MaxPeriodMirrorReopenWindow (REF-05's
	// REOPEN_MAX_WINDOW default) -- PeriodMirrorReopenWindowAdjusted records a
	// clamp or an unparseable/non-positive value replaced by the default.
	PeriodMirrorReopenWindow         time.Duration
	PeriodMirrorReopenWindowAdjusted bool
	// WorkflowRefCallers are the X-Workload-Id values allowed to call
	// GET /v1/close/workflow-refs/{ref}. Default: accounting-period-svc.
	WorkflowRefCallers []string

	OTELExporterEndpoint string

	// Tracker PC-05b (ZS-FIN-CTO-002 D4): the close gates are set per legal entity and book (close_gate_modes). The
	// deployment-wide FINCTRL_CLOSE_GATE_MODE / SUBLEDGER_CONTROL_GATE_MODE now only raise: set to "enforce" by name, or
	// to an unreadable value, they make every entity ENFORCE; unset or "off" they lower nothing, and outside ENV=local an
	// entity with no recorded mode is ENFORCE. In ENV=local they remain the default of an entity with no recorded mode.
	CloseGateModeCeiling     bool
	SubledgerGateModeCeiling bool

	// Tracker TR-05c4 (ZS-FIN-CTO-002 T8): TREASURY_TRANSFER_GATE_MODE for the TREASURY_TRANSFER gate (treasury's close
	// blockers), read like SUBLEDGER_CONTROL_GATE_MODE: "enforce" (the default) or "off", which only ENV=local accepts. It
	// is the mode of an entity with no recorded mode in ENV=local; set to "enforce" by name (or an unreadable value) it
	// raises every entity to ENFORCE (TreasuryTransferGateModeCeiling).
	TreasuryTransferGateMode        string
	TreasuryTransferGateModeInvalid bool
	TreasuryTransferGateModeCeiling bool
}

// MaxPeriodMirrorReopenWindow is accounting-period-svc's REOPEN_MAX_WINDOW default.
const MaxPeriodMirrorReopenWindow = 72 * time.Hour

// DefaultPeriodMirrorReopenWindow is PERIOD_MIRROR_REOPEN_WINDOW's default.
const DefaultPeriodMirrorReopenWindow = 24 * time.Hour

// ErrSigningKeyMissing is returned by Load when neither CLOSE_SIGNING_KEYS nor CLOSE_SIGNING_KEY is set.
type ErrSigningKeyMissing struct{}

func (ErrSigningKeyMissing) Error() string {
	return "CLOSE_SIGNING_KEY is required: close evidence is signed with it, and there is no safe default"
}

type DBConfig struct {
	Host     string
	Port     int
	Name     string
	User     string
	Password string
	SSLMode  string
}

// DSN builds the connection string from the DB_* variables and nothing else.
//
// It used to return TEST_DATABASE_URL when that variable was set, "for
// integration tests" — but no test calls this function (the store suites open
// their own pool from that variable directly), so all it did was give the
// running service a way to silently connect somewhere other than its
// configured database if the variable ever leaked into an environment. The
// store suites DROP tables. A test-only override in production config is a
// footgun with no upside.
func (d DBConfig) DSN() string {
	return "host=" + d.Host +
		" port=" + strconv.Itoa(d.Port) +
		" dbname=" + d.Name +
		" user=" + d.User +
		" password=" + d.Password +
		" sslmode=" + d.SSLMode
}

type KafkaConfig struct {
	Brokers []string
	GroupID string
	Topic   string
}

func Load() (*Config, error) {
	signingKey := env("CLOSE_SIGNING_KEY", "")
	signingKeys := env("CLOSE_SIGNING_KEYS", "")
	if signingKey == "" && signingKeys == "" {
		return nil, ErrSigningKeyMissing{}
	}

	gateMode, gateModeInvalid := normalizeCloseGateMode(os.Getenv("FINCTRL_CLOSE_GATE_MODE"))
	kernelGate, kernelGateInvalid := normalizeCloseGateMode(os.Getenv("KERNEL_CLOSE_GATE_MODE"))
	kernelSeal, kernelSealInvalid := normalizeSealMode(os.Getenv("KERNEL_PERIOD_SEAL_MODE"))
	var kernelRequired []string
	for _, t := range strings.Split(os.Getenv("KERNEL_REQUIRED_RECONCILIATIONS"), ",") {
		if t = strings.ToUpper(strings.TrimSpace(t)); t != "" {
			kernelRequired = append(kernelRequired, t)
		}
	}
	mirrorOn, mirrorAuthoritative, mirrorInvalid := normalizeMirrorMode(os.Getenv("PERIOD_SERVICE_MIRROR"))
	if mirrorAuthoritative && kernelSeal == "off" {
		return nil, fmt.Errorf("PERIOD_SERVICE_MIRROR=authoritative requires KERNEL_PERIOD_SEAL_MODE=enforce: without the kernel seal a posting " +
			"already in flight can land in a period REF-05 has hard-closed")
	}
	reopenWindow, reopenAdjusted := normalizeReopenWindow(os.Getenv("PERIOD_MIRROR_REOPEN_WINDOW"))
	subledgerMode, subledgerModeInvalid := normalizeSubledgerControlGateMode(os.Getenv("SUBLEDGER_CONTROL_GATE_MODE"))
	bankReconMode, bankReconModeInvalid := normalizeSubledgerControlGateMode(os.Getenv("BANK_RECON_GATE_MODE"))
	// ACC-14 negative path 1, "hard close with unresolved bank break", is blocked. Switching the whole blocker off is a
	// local-development convenience; anywhere else an account without a bank feed is excluded on the close checklist, a
	// governed, per-entity, evidenced decision recorded in the close reliance. Same posture as MTLS_REVOCATION_CHECK=off.
	if bankReconMode == "off" && env("ENV", "local") != "local" {
		return nil, fmt.Errorf("BANK_RECON_GATE_MODE=off is accepted only with ENV=local: a hard close must not pass an unresolved bank " +
			"break (ACC-14); exclude an account without a bank feed on the close checklist instead")
	}
	cutoffDays := 4
	if raw := strings.TrimSpace(os.Getenv("BANK_RECON_CUTOFF_DAYS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > 31 {
			// Not silently defaulted: this decides what counts as a
			// reconciled month, and a typo must not change that unnoticed.
			return nil, fmt.Errorf("BANK_RECON_CUTOFF_DAYS must be a whole number of days between 0 and 31, got %q", raw)
		}
		cutoffDays = n
	}

	treasuryMode, treasuryModeInvalid := normalizeSubledgerControlGateMode(os.Getenv("TREASURY_TRANSFER_GATE_MODE"))
	if treasuryMode == "off" && env("ENV", "local") != "local" {
		return nil, fmt.Errorf("TREASURY_TRANSFER_GATE_MODE=off is accepted only with ENV=local: outside it the gate is set per legal " +
			"entity (close_gate_modes, gate TREASURY_TRANSFER), and a deployment-wide setting never weakens it")
	}

	var reperformFrom time.Time
	if raw := strings.TrimSpace(os.Getenv("FINCLOSE_EXCEPTION_REPERFORM_FROM")); raw != "" {
		d, err := time.Parse(time.DateOnly, raw)
		if err != nil {
			return nil, fmt.Errorf("FINCLOSE_EXCEPTION_REPERFORM_FROM must be a date (YYYY-MM-DD), got %q", raw)
		}
		reperformFrom = d
	}

	return &Config{
		Env:  env("ENV", "local"),
		Port: envInt("PORT", 8104),
		DB: DBConfig{
			Host:     env("DB_HOST", "localhost"),
			Port:     envInt("DB_PORT", 5432),
			Name:     env("DB_NAME", "financial_close"),
			User:     env("DB_USER", "postgres"),
			Password: env("DB_PASSWORD", ""),
			SSLMode:  env("DB_SSLMODE", "require"),
		},
		Kafka: KafkaConfig{
			Brokers: strings.Split(env("KAFKA_BROKERS", "localhost:9092"), ","),
			GroupID: env("KAFKA_GROUP_ID", "financial-close-svc"),
			Topic:   env("KAFKA_EVENTS_TOPIC", "zoiko.close.events"),
		},
		AuthZServiceURL:          env("AUTHZ_SERVICE_URL", "http://authorization-svc:8089"),
		AuthzMTLSEnabled:         os.Getenv("AUTHZ_MTLS_ENABLED") == "true",
		AuthzMTLSURL:             env("AUTHZ_MTLS_URL", "https://authorization-svc:8449"),
		MTLSManagementServiceURL: env("MTLS_MANAGEMENT_SERVICE_URL", "http://mtls-management-svc:8140"),
		LedgerServiceURL:         env("LEDGER_SERVICE_URL", "http://general-ledger-svc:8098"),
		APServiceURL:             env("AP_SERVICE_URL", "http://accounts-payable-svc:8099"),
		ARServiceURL:             env("AR_SERVICE_URL", "http://accounts-receivable-svc:8101"),
		// 8094 is the port document-vault-svc listens on. This defaulted to
		// 8092, which nothing in this platform serves.
		VaultServiceURL:         env("VAULT_SERVICE_URL", "http://document-vault-svc:8094"),
		EvidenceRequirementsURL: env("EVIDENCE_REQUIREMENTS_URL", "http://evidence-requirements-svc:8130"),
		AssetServiceURL:         env("ASSET_SERVICE_URL", "http://asset-management-svc:8167"),
		InventoryServiceURL:     env("INVENTORY_SERVICE_URL", "http://inventory-management-svc:8168"),
		ProjectServiceURL:       env("PROJECT_SERVICE_URL", "http://project-accounting-svc:8169"),
		AssetEventsTopic:        env("ASSET_EVENTS_TOPIC", "zoiko.asset.events"),
		InventoryEventsTopic:    env("INVENTORY_EVENTS_TOPIC", "zoiko.inventory.events"),
		ProjectEventsTopic:      env("PROJECT_EVENTS_TOPIC", "zoiko.project.events"),
		CloseSigningKey:         signingKey,
		CloseSigningKeyID:       env("CLOSE_SIGNING_KEY_ID", "legacy"),
		CloseSigningKeys:        signingKeys,
		CloseSigningActiveKid:   env("CLOSE_SIGNING_ACTIVE_KID", ""),
		CloseVerifyKeys:         env("CLOSE_VERIFY_KEYS", ""),
		CloseRevokedKeys:        env("CLOSE_REVOKED_KEYS", ""),

		FinancialControlServiceURL: env("FINCTRL_SERVICE_URL", "http://financial-control-svc:8171"),
		CloseGateMode:              gateMode,
		CloseGateModeInvalid:       gateModeInvalid,

		KernelCloseGateMode:           kernelGate,
		KernelPeriodSealMode:          kernelSeal,
		KernelModeInvalid:             kernelGateInvalid || kernelSealInvalid,
		KernelRequiredReconciliations: kernelRequired,

		PeriodMirrorEnabled:              mirrorOn,
		PeriodAuthoritative:              mirrorAuthoritative,
		PeriodMirrorModeInvalid:          mirrorInvalid,
		AccountingPeriodURL:              env("ACCOUNTING_PERIOD_URL", "http://accounting-period-svc:8174"),
		PeriodMirrorReopenWindow:         reopenWindow,
		PeriodMirrorReopenWindowAdjusted: reopenAdjusted,
		WorkflowRefCallers:               splitList(env("WORKFLOW_REF_CALLERS", "accounting-period-svc")),

		SubledgerControlGateMode:        subledgerMode,
		SubledgerControlGateModeInvalid: subledgerModeInvalid,

		TreasuryServiceURL:           env("TREASURY_SERVICE_URL", "http://treasury-svc:8103"),
		BankReconciliationServiceURL: env("BANK_RECONCILIATION_SERVICE_URL", "http://bank-reconciliation-svc:8102"),
		BankReconGateMode:            bankReconMode,
		BankReconGateModeInvalid:     bankReconModeInvalid,
		BankReconCutoffDays:          cutoffDays,
		ReperformGrants:              env("FINCLOSE_REPERFORM_GRANTS", "false") == "true",
		ExceptionReperformFrom:       reperformFrom,
		EventResidencyRegion:         env("EVENT_RESIDENCY_REGION", ""),
		OTELExporterEndpoint:         env("OTEL_EXPORTER_OTLP_ENDPOINT", "http://otel-collector:4318"),

		CloseGateModeCeiling:     raisesToEnforce(os.Getenv("FINCTRL_CLOSE_GATE_MODE")),
		SubledgerGateModeCeiling: raisesToEnforce(os.Getenv("SUBLEDGER_CONTROL_GATE_MODE")),

		TreasuryTransferGateMode:        treasuryMode,
		TreasuryTransferGateModeInvalid: treasuryModeInvalid,
		TreasuryTransferGateModeCeiling: raisesToEnforce(os.Getenv("TREASURY_TRANSFER_GATE_MODE")),
	}, nil
}

// raisesToEnforce reports a deployment-wide gate setting that makes every entity ENFORCE (tracker PC-05b): "enforce" by
// name, or any value that is neither empty nor "off" (an unreadable setting fails closed). Unset and "off" raise nothing.
func raisesToEnforce(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "off":
		return false
	}
	return true
}

// normalizeCloseGateMode maps FINCTRL_CLOSE_GATE_MODE to "off" or "enforce".
// Unset/empty/"off" is off; anything else is enforce (fail closed on a typo),
// and unrecognised values are reported via the second return.
func normalizeCloseGateMode(raw string) (mode string, invalid bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "off":
		return "off", false
	case "enforce":
		return "enforce", false
	default:
		return "enforce", true
	}
}

// normalizeSealMode maps KERNEL_PERIOD_SEAL_MODE. Unset is "enforce": the seal fences a hard close against in-flight
// postings, so it is on unless switched off by name. "off" is off; anything else is enforce and reported invalid.
func normalizeSealMode(raw string) (mode string, invalid bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "enforce":
		return "enforce", false
	case "off":
		return "off", false
	default:
		return "enforce", true
	}
}

// normalizeMirrorMode maps PERIOD_SERVICE_MIRROR. "on" is the best-effort mirror (phase 1);
// "authoritative" makes REF-05 decide period state (phase 3) and implies on. Unset/"off" is off;
// anything else is off AND reported invalid, so a typo never switches on a write path.
func normalizeMirrorMode(raw string) (on, authoritative, invalid bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "off":
		return false, false, false
	case "on":
		return true, false, false
	case "authoritative":
		return true, true, false
	default:
		return false, false, true
	}
}

// normalizeReopenWindow parses PERIOD_MIRROR_REOPEN_WINDOW: unset -> 24h;
// unparseable or <= 0 -> 24h (adjusted); above REF-05's 72h cap -> 72h (adjusted).
func normalizeReopenWindow(raw string) (time.Duration, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultPeriodMirrorReopenWindow, false
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return DefaultPeriodMirrorReopenWindow, true
	}
	if d > MaxPeriodMirrorReopenWindow {
		return MaxPeriodMirrorReopenWindow, true
	}
	return d, false
}

// splitList splits a comma list, trimming blanks and dropping empties.
func splitList(raw string) []string {
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// normalizeSubledgerControlGateMode maps SUBLEDGER_CONTROL_GATE_MODE to
// "enforce" or "off". Unset/empty/"enforce" is enforce, "off" is off, and
// anything else is enforce with the second return reporting the typo.
func normalizeSubledgerControlGateMode(raw string) (mode string, invalid bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "enforce":
		return "enforce", false
	case "off":
		return "off", false
	default:
		return "enforce", true
	}
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}
