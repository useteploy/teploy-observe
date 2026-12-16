// API key capabilities, mirroring the server's closed scope set
// (internal/auth/apikeys.go). A key is one of three kinds:
//
//   browser  - the key embedded in public pages (the tracker snippet, the
//              browser SDK). Anyone can copy it, so the server lets it send
//              only what a browser sends: events, errors, single log entries
//              and replays, plus experiment exposures and conversions.
//   server   - "telemetry": every ingest route, including historical import,
//              infra reports, LLM records, log batches and OTLP. It must
//              stay on a backend; it is never the key in a snippet.
//   publish  - source-map upload only, for CI.
//
// The dashboard only ever mints browser and server keys here; publish keys
// are minted through the API.

export const BROWSER_SCOPE = "browser";
export const SERVER_SCOPE = "telemetry";
export const PUBLISH_SCOPE = "publish";

/** Scopes to request for each kind the dashboard can mint. */
export const KEY_SCOPES = {
  browser: [BROWSER_SCOPE],
  server: [SERVER_SCOPE],
} as const;

export type KeyKind = "browser" | "server" | "publish";

export function keyKind(scopes: readonly string[] | undefined | null): KeyKind {
  const list = scopes ?? [];
  // telemetry wins: a key that carries it is a server key whatever else it lists.
  if (list.includes(SERVER_SCOPE)) return "server";
  if (list.includes(BROWSER_SCOPE)) return "browser";
  return "publish";
}

export function keyKindLabel(scopes: readonly string[] | undefined | null): string {
  switch (keyKind(scopes)) {
    case "browser":
      return "Browser key";
    case "server":
      return "Server key";
    default:
      return "Source-map key";
  }
}

// What each kind may do, in the words an admin acts on.
export const KEY_KIND_NOTES: Readonly<Record<KeyKind, string>> = {
  browser:
    "Public by design. It can send page telemetry only: events, errors, single log entries and replays. " +
    "It cannot reach historical import, infra reports, LLM records, log batches or OTLP.",
  server:
    "Keep it on your backend and out of any page. It reaches every ingest route, including historical " +
    "import, infra reports, LLM records, log batches and OTLP.",
  publish: "Uploads source maps from CI. It cannot ingest telemetry.",
};

export function keyKindNote(scopes: readonly string[] | undefined | null): string {
  return KEY_KIND_NOTES[keyKind(scopes)];
}
