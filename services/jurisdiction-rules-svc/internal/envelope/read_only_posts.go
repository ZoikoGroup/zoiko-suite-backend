package envelope

import "net/http"

// ReadOnlyPostPaths are POST endpoints that only read: they persist nothing, so they are not material state changes and need no
// Idempotency-Key (INV-08 protects state; a replayed key would only freeze an answer that must follow the stored rules).
var ReadOnlyPostPaths = map[string]bool{
	"/v1/obligation-rules:resolve": true, // rule resolution (CTO directive Q8)
}

// WithReadOnlyPosts returns p with ReadOnlyPostPaths exempted from the idempotency requirement. Every other non-GET request is
// still a material write.
func WithReadOnlyPosts(p Policy) Policy {
	p.MaterialWrite = func(r *http.Request) bool {
		if r.Method == http.MethodPost && ReadOnlyPostPaths[r.URL.Path] {
			return false
		}
		return defaultMaterialWrite(r)
	}
	return p
}
