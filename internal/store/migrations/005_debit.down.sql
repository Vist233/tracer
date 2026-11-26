-- Fails while a debit exists: the ledger is not rewritten to go back.
DROP INDEX entries_account;
ALTER TABLE entries DROP CONSTRAINT entries_kind_check, DROP CONSTRAINT entries_check;
ALTER TABLE entries ADD CONSTRAINT entries_kind_check CHECK (kind IN ('charge', 'credit')),
    ADD CONSTRAINT entries_check CHECK ((kind = 'charge' AND amount <= 0) OR (kind = 'credit' AND amount > 0));
