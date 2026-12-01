-- 068: add ack_note and closed_by to incidents.
--
-- Rename-aside + create + copy (the 064/065/066 pattern; ALTER TABLE ADD COLUMN
-- is disallowed since 057). incidents is a plain mergetree whose reads collapse
-- by argMax over updated_at, so every physical row is copied verbatim with ''
-- backfill for the two new columns. incidents_pre068 stays in place as the
-- recovery artifact.
--
-- Comments pure ASCII (038 rule).

ALTER TABLE incidents RENAME TO incidents_pre068;

CREATE TABLE IF NOT EXISTS incidents (
    incident_id     TEXT NOT NULL,
    tenant_id       TEXT NOT NULL DEFAULT 'default',
    site_id         TEXT NOT NULL,
    title           TEXT NOT NULL,
    description     TEXT NOT NULL DEFAULT '',
    severity        TEXT NOT NULL DEFAULT 'info',
    source          TEXT NOT NULL DEFAULT 'manual',
    rule_id         TEXT NOT NULL DEFAULT '',
    started_at      BIGINT NOT NULL,
    ended_at        BIGINT NOT NULL DEFAULT 0,
    created_by      TEXT NOT NULL DEFAULT '',
    updated_at      BIGINT NOT NULL,
    acknowledged_at BIGINT NOT NULL DEFAULT 0,
    acknowledged_by TEXT NOT NULL DEFAULT '',
    ack_note        TEXT NOT NULL DEFAULT '',
    closed_by       TEXT NOT NULL DEFAULT ''
) WITH (engine = 'mergetree')
ORDER BY (incident_id);

INSERT INTO incidents (
    incident_id, tenant_id, site_id, title, description, severity, source,
    rule_id, started_at, ended_at, created_by, updated_at,
    acknowledged_at, acknowledged_by, ack_note, closed_by
)
SELECT
    incident_id, tenant_id, site_id, title, description, severity, source,
    rule_id, started_at, ended_at, created_by, updated_at,
    acknowledged_at, acknowledged_by, '', ''
FROM incidents_pre068;
