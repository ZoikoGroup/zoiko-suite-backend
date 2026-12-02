-- Migration: 000023_balance_proof.up.sql
--
-- BR-02b (SPEC_DEVIATIONS A1, balance half). ZS-CONTROL-001 §14: "Statement closing balance = book cash balance +/-
-- approved reconciling items". A run frozen from BNK-03 now also freezes the balance evidence that proof needs:
--
-- reconciliation_populations:
--   statement_currency, statement_opening_balance, statement_closing_balance
--                        the accepted BNK-03 statement's own currency and balances (opening + frozen lines = closing
--                        is checked before freezing);
--   book_balances        the GL cash account's balance at the statement date, per currency, as exact text
--                        ({"EUR": "13775.00"}; {} when nothing was ever posted), from general-ledger-svc's
--                        account-balances population;
--   book_balance_watermark, book_balance_query   that read's watermark and exact query.
--   All NULL on populations frozen before this (and on legacy-register populations): their proof is INDETERMINATE.
--
-- reconciliation_certificates: the proof a certificate relied on. balance_result is PASS or
-- PASS_WITH_APPROVED_EXCEPTIONS (nothing else can certify) and unexplained_difference is exactly 0. NULL on older
-- certificates, which were issued without a balance proof.
--
-- Money columns: unconstrained NUMERIC bounded by the 000016 CHECK (scale <= 12, |v| < 1e26). Added NOT VALID and
-- validated after COMMIT; every existing row is NULL, so the validation is trivial.

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE reconciliation_populations
    ADD COLUMN statement_currency        VARCHAR(3),
    ADD COLUMN statement_opening_balance NUMERIC,
    ADD COLUMN statement_closing_balance NUMERIC,
    ADD COLUMN book_balances             JSONB,
    ADD COLUMN book_balance_watermark    TEXT,
    ADD COLUMN book_balance_query        TEXT,
    ADD CONSTRAINT reconciliation_populations_balance_evidence CHECK (
        (statement_currency IS NULL AND statement_opening_balance IS NULL AND statement_closing_balance IS NULL
         AND book_balances IS NULL AND book_balance_watermark IS NULL AND book_balance_query IS NULL)
        OR (statement_currency ~ '^[A-Z]{3}$' AND statement_opening_balance IS NOT NULL
            AND statement_closing_balance IS NOT NULL AND jsonb_typeof(book_balances) = 'object'
            AND book_balance_watermark IS NOT NULL AND book_balance_query IS NOT NULL
            AND bank_source = 'BNK-03')) NOT VALID,
    ADD CONSTRAINT reconciliation_populations_balance_money CHECK (
        (statement_opening_balance IS NULL OR (scale(statement_opening_balance) <= 12 AND abs(statement_opening_balance) < 1e26))
        AND (statement_closing_balance IS NULL OR (scale(statement_closing_balance) <= 12 AND abs(statement_closing_balance) < 1e26))) NOT VALID;

ALTER TABLE reconciliation_certificates
    ADD COLUMN balance_result               VARCHAR(40),
    ADD COLUMN balance_currency             VARCHAR(3),
    ADD COLUMN statement_closing_balance    NUMERIC,
    ADD COLUMN book_balance                 NUMERIC,
    ADD COLUMN open_reconciling_item_count  INTEGER,
    ADD COLUMN open_reconciling_item_amount NUMERIC,
    ADD COLUMN unexplained_difference       NUMERIC,
    ADD CONSTRAINT reconciliation_certificates_balance_proof CHECK (
        (balance_result IS NULL AND balance_currency IS NULL AND statement_closing_balance IS NULL
         AND book_balance IS NULL AND open_reconciling_item_count IS NULL AND open_reconciling_item_amount IS NULL
         AND unexplained_difference IS NULL)
        OR (balance_result IN ('PASS', 'PASS_WITH_APPROVED_EXCEPTIONS')
            AND balance_currency ~ '^[A-Z]{3}$'
            AND statement_closing_balance IS NOT NULL AND book_balance IS NOT NULL
            AND open_reconciling_item_count >= 0 AND open_reconciling_item_amount IS NOT NULL
            AND unexplained_difference = 0
            AND (balance_result = 'PASS') = (open_reconciling_item_count = 0))) NOT VALID,
    ADD CONSTRAINT reconciliation_certificates_balance_money CHECK (
        (statement_closing_balance IS NULL OR (scale(statement_closing_balance) <= 12 AND abs(statement_closing_balance) < 1e26))
        AND (book_balance IS NULL OR (scale(book_balance) <= 12 AND abs(book_balance) < 1e26))
        AND (open_reconciling_item_amount IS NULL OR (scale(open_reconciling_item_amount) <= 12 AND abs(open_reconciling_item_amount) < 1e26))) NOT VALID;

COMMIT;

ALTER TABLE reconciliation_populations  VALIDATE CONSTRAINT reconciliation_populations_balance_evidence;
ALTER TABLE reconciliation_populations  VALIDATE CONSTRAINT reconciliation_populations_balance_money;
ALTER TABLE reconciliation_certificates VALIDATE CONSTRAINT reconciliation_certificates_balance_proof;
ALTER TABLE reconciliation_certificates VALIDATE CONSTRAINT reconciliation_certificates_balance_money;
