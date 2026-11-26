-- Escrow (D-58, step-4-accounts.md §10-§11): a process holds a block of an account's money (a lease) and charges
-- requests against it in memory; accounts.held covers every lease, so the sum of leases never exceeds a balance.
CREATE TABLE leases (
    account_id bigint  NOT NULL REFERENCES accounts,
    instance   text    NOT NULL,
    boot       bigint  NOT NULL,
    amount     bigint  NOT NULL CHECK (amount >= 0),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (account_id, instance, boot)
);

-- What the client pays: one row per request and kind; the request id is the gateway's own (never the client's).
CREATE TABLE entries (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    request_id text        NOT NULL,
    account_id bigint      NOT NULL REFERENCES accounts,
    kind       text        NOT NULL CHECK (kind IN ('charge', 'credit')),
    amount     bigint      NOT NULL CHECK ((kind = 'charge' AND amount <= 0) OR (kind = 'credit' AND amount > 0)),
    detail     jsonb       NOT NULL DEFAULT '{}',
    at         timestamptz NOT NULL DEFAULT now(),
    UNIQUE (request_id, kind)
);

-- What we pay: one row per attempt at a channel, because a retry can cost us twice and the client once.
CREATE TABLE attempts (
    request_id text    NOT NULL,
    n          integer NOT NULL,
    channel    text    NOT NULL,
    input      bigint  NOT NULL,
    cached     bigint  NOT NULL,
    output     bigint  NOT NULL,
    cost       bigint  NOT NULL,
    at         timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (request_id, n)
);
