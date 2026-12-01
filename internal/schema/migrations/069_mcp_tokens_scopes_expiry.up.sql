-- 069: add scopes and expires_at to mcp_tokens.
--
-- Rename-aside + create + copy (the 064/065/066/068 pattern; ALTER TABLE ADD
-- COLUMN is disallowed since 057). Existing tokens receive scopes = ''
-- (unchanged aggregate read access, never incidents:ack) and expires_at = 0
-- (no expiry). mcp_tokens_pre069 stays in place as the recovery artifact.
--
-- Comments pure ASCII (038 rule).

ALTER TABLE mcp_tokens RENAME TO mcp_tokens_pre069;

CREATE TABLE IF NOT EXISTS mcp_tokens (
    token_id     TEXT NOT NULL,
    tenant_id    TEXT NOT NULL DEFAULT 'default',
    name         TEXT NOT NULL,
    hash         TEXT NOT NULL,
    role         TEXT NOT NULL DEFAULT 'viewer',
    scopes       TEXT NOT NULL DEFAULT '',
    created_at   BIGINT NOT NULL,
    last_used_at BIGINT NOT NULL DEFAULT 0,
    expires_at   BIGINT NOT NULL DEFAULT 0,
    revoked_at   BIGINT NOT NULL DEFAULT 0,
    updated_at   BIGINT NOT NULL
) WITH (engine = 'mergetree')
ORDER BY (tenant_id, token_id);

INSERT INTO mcp_tokens (
    token_id, tenant_id, name, hash, role, scopes,
    created_at, last_used_at, expires_at, revoked_at, updated_at
)
SELECT
    token_id, tenant_id, name, hash, role, '',
    created_at, last_used_at, 0, revoked_at, updated_at
FROM mcp_tokens_pre069;
