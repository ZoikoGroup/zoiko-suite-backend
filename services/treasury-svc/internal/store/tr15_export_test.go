package store

// TransferSubjectHashForTest lets the integration tests (package store_test)
// write a v3 hash for a row they rewrite with SQL, to reach the checks that
// come after the hash.
var TransferSubjectHashForTest = transferSubjectHash
