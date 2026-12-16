import { useState, useEffect, useRef } from "preact/hooks";
import { aiConfigSaveBlocker, readAIConfig } from "../lib/aiConfig.js";
import { KEY_SCOPES, keyKindLabel, keyKindNote } from "../lib/apiKeyScopes.js";
import { settingsApi } from "../api/settings.js";
import type { Site, Webhook, User, ShareLink, APIKeyInfo, MCPToken, ServiceToken } from "../api/settings.js";
import { parseServiceTokenLink, settingsTabFromLink } from "../lib/serviceTokenLink.js";
import { formatTokenExpiry, parseTokenExpiryInput, tokenStatus } from "../lib/tokenExpiry.js";
import { get } from "../api/helpers.js";
import StatusBadge from "../components/shared/StatusBadge.js";
import Modal from "../components/shared/Modal.js";
import ConfirmDialog from "../components/shared/ConfirmDialog.js";
import LoadError from "../components/shared/LoadError.js";
import {
  signalRows, formatDays, EXPORT_NOTES, DELETION_NOTES, IDENTITY_NOTES, UNPOLICED_SIGNALS,
} from "../lib/dataHandling.js";
import type { MetaPolicy } from "../lib/dataHandling.js";
import "../styles/settings.css";
import "../styles/meta.css";
import { useFilters } from "../hooks/useFilters.js";
import { copyToClipboard } from "../lib/clipboard.js";
import { storedTheme, setTheme } from "../lib/theme.js";
import type { Theme } from "../lib/theme.js";

export const config = { mode: "app" };

// Some endpoints send ISO strings and some send epoch milliseconds; passing a
// number through the ISO path renders the raw value instead of a date.
function formatDate(value: string | number): string {
  if (!value) return "--";
  try {
    const d = typeof value === "number" ? new Date(value) : new Date(value);
    if (Number.isNaN(d.getTime())) return String(value);
    return d.toLocaleDateString("en-US", {
      month: "short", day: "numeric", year: "numeric",
    });
  } catch { return String(value); }
}

// Share links and tracker snippets are pasted elsewhere, so they need an
// absolute URL. The dashboard's own origin is the instance's address.
function instanceOrigin(): string {
  return typeof window === "undefined" ? "" : window.location.origin;
}

function shareUrl(token: string): string {
  return `${instanceOrigin()}/share/${token}`;
}

// Browsers load the tracker from the public ingest host, which is not the
// dashboard origin when the dashboard is bound to a private address.
function trackerSnippet(base: string, siteId: string, apiKey: string): string {
  const origin = base || instanceOrigin();
  return `<script defer src="${origin}/t/observe.js"\n        data-site-id="${siteId}"\n        data-api-key="${apiKey}"></script>`;
}

function SettingsSkeleton() {
  return (
    <div class="settings-loading">
      {Array.from({ length: 3 }).map((_, i) => (
        <div class="settings-skeleton-row" key={i}>
          <div class="settings-skeleton-bar" style={{ width: "120px" }} />
          <div class="settings-skeleton-bar" style={{ flex: 1 }} />
          <div class="settings-skeleton-bar" style={{ width: "80px" }} />
        </div>
      ))}
    </div>
  );
}

// This keyed panel unmounts on close/site switch. Raw tokens are deliberately
// kept only here, until dismissal or navigation; list rows are display-only.
function ShareLinksPanel({ siteId }: { siteId: string }) {
  const [shareLinks, setShareLinks] = useState<ShareLink[]>([]);
  const [newShareLink, setNewShareLink] = useState<ShareLink | null>(null);
  const [shareTtlDays, setShareTtlDays] = useState(365);
  const [loading, setLoading] = useState(true);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const mounted = useRef(true);
  const pending = useRef(false);

  const loadShareLinks = async () => {
    if (pending.current) return;
    pending.current = true;
    setLoading(true);
    setError("");
    try {
      const links = await settingsApi.shareLinks(siteId);
      if (mounted.current) {
        setShareLinks(links || []);
        setNewShareLink(current => current && links?.some(link => link.id === current.id && link.status === "active") ? current : null);
      }
    } catch {
      if (mounted.current) setError("Could not load share links. Please retry.");
    } finally {
      pending.current = false;
      if (mounted.current) setLoading(false);
    }
  };

  useEffect(() => {
    mounted.current = true;
    void loadShareLinks();
    return () => { mounted.current = false; };
  }, [siteId]);

  const handleCreateShareLink = async () => {
    if (pending.current || newShareLink) return;
    pending.current = true;
    setBusy(true);
    setError("");
    try {
      const link = await settingsApi.createShareLink(siteId, shareTtlDays);
      if (!link?.id || link.site_id !== siteId || !/^[a-f0-9]{32}$/.test(link.token)) {
        throw new Error("Invalid share creation response");
      }
      if (!mounted.current) return;
      // Save the one-time response before any list refresh can mask it.
      setNewShareLink(link);
      setShareLinks(prev => [{ ...link, token: `${link.token.slice(0, 8)}…` }, ...prev]);
    } catch {
      if (mounted.current) setError("Could not confirm link creation. Check the list before retrying; a link may have been created.");
    } finally {
      pending.current = false;
      if (mounted.current) setBusy(false);
    }
  };

  const handleRevokeShareLink = async (id: string) => {
    if (pending.current) return;
    pending.current = true;
    setBusy(true);
    setError("");
    try {
      const link = await settingsApi.revokeShareLink(siteId, id);
      // Only the confirmed backend result can replace a visible row. Never
      // turn an empty/old endpoint response into a local success indication.
      if (!link || link.id !== id || link.site_id !== siteId || link.status !== "revoked" || !link.revoked_at) {
        throw new Error("Revocation was not confirmed");
      }
      if (!mounted.current) return;
      setShareLinks(prev => prev.map(current => current.id === id ? link : current));
      setNewShareLink(current => current?.id === id ? null : current);
    } catch {
      if (mounted.current) setError("Could not confirm revocation. The link may still work. Refresh the list or retry.");
    } finally {
      pending.current = false;
      if (mounted.current) setBusy(false);
    }
  };

  const expiryLabel = (link: ShareLink): string => {
    if (link.status === "revoked") return "revoked";
    if (!link.expires_at) return "no expiry";
    const days = Math.round((link.expires_at - Date.now()) / 86_400_000);
    if (link.status === "expired" || link.expires_at <= Date.now()) return "expired";
    return `expires ${formatDate(link.expires_at)} · ${days}d left`;
  };

  return (
    <div style={{ padding: "8px 16px 16px", borderBottom: "1px solid var(--obs-border-subtle)" }}>
      <div style={{ display: "flex", alignItems: "center", justifyContent: "space-between", marginBottom: "8px" }}>
        <span style={{ fontSize: "12px", fontWeight: 600 }}>Share Links ({shareLinks.length})</span>
        <div style={{ display: "flex", alignItems: "center", gap: "8px" }}>
          <select class="obs-input" style={{ width: "auto" }} value={String(shareTtlDays)}
            onChange={(e) => setShareTtlDays(Number((e.target as HTMLSelectElement).value))}
            aria-label="Share link lifetime" disabled={busy || loading}>
            <option value="30">30 days</option>
            <option value="90">90 days</option>
            <option value="365">1 year</option>
            <option value="3650">10 years</option>
          </select>
          <button class="obs-btn obs-btn--sm" onClick={handleCreateShareLink}
            disabled={busy || loading || !!newShareLink}>Create Link</button>
        </div>
      </div>
      {newShareLink && (
        <div class="settings-key-display" style={{ flexWrap: "wrap" }}>
          <div class="settings-key-note" style={{ width: "100%" }}>
            Save this link now. Its token is shown only once and disappears when you dismiss or leave this panel.
          </div>
          <code class="settings-key-value">{shareUrl(newShareLink.token)}</code>
          <span class="settings-row-date">{expiryLabel(newShareLink)}</span>
          <button class="obs-btn obs-btn--sm" onClick={() => copyToClipboard(shareUrl(newShareLink.token))}>Copy Link</button>
          <button class="obs-btn obs-btn--sm" onClick={() => copyToClipboard(newShareLink.token)}>Copy Token</button>
          <button class="obs-btn obs-btn--sm" onClick={() => setNewShareLink(null)}>Done</button>
        </div>
      )}
      {error && (
        <div role="alert">
          {error} <button class="obs-btn obs-btn--sm" disabled={busy || loading} onClick={loadShareLinks}>Refresh</button>
        </div>
      )}
      {loading ? <div>Loading share links...</div> : shareLinks.length === 0 ? (error ? null : <div>No share links</div>) : (
        shareLinks.map(link => (
          <div key={link.id} style={{ display: "flex", alignItems: "center", gap: "8px", padding: "4px 0", fontSize: "12px" }}>
            <code style={{ flex: 1 }}>{link.token}</code>
            <span class="settings-row-date">{expiryLabel(link)}</span>
            <button class="obs-btn obs-btn--sm obs-btn--danger"
              disabled={busy || link.status === "revoked"}
              onClick={() => handleRevokeShareLink(link.id)}>Revoke</button>
          </div>
        ))
      )}
      <div class="settings-key-note">Existing tokens are masked. Create a new link if you no longer have the original.</div>
    </div>
  );
}

