-- name: SaveHumanSessions :exec
INSERT INTO cached_human_sessions (host_id, snapshot) VALUES (?, ?)
ON CONFLICT (host_id) DO UPDATE SET snapshot = excluded.snapshot;

-- name: LoadHumanSessions :one
SELECT snapshot FROM cached_human_sessions WHERE host_id = ?;
