import { test, expect, Page } from "@playwright/test";
import { login } from "./helpers.js";

/**
 * Security audit 2026-12, D-4: the dashboard is served with an enforced
 * Content-Security-Policy (script-src 'self' plus a hash of the inline theme
 * script). This walks sign-in, every dashboard route and every settings tab
 * in one signed-in page and fails on any CSP violation, so a UI change the
 * policy would break is caught in the browser, not by an operator.
 *
 * One login for the whole walk: the server limits logins per IP, so a login
 * per route would trip it. Skipped cleanly when no instance answers.
 */

const ROUTES = [
  "/", "/errors", "/sessions", "/persons", "/cohorts", "/logs", "/traces",
  "/alerts", "/flags", "/experiments", "/surveys", "/llm", "/monitoring",
  "/dashboards", "/insights", "/events", "/campaigns", "/settings",
  "/explorer", "/integrations", "/reports", "/docs", "/releases",
  "/incidents", "/boards", "/metrics", "/audit", "/onboard",
];

type Violation = { directive: string; blocked: string; source: string };

// Recorded in the page itself, so a violation is caught even when the browser
// does not also log it (report-only mode, or a refusal inside a frame).
async function recordViolations(page: Page) {
  await page.addInitScript(() => {
    const w = window as unknown as { __cspViolations?: Violation[] };
    w.__cspViolations = [];
    document.addEventListener("securitypolicyviolation", (e) => {
      w.__cspViolations!.push({
        directive: e.effectiveDirective,
        blocked: e.blockedURI,
        source: `${e.sourceFile}:${e.lineNumber}`,
      });
    });
  });
}

async function violations(page: Page): Promise<Violation[]> {
  return page.evaluate(
    () => (window as unknown as { __cspViolations?: Violation[] }).__cspViolations ?? [],
  );
}

test.beforeAll(async ({ request }) => {
  let up = false;
  try {
    up = (await request.get("/healthz", { timeout: 5000 })).ok();
  } catch {
    up = false;
  }
  test.skip(!up, "no Observe instance at baseURL - see e2e/README.md");
});

test("the dashboard runs under its Content-Security-Policy with no violation", async ({ page }) => {
  test.setTimeout(180_000);
  const consoleCSP: string[] = [];
  page.on("console", (msg) => {
    if (/Content Security Policy/i.test(msg.text())) consoleCSP.push(msg.text());
  });
  await recordViolations(page);

  // The policy is enforced (not report-only) and scripts are restricted.
  const first = await page.goto("/login");
  const policy = first?.headers()["content-security-policy"] ?? "";
  expect(policy, "dashboard Content-Security-Policy").toMatch(/script-src 'self' 'sha256-/);
  expect(policy).not.toMatch(/script-src[^;]*'unsafe-(inline|eval)'/);

  // The inline theme boot runs (its hash is admitted): a stored light theme
  // is applied before the app mounts.
  await page.evaluate(() => localStorage.setItem("obs_theme", "light"));
  await page.reload();
  expect(await page.evaluate(() => document.documentElement.getAttribute("data-theme"))).toBe("light");
  await page.evaluate(() => localStorage.removeItem("obs_theme"));
  expect(await violations(page)).toEqual([]);

  await login(page);
  const seen: Record<string, Violation[]> = {};
  for (const route of ROUTES) {
    await page.goto(route, { waitUntil: "networkidle" });
    await page.waitForTimeout(250);
    const v = await violations(page);
    if (v.length) seen[route] = v;
  }

  await page.goto("/settings", { waitUntil: "networkidle" });
  const tabs = page.locator('[role="tablist"][aria-label="Settings sections"] [role="tab"]');
  const n = await tabs.count();
  for (let i = 0; i < n; i++) {
    await tabs.nth(i).click();
    await page.waitForLoadState("networkidle");
    await page.waitForTimeout(150);
  }
  const v = await violations(page);
  if (v.length) seen[`/settings (${n} tabs)`] = v;

  expect(seen, "CSP violations by route").toEqual({});
  expect(consoleCSP, "CSP messages in the console").toEqual([]);
});
