-- The review knowledge base: what reviewers' runs reported, derived from the
-- run, finding and section events by package reviews. Unlike events, these
-- rows are deleted and rebuilt from the log whenever the derivation changes
-- (review_sync.version). Times are RFC 3339 UTC text; order is seq order.

-- One row per run, the daemon's included.
CREATE TABLE reviews (
    run_id           TEXT    PRIMARY KEY,
    seq              INTEGER NOT NULL UNIQUE, -- of run.started
    repo             TEXT    NOT NULL COLLATE NOCASE,
    pr               INTEGER NOT NULL,
    source           TEXT    NOT NULL, -- engine or cli
    reviewer         TEXT    NOT NULL,
    head_sha         TEXT    NOT NULL,
    started_at       TEXT    NOT NULL,
    started_version  INTEGER NOT NULL,
    started          TEXT    NOT NULL, -- run.started payload, JSON
    -- From a version 2 run.started with a review; NULL otherwise.
    kind             TEXT,
    review_at        TEXT,
    set_hash         TEXT,
    -- From run.finished, the first one; NULL while the run is open.
    finished_at      TEXT,
    status           TEXT,
    error_kind       TEXT,
    model            TEXT,
    cost_usd         REAL,
    finished_version INTEGER,
    finished         TEXT -- run.finished payload, JSON
) STRICT;

CREATE INDEX reviews_by_pr ON reviews (repo, pr, seq);

-- The findings vidan accepted. The fingerprint is derived here, not recorded,
-- so a rebuild can redefine it.
CREATE TABLE review_findings (
    run_id      TEXT    NOT NULL,
    seq         INTEGER NOT NULL, -- of finding.reported
    finding_id  TEXT    NOT NULL, -- <run>/f<n>
    path        TEXT    NOT NULL,
    rule        TEXT    NOT NULL,
    severity    TEXT    NOT NULL,
    fingerprint TEXT    NOT NULL,
    finding     TEXT    NOT NULL, -- finding.reported payload, JSON
    PRIMARY KEY (run_id, seq)
) STRICT;

CREATE TABLE review_sections (
    run_id  TEXT    NOT NULL,
    seq     INTEGER NOT NULL, -- of section.reported
    skill   TEXT    NOT NULL,
    title   TEXT    NOT NULL,
    section TEXT    NOT NULL, -- section.reported payload, JSON
    PRIMARY KEY (run_id, seq)
) STRICT;

-- How far the tables are: the version of the derivation that built them, and
-- the seq of the last event applied.
CREATE TABLE review_sync (
    id      INTEGER PRIMARY KEY CHECK (id = 1),
    version INTEGER NOT NULL,
    seq     INTEGER NOT NULL
) STRICT;

INSERT INTO review_sync (id, version, seq) VALUES (1, 0, 0);
