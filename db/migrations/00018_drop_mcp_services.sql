-- +goose Up
-- Refuse to drop hosted MCP tables while definitions or instances remain.
-- +goose StatementBegin
CREATE TEMP TRIGGER mesh_refuse_nonempty_mcp_services
BEFORE DELETE ON mcp_services
BEGIN
    SELECT RAISE(ABORT, 'cannot drop mcp_services: hosted MCP service definitions still exist; remove them before upgrading');
END;
-- +goose StatementEnd
DELETE FROM mcp_services;
DROP TRIGGER temp.mesh_refuse_nonempty_mcp_services;

-- +goose StatementBegin
CREATE TEMP TRIGGER mesh_refuse_nonempty_mcp_instances
BEFORE DELETE ON mcp_instances
BEGIN
    SELECT RAISE(ABORT, 'cannot drop mcp_instances: hosted MCP instances still exist; stop and remove them before upgrading');
END;
-- +goose StatementEnd
DELETE FROM mcp_instances;
DROP TRIGGER temp.mesh_refuse_nonempty_mcp_instances;

DROP INDEX mcp_instances_service;
DROP TABLE mcp_instances;
DROP TABLE mcp_services;

-- +goose Down
CREATE TABLE mcp_services (
    id TEXT PRIMARY KEY CHECK (length(id) = 32),
    name TEXT NOT NULL UNIQUE CHECK (length(name) BETWEEN 1 AND 63),
    revision INTEGER NOT NULL CHECK (revision > 0),
    transport TEXT NOT NULL CHECK (transport IN ('stdio', 'http')),
    record TEXT NOT NULL CHECK (json_valid(record))
) STRICT;

CREATE TABLE mcp_instances (
    id TEXT PRIMARY KEY CHECK (length(id) = 32),
    service_id TEXT NOT NULL,
    record TEXT NOT NULL CHECK (json_valid(record))
) STRICT;
CREATE INDEX mcp_instances_service ON mcp_instances (service_id);
