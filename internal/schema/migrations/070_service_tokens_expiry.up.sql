-- 070: add expires_at to service_tokens.
--
-- Rename-aside + create + copy (the 064/065/066/068/069 pattern; ALTER TABLE
-- ADD COLUMN is disallowed since 057). Existing tokens receive expires_at = 0
-- (no expiry) and keep their exact existing scopes. service_tokens_pre070 stays
-- in place as the recovery artifact.
--
-- Comments pure ASCII (038 rule).

ALTER TABLE service_tokens RENAME TO service_tokens_pre070;

CREATE TABLE IF NOT EXISTS service_tokens (
    token_id     TEXT NOT NULL,
    tenant_id    TEXT NOT NULL DEFAULT 'default',
    name         TEXT NOT NULL,
    managed_by   TEXT NOT NULL,
    hash         TEXT NOT NULL,
    scopes       TEXT NOT NULL,
    created_by   TEXT NOT NULL,
    created_at   BIGINT NOT NULL,
    last_used_at BIGINT NOT NULL DEFAULT 0,
    expires_at   BIGINT NOT NULL DEFAULT 0,
    revoked_at   BIGINT NOT NULL DEFAULT 0,
    updated_at   BIGINT NOT NULL
) WITH (engine = 'mergetree')
ORDER BY (tenant_id, token_id);

INSERT INTO service_tokens (
    token_id, tenant_id, name, managed_by, hash, scopes, created_by,
    created_at, last_used_at, expires_at, revoked_at, updated_at
)
SELECT
    token_id, tenant_id, name, managed_by, hash, scopes, created_by,
    created_at, last_used_at, 0, revoked_at, updated_at
FROM service_tokens_pre070;
