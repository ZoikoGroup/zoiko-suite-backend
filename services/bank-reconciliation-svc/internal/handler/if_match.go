package handler

import (
	"net/http"
	"strconv"
	"strings"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// BR-13: expected-version concurrency for the commands that change an existing aggregate the certification depends
// on (ZS-API-001 A-08 and §10; ZS-SVC-E-001 §4; ZS-CONTROL-001 §25).
//
// The ETag of a run, a match group or a reconciling item is its version in quotes ("7"), returned by every GET and
// by every command that changes it. A command on an existing aggregate must send it back in If-Match:
//
//	missing If-Match            428 precondition_required
//	malformed, weak, a list, *  412 stale_version   (a strong, single validator is required; "*" would defeat the guard)
//	not the current version     412 stale_version   (decided by the store under the row lock)
//
// Appending a child (declaring a reconciling item, proposing a group, starting a run) is append-only and is exempt, as
// the standard allows.

// ifMatch is middleware for a command that changes an existing aggregate. It parses If-Match and passes the version
// to the store through the request context.
func ifMatch(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		version, ok := requireIfMatch(w, r)
		if !ok {
			return
		}
		next(w, r.WithContext(domain.WithExpectedVersion(r.Context(), version)))
	}
}

func requireIfMatch(w http.ResponseWriter, r *http.Request) (int64, bool) {
	raw := strings.TrimSpace(r.Header.Get("If-Match"))
	if raw == "" {
		writeError(w, http.StatusPreconditionRequired, "precondition_required",
			"If-Match is required when changing an existing resource; send the ETag from the last GET")
		return 0, false
	}
	v, err := parseETagVersion(raw)
	if err != nil {
		writeError(w, http.StatusPreconditionFailed, "stale_version", "If-Match "+raw+" is not a version of this resource")
		return 0, false
	}
	return v, true
}

// parseETagVersion accepts exactly one strong validator: "7" (or a bare 7).
func parseETagVersion(raw string) (int64, error) {
	if strings.HasPrefix(raw, "W/") || strings.Contains(raw, ",") || raw == "*" {
		return 0, strconv.ErrSyntax
	}
	if strings.HasPrefix(raw, `"`) {
		if len(raw) < 3 || !strings.HasSuffix(raw, `"`) {
			return 0, strconv.ErrSyntax
		}
		raw = raw[1 : len(raw)-1]
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 1 {
		return 0, strconv.ErrSyntax
	}
	return v, nil
}

// setETag writes the aggregate's version as its strong ETag.
func setETag(w http.ResponseWriter, version int64) {
	if version > 0 {
		w.Header().Set("ETag", `"`+strconv.FormatInt(version, 10)+`"`)
	}
}
