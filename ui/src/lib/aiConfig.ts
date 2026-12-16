export interface AIConfig { provider: string; endpoint: string; model: string; has_key: boolean; api_key?: string }
export async function readAIConfig(response: Response): Promise<AIConfig> {
  const data = await response.json();
  if (!response.ok) throw new Error(data?.detail || data?.error || data?.title || `API ${response.status}`);
  if (!data || typeof data.provider !== "string" || typeof data.endpoint !== "string" || typeof data.model !== "string" || typeof data.has_key !== "boolean") throw new Error("Invalid AI configuration response");
  return data;
}

// A blank endpoint means the server's default, the same value the server
// compares against (internal/aiquery: withDefaults).
export const DEFAULT_AI_ENDPOINT = "https://api.openai.com/v1/chat/completions";

/** The origin a key is bound to: scheme, host and port, default ports folded in. */
export function endpointOrigin(endpoint: string): string {
  let raw = (endpoint ?? "").trim();
  if (raw === "") raw = DEFAULT_AI_ENDPOINT;
  try {
    const u = new URL(raw);
    // A trailing dot is the same name (the server strips it too).
    const host = u.hostname.toLowerCase().replace(/\.+$/, "");
    return `${u.protocol.toLowerCase()}//${host}:${u.port || (u.protocol === "https:" ? "443" : "80")}`;
  } catch {
    // Not parseable: compare the text itself so a malformed edit still counts as a change.
    return raw.toLowerCase();
  }
}

/**
 * True when moving the endpoint from `stored` to `submitted` would send the
 * stored API key somewhere else: another host, port, or scheme (a downgrade
 * to http included). The path is not part of it. Mirrors the server rule
 * (security audit 2026-12, O-4): the key is only ever sent to the origin it
 * was entered for.
 */
export function endpointMovesKey(stored: string, submitted: string): boolean {
  return endpointOrigin(stored) !== endpointOrigin(submitted);
}

/**
 * What the form still needs before it may save, or null when it is ready.
 * The server enforces the same rule and answers 400; this is the same answer
 * one keystroke earlier, so nobody types a model name, presses Save, and
 * loses the edit to an error. `stored` is the endpoint as last loaded, with
 * `hasKey` saying whether a key is stored for it.
 */
export function aiConfigSaveBlocker(stored: { endpoint: string; has_key: boolean }, draft: AIConfig): string | null {
  const typed = (draft.api_key ?? "").trim();
  if (typed !== "") return null;
  if (stored.has_key && endpointMovesKey(stored.endpoint, draft.endpoint)) {
    return "The endpoint moved to a different origin. Re-enter the API key to confirm it may be sent there.";
  }
  return null;
}
