package store

// AccountLockKeysForTest exposes the advisory-lock keys to the external test package, so the key-equality test
// can compare them with the SQL functions the database triggers use.
func AccountLockKeysForTest(tenantID, accountID, date string) (account, day int64, err error) {
	if account, err = accountKey(tenantID, accountID); err != nil {
		return 0, 0, err
	}
	if day, err = accountDayKey(tenantID, accountID, date); err != nil {
		return 0, 0, err
	}
	return account, day, nil
}

// CanonicalJSONForTest exposes the manifest's canonical serialiser to the external test package.
func CanonicalJSONForTest(v any) ([]byte, error) { return canonicalJSON(v) }
