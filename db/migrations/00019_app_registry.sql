-- +goose Up
-- Typed durable tables for the unified private route/app runtime.
-- Legacy app_names and private_app_state keys (apps.edge, apps.origin) stay
-- untouched here so the daemon can run one verified cutover import under
-- daemon.lock before removing them atomically.
CREATE TABLE app_registry_labels (
    label TEXT PRIMARY KEY CHECK (length(label) BETWEEN 1 AND 63),
    owner_id TEXT CHECK (owner_id IS NULL OR length(owner_id) = 43),
    final_status TEXT CHECK (final_status IS NULL OR final_status IN ('expired', 'deleted')),
    CHECK ((owner_id IS NULL AND final_status IS NULL) OR owner_id IS NOT NULL),
    UNIQUE (label, owner_id)
) STRICT;

CREATE TABLE app_registry_apps (
    label TEXT PRIMARY KEY CHECK (length(label) BETWEEN 1 AND 63),
    owner_id TEXT NOT NULL CHECK (length(owner_id) = 43),
    kind TEXT NOT NULL CHECK (kind IN ('static', 'server')),
    status TEXT NOT NULL CHECK (status IN ('active', 'expired', 'deleted')),
    ready INTEGER NOT NULL CHECK (ready IN (0, 1) AND (status = 'active' OR ready = 0)),
    revision TEXT NOT NULL CHECK (length(revision) <= 128),
    generation BLOB NOT NULL CHECK (length(generation) = 8),
    expires_at_ms INTEGER NOT NULL,
    workspace_json TEXT NOT NULL CHECK (json_valid(workspace_json)),
    FOREIGN KEY (label, owner_id) REFERENCES app_registry_labels (label, owner_id)
) STRICT;

CREATE INDEX app_registry_apps_owner_label ON app_registry_apps (owner_id, label);
CREATE INDEX app_registry_apps_active_deadline ON app_registry_apps (expires_at_ms, label) WHERE status = 'active';
CREATE INDEX app_registry_apps_active_owner ON app_registry_apps (owner_id) WHERE status = 'active';

CREATE TABLE app_registry_hostnames (
    hostname TEXT PRIMARY KEY CHECK (length(hostname) BETWEEN 1 AND 253),
    owner_id TEXT NOT NULL CHECK (length(owner_id) = 43),
    app_label TEXT CHECK (app_label IS NULL OR length(app_label) BETWEEN 1 AND 63),
    active INTEGER NOT NULL CHECK (active IN (0, 1)),
    FOREIGN KEY (app_label, owner_id) REFERENCES app_registry_labels (label, owner_id)
) STRICT;

CREATE INDEX app_registry_hostnames_app_owner ON app_registry_hostnames (app_label, owner_id) WHERE app_label IS NOT NULL;
CREATE INDEX app_registry_hostnames_active_app ON app_registry_hostnames (app_label, owner_id, hostname) WHERE active = 1 AND app_label IS NOT NULL;

CREATE TABLE app_registry_owner_receipts (
    owner_id TEXT PRIMARY KEY CHECK (length(owner_id) = 43),
    sequence BLOB NOT NULL CHECK (length(sequence) = 8),
    request_id TEXT NOT NULL CHECK (length(request_id) <= 128),
    body_digest TEXT NOT NULL CHECK (length(body_digest) <= 128),
    result_json TEXT NOT NULL CHECK (json_valid(result_json)),
    error_text TEXT NOT NULL
) STRICT;

CREATE TABLE app_registry_uploads (
    upload_id TEXT PRIMARY KEY CHECK (length(upload_id) BETWEEN 1 AND 128),
    owner_id TEXT NOT NULL CHECK (length(owner_id) = 43),
    expires_at_ms INTEGER NOT NULL,
    recipe_digest TEXT NOT NULL CHECK (length(recipe_digest) <= 128),
    app_label TEXT CHECK (app_label IS NULL OR length(app_label) BETWEEN 1 AND 63),
    state_json TEXT NOT NULL CHECK (json_valid(state_json)),
    FOREIGN KEY (app_label, owner_id) REFERENCES app_registry_labels (label, owner_id)
) STRICT;

CREATE INDEX app_registry_uploads_owner ON app_registry_uploads (owner_id, expires_at_ms);

CREATE TABLE app_registry_import (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    imported_at_ms INTEGER NOT NULL,
    summary_json TEXT NOT NULL CHECK (json_valid(summary_json))
) STRICT;

-- +goose Down
-- Refuse downgrade once the cutover import has committed or any app rows exist.
CREATE TEMP TABLE app_registry_downgrade_guard (
    state_is_empty INTEGER NOT NULL CHECK (state_is_empty = 1)
);
INSERT INTO app_registry_downgrade_guard
    SELECT NOT EXISTS (SELECT 1 FROM app_registry_import)
       AND NOT EXISTS (SELECT 1 FROM app_registry_labels)
       AND NOT EXISTS (SELECT 1 FROM app_registry_apps)
       AND NOT EXISTS (SELECT 1 FROM app_registry_hostnames)
       AND NOT EXISTS (SELECT 1 FROM app_registry_owner_receipts)
       AND NOT EXISTS (SELECT 1 FROM app_registry_uploads);
DROP TABLE app_registry_downgrade_guard;

DROP TABLE app_registry_import;
DROP INDEX app_registry_uploads_owner;
DROP TABLE app_registry_uploads;
DROP TABLE app_registry_owner_receipts;
DROP INDEX app_registry_hostnames_active_app;
DROP INDEX app_registry_hostnames_app_owner;
DROP TABLE app_registry_hostnames;
DROP INDEX app_registry_apps_active_owner;
DROP INDEX app_registry_apps_active_deadline;
DROP INDEX app_registry_apps_owner_label;
DROP TABLE app_registry_apps;
DROP TABLE app_registry_labels;
