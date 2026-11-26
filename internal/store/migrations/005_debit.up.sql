-- An owner's debit takes money away (D-59): a third kind of entry, negative like a charge. The index serves the
-- admin API's ledger and usage queries of one account without reading every entry.
ALTER TABLE entries DROP CONSTRAINT entries_kind_check, DROP CONSTRAINT entries_check;
ALTER TABLE entries ADD CONSTRAINT entries_kind_check CHECK (kind IN ('charge', 'credit', 'debit')),
    ADD CONSTRAINT entries_check CHECK ((kind = 'charge' AND amount <= 0) OR (kind = 'credit' AND amount > 0)
                                        OR (kind = 'debit' AND amount < 0));
CREATE INDEX entries_account ON entries (account_id, id);
