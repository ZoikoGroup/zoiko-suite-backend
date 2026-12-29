-- Down 000029: deliberately changes nothing. Re-activating links on a revoked
-- connection would reopen the fault 000029 repaired (a replacement connection
-- for the same issuer inheriting them unreviewed), and the rows it suspended are
-- not distinguishable from those a revoke suspends.
SELECT 1;
