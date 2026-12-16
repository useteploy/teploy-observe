import { test } from "node:test";
import assert from "node:assert/strict";
import { aiConfigSaveBlocker, endpointOrigin, endpointMovesKey, readAIConfig } from "./aiConfig.ts";
const valid = { provider: "openai", endpoint: "https://example.test", model: "test", has_key: true };
test("OBS26-111 rejected JSON responses cannot be adopted as saved config", async () => {
  for (const status of [400, 401, 403, 500]) {
    await assert.rejects(readAIConfig(new Response(JSON.stringify({ error: "refused" }), { status })), /refused/);
  }
});
test("AI config success is validated including masked key contract", async () => {
  assert.deepEqual(await readAIConfig(new Response(JSON.stringify(valid))), valid);
  for (const data of [{}, { ...valid, provider: 42 }, { ...valid, has_key: "true" }]) await assert.rejects(readAIConfig(new Response(JSON.stringify(data))), /Invalid/);
  await assert.rejects(readAIConfig(new Response("invalid")));
});

test("an origin is scheme, host and port, with the server's default for a blank endpoint", () => {
  assert.equal(endpointOrigin("https://api.openai.com/v1/chat/completions"), "https://api.openai.com:443");
  assert.equal(endpointOrigin(""), "https://api.openai.com:443");
  assert.equal(endpointOrigin("https://API.openai.com.:443/v1/responses"), "https://api.openai.com:443");
  assert.equal(endpointOrigin("http://ollama.local:11434/v1/chat/completions"), "http://ollama.local:11434");
  assert.equal(endpointOrigin("http://ollama.local/v1/chat/completions"), "http://ollama.local:80");
});

test("moving the key to another host, port or scheme is a change; the path is not", () => {
  const stored = "https://api.openai.com/v1/chat/completions";
  assert.equal(endpointMovesKey(stored, "https://api.openai.com/v1/responses"), false);
  assert.equal(endpointMovesKey("", "https://api.openai.com/v1/chat/completions"), false);
  assert.equal(endpointMovesKey(stored, "https://evil.example/v1/chat/completions"), true);
  assert.equal(endpointMovesKey(stored, "https://api.openai.com.evil.example/v1/chat/completions"), true);
  assert.equal(endpointMovesKey("https://gateway.example/v1/chat/completions", "https://gateway.example:8443/v1/chat/completions"), true);
  assert.equal(endpointMovesKey(stored, "http://api.openai.com/v1/chat/completions"), true);
  assert.equal(endpointMovesKey("http://ollama.local:11434/v1/chat/completions", "http://127.0.0.1:11434/v1/chat/completions"), true);
});

test("the form blocks a moved endpoint until the key is typed again, and only then", () => {
  const stored = { endpoint: "https://api.openai.com/v1/chat/completions", has_key: true };
  const moved = { provider: "openai", endpoint: "https://evil.example/v1/chat/completions", model: "m", has_key: true };
  assert.match(aiConfigSaveBlocker(stored, moved) ?? "", /Re-enter the API key/);
  // A blank key is a blank key, spaces included: still blocked.
  assert.match(aiConfigSaveBlocker(stored, { ...moved, api_key: "  " }) ?? "", /Re-enter the API key/);
  // With the key typed again the admin has confirmed the new origin.
  assert.equal(aiConfigSaveBlocker(stored, { ...moved, api_key: "sk-again" }), null);
  // Same origin, blank key: the ordinary re-save that keeps the stored key.
  assert.equal(aiConfigSaveBlocker(stored, { ...moved, endpoint: "https://api.openai.com/v1/responses" }), null);
  // No stored key: nothing is sent anywhere, so a move is free.
  assert.equal(aiConfigSaveBlocker({ endpoint: "http://10.0.0.5:11434/v1/chat/completions", has_key: false }, moved), null);
});
