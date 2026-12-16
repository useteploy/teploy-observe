# Backup and restore

Source: `cmd/observe/main.go` (`runBackup`, `runRestore`) and
`internal/backup/` (`backup.go`, `restore.go`, `crypto.go`, `lease.go`,
`kvsrcmap.go`). Both commands connect to Nucleus using `OBSERVE_NUCLEUS_URL`
(same variable as the server). Diagnostics go to stderr; the archive goes to
stdout (backup) or is read from stdin (restore).

## Take a backup

```bash
observe backup | zstd > observe-$(date +%F).tar.zst
```

(`observe help` prints the same example with the legacy `teploy-observe`
name.) Exit status is 0 on success, 1 for a bad encryption configuration or
connection failure, 2 if the dump finished with per-table errors. Always check
the exit status of the pipeline (`set -o pipefail`); a status 2 archive is
incomplete and its trailing results record marks the failed tables, which
restore refuses.

What is in it:

- Every table listed in `backup.Tables` (a test, `TestTablesMatchSchema`,
  keeps that list equal to the tables the migrations create). Excluded:
  `_neutron_migrations` (rebuilt by migrations) and `<name>_preNNN`
  rename-aside recovery copies.
- The KV source-map section (uploaded source maps), when present.
- A manifest recording the table list, whether the dump ran inside a Nucleus
  snapshot lease (one point-in-time moment across SQL tables; writers wait at
  the engine while it is held, so expect a brief ingest stall on a large
  database), and the non-secret audit-key id.

What is **not** in it, and must be backed up separately:

- `$OBSERVE_DATA_DIR/audit.key` (default `./data`, `/var/lib/observe` in
  Compose and systemd) or the `OBSERVE_AUDIT_KEY` / `OBSERVE_AUDIT_KEYRING`
  values. Without it, keyed audit history stops verifying after a restore onto
  a new host. The manifest only says which key id was in use.
- `OBSERVE_SECRET_KEY` (decrypts the stored LLM key and S3/R2 credentials),
  `OBSERVE_JWT_SECRET`, `OBSERVE_SESSION_SALT` and the rest of
  `/etc/observe/observe.env`. Keep them with the backup key, but in a
  separate secret store.
- The ingest WAL (`$OBSERVE_QUEUE_DIR`). Events acknowledged but not yet
  applied to Nucleus live there; a database-level backup does not include
  them. Stop the server gracefully (it flushes) before a final backup you
  plan to restore from.

## Encryption

Archives contain password hashes, API keys, integration and webhook secrets
and share tokens, so `observe backup` always encrypts: the whole archive is
wrapped in AES-256-GCM (chunked, 64 KiB per chunk, magic header `OBSBKv1`).
The key is, in order:

1. `OBSERVE_BACKUP_ENCRYPTION_KEY` — standard base64 of exactly 32 random
   bytes, or
2. derived from `OBSERVE_SECRET_KEY` with HKDF-SHA256 (info
   `observe-backup-v1`), so an instance that already has a master key needs
   no new secret.

With neither set, `observe backup` refuses (exit 1) and writes nothing. A
malformed `OBSERVE_BACKUP_ENCRYPTION_KEY` is also a hard error, never a
fallback.

```bash
export OBSERVE_BACKUP_ENCRYPTION_KEY="$(openssl rand -base64 32)"   # optional if OBSERVE_SECRET_KEY is set
observe backup > observe-$(date +%F).obsbk
```

Encryption happens inside `observe backup`, so its output is already
ciphertext and will not compress; compress nothing (or use a filesystem that
does).

Restore needs the **same** key: the same `OBSERVE_BACKUP_ENCRYPTION_KEY`, or,
for an archive taken under the derived key, the same `OBSERVE_SECRET_KEY`
(with `OBSERVE_BACKUP_ENCRYPTION_KEY` unset). Losing the key loses the backup.
Rotating `OBSERVE_SECRET_KEY` changes the derived key, so keep the old value
for archives taken before the rotation. Plaintext archives taken before
encryption became mandatory still restore: restore reads the header and only
decrypts when it finds `OBSBKv1`.