// ─── Sites ───

function SitesSection() {
  const [sites, setSites] = useState<Site[]>([]);
  const [loading, setLoading] = useState(true);
  const [showCreate, setShowCreate] = useState(false);
  const [creating, setCreating] = useState(false);
  // A minted key is shown exactly once. kind is what it may be used for:
  // "browser" is the public key of the tracker snippet, "server" the
  // backend credential that reaches every ingest route.
  const [newKey, setNewKey] = useState<{ key: string; siteId: string; kind: "browser" | "server" } | null>(null);
  const [publicUrl, setPublicUrl] = useState("");
  const [formName, setFormName] = useState("");
  const [formDomain, setFormDomain] = useState("");
  const [deletingSiteId, setDeletingSiteId] = useState<string | null>(null);
  const [deleteLoading, setDeleteLoading] = useState(false);

  // Share links
  const [selectedSiteId, setSelectedSiteId] = useState<string | null>(null);

  const refresh = async () => {
    const data = await settingsApi.sites();
    setSites(data || []);
  };

  useEffect(() => {
    setLoading(true);
    refresh().finally(() => setLoading(false));
    fetch("/api/v1/config")
      .then((r) => (r.ok ? r.json() : null))
      .then((r) => setPublicUrl(typeof r?.public_url === "string" ? r.public_url : ""))
      .catch(() => {});
  }, []);

  const handleCreate = async () => {
    if (!formName.trim()) return;
    setCreating(true);
    try {
      await settingsApi.createSite({ name: formName.trim(), domain: formDomain.trim() || undefined });
      setShowCreate(false);
      setFormName(""); setFormDomain("");
      await refresh();
    } catch (err) { console.error("Failed to create site:", err); }
    finally { setCreating(false); }
  };

  const handleDeleteConfirm = async () => {
    if (!deletingSiteId) return;
    setDeleteLoading(true);
    try {
      await settingsApi.deleteSite(deletingSiteId);
      setSites(prev => prev.filter(s => s.site_id !== deletingSiteId));
      setDeletingSiteId(null);
    } catch (err) { console.error("Failed to delete site:", err); }
    finally { setDeleteLoading(false); }
  };

  // The tracker key is a BROWSER key on purpose: it is pasted into public
  // pages, so it can only send page telemetry. Backend ingest (OTLP, log
  // batches, historical import, infra reports, LLM records) takes the
  // separate server key, which must never ride in a snippet.
  const handleGenerateKey = async (siteId: string, kind: "browser" | "server") => {
    try {
      const result = await settingsApi.createAPIKey(siteId, {
        label: kind === "browser" ? "browser" : "server",
        scopes: [...KEY_SCOPES[kind]],
      });
      setNewKey({ key: result.key, siteId, kind });
    } catch (err) { console.error("Failed to generate API key:", err); }
  };

  const handleShowShareLinks = (siteId: string) => {
    setSelectedSiteId(current => current === siteId ? null : siteId);
  };

  return (
    <div class="settings-section">
      <div class="settings-section-header">
        <h2 class="settings-section-title">Sites</h2>
        <button class="obs-btn obs-btn--primary obs-btn--sm" onClick={() => setShowCreate(true)}>Add Site</button>
      </div>

      {loading ? <SettingsSkeleton /> : sites.length === 0 ? (
        <div class="obs-empty-state">No sites configured</div>
      ) : (
        <div class="settings-list">
          {sites.map(s => (
            <div key={s.site_id}>
              <div class="settings-row">
                <span class="settings-row-name">{s.name}</span>
                {/* The site id is what every integration needs, so show it
                    alongside the domain rather than only when there is none. */}
                <span class="settings-row-value">
                  {s.domain ? `${s.domain} · ` : ""}
                  <code style={{ fontSize: "11px" }}>{s.site_id}</code>
                  {s.managed_by ? ` · managed by ${s.managed_by}` : ""}
                </span>
                <button class="obs-btn obs-btn--sm" onClick={() => copyToClipboard(s.site_id)}>Copy ID</button>
                <button class="obs-btn obs-btn--sm" title="Public key for the tracker snippet: page telemetry only"
                  onClick={() => handleGenerateKey(s.site_id, "browser")}>Tracker Key</button>
                <button class="obs-btn obs-btn--sm" title="Backend credential: every ingest route. Keep it off public pages."
                  onClick={() => handleGenerateKey(s.site_id, "server")}>Server Key</button>
                <button class="obs-btn obs-btn--sm" onClick={() => handleShowShareLinks(s.site_id)}>Share</button>
                <button class="obs-btn obs-btn--sm obs-btn--danger" onClick={() => setDeletingSiteId(s.site_id)}>Delete</button>
                <span class="settings-row-date">{formatDate(s.created_at)}</span>
              </div>
              {selectedSiteId === s.site_id && (
                <ShareLinksPanel key={s.site_id} siteId={s.site_id} />
              )}
            </div>
          ))}
        </div>
      )}

      {newKey && (
        <>
          <div class="settings-key-display">
            <span class="settings-key-value">{newKey.key}</span>
            <button class="obs-btn obs-btn--sm" onClick={() => copyToClipboard(newKey.key)}>Copy</button>
          </div>
          <div class="settings-key-note">
            <strong>{keyKindLabel(KEY_SCOPES[newKey.kind])}</strong> — save this key now. It will not be shown again.
          </div>
          <div class="settings-key-note">{keyKindNote(KEY_SCOPES[newKey.kind])}</div>
          {newKey.kind === "browser" ? (
            /* A key on its own is not enough to install the tracker — it also
               needs the site id and the right attribute names. Ship the whole
               snippet so nobody has to reconstruct it. */
            <div class="settings-key-display" style={{ marginTop: "8px", alignItems: "flex-start" }}>
              <pre class="settings-key-value" style={{ whiteSpace: "pre-wrap", overflowWrap: "anywhere", margin: 0 }}>
                {trackerSnippet(publicUrl, newKey.siteId, newKey.key)}
              </pre>
              <button
                class="obs-btn obs-btn--sm"
                onClick={() => copyToClipboard(trackerSnippet(publicUrl, newKey.siteId, newKey.key))}
              >
                Copy Snippet
              </button>
            </div>
          ) : (
            <div class="settings-key-note">
              Send it as the <code>X-API-Key</code> header from your backend. Do not put it in a page or a snippet.
            </div>
          )}
          <div class="settings-key-note">
            Site ID <code>{newKey.siteId}</code> — required by every integration.
          </div>
        </>
      )}

      <Modal open={showCreate} onClose={() => setShowCreate(false)} title="Add Site">
        <div class="obs-form-group">
          <label class="obs-label">Name</label>
          <input class="obs-input" placeholder="My App" value={formName}
            onInput={(e) => setFormName((e.target as HTMLInputElement).value)} />
        </div>
        <div class="obs-form-group">
          <label class="obs-label">Domain (optional)</label>
          <input class="obs-input" placeholder="example.com" value={formDomain}
            onInput={(e) => setFormDomain((e.target as HTMLInputElement).value)} />
        </div>
        <div style={{ display: "flex", justifyContent: "flex-end", gap: "8px", marginTop: "8px" }}>
          <button class="obs-btn" onClick={() => setShowCreate(false)}>Cancel</button>
          <button class="obs-btn obs-btn--primary" onClick={handleCreate} disabled={creating || !formName.trim()}>
            {creating ? "Creating..." : "Create"}
          </button>
        </div>
      </Modal>

      <ConfirmDialog
        open={!!deletingSiteId}
        onClose={() => setDeletingSiteId(null)}
        onConfirm={handleDeleteConfirm}
        title="Delete Site"
        message="This removes the site record and revokes its API keys immediately. The events, sessions, replays and errors it captured are not deleted now — they remain until each signal's retention window expires (see Data Handling). This cannot be undone."
        loading={deleteLoading}
      />
    </div>
  );
}

// ─── Data Handling (O13 privacy + data-controls surface) ───

interface MetaSnapshot {
  retention?: MetaPolicy[];
  tables?: Array<{ table: string; rows: number }>;
}

interface ScheduledExportRow {
  export_id: string;
  name: string;
  cron: string;
  format: string;
  last_status: string;
  last_error: string;
  last_rows: number;
}

