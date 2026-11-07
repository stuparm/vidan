-- The append-only event log. Rows are never updated or deleted.
CREATE TABLE events (
    -- AUTOINCREMENT: a seq is never reused, so seq is the journal's total order.
    seq                    INTEGER PRIMARY KEY AUTOINCREMENT,
    id                     TEXT    NOT NULL UNIQUE, -- ULID
    dedup_key              TEXT    NOT NULL UNIQUE,
    type                   TEXT    NOT NULL,
    schema_version         INTEGER NOT NULL,
    observed_at            INTEGER NOT NULL, -- Unix nanoseconds
    occurred_at            INTEGER NOT NULL, -- Unix nanoseconds
    subject                TEXT    NOT NULL, -- JSON
    source                 TEXT    NOT NULL,
    actor                  TEXT    NOT NULL,
    agent                  TEXT    NOT NULL,
    performed_by_action_id TEXT    NOT NULL,
    causation_id           TEXT    NOT NULL,
    correlation_id         TEXT    NOT NULL,
    data                   TEXT    NOT NULL, -- JSON
    -- Derived from subject for indexing; subject stays the only source.
    repo                   TEXT GENERATED ALWAYS AS (json_extract(subject, '$.repo')) VIRTUAL,
    pr                     INTEGER GENERATED ALWAYS AS (json_extract(subject, '$.pr')) VIRTUAL
) STRICT;

CREATE INDEX events_by_pr ON events (repo, pr, seq);
CREATE INDEX events_by_type ON events (type, seq);
