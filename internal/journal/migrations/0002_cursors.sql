-- Values producers keep next to the journal, such as how far they have read a
-- source. They are not events: rebuilding derived state leaves them alone.
CREATE TABLE cursors (
    key        TEXT    PRIMARY KEY,
    value      TEXT    NOT NULL,
    updated_at INTEGER NOT NULL -- Unix nanoseconds
) STRICT;
