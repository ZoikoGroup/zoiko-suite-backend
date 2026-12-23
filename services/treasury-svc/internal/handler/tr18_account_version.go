package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"zoiko.io/treasury-svc/internal/domain"
)

// TR-18 (treasury A8): ZS-SVC-E-001 §4 "Mutable aggregates use
// expected-version/ETag semantics." A bank account's version
// (domain.BankAccount.RowVersion) is its ETag. Every account command must
// name the version it was decided on, as the If-Match header or the body's
// expected_version (the platform rule, docs/architecture/03-microservices.md):
//
//   - neither: 428 precondition_required
//   - malformed, a wildcard or a list: 400 invalid_if_match
//   - both, disagreeing: 400 if_match_mismatch
//   - not the account's current version: 412 stale_version, with the
//     current version as the ETag
//
// The store checks the version again in the UPDATE that applies the command,
// so a change made between the read and the write is refused too.

// accountETag is the ETag of an account at version v: "v<N>", the platform
// format (identity-envelope apicontract.FormatETag).
func accountETag(v int64) string { return `"v` + strconv.FormatInt(v, 10) + `"` }

// parseAccountETag reads one If-Match value: "v<N>", "<N>", optionally
// quoted or weak. ok is false for anything else, including "*".
func parseAccountETag(raw string) (int64, bool) {
	v := strings.TrimSpace(raw)
	v = strings.TrimPrefix(v, "W/")
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		v = v[1 : len(v)-1]
	}
	v = strings.TrimPrefix(v, "v")
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

// requireAccountVersion is the version an account command was decided on.
// bodyVersion is the request's expected_version (nil when absent). It
// writes the refusal and returns false when there is no usable version.
func requireAccountVersion(w http.ResponseWriter, r *http.Request, bodyVersion *int64) (int64, bool) {
	header := strings.TrimSpace(r.Header.Get("If-Match"))
	var fromHeader int64
	if header != "" {
		v, ok := parseAccountETag(header)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_if_match",
				`If-Match must be the account's ETag from its latest read, for example "v3"; a wildcard or a list is not accepted`)
			return 0, false
		}
		fromHeader = v
	}
	if bodyVersion != nil && *bodyVersion < 1 {
		writeError(w, http.StatusBadRequest, "invalid_if_match", "expected_version must be the account's row_version from its latest read")
		return 0, false
	}
	switch {
	case header != "" && bodyVersion != nil && *bodyVersion != fromHeader:
		writeError(w, http.StatusBadRequest, "if_match_mismatch", "If-Match and expected_version name different versions")
		return 0, false
	case header != "":
		return fromHeader, true
	case bodyVersion != nil:
		return *bodyVersion, true
	}
	writeError(w, http.StatusPreconditionRequired, "precondition_required",
		"an account command must name the account version it was decided on: send its ETag as If-Match or its row_version as expected_version")
	return 0, false
}

// refuseStaleAccount writes 412 when acct is no longer at version expected.
func refuseStaleAccount(w http.ResponseWriter, acct *domain.BankAccount, expected int64) bool {
	if acct.RowVersion == expected {
		return false
	}
	writeStaleAccount(w, acct.RowVersion)
	return true
}

func writeStaleAccount(w http.ResponseWriter, current int64) {
	w.Header().Set("ETag", accountETag(current))
	writeError(w, http.StatusPreconditionFailed, "stale_version", "the bank account has changed since this version; read it again")
}

// writeAccount writes an account with its ETag.
func writeAccount(w http.ResponseWriter, status int, acct *domain.BankAccount) {
	w.Header().Set("ETag", accountETag(acct.RowVersion))
	writeJSON(w, status, acct)
}

// staleAccountVersion is the current version a store refusal names.
func staleAccountVersion(err error) (int64, bool) {
	var stale *domain.StaleAccountVersionError
	if errors.As(err, &stale) {
		return stale.Current, true
	}
	return 0, false
}

// decodeOptionalJSON decodes a body that may be empty; a malformed one is an
// error (before TR-18 suspend and close ignored it).
func decodeOptionalJSON(r *http.Request, v any) error {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}
