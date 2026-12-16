package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"sync"
)

// Content-Security-Policy for the dashboard (security audit 2026-12, D-4).
//
// The dashboard keeps its session token in localStorage, so a template
// escaping bug anywhere in it would hand that token to injected script. An
// enforced script-src 'self' plus a hash of the one inline script turns such a
// bug into a refused script and a console error.
//
// Two policies, chosen by path (contentSecurityPolicies):
//
//   - The dashboard policy (dashboardCSP) on every page and asset the SPA
//     serves, the share pages included.
//   - The always-safe directives (safeCSP) on the JSON API and on the
//     surfaces served to third-party sites: tracker scripts, the pixel, link
//     redirects, OTLP and the Sentry wire endpoints. A CSP header on a script,
//     JSON or image response does not apply to the page that loads it, so
//     these keep working cross-origin either way; they get the short policy
//     because no dashboard document is ever rendered from them. The Swagger
//     UI at /api/docs loads its scripts from a CDN and an inline block, so it
//     stays on the safe policy too.
//
// OBSERVE_CSP_REPORT_ONLY=true (or 1) is the escape hatch: the safe
// directives stay enforced and the dashboard policy is sent as
// Content-Security-Policy-Report-Only, so an operator who meets a page the
// policy breaks keeps a working dashboard while the browser console names what
// was refused. There is no report endpoint; violations go to the console.

// safeCSP holds the directives that cannot break the SPA or any caller:
// framing is limited to the same origin (as X-Frame-Options already was),
// plugins and <object> are refused, a <base> tag cannot redirect relative
// script loads, and forms can only post to the instance.
const safeCSP = "frame-ancestors 'self'; object-src 'none'; base-uri 'self'; form-action 'self'"

// dashboardDirectives is the dashboard policy without the inline-script
// hashes; dashboardCSP appends them to script-src.
//
//   - script-src 'self': the bundle and the rrweb replayer (/rrweb/) are
//     same-origin. No 'unsafe-inline', no 'unsafe-eval', no inline handlers,
//     so a javascript: URL is refused as well. The theme boot in index.html is
//     the only inline script and is admitted by its hash.
//   - style-src keeps 'unsafe-inline': preact writes style="" attributes and
//     el.style.* throughout the dashboard, and rrweb rebuilds recorded styles
//     inline. Inline styles cannot run script.
//   - style-src and font-src name Google Fonts: ui/src/styles/dashboard.css
//     @imports Inter from fonts.googleapis.com. That is existing behaviour,
//     recorded here so the policy fits the page as built; self-hosting the
//     font would let both entries go.
//   - connect-src 'self': the API, the log EventSource and the replay asset
//     proxy are same-origin. The dashboard calls no other origin.
//   - img-src 'self' data: blob:; recorded replay images load only through
//     the same-origin asset proxy (internal/replays/assets.go).
//   - frame-src 'self' blob: for the replay player's sandboxed iframe (it is
//     about:blank and inherits this policy; the player also injects its own
//     stricter meta CSP into every rebuilt document).
//   - worker-src 'self' blob: for rrweb's canvas decoding worker.
const dashboardDirectives = "default-src 'self'; script-src 'self'; " +
	"style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; " +
	"font-src 'self' data: https://fonts.gstatic.com; " +
	"img-src 'self' data: blob:; connect-src 'self'; " +
	"frame-src 'self' blob:; worker-src 'self' blob:; " +
	safeCSP

var scriptOpenTag = regexp.MustCompile(`(?is)<script\b([^>]*)>`)

// srcAttr matches a src attribute as an attribute (not as part of another
// name such as data-src).
var srcAttr = regexp.MustCompile(`(?i)(?:^|\s)src\s*=`)

// inlineScriptHashes returns the CSP hash tokens for every inline <script>
// body in the page: sha256 over the exact text between the tag and its
// closing </script>, the way a browser hashes it. The HTML parser turns CRLF
// and lone CR into LF before the script text exists, so the hash is taken
// over the text with the same normalisation. Scripts with a src are skipped;
// 'self' covers them.
func inlineScriptHashes(indexHTML []byte) []string {
	var out []string
	for _, m := range scriptOpenTag.FindAllSubmatchIndex(indexHTML, -1) {
		if srcAttr.Match(indexHTML[m[2]:m[3]]) {
			continue
		}
		body := indexHTML[m[1]:]
		end := bytes.Index(bytes.ToLower(body), []byte("</script"))
		if end < 0 {
			continue
		}
		text := bytes.ReplaceAll(body[:end], []byte("\r\n"), []byte("\n"))
		text = bytes.ReplaceAll(text, []byte("\r"), []byte("\n"))
		sum := sha256.Sum256(text)
		out = append(out, "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'")
	}
	return out
}

// dashboardPolicyFor is the dashboard policy for the given index.html: the
// directives with the page's inline-script hashes added to script-src.
func dashboardPolicyFor(indexHTML []byte) string {
	hashes := inlineScriptHashes(indexHTML)
	if len(hashes) == 0 {
		return dashboardDirectives
	}
	return strings.Replace(dashboardDirectives, "script-src 'self'", "script-src 'self' "+strings.Join(hashes, " "), 1)
}

// dashboardCSP is the full policy for the embedded dashboard. The hash is
// computed from the embedded index.html rather than written into a constant,
// so a UI rebuild that edits the inline script cannot leave a stale hash
// behind. An unreadable page yields the policy without a hash: the theme
// boot is then refused and the dashboard still works (dark theme on first
// paint), which is the right way for this to fail.
var dashboardCSP = sync.OnceValue(func() string {
	indexHTML, err := fs.ReadFile(uiFS, "ui/dist/index.html")
	if err != nil {
		return dashboardDirectives
	}
	return dashboardPolicyFor(indexHTML)
})

// cspReportOnlyFromEnv reads OBSERVE_CSP_REPORT_ONLY.
func cspReportOnlyFromEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("OBSERVE_CSP_REPORT_ONLY"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// cspSafeOnlyPrefixes are the path prefixes that never render a dashboard
// document: the JSON API (and the Swagger UI under it), OTLP, the tracker
// scripts and pixel, and link redirects.
var cspSafeOnlyPrefixes = []string{"/api/", "/v1/", "/t/", "/l/"}

// contentSecurityPolicies returns the enforced and the report-only policy for
// a request path. reportOnly is OBSERVE_CSP_REPORT_ONLY: the dashboard policy
// moves to the report-only header and only the safe directives are enforced.
func contentSecurityPolicies(path string, reportOnly bool) (enforced, reportOnlyPolicy string) {
	for _, p := range cspSafeOnlyPrefixes {
		if strings.HasPrefix(path, p) {
			return safeCSP, ""
		}
	}
	if reportOnly {
		return safeCSP, dashboardCSP()
	}
	return dashboardCSP(), ""
}
