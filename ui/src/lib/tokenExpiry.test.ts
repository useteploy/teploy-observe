import { test } from "node:test";
import assert from "node:assert/strict";
import { formatTokenExpiry, isTokenExpired, parseTokenExpiryInput, tokenStatus } from "./tokenExpiry.ts";

const NOW = Date.UTC(2026, 10, 30, 12, 0, 0);
const fmt = (ms: number) => new Date(ms).toISOString().slice(0, 10);

test("tokens without expiry are active and labeled no expiry", () => {
  const tok = { expires_at: 0, revoked_at: 0 };
  assert.equal(isTokenExpired(tok, NOW), false);
  assert.equal(tokenStatus(tok, NOW), "enabled");
  assert.equal(formatTokenExpiry(tok, fmt, NOW), "no expiry");
});

test("future expiry is active and formats expires date", () => {
  const future = NOW + 24 * 3600 * 1000;
  const tok = { expires_at: future, expired: false, revoked_at: 0 };
  assert.equal(isTokenExpired(tok, NOW), false);
  assert.equal(tokenStatus(tok, NOW), "enabled");
  assert.equal(formatTokenExpiry(tok, fmt, NOW), `expires ${fmt(future)}`);
});

test("past expiry or server expired flag reports expired status and label", () => {
  const past = NOW - 1000;
  assert.equal(isTokenExpired({ expires_at: past }, NOW), true);
  assert.equal(tokenStatus({ expires_at: past, revoked_at: 0 }, NOW), "expired");
  assert.equal(formatTokenExpiry({ expires_at: past }, fmt, NOW), `expired ${fmt(past)}`);

  // Server-reported expired flag takes effect even if client clock lags slightly.
  const slightFuture = NOW + 5000;
  assert.equal(isTokenExpired({ expires_at: slightFuture, expired: true }, NOW), true);
  assert.equal(tokenStatus({ expires_at: slightFuture, expired: true, revoked_at: 0 }, NOW), "expired");
  assert.equal(formatTokenExpiry({ expires_at: slightFuture, expired: true }, fmt, NOW), `expired ${fmt(slightFuture)}`);
});

test("revoked takes precedence over expired", () => {
  assert.equal(tokenStatus({ expires_at: NOW - 1000, revoked_at: NOW - 2000 }, NOW), "revoked");
});

test("parseTokenExpiryInput accepts blank or future timestamp and rejects past or invalid", () => {
  assert.deepEqual(parseTokenExpiryInput("", NOW), {});
  assert.deepEqual(parseTokenExpiryInput("   ", NOW), {});

  const futureIso = new Date(NOW + 3600 * 1000).toISOString();
  assert.deepEqual(parseTokenExpiryInput(futureIso, NOW), { expiresAt: NOW + 3600 * 1000 });

  const pastIso = new Date(NOW - 3600 * 1000).toISOString();
  assert.ok(parseTokenExpiryInput(pastIso, NOW).error);
  assert.ok(parseTokenExpiryInput("not-a-date", NOW).error);
});