function DataHandlingSection() {
  // Retention comes from the live policy set via /api/v1/meta (admin-only);
  // exports status from the scheduled-exports list. Each block fails alone.
  const [policies, setPolicies] = useState<MetaPolicy[] | null>(null);
  const [policiesError, setPoliciesError] = useState<string | null>(null);
  const [exports, setExports] = useState<ScheduledExportRow[] | null>(null);
  const [exportsError, setExportsError] = useState<string | null>(null);
  const [reloadKey, setReloadKey] = useState(0);

  useEffect(() => {
    setPoliciesError(null);
    get<MetaSnapshot>("/api/v1/meta")
      .then((m) => { setPolicies(m?.retention ?? []); })
      .catch((err) => { setPoliciesError(err instanceof Error ? err.message : String(err)); });
    setExportsError(null);
    get<ScheduledExportRow[]>("/api/v1/exports/scheduled")
      .then((e) => { setExports(Array.isArray(e) ? e : []); })
      .catch((err) => { setExportsError(err instanceof Error ? err.message : String(err)); });
  }, [reloadKey]);

  const retry = () => setReloadKey((k) => k + 1);
  const rows = policies !== null ? signalRows(policies) : [];

  return (
    <div class="settings-section" data-testid="data-handling">
      <div class="settings-section-header">
        <h2 class="settings-section-title">Data Handling</h2>
      </div>
      <div class="settings-key-note" style={{ marginBottom: "16px" }}>
        What this instance does with the data it holds: how long each signal is
        kept, what export and deletion actually do, and where those mechanisms
        stop. Every row below reflects the running configuration — not an
        aspiration.
      </div>

      <section aria-label="Retention by signal" style={{ marginBottom: "24px" }}>
        <h3 style={{ fontSize: "13px", fontWeight: 600, margin: "0 0 8px" }}>Retention by signal</h3>
        {policiesError !== null ? (
          <LoadError what="retention policies" detail={policiesError} onRetry={retry} />
        ) : policies === null ? (
          <SettingsSkeleton />
        ) : (
          <div class="obs-scrollable">
            <table class="meta-table" style={{ width: "100%" }}>
              <thead>
                <tr>
                  <th scope="col" style={{ textAlign: "left" }}>Signal</th>
                  <th scope="col" style={{ textAlign: "left" }}>Kept for</th>
                  <th scope="col" style={{ textAlign: "left" }}>Deletion behavior</th>
                </tr>
              </thead>
              <tbody>
                {rows.map((r) => (
                  <tr key={r.signal}>
                    <td>{r.signal}</td>
                    <td style={{ fontVariantNumeric: "tabular-nums" }}>{formatDays(r.days)}</td>
                    <td style={{ color: "var(--obs-text-muted)" }}>{r.deletion}</td>
                  </tr>
                ))}
                {UNPOLICED_SIGNALS.map((u) => (
                  <tr key={u.signal}>
                    <td>{u.signal}</td>
                    <td>release-count / manual</td>
                    <td style={{ color: "var(--obs-text-muted)" }}>{u.note}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
        <p class="settings-key-note" style={{ marginTop: "8px" }}>
          Retention runs as a scheduled cleanup job; a policy of N days means data
          older than N days is deleted by that job, not that deletion is
          instantaneous at exactly N days.
        </p>
      </section>

      <section aria-label="Export status" style={{ marginBottom: "24px" }}>
        <h3 style={{ fontSize: "13px", fontWeight: 600, margin: "0 0 8px" }}>Export</h3>
        <ul style={{ margin: "0 0 12px", paddingLeft: "18px", fontSize: "13px", color: "var(--obs-text-secondary)" }}>
          {EXPORT_NOTES.map((n) => <li key={n.slice(0, 40)} style={{ marginBottom: "4px" }}>{n}</li>)}
        </ul>
        {exportsError !== null ? (
          <LoadError what="scheduled exports" detail={exportsError} onRetry={retry} />
        ) : exports === null ? (
          <SettingsSkeleton />
        ) : exports.length === 0 ? (
          <div class="obs-empty-state">No scheduled SQL exports configured.</div>
        ) : (
          <div class="obs-scrollable">
            <table class="meta-table" style={{ width: "100%" }}>
              <thead>
                <tr>
                  <th scope="col" style={{ textAlign: "left" }}>Name</th>
                  <th scope="col" style={{ textAlign: "left" }}>Schedule</th>
                  <th scope="col" style={{ textAlign: "left" }}>Last run</th>
                  <th scope="col" style={{ textAlign: "right" }}>Rows</th>
                </tr>
              </thead>
              <tbody>
                {exports.map((e) => (
                  <tr key={e.export_id}>
                    <td>{e.name}</td>
                    <td><code style={{ fontSize: "11px" }}>{e.cron}</code></td>
                    <td>
                      <StatusBadge
                        status={e.last_status === "success" ? "enabled" : e.last_status ? "error" : "disabled"}
                        size="sm"
                      />
                      <span style={{ marginLeft: "6px" }}>{e.last_status || "never run"}</span>
                      {e.last_error && (
                        <div style={{ color: "var(--obs-danger)", fontSize: "11px" }}>{e.last_error}</div>
                      )}
                    </td>
                    <td style={{ textAlign: "right", fontVariantNumeric: "tabular-nums" }}>{e.last_rows || ""}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>

      <section aria-label="Deletion" style={{ marginBottom: "24px" }}>
        <h3 style={{ fontSize: "13px", fontWeight: 600, margin: "0 0 8px" }}>Deletion</h3>
        <ul style={{ margin: 0, paddingLeft: "18px", fontSize: "13px", color: "var(--obs-text-secondary)" }}>
          {DELETION_NOTES.map((n) => <li key={n.slice(0, 40)} style={{ marginBottom: "4px" }}>{n}</li>)}
        </ul>
      </section>

      <section aria-label="Identity handling">
        <h3 style={{ fontSize: "13px", fontWeight: 600, margin: "0 0 8px" }}>Identity</h3>
        <ul style={{ margin: 0, paddingLeft: "18px", fontSize: "13px", color: "var(--obs-text-secondary)" }}>
          {IDENTITY_NOTES.map((n) => <li key={n.slice(0, 40)} style={{ marginBottom: "4px" }}>{n}</li>)}
        </ul>
      </section>
    </div>
  );
}

// ─── Webhooks ───

function WebhooksSection() {
  const { state: { siteId } } = useFilters();

  const [webhooks, setWebhooks] = useState<Webhook[]>([]);
  const [loading, setLoading] = useState(true);
  const [showCreate, setShowCreate] = useState(false);
  const [creating, setCreating] = useState(false);
  const [formName, setFormName] = useState("");
  const [formType, setFormType] = useState("http");
  const [formUrl, setFormUrl] = useState("");
  const [deletingWebhookId, setDeletingWebhookId] = useState<string | null>(null);
  const [deleteLoading, setDeleteLoading] = useState(false);

  const refresh = async () => {
    const data = await settingsApi.webhooks(siteId);
    setWebhooks(data || []);
  };

  useEffect(() => {
    setLoading(true);
    refresh().finally(() => setLoading(false));
  }, [siteId]);

  const handleCreate = async () => {
    if (!formName.trim() || !formUrl.trim()) return;
    setCreating(true);
    try {
      await settingsApi.createWebhook({ site_id: siteId, name: formName.trim(), webhook_type: formType, url: formUrl.trim() });
      setShowCreate(false);
      setFormName(""); setFormUrl(""); setFormType("http");
      await refresh();
    } catch (err) { console.error("Failed to create webhook:", err); }
    finally { setCreating(false); }
  };

  const handleDeleteConfirm = async () => {
    if (!deletingWebhookId) return;
    setDeleteLoading(true);
    try {
      await settingsApi.deleteWebhook(deletingWebhookId);
      setWebhooks(prev => prev.filter(w => w.webhook_id !== deletingWebhookId));
      setDeletingWebhookId(null);
    } catch (err) { console.error("Failed to delete webhook:", err); }
    finally { setDeleteLoading(false); }
  };

  return (
    <div class="settings-section">
      <div class="settings-section-header">
        <h2 class="settings-section-title">Webhooks</h2>
        <button class="obs-btn obs-btn--primary obs-btn--sm" onClick={() => setShowCreate(true)}>Add Webhook</button>
      </div>

      {loading ? <SettingsSkeleton /> : webhooks.length === 0 ? (
        <div class="obs-empty-state">No webhooks configured</div>
      ) : (
        <div class="settings-list">
          {webhooks.map(w => (
            <div key={w.webhook_id} class="settings-row">
              <StatusBadge status={w.enabled ? "enabled" : "disabled"} size="sm" />
              <span class="settings-row-name">{w.name}</span>
              <span class="settings-row-value">{w.url}</span>
              <span style={{ fontSize: "11px", color: "var(--obs-text-muted)" }}>{w.webhook_type}</span>
              <button class="obs-btn obs-btn--sm obs-btn--danger" onClick={() => setDeletingWebhookId(w.webhook_id)}>Delete</button>
            </div>
          ))}
        </div>
      )}

      <Modal open={showCreate} onClose={() => setShowCreate(false)} title="Add Webhook">
        <div class="obs-form-group">
          <label class="obs-label">Name</label>
          <input class="obs-input" placeholder="Slack Alerts" value={formName}
            onInput={(e) => setFormName((e.target as HTMLInputElement).value)} />
        </div>
        <div class="obs-form-group">
          <label class="obs-label">Type</label>
          <select class="obs-select" value={formType}
            onChange={(e) => setFormType((e.target as HTMLSelectElement).value)}>
            <option value="http">HTTP</option>
            <option value="slack">Slack</option>
          </select>
        </div>
        <div class="obs-form-group">
          <label class="obs-label">URL</label>
          <input class="obs-input" placeholder="https://hooks.slack.com/..." value={formUrl}
            onInput={(e) => setFormUrl((e.target as HTMLInputElement).value)} />
        </div>
        <div style={{ display: "flex", justifyContent: "flex-end", gap: "8px", marginTop: "8px" }}>
          <button class="obs-btn" onClick={() => setShowCreate(false)}>Cancel</button>
          <button class="obs-btn obs-btn--primary" onClick={handleCreate}
            disabled={creating || !formName.trim() || !formUrl.trim()}>
            {creating ? "Creating..." : "Create"}
          </button>
        </div>
      </Modal>

      <ConfirmDialog
        open={!!deletingWebhookId}
        onClose={() => setDeletingWebhookId(null)}
        onConfirm={handleDeleteConfirm}
        title="Delete Webhook"
        message="This webhook will stop receiving notifications. This cannot be undone."
        loading={deleteLoading}
      />
    </div>
  );
}

// ─── Users ───

function UsersSection() {
  const [users, setUsers] = useState<User[]>([]);
  const [loading, setLoading] = useState(true);
  const [showCreate, setShowCreate] = useState(false);
  const [creating, setCreating] = useState(false);
  const [formUsername, setFormUsername] = useState("");
  const [formPassword, setFormPassword] = useState("");
  const [formRole, setFormRole] = useState("viewer");

  const refresh = async () => {
    const data = await settingsApi.users();
    setUsers(data || []);
  };

  useEffect(() => {
    setLoading(true);
    refresh().finally(() => setLoading(false));
  }, []);

  const handleCreate = async () => {
    if (!formUsername.trim() || !formPassword.trim()) return;
    setCreating(true);
    try {
      await settingsApi.createUser({ username: formUsername.trim(), password: formPassword.trim(), role: formRole });
      setShowCreate(false);
      setFormUsername(""); setFormPassword(""); setFormRole("viewer");
      await refresh();
    } catch (err) { console.error("Failed to create user:", err); }
    finally { setCreating(false); }
  };

  const handleRoleChange = async (userId: string, newRole: string) => {
    try {
      await settingsApi.updateRole(userId, newRole);
      setUsers(prev => prev.map(u => u.user_id === userId ? { ...u, role: newRole } : u));
    } catch (err) { console.error("Failed to update role:", err); }
  };

  return (
    <div class="settings-section">
      <div class="settings-section-header">
        <h2 class="settings-section-title">Users</h2>
        <button class="obs-btn obs-btn--primary obs-btn--sm" onClick={() => setShowCreate(true)}>Add User</button>
      </div>

      {loading ? <SettingsSkeleton /> : users.length === 0 ? (
        <div class="obs-empty-state">No users found</div>
      ) : (
        <div class="settings-list">
          {users.map(u => (
            <div key={u.user_id} class="settings-row">
              <span class="settings-row-name">{u.username}</span>
              {u.email && <span class="settings-row-value">{u.email}</span>}
              <select class="obs-select" value={u.role} style={{ width: "100px", padding: "4px 8px", fontSize: "12px" }}
                onChange={(e) => handleRoleChange(u.user_id, (e.target as HTMLSelectElement).value)}>
                <option value="viewer">Viewer</option>
                <option value="editor">Editor</option>
                <option value="admin">Admin</option>
              </select>
              <span class="settings-row-date">{formatDate(u.created_at)}</span>
            </div>
          ))}
        </div>
      )}

      <Modal open={showCreate} onClose={() => setShowCreate(false)} title="Add User">
        <div class="obs-form-group">
          <label class="obs-label">Username</label>
          <input class="obs-input" placeholder="jane" value={formUsername}
            onInput={(e) => setFormUsername((e.target as HTMLInputElement).value)} />
        </div>
        <div class="obs-form-group">
          <label class="obs-label">Password</label>
          <input class="obs-input" type="password" placeholder="Password" value={formPassword}
            onInput={(e) => setFormPassword((e.target as HTMLInputElement).value)} />
        </div>
        <div class="obs-form-group">
          <label class="obs-label">Role</label>
          <select class="obs-select" value={formRole}
            onChange={(e) => setFormRole((e.target as HTMLSelectElement).value)}>
            <option value="viewer">Viewer</option>
            <option value="editor">Editor</option>
            <option value="admin">Admin</option>
          </select>
        </div>
        <div style={{ display: "flex", justifyContent: "flex-end", gap: "8px", marginTop: "8px" }}>
          <button class="obs-btn" onClick={() => setShowCreate(false)}>Cancel</button>
          <button class="obs-btn obs-btn--primary" onClick={handleCreate}
            disabled={creating || !formUsername.trim() || !formPassword.trim()}>
            {creating ? "Creating..." : "Create"}
          </button>
        </div>
      </Modal>
    </div>
  );
}

// ─── Password ───

// ─── API Keys ───

function APIKeysSection() {
  const { state: { siteId } } = useFilters();

  const [keys, setKeys] = useState<APIKeyInfo[]>([]);
  const [loading, setLoading] = useState(true);
  const [revokingId, setRevokingId] = useState<string | null>(null);
  const [revokeLoading, setRevokeLoading] = useState(false);

  useEffect(() => {
    setLoading(true);
    settingsApi.listAPIKeys(siteId)
      .then(d => setKeys(d || []))
      .catch(() => setKeys([]))
      .finally(() => setLoading(false));
  }, [siteId]);

  const handleRevoke = async () => {
    if (!revokingId) return;
    setRevokeLoading(true);
    try {
      await settingsApi.revokeAPIKey(revokingId);
      setKeys(prev => prev.map(k => k.key_id === revokingId ? { ...k, revoked: true } : k));
      setRevokingId(null);
    } catch (err) { console.error("Failed to revoke key:", err); }
    finally { setRevokeLoading(false); }
  };

  return (
    <div class="settings-section">
      <div class="settings-section-header">
        <h2 class="settings-section-title">API Keys</h2>
      </div>

      {loading ? <SettingsSkeleton /> : keys.length === 0 ? (
        <div class="obs-empty-state">No API keys. Generate one from the Sites section above.</div>
      ) : (
        <div class="settings-list">
          <div class="settings-key-note">
            A <strong>browser key</strong> is the public key of the tracker snippet: it sends page telemetry only.
            A <strong>server key</strong> reaches every ingest route — keep it on your backend. Keys made before
            this distinction existed are server keys; rotate any that sit in a page for a browser key.
          </div>
          {keys.map(k => (
            <div key={k.key_id} class="settings-row">
              <StatusBadge status={k.revoked ? "disabled" : "enabled"} size="sm" />
              <span class="settings-row-name">{k.label || "default"}</span>
              <span class="settings-row-value" style={{ fontFamily: "var(--obs-font-mono, 'SF Mono', monospace)", fontSize: "11px" }}>
                {k.key_id.slice(0, 8)}...{k.created_by ? ` · by ${k.created_by}` : ""}
              </span>
              {/* Which routes the key unlocks: a browser key is public, a
                  server key must stay on a backend. */}
              <span class="settings-key-note" style={{ margin: 0 }} title={keyKindNote(k.scopes)}>{keyKindLabel(k.scopes)}</span>
              <span class="settings-row-date">{k.created_at}</span>
              {!k.revoked && (
                <button class="obs-btn obs-btn--sm obs-btn--danger" onClick={() => setRevokingId(k.key_id)}>
                  Revoke
                </button>
              )}
            </div>
          ))}
        </div>
      )}

      <ConfirmDialog
        open={!!revokingId}
        onClose={() => setRevokingId(null)}
        onConfirm={handleRevoke}
        title="Revoke API Key"
        message="This key will immediately stop working. Any services using it will lose access."
        confirmLabel="Revoke"
        loading={revokeLoading}
      />
    </div>
  );
}

// ─── MCP ───

// Mirrors Dash's MCP settings panel: create, revoke, show the secret once.
// What is different is the boundary note — Observe holds personal data and Dash
// does not, so the panel has to say what a token can actually reach before
// somebody hands one to an agent.
const MCP_SCOPES: Array<{ value: string; hint: string }> = [
  { value: "incidents:ack", hint: "Acknowledge incidents via observe_incident_ack (separately granted write; never implied by viewer or editor)" },
  { value: "incidents:read", hint: "Limit reads to incidents only (hides SQL, live stats, and feature flag tools)" },
];

function MCPSection() {
  const [tokens, setTokens] = useState<MCPToken[]>([]);
  const [loading, setLoading] = useState(true);
  const [showCreate, setShowCreate] = useState(false);
  const [creating, setCreating] = useState(false);
  const [createError, setCreateError] = useState("");
  const [formName, setFormName] = useState("");
  const [formRole, setFormRole] = useState("viewer");
  const [formScopes, setFormScopes] = useState<string[]>([]);
  const [formExpiresAt, setFormExpiresAt] = useState("");
  const [newToken, setNewToken] = useState<string | null>(null);
  const [revokingId, setRevokingId] = useState<string | null>(null);
  const [revokeLoading, setRevokeLoading] = useState(false);

  const refresh = async () => {
    const data = await settingsApi.mcpTokens();
    setTokens(data || []);
  };

  useEffect(() => {
    setLoading(true);
    refresh().catch(() => setTokens([])).finally(() => setLoading(false));
  }, []);

  const toggleScope = (scope: string) => {
    setFormScopes(prev => prev.includes(scope) ? prev.filter(s => s !== scope) : [...prev, scope]);
  };

  const handleCreate = async () => {
    if (!formName.trim()) return;
    const parsed = parseTokenExpiryInput(formExpiresAt);
    if (parsed.error) {
      setCreateError(parsed.error);
      return;
    }
    setCreating(true);
    setCreateError("");
    try {
      const result = await settingsApi.createMCPToken({
        name: formName.trim(),
        role: formRole,
        scopes: formScopes.length > 0 ? formScopes : undefined,
        expires_at: parsed.expiresAt,
      });
      setNewToken(result.token);
      setShowCreate(false);
      setFormName("");
      setFormScopes([]);
      setFormExpiresAt("");
      await refresh();
    } catch (err) {
      setCreateError(err instanceof Error ? err.message : "Failed to create MCP token");
      console.error("Failed to create MCP token:", err);
    } finally { setCreating(false); }
  };

  const handleRevoke = async () => {
    if (!revokingId) return;
    setRevokeLoading(true);
    try {
      await settingsApi.revokeMCPToken(revokingId);
      setTokens(prev => prev.map(t => t.id === revokingId ? { ...t, revoked_at: Date.now() } : t));
      setRevokingId(null);
    } catch (err) { console.error("Failed to revoke MCP token:", err); }
    finally { setRevokeLoading(false); }
  };

  const endpoint = `${instanceOrigin()}/api/mcp`;

  return (
    <div class="settings-section">
      <div class="settings-section-header">
        <h2 class="settings-section-title">MCP Tokens</h2>
        <button class="obs-btn obs-btn--primary obs-btn--sm" onClick={() => setShowCreate(true)}>Create Token</button>
      </div>

      <div class="settings-key-note" style={{ marginBottom: "12px" }}>
        An MCP client authenticates to <code>{endpoint}</code> with one of these tokens as a bearer
        token. Tools reach analytics aggregates only: rollups, error issues, service metrics,
        incidents, flags and monitor configuration. Raw events, sessions, session replays, heatmaps,
        cohort membership and LLM prompts are not reachable through any token. Every call is recorded
        in the audit log against the token that made it. See docs/mcp.md.
      </div>

      {newToken && (
        <>
          <div class="settings-key-display">
            <span class="settings-key-value">{newToken}</span>
            <button class="obs-btn obs-btn--sm" onClick={() => copyToClipboard(newToken)}>Copy</button>
          </div>
          <div class="settings-key-note">Save this token now. It will not be shown again.</div>
        </>
      )}

      {loading ? <SettingsSkeleton /> : tokens.length === 0 ? (
        <div class="obs-empty-state">No MCP tokens</div>
      ) : (
        <div class="settings-list">
          {tokens.map(t => (
            <div key={t.id} class="settings-row">
              <StatusBadge status={tokenStatus(t)} size="sm" />
              <span class="settings-row-name">{t.name}</span>
              <span class="settings-row-value">
                {t.role}
                {t.scopes && t.scopes.length > 0 ? ` · ${t.scopes.join(", ")}` : ""}
                {" · "}
                <code style={{ fontSize: "11px" }}>{t.id}</code>
              </span>
              <span class="settings-row-date">{formatTokenExpiry(t, formatDate)}</span>
              <span class="settings-row-date">
                {t.last_used_at ? `last used ${formatDate(t.last_used_at)}` : "never used"}
              </span>
              <span class="settings-row-date">{formatDate(t.created_at)}</span>
              {!t.revoked_at && (
                <button class="obs-btn obs-btn--sm obs-btn--danger" onClick={() => setRevokingId(t.id)}>
                  Revoke
                </button>
              )}
            </div>
          ))}
        </div>
      )}

      <Modal open={showCreate} onClose={() => setShowCreate(false)} title="Create MCP Token">
        <div class="obs-form-group">
          <label class="obs-label">Name</label>
          <input class="obs-input" placeholder="claude-code" value={formName}
            onInput={(e) => setFormName((e.target as HTMLInputElement).value)} />
        </div>
        <div class="obs-form-group">
          <label class="obs-label">Role</label>
          <select class="obs-input" value={formRole}
            onChange={(e) => setFormRole((e.target as HTMLSelectElement).value)}>
            <option value="viewer">Viewer — read-only</option>
            <option value="editor">Editor — may also use mutating tools</option>
          </select>
          {/* Read-only is about mutation, not sensitivity. Saying so here stops
              anyone reading "editor" as "sees more data" — it does not. */}
          <div class="settings-key-note" style={{ marginTop: "6px" }}>
            The role governs mutation only. Neither role reaches personal data.
          </div>
        </div>
        <div class="obs-form-group">
          <label class="obs-label">Scopes (optional)</label>
          {MCP_SCOPES.map(s => (
            <label key={s.value} style={{ display: "flex", gap: "8px", alignItems: "baseline", marginBottom: "6px" }}>
              <input type="checkbox" checked={formScopes.includes(s.value)} onChange={() => toggleScope(s.value)} />
              <span><code style={{ fontSize: "11px" }}>{s.value}</code> {s.hint}</span>
            </label>
          ))}
        </div>
        <div class="obs-form-group">
          <label class="obs-label">Expires at (optional)</label>
          <input class="obs-input" type="datetime-local" value={formExpiresAt}
            onInput={(e) => setFormExpiresAt((e.target as HTMLInputElement).value)} />
          <div class="settings-key-note" style={{ marginTop: "6px" }}>
            Leave blank for a token that does not expire.
          </div>
        </div>
        {createError && <div class="settings-key-note">{createError}</div>}
        <div style={{ display: "flex", justifyContent: "flex-end", gap: "8px", marginTop: "8px" }}>
          <button class="obs-btn" onClick={() => setShowCreate(false)}>Cancel</button>
          <button class="obs-btn obs-btn--primary" onClick={handleCreate} disabled={creating || !formName.trim()}>
            {creating ? "Creating..." : "Create"}
          </button>
        </div>
      </Modal>

      <ConfirmDialog
        open={!!revokingId}
        onClose={() => setRevokingId(null)}
        onConfirm={handleRevoke}
        title="Revoke MCP Token"
        message="This token will immediately stop working. Any MCP client using it will lose access."
        confirmLabel="Revoke"
        loading={revokeLoading}
      />
    </div>
  );
}

// ─── Service tokens ───

const SERVICE_SCOPES: Array<{ value: string; hint: string }> = [
  { value: "sites:create", hint: "Create sites by external reference" },
  { value: "keys:mint", hint: "Mint telemetry keys for its own sites" },
  { value: "share:mint", hint: "Mint share links for its own sites; a share link reads that site's dashboard" },
  { value: "webhooks:write", hint: "Add and remove webhooks on its own sites. Warning: this sends alert titles, which can contain error text from your data, to any public URL the token names" },
  { value: "alerts:read", hint: "Read alert rules and history for its own sites" },
  { value: "incidents:read", hint: "Read active and historical incidents for its own sites" },
  { value: "incidents:ack", hint: "Acknowledge incidents on its own sites (separately granted write)" },
];

function ServiceTokensSection() {
  const [tokens, setTokens] = useState<ServiceToken[]>([]);
  const [loading, setLoading] = useState(true);
  const [showCreate, setShowCreate] = useState(false);
  const [creating, setCreating] = useState(false);
  const [createError, setCreateError] = useState("");
  const [formName, setFormName] = useState("");
  const [formManagedBy, setFormManagedBy] = useState("");
  const [formScopes, setFormScopes] = useState<string[]>([]);
  const [formExpiresAt, setFormExpiresAt] = useState("");
  const [newToken, setNewToken] = useState<string | null>(null);
  const [revokingId, setRevokingId] = useState<string | null>(null);
  const [revokeLoading, setRevokeLoading] = useState(false);

  const refresh = async () => {
    const data = await settingsApi.serviceTokens();
    setTokens(data || []);
  };

  useEffect(() => {
    setLoading(true);
    refresh().catch(() => setTokens([])).finally(() => setLoading(false));
    // A link from another product fills the form in. An admin still reviews it
    // and presses Create: nothing is created from a link.
    const prefill = parseServiceTokenLink(window.location.search, SERVICE_SCOPES.map(s => s.value));
    if (prefill) {
      setFormName(prefill.name);
      setFormScopes(prefill.scopes);
      setShowCreate(true);
    }
  }, []);

  const toggleScope = (scope: string) => {
    setFormScopes(prev => prev.includes(scope) ? prev.filter(s => s !== scope) : [...prev, scope]);
  };

  const handleCreate = async () => {
    if (!formName.trim() || formScopes.length === 0) return;
    const parsed = parseTokenExpiryInput(formExpiresAt);
    if (parsed.error) {
      setCreateError(parsed.error);
      return;
    }
    setCreating(true);
    setCreateError("");
    try {
      const result = await settingsApi.createServiceToken({
        name: formName.trim(),
        managed_by: formManagedBy.trim() || undefined,
        scopes: formScopes,
        expires_at: parsed.expiresAt,
      });
      setNewToken(result.token);
      setShowCreate(false);
      setFormName("");
      setFormManagedBy("");
      setFormScopes([]);
      setFormExpiresAt("");
      await refresh();
    } catch (err) {
      setCreateError(err instanceof Error ? err.message : "Creating the token failed");
    } finally { setCreating(false); }
  };

  const handleRevoke = async () => {
    if (!revokingId) return;
    setRevokeLoading(true);
    try {
      await settingsApi.revokeServiceToken(revokingId);
      setTokens(prev => prev.map(t => t.id === revokingId ? { ...t, revoked_at: Date.now() } : t));
      setRevokingId(null);
    } catch (err) { console.error("Failed to revoke service token:", err); }
    finally { setRevokeLoading(false); }
  };

  return (
    <div class="settings-section">
      <div class="settings-section-header">
        <h2 class="settings-section-title">Service Tokens</h2>
        <button class="obs-btn obs-btn--primary obs-btn--sm" onClick={() => setShowCreate(true)}>Create Token</button>
      </div>

      <div class="settings-key-note" style={{ marginBottom: "12px" }}>
        Lets another Teploy product provision this instance. A token acts only on sites created
        under its own manager name, and can never reach users, SQL, stored telemetry or site
        deletion. What it creates outlives it: revoking a token leaves its keys, share links and
        webhooks working. Writes and refusals are recorded in the audit log. See docs/service-tokens.md.
      </div>

      {newToken && (
        <>
          <div class="settings-key-display">
            <span class="settings-key-value">{newToken}</span>
            <button class="obs-btn obs-btn--sm" onClick={() => copyToClipboard(newToken)}>Copy</button>
          </div>
          <div class="settings-key-note">Save this token now. It will not be shown again.</div>
        </>
      )}

      {loading ? <SettingsSkeleton /> : tokens.length === 0 ? (
        <div class="obs-empty-state">No service tokens</div>
      ) : (
        <div class="settings-list">
          {tokens.map(t => (
            <div key={t.id} class="settings-row">
              <StatusBadge status={tokenStatus(t)} size="sm" />
              <span class="settings-row-name">{t.name}</span>
              <span class="settings-row-value">
                {t.scopes.join(", ")} · manages {t.managed_by} · <code style={{ fontSize: "11px" }}>{t.id}</code>
              </span>
              <span class="settings-row-date">{formatTokenExpiry(t, formatDate)}</span>
              <span class="settings-row-date">
                {t.last_used_at ? `last used ${formatDate(t.last_used_at)}` : "never used"}
              </span>
              <span class="settings-row-date">{formatDate(t.created_at)} by {t.created_by}</span>
              {!t.revoked_at && (
                <button class="obs-btn obs-btn--sm obs-btn--danger" onClick={() => setRevokingId(t.id)}>
                  Revoke
                </button>
              )}
            </div>
          ))}
        </div>
      )}

      <Modal open={showCreate} onClose={() => setShowCreate(false)} title="Create Service Token">
        <div class="obs-form-group">
          <label class="obs-label">Name</label>
          <input class="obs-input" placeholder="teploy-dash" value={formName}
            onInput={(e) => setFormName((e.target as HTMLInputElement).value)} />
        </div>
        <div class="obs-form-group">
          <label class="obs-label">Manager name (optional)</label>
          <input class="obs-input" placeholder="Defaults to the token name" value={formManagedBy}
            onInput={(e) => setFormManagedBy((e.target as HTMLInputElement).value)} />
          <div class="settings-key-note" style={{ marginTop: "6px" }}>
            Sites belong to this name, not to the token. A replacement token with the same manager
            name keeps access to them after this one is revoked.
          </div>
        </div>
        <div class="obs-form-group">
          <label class="obs-label">Scopes</label>
          {SERVICE_SCOPES.map(s => (
            <label key={s.value} style={{ display: "flex", gap: "8px", alignItems: "baseline", marginBottom: "6px" }}>
              <input type="checkbox" checked={formScopes.includes(s.value)} onChange={() => toggleScope(s.value)} />
              <span><code style={{ fontSize: "11px" }}>{s.value}</code> {s.hint}</span>
            </label>
          ))}
        </div>
        <div class="obs-form-group">
          <label class="obs-label">Expires at (optional)</label>
          <input class="obs-input" type="datetime-local" value={formExpiresAt}
            onInput={(e) => setFormExpiresAt((e.target as HTMLInputElement).value)} />
          <div class="settings-key-note" style={{ marginTop: "6px" }}>
            Leave blank for a token that does not expire.
          </div>
        </div>
        {createError && <div class="settings-key-note">{createError}</div>}
        <div style={{ display: "flex", justifyContent: "flex-end", gap: "8px", marginTop: "8px" }}>
          <button class="obs-btn" onClick={() => setShowCreate(false)}>Cancel</button>
          <button class="obs-btn obs-btn--primary" onClick={handleCreate}
            disabled={creating || !formName.trim() || formScopes.length === 0}>
            {creating ? "Creating..." : "Create"}
          </button>
        </div>
      </Modal>

      <ConfirmDialog
        open={!!revokingId}
        onClose={() => setRevokingId(null)}
        onConfirm={handleRevoke}
        title="Revoke Service Token"
        message="This token stops working immediately, but what it created does not. Telemetry keys, share links and webhooks it made keep working until you revoke each one. To find them, filter the Audit log by this token's id: each service.keys.mint, service.share.mint and service.webhooks.write row names the key, link or webhook. Revoke them under Settings: API Keys, a site's Share panel, and Webhooks."
        confirmLabel="Revoke"
        loading={revokeLoading}
      />
    </div>
  );
}

// ─── Appearance ───

// The theme switch used to be a button at the bottom of the sidebar, where it
// was unreachable below 480px (the sidebar collapses to zero width there) and
// icon-only up to 768px. Settings is the one surface every screen size gets.
const THEME_OPTIONS: Array<{ value: Theme; label: string; icon: string; hint: string }> = [
  {
    value: "dark",
    label: "Dark",
    icon: "M9.37 5.51A7.35 7.35 0 0 0 9.1 7.5c0 4.08 3.32 7.4 7.4 7.4.68 0 1.35-.09 1.99-.27A7.014 7.014 0 0 1 12 19c-3.86 0-7-3.14-7-7 0-2.93 1.81-5.45 4.37-6.49zM12 3a9 9 0 1 0 9 9c0-.46-.04-.92-.1-1.36a5.389 5.389 0 0 1-4.4 2.26 5.403 5.403 0 0 1-3.14-9.8c-.44-.06-.9-.1-1.36-.1z",
    hint: "Default",
  },
  {
    value: "light",
    label: "Light",
    icon: "M12 7c-2.76 0-5 2.24-5 5s2.24 5 5 5 5-2.24 5-5-2.24-5-5-5zM2 13h2c.55 0 1-.45 1-1s-.45-1-1-1H2c-.55 0-1 .45-1 1s.45 1 1 1zm18 0h2c.55 0 1-.45 1-1s-.45-1-1-1h-2c-.55 0-1 .45-1 1s.45 1 1 1zM11 2v2c0 .55.45 1 1 1s1-.45 1-1V2c0-.55-.45-1-1-1s-1 .45-1 1zm0 18v2c0 .55.45 1 1 1s1-.45 1-1v-2c0-.55-.45-1-1-1s-1 .45-1 1zM5.99 4.58c-.39-.39-1.03-.39-1.41 0-.39.39-.39 1.03 0 1.41l1.06 1.06c.39.39 1.03.39 1.41 0s.39-1.03 0-1.41L5.99 4.58zm12.37 12.37c-.39-.39-1.03-.39-1.41 0-.39.39-.39 1.03 0 1.41l1.06 1.06c.39.39 1.03.39 1.41 0 .39-.39.39-1.03 0-1.41l-1.06-1.06zm1.06-10.96c.39-.39.39-1.03 0-1.41-.39-.39-1.03-.39-1.41 0l-1.06 1.06c-.39.39-.39 1.03 0 1.41s1.03.39 1.41 0l1.06-1.06zM7.05 18.36c.39-.39.39-1.03 0-1.41-.39-.39-1.03-.39-1.41 0l-1.06 1.06c-.39.39-.39 1.03 0 1.41s1.03.39 1.41 0l1.06-1.06z",
    hint: "",
  },
];

function AppearanceSection() {
  const [theme, setThemeState] = useState<Theme>(() => storedTheme());

  const choose = (next: Theme) => {
    // Persist and flip <html> data-theme immediately — the change is live,
    // including this page, because everything reads the same CSS variables.
    setTheme(next);
    setThemeState(next);
  };

  return (
    <div class="settings-section">
      <div class="settings-section-header">
        <h2 class="settings-section-title">Appearance</h2>
      </div>
      <div class="settings-key-note" style={{ marginBottom: "16px" }}>
        Applies immediately and is remembered per browser — it carries across
        reloads, tabs and the login page.
      </div>
      <div role="group" aria-label="Color theme" style={{ display: "flex", gap: "8px", flexWrap: "wrap" }}>
        {THEME_OPTIONS.map((opt) => (
          <button
            key={opt.value}
            class={`obs-btn ${theme === opt.value ? "obs-btn--primary" : ""}`}
            aria-pressed={theme === opt.value}
            onClick={() => choose(opt.value)}
            style={{ display: "inline-flex", alignItems: "center", gap: "8px" }}
          >
            <svg width="16" height="16" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
              <path d={opt.icon} />
            </svg>
            {opt.label}
            {opt.hint && <span style={{ fontSize: "11px", opacity: 0.7 }}>{opt.hint}</span>}
          </button>
        ))}
      </div>
    </div>
  );
}

function PasswordSection() {
  const [currentPw, setCurrentPw] = useState("");
  const [newPw, setNewPw] = useState("");
  const [confirmPw, setConfirmPw] = useState("");
  const [saving, setSaving] = useState(false);
  const [message, setMessage] = useState<{ type: "ok" | "error"; text: string } | null>(null);

  const handleChange = async () => {
    if (!currentPw || !newPw) return;
    if (newPw !== confirmPw) {
      setMessage({ type: "error", text: "New passwords do not match" });
      return;
    }
    if (newPw.length < 8) {
      setMessage({ type: "error", text: "New password must be at least 8 characters" });
      return;
    }
    setSaving(true);
    setMessage(null);
    try {
      const token = localStorage.getItem("obs_token");
      const res = await fetch("/api/v1/auth/password", {
        method: "POST",
        headers: { "Content-Type": "application/json", ...(token ? { Authorization: `Bearer ${token}` } : {}) },
        body: JSON.stringify({ current_password: currentPw, new_password: newPw }),
      });
      if (!res.ok) {
        const data = await res.json().catch(() => null);
        throw new Error(data?.error || `Error ${res.status}`);
      }
      setCurrentPw(""); setNewPw(""); setConfirmPw("");
      setMessage({ type: "ok", text: "Password changed successfully" });
    } catch (err: any) {
      setMessage({ type: "error", text: err.message || "Failed to change password" });
    } finally { setSaving(false); }
  };

  return (
    <div class="settings-section">
      <div class="settings-section-header">
        <h2 class="settings-section-title">Change Password</h2>
      </div>
      <div style={{ maxWidth: "400px" }}>
        <div class="obs-form-group">
          <label class="obs-label">Current Password</label>
          <input class="obs-input" type="password" value={currentPw}
            onInput={(e) => setCurrentPw((e.target as HTMLInputElement).value)} />
        </div>
        <div class="obs-form-group">
          <label class="obs-label">New Password</label>
          <input class="obs-input" type="password" value={newPw}
            onInput={(e) => setNewPw((e.target as HTMLInputElement).value)} />
        </div>
        <div class="obs-form-group">
          <label class="obs-label">Confirm New Password</label>
          <input class="obs-input" type="password" value={confirmPw}
            onInput={(e) => setConfirmPw((e.target as HTMLInputElement).value)} />
        </div>
        {message && (
          <div style={{ fontSize: "12px", marginBottom: "12px", color: message.type === "ok" ? "var(--obs-success)" : "var(--obs-danger)" }}>
            {message.text}
          </div>
        )}
        <button class="obs-btn obs-btn--primary" onClick={handleChange}
          disabled={saving || !currentPw || !newPw || !confirmPw}>
          {saving ? "Saving..." : "Change Password"}
        </button>
      </div>
    </div>
  );
}

// ─── Main ───

function AISection() {
  const [cfg, setCfg] = useState<{ provider: string; endpoint: string; model: string; has_key: boolean; api_key?: string } | null>(null);
  // The endpoint as last loaded from the server: what the stored key is
  // bound to. A save that moves it needs the key typed again (the server
  // enforces this; the form says so before the request).
  const [stored, setStored] = useState<{ endpoint: string; has_key: boolean }>({ endpoint: "", has_key: false });
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [message, setMessage] = useState<string | null>(null);

  const mounted = useRef(true);
  const pending = useRef(false);
  useEffect(() => {
    mounted.current = true;
    fetch("/api/v1/ai/config", { headers: { Authorization: "Bearer " + localStorage.getItem("obs_token") } })
      .then(readAIConfig).then(data => {
        if (!mounted.current) return;
        setCfg(data);
        setStored({ endpoint: data.endpoint, has_key: data.has_key });
      })
      .catch(e => { if (mounted.current) setMessage("Error: " + e.message); })
      .finally(() => { if (mounted.current) setLoading(false); });
    return () => { mounted.current = false; };
  }, []);

  const save = async () => {
    if (!cfg || pending.current) return;
    const blocker = aiConfigSaveBlocker(stored, cfg);
    if (blocker) { setMessage(blocker); return; }
    pending.current = true;
    setSaving(true);
    setMessage(null);
    try {
      const r = await fetch("/api/v1/ai/config", {
        method: "PUT",
        headers: { "Content-Type": "application/json", Authorization: "Bearer " + localStorage.getItem("obs_token") },
        body: JSON.stringify(cfg),
      });
      const data = await readAIConfig(r);
      if (!mounted.current) return;
      setCfg(data);
      setStored({ endpoint: data.endpoint, has_key: data.has_key });
      setMessage("Saved");
    } catch (e: any) {
      if (mounted.current) setMessage("Error: " + (e.message || "save failed"));
    } finally {
      pending.current = false;
      if (mounted.current) setSaving(false);
    }
  };

  if (loading) return <SettingsSkeleton />;
  const blocker = cfg ? aiConfigSaveBlocker(stored, cfg) : null;
  return (
    <div class="settings-section">
      <h2>AI query assistant</h2>
      <p style={{ color: "var(--obs-text-muted)", fontSize: "13px" }}>
        Provide an OpenAI-compatible endpoint and API key. Observe sends only the
        schema and your question — no stored data leaves the instance.
      </p>
      <p class="settings-key-note">
        The endpoint must be a public address. An LLM on a private network (a local Ollama, an
        in-network gateway) needs its address allowlisted by the operator in{" "}
        <code>OBSERVE_AI_ENDPOINT_ALLOW_CIDRS</code>.
      </p>
      <div class="obs-label-grid" style={{ gap: "12px 16px", maxWidth: "640px" }}>
        <label>Provider</label>
        <input class="obs-input" disabled={saving || !cfg} value={cfg?.provider || ""} onInput={(e) => setCfg({ ...cfg!, provider: (e.target as HTMLInputElement).value })} placeholder="openai / anthropic / ollama" />
        <label>Endpoint</label>
        <input class="obs-input" disabled={saving || !cfg} value={cfg?.endpoint || ""} onInput={(e) => setCfg({ ...cfg!, endpoint: (e.target as HTMLInputElement).value })} placeholder="https://api.openai.com/v1/chat/completions" />
        <label>Model</label>
        <input class="obs-input" disabled={saving || !cfg} value={cfg?.model || ""} onInput={(e) => setCfg({ ...cfg!, model: (e.target as HTMLInputElement).value })} placeholder="gpt-4o-mini" />
        <label>API Key</label>
        <div>
          <input class="obs-input" disabled={saving || !cfg} type="password"
            value={cfg?.api_key || ""}
            onInput={(e) => setCfg({ ...cfg!, api_key: (e.target as HTMLInputElement).value })}
            placeholder={cfg?.has_key ? "(stored) leave blank to keep" : "sk-..."} />
          {blocker && <div class="settings-key-note" style={{ color: "var(--obs-warning, #f59e0b)" }}>{blocker}</div>}
        </div>
      </div>
      <div style={{ marginTop: "16px", display: "flex", gap: "12px", alignItems: "center" }}>
        <button class="obs-btn obs-btn--primary" onClick={save} disabled={saving || !cfg}>
          {saving ? "Saving..." : "Save"}
        </button>
        {message && <span style={{ color: message.startsWith("Error") ? "var(--obs-danger)" : "var(--obs-text-muted)" }}>{message}</span>}
      </div>
    </div>
  );
}

interface ScheduledExport {
  export_id: string;
  name: string;
  sql: string;
  format: string;
  cron: string;
  destination_type: string;
  destination_cfg: string;
  enabled: string;
  last_run_at: number;
  last_status: string;
  last_error: string;
  last_rows: number;
}

function ExportsSection() {
  const [exports, setExports] = useState<ScheduledExport[]>([]);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState("");
  const [showCreate, setShowCreate] = useState(false);
  const [form, setForm] = useState({
    name: "", sql: "", cron: "@daily", format: "ndjson",
    endpoint: "", region: "us-east-1", bucket: "", prefix: "observe/", access_key_id: "", secret_access_key: "",
  });

  const load = async () => {
    setLoading(true);
    setLoadError("");
    try {
      const r = await fetch("/api/v1/exports/scheduled", { headers: { Authorization: "Bearer " + localStorage.getItem("obs_token") } });
      if (!r.ok) {
        const body = await r.text();
        let msg = `Server error ${r.status}`;
        try { msg = JSON.parse(body).error ?? msg; } catch { /* non-JSON */ }
        setLoadError(msg);
        return;
      }
      const data = await r.json();
      setExports(Array.isArray(data) ? data : []);
    } catch (e) {
      setLoadError(String(e));
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => { load(); }, []);

  const create = async () => {
    const body = {
      name: form.name, sql: form.sql, cron: form.cron, format: form.format,
      destination_type: "s3",
      destination: {
        endpoint: form.endpoint, region: form.region, bucket: form.bucket, prefix: form.prefix,
        access_key_id: form.access_key_id, secret_access_key: form.secret_access_key,
        force_path_style: !!form.endpoint,
      },
    };
    const r = await fetch("/api/v1/exports/scheduled", {
      method: "POST",
      headers: { "Content-Type": "application/json", Authorization: "Bearer " + localStorage.getItem("obs_token") },
      body: JSON.stringify(body),
    });
    if (r.ok) {
      setShowCreate(false);
      setForm({ ...form, name: "", sql: "" });
      load();
    } else {
      alert("Create failed: " + await r.text());
    }
  };

  const runNow = async (id: string) => {
    await fetch(`/api/v1/exports/scheduled/${id}/run`, {
      method: "POST",
      headers: { Authorization: "Bearer " + localStorage.getItem("obs_token") },
    });
    load();
  };

  const remove = async (id: string) => {
    if (!confirm("Delete this export?")) return;
    await fetch(`/api/v1/exports/scheduled/${id}`, {
      method: "DELETE",
      headers: { Authorization: "Bearer " + localStorage.getItem("obs_token") },
    });
    load();
  };

  if (loading) return <SettingsSkeleton />;
  if (loadError) return (
    <div class="settings-section">
      <h2>Scheduled SQL exports</h2>
      <div class="obs-empty-state" style={{ color: "var(--obs-danger, #e54)" }}>
        Failed to load exports: {loadError}
      </div>
      <button class="obs-btn" onClick={load} style={{ marginTop: "8px" }}>Retry</button>
    </div>
  );
  return (
    <div class="settings-section">
      <div style={{ display: "flex", justifyContent: "space-between", alignItems: "center" }}>
        <h2>Scheduled SQL exports</h2>
        <button class="obs-btn obs-btn--primary" onClick={() => setShowCreate(true)}>New export</button>
      </div>
      <p style={{ color: "var(--obs-text-muted)", fontSize: "13px" }}>
        Run a SELECT on a schedule, upload the result to S3 / R2 / any
        S3-compatible target as NDJSON or CSV. Destinations must be public
        addresses; storage on a private network (a LAN MinIO) is allowlisted by
        the operator in <code>OBSERVE_EXPORT_ALLOW_CIDRS</code>.
      </p>
      {exports.length === 0 && (
        <div class="obs-empty-state">No scheduled exports yet.</div>
      )}
      {exports.map(e => (
        <div key={e.export_id} style={{ border: "1px solid var(--obs-border)", borderRadius: "6px", padding: "12px", marginBottom: "8px" }}>
          <div style={{ display: "flex", justifyContent: "space-between", alignItems: "center" }}>
            <strong>{e.name}</strong>
            <div style={{ display: "flex", gap: "8px" }}>
              <button class="obs-btn" onClick={() => runNow(e.export_id)}>Run now</button>
              <button class="obs-btn" onClick={() => remove(e.export_id)}>Delete</button>
            </div>
          </div>
          <div style={{ fontSize: "12px", fontFamily: "ui-monospace, monospace", color: "var(--obs-text-muted)", marginTop: "4px" }}>{e.sql}</div>
          <div style={{ fontSize: "12px", marginTop: "6px" }}>
            cron: {e.cron} &middot; format: {e.format} &middot;
            last: {e.last_status || "never"} {e.last_rows ? `(${e.last_rows} rows)` : ""}
            {e.last_error && <span style={{ color: "var(--obs-danger)" }}> — {e.last_error}</span>}
          </div>
        </div>
      ))}

      {showCreate && (
        <Modal open onClose={() => setShowCreate(false)} title="New scheduled export">
          <div class="obs-label-grid">
            <label>Name</label>
            <input class="obs-input" value={form.name} onInput={(e) => setForm({ ...form, name: (e.target as HTMLInputElement).value })} />
            <label>Cron</label>
            <select class="obs-input" value={form.cron} onChange={(e) => setForm({ ...form, cron: (e.target as HTMLSelectElement).value })}>
              <option value="@hourly">Hourly</option>
              <option value="@daily">Daily</option>
              <option value="@weekly">Weekly</option>
              <option value="*/15 * * * *">Every 15 min</option>
            </select>
            <label>Format</label>
            <select class="obs-input" value={form.format} onChange={(e) => setForm({ ...form, format: (e.target as HTMLSelectElement).value })}>
              <option value="ndjson">NDJSON</option>
              <option value="csv">CSV</option>
            </select>
            <label>SQL</label>
            <textarea class="obs-input" rows={4} value={form.sql} onInput={(e) => setForm({ ...form, sql: (e.target as HTMLTextAreaElement).value })} placeholder="SELECT ... FROM events ..." />
            <label>Endpoint</label>
            <input class="obs-input" value={form.endpoint} onInput={(e) => setForm({ ...form, endpoint: (e.target as HTMLInputElement).value })} placeholder="(blank for AWS) or https://<account>.r2.cloudflarestorage.com" />
            <label>Region</label>
            <input class="obs-input" value={form.region} onInput={(e) => setForm({ ...form, region: (e.target as HTMLInputElement).value })} />
            <label>Bucket</label>
            <input class="obs-input" value={form.bucket} onInput={(e) => setForm({ ...form, bucket: (e.target as HTMLInputElement).value })} />
            <label>Prefix</label>
            <input class="obs-input" value={form.prefix} onInput={(e) => setForm({ ...form, prefix: (e.target as HTMLInputElement).value })} />
            <label>Access Key</label>
            <input class="obs-input" value={form.access_key_id} onInput={(e) => setForm({ ...form, access_key_id: (e.target as HTMLInputElement).value })} />
            <label>Secret</label>
            <input class="obs-input" type="password" value={form.secret_access_key} onInput={(e) => setForm({ ...form, secret_access_key: (e.target as HTMLInputElement).value })} />
          </div>
          <div style={{ marginTop: "16px", display: "flex", gap: "12px", justifyContent: "flex-end" }}>
            <button class="obs-btn" onClick={() => setShowCreate(false)}>Cancel</button>
            <button class="obs-btn obs-btn--primary" onClick={create} disabled={!form.name || !form.sql || !form.bucket}>Create</button>
          </div>
        </Modal>
      )}
    </div>
  );
}

export default function SettingsPage() {
  const [tab, setTab] = useState("sites");

  const tabs = [
    { key: "sites", label: "Sites" },
    { key: "data", label: "Data Handling" },
    { key: "webhooks", label: "Webhooks" },
    { key: "users", label: "Users" },
    { key: "keys", label: "API Keys" },
    { key: "mcp", label: "MCP" },
    { key: "service-tokens", label: "Service Tokens" },
    { key: "appearance", label: "Appearance" },
    { key: "password", label: "Password" },
    { key: "ai", label: "AI" },
    { key: "exports", label: "Exports" },
  ];

  useEffect(() => {
    const linked = settingsTabFromLink(window.location.search, tabs.map(t => t.key));
    if (linked) setTab(linked);
  }, []);

  return (
    <div>
      <div class="obs-page-header">
        <h1 class="obs-page-title">Settings</h1>
      </div>

      <div class="obs-tabs-bar" style={{ marginBottom: "20px" }} role="tablist" aria-label="Settings sections">
        {tabs.map(t => (
          <button key={t.key}
            class={`obs-tab ${tab === t.key ? "obs-tab--active" : ""}`}
            role="tab"
            aria-selected={tab === t.key}
            onClick={() => setTab(t.key)}>
            {t.label}
          </button>
        ))}
      </div>

      {tab === "sites" && <SitesSection />}
      {tab === "data" && <DataHandlingSection />}
      {tab === "webhooks" && <WebhooksSection />}
      {tab === "users" && <UsersSection />}
      {tab === "keys" && <APIKeysSection />}
      {tab === "mcp" && <MCPSection />}
      {tab === "service-tokens" && <ServiceTokensSection />}
      {tab === "appearance" && <AppearanceSection />}
      {tab === "password" && <PasswordSection />}
      {tab === "ai" && <AISection />}
      {tab === "exports" && <ExportsSection />}
    </div>
  );
}
