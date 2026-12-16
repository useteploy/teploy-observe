import { test } from "node:test";
import assert from "node:assert/strict";
import { KEY_SCOPES, keyKind, keyKindLabel, keyKindNote } from "./apiKeyScopes.ts";

test("a key with telemetry is a server key, whatever else it lists", () => {
  assert.equal(keyKind(["telemetry"]), "server");
  assert.equal(keyKind(["telemetry", "publish"]), "server");
  assert.equal(keyKind(["publish", "telemetry"]), "server");
});

test("a browser key is exactly the scope embedded in pages", () => {
  assert.equal(keyKind(["browser"]), "browser");
  assert.deepEqual(KEY_SCOPES.browser, ["browser"]);
  assert.deepEqual(KEY_SCOPES.server, ["telemetry"]);
});

test("anything without telemetry or browser is a source-map key", () => {
  assert.equal(keyKind(["publish"]), "publish");
  assert.equal(keyKind([]), "publish");
  assert.equal(keyKind(undefined), "publish");
  assert.equal(keyKind(null), "publish");
});

test("labels name the kind so a list can be read at a glance", () => {
  assert.equal(keyKindLabel(["browser"]), "Browser key");
  assert.equal(keyKindLabel(["telemetry"]), "Server key");
  assert.equal(keyKindLabel(["publish"]), "Source-map key");
});

test("every kind has a note, and the browser note never promises more than page telemetry", () => {
  for (const scopes of [["browser"], ["telemetry"], ["publish"]]) {
    assert.ok(keyKindNote(scopes).length > 20, scopes.join(","));
  }
  const browser = keyKindNote(["browser"]).toLowerCase();
  assert.ok(browser.includes("events") && browser.includes("replays"));
  for (const serverOnly of ["historical import", "infra reports", "log batches", "otlp"]) {
    assert.ok(browser.includes(serverOnly), `browser note should name ${serverOnly}`);
  }
  assert.ok(keyKindNote(["telemetry"]).toLowerCase().includes("out of any page"));
});
