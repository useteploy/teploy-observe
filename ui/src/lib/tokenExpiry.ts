// Token expiry presentation and mint-form parsing shared between MCP tokens
// and service tokens in Settings.

export type TokenStatus = "enabled" | "expired" | "revoked";

export interface TokenExpiryFields {
  expires_at?: number;
  expired?: boolean;
  revoked_at?: number;
}

export function isTokenExpired(t: TokenExpiryFields, now = Date.now()): boolean {
  if (t.expired) return true;
  return typeof t.expires_at === "number" && t.expires_at > 0 && now >= t.expires_at;
}

export function tokenStatus(t: TokenExpiryFields, now = Date.now()): TokenStatus {
  if (t.revoked_at && t.revoked_at > 0) return "revoked";
  if (isTokenExpired(t, now)) return "expired";
  return "enabled";
}

export function formatTokenExpiry(
  t: TokenExpiryFields,
  formatDate: (ts: number) => string,
  now = Date.now(),
): string {
  if (!t.expires_at || t.expires_at <= 0) return "no expiry";
  const label = formatDate(t.expires_at);
  return isTokenExpired(t, now) ? `expired ${label}` : `expires ${label}`;
}

export function parseTokenExpiryInput(
  raw: string,
  now = Date.now(),
): { expiresAt?: number; error?: string } {
  const trimmed = raw.trim();
  if (!trimmed) return {};
  const ms = Date.parse(trimmed);
  if (!Number.isFinite(ms)) {
    return { error: "Expiry must be a valid date and time" };
  }
  if (ms <= now) {
    return { error: "Expiry must be in the future" };
  }
  return { expiresAt: ms };
}
