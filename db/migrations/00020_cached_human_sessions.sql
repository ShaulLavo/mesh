-- +goose Up
-- A filtered list cannot establish that an omitted terminal has stopped.
CREATE TABLE cached_human_sessions (
    host_id TEXT PRIMARY KEY REFERENCES hosts(id) ON DELETE CASCADE,
    snapshot TEXT NOT NULL CHECK (json_valid(snapshot) AND json_type(snapshot) = 'array')
) STRICT;

-- +goose Down
DROP TABLE cached_human_sessions;