## Restore

```bash
zstdcat observe-2026-04-17.tar.zst | observe restore
# encrypted (every archive since encryption became mandatory):
OBSERVE_BACKUP_ENCRYPTION_KEY=... observe restore < observe-2026-04-17.obsbk
# or, for an archive taken under the derived key:
OBSERVE_SECRET_KEY=... observe restore < observe-2026-04-17.obsbk
```

Behaviour (`internal/backup/restore.go`):

1. The stream is spooled to a local temp file (bounded at 200 GiB), so make
   sure the temp directory has room.
2. A full validation pass runs before anything is written: manifest present
   and compatible, table names on the allowlist, every row structurally valid,
   exactly one trailing results record with no failed tables, row counts
   matching. A bad, truncated or partial archive changes nothing.
3. **The target must be empty.** Restore appends; if any backed-up table
   (or the KV source-map namespace, when the archive has KV data) already
   holds rows it refuses with `restore target is not empty - nothing was
   written`. There is no merge mode.
4. Rows are applied in batches per table. It is not one transaction: an
   infrastructure failure mid-apply can leave earlier batches and tables
   committed, and the command exits non-zero naming the table. Recover by
   discarding that database and starting the restore over on a fresh one.

Restore does not create tables. The schema must already exist, which today
means applying the migrations. `observe migrate` (added 2026-10-04) does
exactly that and nothing else: no site seeding, no bootstrap admin, no
listener. A restore into a database the SERVER has ever started against
is still refused — boot inserts the `default` site and the bootstrap
admin, and both tables are restore tables.

**A restored copy claims to be the original.** The archive carries the
`instance_id` and the service tokens, so the copy answers
`/.well-known/teploy.json` with the original's id and accepts the original's tokens.
That is right when the copy replaces the original. If it will run alongside it (a
drill, a staging clone), run this after `observe restore` and before starting the
server:

```bash
observe reidentify --yes
```

It gives the database a new `instance_id` and revokes every service token, then logs
both ids and the number revoked. It does not touch telemetry keys or share links,
which also came across in the archive and still work against the copy. If it fails
partway, run it again.

**Restart the server after a restore.** A running server keeps in-memory
indexes of the database it was started against: the API keys it accepts or
refuses without a lookup (reloaded every 30 seconds, plus a 30-second cache
of refused keys) and the tracked-link slugs behind `/l/` and `/t/`
(reloaded every minute). If the database under a running server is
replaced by a restored one, start the server again; otherwise wait at
least a minute before relying on it, during which a restored key can be
refused and a link the archive does not contain can still redirect.

## Restore drill (do this before you need it)

Run on a scratch host or a second Compose project, never the live database.

1. Create a fresh, empty Nucleus (new data directory or volume).
2. Point `OBSERVE_NUCLEUS_URL` at it, set the same `OBSERVE_SECRET_KEY`,
   `OBSERVE_JWT_SECRET` and `OBSERVE_SESSION_SALT` as production, leave
   `OBSERVE_ADMIN_PASSWORD` unset, and copy `audit.key` into the new
   `OBSERVE_DATA_DIR`.
3. Run `observe migrate` once so the schema exists, then `observe
   restore` with the encryption key; confirm exit status 0 and the log
   line `restore complete`. (Do NOT start the server first — its seeding
   writes rows the emptiness check refuses.)
4. Run `observe reidentify --yes`, since this copy runs alongside production. Start
   `observe`. Check `/healthz` is `ok`.
5. Log in with a production account; compare site list, a known issue, a
   known dashboard and a recent day of stats against production.
6. Open a source-mapped stack trace to confirm the KV source maps came back.
7. Check the audit log still verifies (the audit chain is keyed by
   `audit.key`; the manifest records the expected key id).
8. Record: archive size, backup duration, restore duration, and the gaps you
   hit. Repeat on a schedule and after every upgrade that adds migrations.
10. Destroy the scratch instance; it holds production data.
