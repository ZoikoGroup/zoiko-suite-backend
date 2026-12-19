package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

const expectedVersionHeader = "X-Expected-Version"

// maxExpectedVersionBody bounds the body read to look for expected_version; the
// same cap the idempotency middleware applies.
const maxExpectedVersionBody = 1 << 20

// parseExpectedVersion reads the optional optimistic-concurrency precondition:
// "expected_version" in a JSON object body, or the X-Expected-Version header.
// ok is false when neither is present. A value that is not an integer >= 1 is an
// error (HTTP 400), as is a header and a body field that disagree.
func parseExpectedVersion(r *http.Request) (v int64, ok bool, err error) {
	var fromHeader, fromBody *int64
	if h := strings.TrimSpace(r.Header.Get(expectedVersionHeader)); h != "" {
		n, perr := parseVersion(h)
		if perr != nil {
			return 0, false, perr
		}
		fromHeader = &n
	}
	if r.Body != nil && r.Body != http.NoBody {
		raw, rerr := io.ReadAll(http.MaxBytesReader(nil, r.Body, maxExpectedVersionBody))
		_ = r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(raw))
		if rerr != nil {
			return 0, false, errors.New("request body could not be read")
		}
		// A body that is not a JSON object is left for the handler to refuse.
		var probe struct {
			ExpectedVersion json.RawMessage `json:"expected_version"`
		}
		if json.Unmarshal(raw, &probe) == nil && len(probe.ExpectedVersion) > 0 && string(probe.ExpectedVersion) != "null" {
			n, perr := parseVersion(string(probe.ExpectedVersion))
			if perr != nil {
				return 0, false, perr
			}
			fromBody = &n
		}
	}
	switch {
	case fromHeader != nil && fromBody != nil && *fromHeader != *fromBody:
		return 0, false, errors.New("X-Expected-Version and expected_version disagree")
	case fromBody != nil:
		return *fromBody, true, nil
	case fromHeader != nil:
		return *fromHeader, true, nil
	}
	return 0, false, nil
}

func parseVersion(s string) (int64, error) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 1 {
		return 0, errors.New("expected_version must be an integer >= 1")
	}
	return n, nil
}

// requireExpectedVersion is the REQUIRE_EXPECTED_VERSION switch (CTO directive S6). It is process-wide, set once at
// start-up by SetRequireExpectedVersion, and OFF by default. When ON, every route wrapped by withExpectedVersion
// refuses a request that states no version with 428 expected_version_required. Routes that are explicitly
// append-only are not wrapped and are therefore exempt.
var requireExpectedVersion atomic.Bool

// SetRequireExpectedVersion turns the mandatory-precondition behaviour on or off.
func SetRequireExpectedVersion(on bool) { requireExpectedVersion.Store(on) }

// withExpectedVersion wraps a state-changing route of a versioned aggregate. With
// the switch OFF and no precondition stated the route behaves exactly as before; with
// one, the value rides the request context down to the row lock, where the store
// compares it before changing anything. With the switch ON a missing value is
// refused here with 428 expected_version_required (never silently bypassed). A
// malformed value is refused with 400 either way.
func withExpectedVersion(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v, ok, err := parseExpectedVersion(r)
		if err != nil {
			writeCoded(w, http.StatusBadRequest, "invalid_expected_version", err.Error())
			return
		}
		if !ok && requireExpectedVersion.Load() {
			writeCoded(w, http.StatusPreconditionRequired, "expected_version_required",
				"expected_version (body) or X-Expected-Version (header) is required on this command; read the aggregate's row_version first")
			return
		}
		if ok {
			r = r.WithContext(store.WithExpectedVersion(r.Context(), v))
		}
		next(w, r)
	}
}

// writeVersionConflict answers a store.VersionConflict with 409 and the current
// row_version, and reports whether err was one.
func writeVersionConflict(w http.ResponseWriter, err error) bool {
	var vc *domain.VersionConflict
	if !errors.As(err, &vc) {
		return false
	}
	writeJSON(w, http.StatusConflict, map[string]interface{}{
		"error":       vc.Error(),
		"code":        "version_conflict",
		"row_version": vc.Current,
	})
	return true
}
