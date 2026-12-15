package store

import "zoiko.io/bank-reconciliation-svc/internal/canonjson"

// canonicalJSON is the manifest's serialiser (BR-17e): RFC 8785, integers only, money as decimal strings.
func canonicalJSON(v any) ([]byte, error) { return canonjson.Marshal(v) }
