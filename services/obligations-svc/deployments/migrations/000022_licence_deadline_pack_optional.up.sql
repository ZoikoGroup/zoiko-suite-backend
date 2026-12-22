-- 000022 (withdrawn): this migration once made the released rule pack optional on a CERTIFIED licence deadline.
-- The CTO's round 2 decision (ZS-LEG-CTO-002, Q2) rejects that: a certified deadline must carry a verified rule pack and its
-- immutable version. It was never released. The version number is kept so a database that already applied the old text, and
-- one that did not, follow the same history; 000023 restores the strict constraint in either case.
SELECT 1;
