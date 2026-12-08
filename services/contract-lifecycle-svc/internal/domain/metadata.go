package domain

import (
	"errors"
	"regexp"
	"strings"
)

var (
	ErrInvalidJurisdiction    = errors.New("jurisdiction must be 2-16 characters of A-Z, 0-9, '-' or '_' (e.g. GB, US-DE)")
	ErrInvalidRenewalNotice   = errors.New("renewal_notice_days must be between 0 and 730")
	ErrInvalidDocumentHash    = errors.New("document_hash must be a sha256 digest as 64 hex characters")
	ErrDocumentHashNeedsVault = errors.New("document_hash requires document_vault_id")
)

// MaxRenewalNoticeDays bounds renewal_notice_days; it mirrors the table CHECK.
const MaxRenewalNoticeDays = 730

var (
	jurisdictionRe = regexp.MustCompile(`^[A-Z0-9][A-Z0-9_-]{1,15}$`)
	sha256HexRe    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// NormalizeJurisdiction trims and upper-cases a jurisdiction code. Empty stays
// empty (meaning "not set"); anything else must match the code shape.
func NormalizeJurisdiction(s string) (string, error) {
	s = strings.ToUpper(strings.TrimSpace(s))
	if s == "" {
		return "", nil
	}
	if !jurisdictionRe.MatchString(s) {
		return "", ErrInvalidJurisdiction
	}
	return s, nil
}

// ValidateRenewalNotice checks renewal_notice_days when it is set.
func ValidateRenewalNotice(days *int) error {
	if days != nil && (*days < 0 || *days > MaxRenewalNoticeDays) {
		return ErrInvalidRenewalNotice
	}
	return nil
}

// NormalizeDocumentHash lower-cases and validates a sha256 hex digest, accepting
// an optional "sha256:" prefix. Empty stays empty.
func NormalizeDocumentHash(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimPrefix(s, "sha256:")
	if s == "" {
		return "", nil
	}
	if !sha256HexRe.MatchString(s) {
		return "", ErrInvalidDocumentHash
	}
	return s, nil
}
