"""Unit tests for migrate.py's baseline detection (no database needed).

    python -m unittest deployments/migrate_test.py
"""
import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import migrate  # noqa: E402


class Created(unittest.TestCase):
    def test_tables_indexes_columns_constraints(self):
        sql = """
        CREATE TABLE IF NOT EXISTS public.delegation_grants (id uuid);
        CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS idx_a ON t (x);
        ALTER TABLE delegation_grants
            ADD COLUMN IF NOT EXISTS version BIGINT,
            ADD COLUMN reason TEXT;
        ALTER TABLE t ADD CONSTRAINT t_check CHECK (x > 0) NOT VALID;
        CREATE OR REPLACE FUNCTION f_x() RETURNS trigger AS $$ BEGIN
            CREATE TABLE not_really_created (x int);  -- inside a body: ignored
        END $$ LANGUAGE plpgsql;
        CREATE TRIGGER trg_x BEFORE UPDATE ON t FOR EACH ROW EXECUTE FUNCTION f_x();
        CREATE POLICY p_x ON t USING (true);
        CREATE TYPE mood AS ENUM ('a');
        """
        got = set((k, n, t) for k, n, t in migrate.created(sql))
        want = {("rel", "delegation_grants", None), ("rel", "idx_a", None),
                ("col", "version", "delegation_grants"), ("col", "reason", "delegation_grants"),
                ("con", "t_check", None), ("fn", "f_x", None), ("trg", "trg_x", None),
                ("pol", "p_x", None), ("typ", "mood", None)}
        self.assertEqual(want, got)

    def test_comments_are_not_objects(self):
        self.assertEqual([], migrate.created("-- CREATE TABLE ghost (x int);"))


class Dropped(unittest.TestCase):
    def test_later_drops_and_renames(self):
        sql = """DROP INDEX IF EXISTS idx_old; ALTER TABLE t DROP COLUMN IF EXISTS c1;
                 ALTER TABLE t RENAME COLUMN c2 TO c3; DROP TABLE IF EXISTS public.gone;"""
        self.assertEqual({"idx_old", "c1", "c2", "gone"}, migrate.dropped(sql))


class Checksum(unittest.TestCase):
    def test_line_endings_do_not_change_the_checksum(self):
        # init-db.sh hashes with `tr -d '\r'`; a Windows checkout must agree.
        import tempfile
        d = tempfile.mkdtemp()
        a, b = os.path.join(d, "a.sql"), os.path.join(d, "b.sql")
        open(a, "wb").write(b"SELECT 1;\r\nSELECT 2;\r\n")
        open(b, "wb").write(b"SELECT 1;\nSELECT 2;\n")
        self.assertEqual(migrate.checksum(a), migrate.checksum(b))


class Services(unittest.TestCase):
    def test_every_listed_database_has_a_mounted_directory(self):
        svcs = migrate.services()
        self.assertGreater(len(svcs), 0)
        for db, d in svcs:
            self.assertTrue(os.path.isdir(d), f"{db}: {d} does not exist")
            self.assertTrue(migrate.files(d), f"{db}: no *.up.sql in {d}")


# Two migrations sharing a number are the residue of merging branches that each added one. Every runner here
# (init-db.sh, migrate.py, deployments/supabase) records a migration by its FULL filename and applies files in byte
# order of the filename, so a shared number is deterministic and safe -- and renaming either file would be the hazard:
# every tracked database would see the new name as pending and run its DDL a second time. The existing pairs therefore
# stay as they are, frozen here; a NEW shared number fails, so the next merge renumbers before it lands.
KNOWN_DUPLICATE_NUMBERS = {
    "access-control-svc": {"000017": 2, "000018": 2, "000019": 2, "000020": 2, "000022": 2, "000023": 2, "000024": 3, "000025": 3, "000026": 3, "000027": 2, "000046": 2, "000047": 2, "000048": 2, "000049": 2, "000050": 2, "000051": 2, "000052": 2},
    "accounts-receivable-svc": {"000006": 2},
    "ai-governance-svc": {"000005": 2, "000006": 2},
    "authorization-svc": {"000037": 2, "000038": 2},
    "counterparty-management-svc": {"000002": 2},
    "financial-close-svc": {"000015": 2},
    "general-ledger-svc": {"000006": 2, "000029": 2, "000030": 2, "000031": 2, "000032": 2},
    "identity-context-svc": {"000012": 2, "000013": 2, "000016": 2, "000017": 2, "000018": 2, "000020": 2},
    "jurisdiction-rules-svc": {"000005": 2, "000006": 2, "000007": 2, "000008": 2, "000009": 2, "000032": 2},
    "notification-svc": {"000015": 2, "000016": 2, "000017": 2, "000018": 2, "000019": 2, "000020": 2, "000021": 2, "000022": 2, "000023": 2, "000024": 2, "000032": 2, "000034": 2},
    "policy-svc": {"000003": 2, "000009": 2},
    "privacy-transfer-svc": {"000005": 2, "000006": 2},
    "reconciliation-intelligence-svc": {"000007": 2},
    "tenant-entity-registry-svc": {"000014": 2},
}


class Numbering(unittest.TestCase):
    def test_no_new_duplicate_migration_numbers(self):
        import collections
        import re
        root = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "services")
        for svc in sorted(os.listdir(root)):
            d = os.path.join(root, svc, "deployments", "migrations")
            if not os.path.isdir(d):
                continue
            counts = collections.Counter(
                m.group(1) for f in os.listdir(d) for m in [re.match(r"^(\d+)_.*\.up\.sql$", f)] if m)
            known = KNOWN_DUPLICATE_NUMBERS.get(svc, {})
            for number, n in counts.items():
                if n > 1:
                    self.assertEqual(n, known.get(number), f"{svc}: {n} migrations numbered {number}; give the new one the next free number")


if __name__ == "__main__":
    unittest.main()
