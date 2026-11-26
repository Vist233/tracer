-- Money is in micro-dollars (bigint), never floating point. The database refuses nonsense on its own: a bug in
-- Go must not become money (step-4-accounts.md §3).
CREATE TABLE accounts (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name       text        NOT NULL UNIQUE,
    balance    bigint      NOT NULL DEFAULT 0,
    held       bigint      NOT NULL DEFAULT 0 CHECK (held >= 0),
    frozen     boolean     NOT NULL DEFAULT false,
    owner      boolean     NOT NULL DEFAULT false, -- the owner's own: no cache salt (P4-9)
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE keys (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    account_id bigint      NOT NULL REFERENCES accounts,
    hash       bytea       NOT NULL UNIQUE CHECK (length(hash) = 32), -- SHA-256 of the key; the key itself is never stored
    prefix     text        NOT NULL,                                   -- first characters, to recognise it in lists
    name       text        NOT NULL DEFAULT '',
    models     text[]      NOT NULL DEFAULT '{}',   -- empty: every model
    channels   text[]      NOT NULL DEFAULT '{}',   -- channels granted beyond those open to all (plan channels, D-48)
    limits     jsonb       NOT NULL DEFAULT '{}',
    expires_at timestamptz,
    revoked_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- A price is never changed, a new one is added: a request keeps the price it started with.
CREATE TABLE prices (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    model      text        NOT NULL,
    input      bigint      NOT NULL CHECK (input >= 0),  -- micro-dollars per million tokens
    cached     bigint      NOT NULL CHECK (cached >= 0),
    output     bigint      NOT NULL CHECK (output >= 0),
    max_output integer     NOT NULL CHECK (max_output > 0), -- the output cap when a request names none (P4-7)
    valid_from timestamptz NOT NULL DEFAULT now(),
    UNIQUE (model, valid_from)
);

CREATE TABLE audit (
    id     bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at     timestamptz NOT NULL DEFAULT now(),
    actor  text        NOT NULL,
    action text        NOT NULL,
    target text        NOT NULL,
    detail jsonb       NOT NULL DEFAULT '{}'
);
