-- A process that holds leases says it is alive; one that has not said so for a while is dead, and any other
-- process may give its leases back (BUG-36: a machine that never starts again).
CREATE TABLE instances (
    instance text        NOT NULL,
    boot     bigint      NOT NULL,
    beat     timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (instance, boot)
);
