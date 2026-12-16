// Settings API — sites, API keys, webhooks, users, share links.

import { get, post, del } from "./helpers.js";

const BASE = "/api/v1";
const PLATFORM = "/api/v1/platform";

export interface Site {
  site_id: string; name: string; domain: string; created_at: number;
  // Set when a service token provisioned the site.
  external_ref?: string; managed_by?: string;
}

export interface APIKey {
  key_id: string; site_id: string; key_prefix: string; created_at: string;
}

export interface APIKeyInfo {
  key_id: string; site_id: string; label: string; created_at: string; revoked: boolean;
  created_by?: string;
  // The server's capability list: ["browser"] for a key embedded in pages,
  // ["telemetry"] for a server key, ["publish"] for CI. Absent on very old rows.
  scopes?: string[];
}

// How a minted key may be used. Omitted scopes mean a server (telemetry)
// key on the server; the dashboard always names the kind it wants.
export interface CreateAPIKeyOptions {
  label?: string;
  scopes?: string[];
}

export interface Webhook {
  webhook_id: string; site_id: string; name: string;
  webhook_type: string; url: string; enabled: boolean; created_at: string;
}

export interface User {
  user_id: string; username: string; email: string; role: string; created_at: string;
}

// A service token. The secret itself is returned exactly once, by
// createServiceToken; nothing else ever carries it.
export interface ServiceToken {
  id: string; name: string; managed_by: string; scopes: string[];
  created_by: string; created_at: number; last_used_at: number;
  expires_at: number; expired?: boolean; revoked_at: number;
}

// An MCP access token. The secret itself is returned exactly once, by
// createMCPToken; nothing else ever carries it.
export interface MCPToken {
  id: string; name: string; role: string; scopes?: string[];
  created_at: number; last_used_at: number;
  expires_at: number; expired?: boolean; revoked_at: number;
}

export interface ShareLink {
  // Timestamps are epoch milliseconds on the wire, not ISO strings.
  id: string; token: string; site_id: string; created_at: number;
  expires_at: number; revoked_at?: number; last_used_at?: number;
  status: "active" | "expired" | "revoked";
  // token is raw only in the creation response; list/revoke responses mask it.
}

export const settingsApi = {
  // Sites
  sites: () => get<Site[]>(`${BASE}/sites`),
  createSite: (data: { name: string; domain?: string }) =>
    post<Site>(`${BASE}/sites`, data),
  deleteSite: (siteId: string) =>
    del(`${BASE}/sites/${siteId}`),
  createAPIKey: (siteId: string, opts: CreateAPIKeyOptions = {}) =>
    post<{ key: string }>(`${BASE}/sites/${siteId}/keys`, opts.scopes ? { label: opts.label, scopes: opts.scopes } : {}),
  listAPIKeys: (siteId: string) =>
    get<APIKeyInfo[]>(`${BASE}/sites/${siteId}/keys`),
  revokeAPIKey: (keyId: string) =>
    del(`${BASE}/keys/${keyId}`),

  // Share links
  shareLinks: (siteId: string) =>
    get<ShareLink[]>(`${BASE}/sites/${siteId}/share`),
  createShareLink: (siteId: string, ttlDays?: number) =>
    post<ShareLink>(`${BASE}/sites/${siteId}/share`, ttlDays ? { ttl_days: ttlDays } : {}),
  revokeShareLink: (siteId: string, id: string) =>
    del<ShareLink>(`${BASE}/sites/${encodeURIComponent(siteId)}/share/${encodeURIComponent(id)}`),

  // Webhooks
  webhooks: (siteId: string) =>
    get<Webhook[]>(`${PLATFORM}/webhooks?site_id=${siteId}`),
  createWebhook: (data: { site_id: string; name: string; webhook_type: string; url: string }) =>
    post<Webhook>(`${PLATFORM}/webhooks`, data),
  deleteWebhook: (webhookId: string) =>
    del(`${PLATFORM}/webhooks/${webhookId}`),

  // Users
  users: () => get<User[]>(`${PLATFORM}/users`),
  createUser: (data: { username: string; password: string; role?: string }) =>
    post<User>(`${PLATFORM}/users`, data),
  updateRole: (userId: string, role: string) =>
    post<{ ok: boolean }>(`${PLATFORM}/users/${userId}/role`, { role }),

  // Service tokens
  serviceTokens: () => get<ServiceToken[]>(`${BASE}/service-tokens`),
  createServiceToken: (data: { name: string; managed_by?: string; scopes: string[]; expires_at?: number }) =>
    post<{ token: string; record: ServiceToken }>(`${BASE}/service-tokens`, data),
  revokeServiceToken: (tokenId: string) =>
    del(`${BASE}/service-tokens/${tokenId}`),

  // MCP tokens
  mcpTokens: () => get<MCPToken[]>(`${BASE}/mcp/tokens`),
  createMCPToken: (data: { name: string; role: string; scopes?: string[]; expires_at?: number }) =>
    post<{ token: string; record: MCPToken }>(`${BASE}/mcp/tokens`, data),
  revokeMCPToken: (tokenId: string) =>
    del(`${BASE}/mcp/tokens/${tokenId}`),
};
