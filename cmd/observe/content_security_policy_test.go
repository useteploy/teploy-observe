package main

import (
	"crypto/sha256"
	"encoding/base64"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/neutron-build/neutron/go/neutron"
	"github.com/useteploy/teploy-observe/internal/ingest"
)

// Security audit 2026-12, D-4: the dashboard is served with an enforced
// script-src CSP, the API and the third-party surfaces with the safe
// directives only, and nothing about either breaks cross-origin ingest.

// cspDirective returns the value of one directive in a policy, and whether
// the directive is present.
func cspDirective(policy, name string) (string, bool) {
	for _, d := range strings.Split(policy, ";") {
		d = strings.TrimSpace(d)
		if d == name {
			return "", true
		}
		if strings.HasPrefix(d, name+" ") {
			return strings.TrimSpace(strings.TrimPrefix(d, name)), true
		}
	}
	return "", false
}

func embeddedIndexHTML(t *testing.T) string {
	t.Helper()
	b, err := fs.ReadFile(uiFS, "ui/dist/index.html")
	if err != nil {
		t.Fatalf("embedded index.html: %v", err)
	}
	return string(b)
}

func headersFor(h http.Handler, method, path string) http.Header {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec.Header()
}

// The hash in the served policy is the hash of the inline theme script that
// is actually embedded, computed here independently of inlineScriptHashes,
// and every other script on the page is a same-origin src that 'self' covers.
// A UI rebuild that adds an inline script, an inline handler, or a script
// from another origin fails here instead of shipping a dashboard the policy
// silently breaks.
func TestDashboardCSPCoversEmbeddedIndex(t *testing.T) {
	page := embeddedIndexHTML(t)
	policy := dashboardCSP()
	scriptSrc, ok := cspDirective(policy, "script-src")
	if !ok {
		t.Fatalf("dashboard policy has no script-src: %q", policy)
	}

	tags := regexp.MustCompile(`(?is)<script\b([^>]*)>`).FindAllStringSubmatchIndex(page, -1)
	if len(tags) == 0 {
		t.Fatal("embedded index.html has no <script> tags; the fixture is not the built dashboard")
	}
	inline := 0
	for _, m := range tags {
		attrs := page[m[2]:m[3]]
		if src := regexp.MustCompile(`(?i)\ssrc="([^"]*)"`).FindStringSubmatch(attrs); src != nil {
			if !strings.HasPrefix(src[1], "/") || strings.HasPrefix(src[1], "//") {
				t.Errorf("script src %q is not same-origin; script-src 'self' would refuse it", src[1])
			}
			continue
		}
		rest := page[m[1]:]
		end := strings.Index(rest, "</script>")
		if end < 0 {
			t.Fatal("unterminated inline script in index.html")
		}
		sum := sha256.Sum256([]byte(rest[:end]))
		want := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
		if !strings.Contains(scriptSrc, want) {
			t.Errorf("script-src %q does not admit the inline script (want %s)", scriptSrc, want)
		}
		inline++
	}
	if inline == 0 {
		t.Error("no inline script found; the theme boot moved - drop its hash expectation deliberately")
	}
	if regexp.MustCompile(`(?i)\son[a-z]+\s*=`).MatchString(page) {
		t.Error("index.html carries an inline event handler, which script-src refuses")
	}
}

func TestDashboardCSPShape(t *testing.T) {
	policy := dashboardCSP()
	scriptSrc, _ := cspDirective(policy, "script-src")
	for _, bad := range []string{"'unsafe-inline'", "'unsafe-eval'", "*", "data:", "http:", "https:"} {
		for _, tok := range strings.Fields(scriptSrc) {
			if tok == bad {
				t.Errorf("script-src carries %s: %q", bad, scriptSrc)
			}
		}
	}
	for name, want := range map[string]string{
		"default-src":     "'self'",
		"connect-src":     "'self'",
		"object-src":      "'none'",
		"base-uri":        "'self'",
		"frame-ancestors": "'self'",
		"form-action":     "'self'",
	} {
		if got, ok := cspDirective(policy, name); !ok || got != want {
			t.Errorf("%s = %q (present %v), want %q", name, got, ok, want)
		}
	}
}

func TestInlineScriptHashes(t *testing.T) {
	hash := func(s string) string {
		sum := sha256.Sum256([]byte(s))
		return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	}
	page := "<html><head>" +
		"<script>a()\r\nb()\r</script>" + // browsers hash the LF-normalised text
		`<script type="module" src="/assets/x.js"></script>` +
		`<SCRIPT data-src="x">c()</SCRIPT>` + // data-src is not src
		"</head></html>"
	got := inlineScriptHashes([]byte(page))
	want := []string{hash("a()\nb()\n"), hash("c()")}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("hashes = %v, want %v", got, want)
	}
	if p := dashboardPolicyFor([]byte("<html></html>")); p != dashboardDirectives {
		t.Fatalf("a page without inline scripts must get the bare policy, got %q", p)
	}
}

// Every path gets the policy it should: the dashboard policy wherever a
// dashboard document can be rendered (the SPA fallback, share pages,
// assets), the safe directives on the API, Swagger, OTLP and the
// third-party surfaces; report-only mode moves the dashboard policy to the
// report-only header.
func TestSecurityHeadersCSPByPath(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	for _, reportOnly := range []bool{false, true} {
		t.Run(map[bool]string{false: "enforced", true: "report-only"}[reportOnly], func(t *testing.T) {
			if reportOnly {
				t.Setenv("OBSERVE_CSP_REPORT_ONLY", "true")
			} else {
				t.Setenv("OBSERVE_CSP_REPORT_ONLY", "")
			}
			h := securityHeadersMiddleware(false)(ok)
			for _, p := range []string{"/", "/login", "/settings", "/sessions/abc", "/share/tok", "/assets/index.js", "/rrweb/replayer.js", "/docs"} {
				hdr := headersFor(h, http.MethodGet, p)
				enforced, ro := hdr.Get("Content-Security-Policy"), hdr.Get("Content-Security-Policy-Report-Only")
				if reportOnly {
					if enforced != safeCSP || ro != dashboardCSP() {
						t.Errorf("%s: enforced %q report-only %q", p, enforced, ro)
					}
				} else if enforced != dashboardCSP() || ro != "" {
					t.Errorf("%s: enforced %q report-only %q", p, enforced, ro)
				}
			}
			for _, p := range []string{"/api/v1/sites", "/api/docs", "/api/1/envelope/", "/v1/traces", "/t/observe.js", "/t/abc/pixel.gif", "/l/abc"} {
				hdr := headersFor(h, http.MethodGet, p)
				if got := hdr.Get("Content-Security-Policy"); got != safeCSP {
					t.Errorf("%s: Content-Security-Policy = %q, want the safe directives", p, got)
				}
				if got := hdr.Get("Content-Security-Policy-Report-Only"); got != "" {
					t.Errorf("%s: unexpected report-only policy %q", p, got)
				}
			}
		})
	}
}

// A handler's own policy (the replay asset proxy's deny-all sandbox) is the
// one the browser sees.
func TestSecurityHeadersCSPHandlerPolicyWins(t *testing.T) {
	const own = "default-src 'none'; sandbox"
	h := securityHeadersMiddleware(false)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", own)
	}))
	if got := headersFor(h, http.MethodGet, "/api/v1/replay-assets/x").Get("Content-Security-Policy"); got != own {
		t.Fatalf("Content-Security-Policy = %q, want the handler's %q", got, own)
	}
}

// The surfaces third-party sites use - the tracker scripts and the CORS
// ingest endpoints - keep working cross-origin with the policy in place:
// served through the production middleware stack behind the public ingest
// listener's allowlist, the scripts stay plain loadable JavaScript with no
// cross-origin isolation header, and preflight and keyed POST still grant the
// calling origin.
func TestCSPKeepsThirdPartySurfacesCrossOrigin(t *testing.T) {
	t.Setenv("OBSERVE_CSP_REPORT_ONLY", "")
	app := neutron.New(neutron.WithMiddleware(queryRefusalMetadata, securityHeadersMiddleware(true)))
	r := app.Router()
	r.HandleFunc("GET /t/observe.js", serveTracker)
	r.HandleFunc("GET /t/observe-errors.js", serveErrorTracker)
	r.HandleFunc("GET /t/observe-replay.js", serveReplayTracker)
	r.HandleFunc("GET /t/observe-replay-delta.js", serveReplayDeltaTracker)
	r.HandleFunc("GET /t/observe-feedback.js", serveFeedbackWidget)
	public := ingestOnly(app.Handler())

	for _, p := range []string{"/t/observe.js", "/t/observe-errors.js", "/t/observe-replay.js", "/t/observe-replay-delta.js", "/t/observe-feedback.js"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set("Origin", corsTestOrigin)
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		req.Header.Set("Sec-Fetch-Dest", "script")
		rec := httptest.NewRecorder()
		public.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("%s: status %d, %d bytes", p, rec.Code, rec.Body.Len())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/javascript") {
			t.Errorf("%s: Content-Type %q; nosniff refuses a script without a JavaScript type", p, ct)
		}
		for _, hdr := range []string{"Cross-Origin-Resource-Policy", "Cross-Origin-Embedder-Policy", "Cross-Origin-Opener-Policy"} {
			if v := rec.Header().Get(hdr); v != "" {
				t.Errorf("%s: %s = %q would block or isolate the embedding site", p, hdr, v)
			}
		}
		if _, has := cspDirective(rec.Header().Get("Content-Security-Policy"), "script-src"); has {
			t.Errorf("%s: carries the dashboard policy; tracker scripts get the safe directives", p)
		}
	}

	ingestH := ingestTestServer(t, fakeSiteKey, ingest.NewRateLimiter(1000, time.Second, 1000))
	pre := httptest.NewRequest(http.MethodOptions, "/api/v1/replays", nil)
	pre.Header.Set("Origin", corsTestOrigin)
	pre.Header.Set("Access-Control-Request-Method", "POST")
	pre.Header.Set("Access-Control-Request-Headers", "content-type,x-api-key")
	rec := httptest.NewRecorder()
	ingestH.ServeHTTP(rec, pre)
	assertCORS(t, "preflight", rec, http.StatusNoContent)
	if got := rec.Header().Get("Content-Security-Policy"); got != safeCSP {
		t.Errorf("preflight: Content-Security-Policy = %q, want the safe directives", got)
	}
	rec = httptest.NewRecorder()
	ingestH.ServeHTTP(rec, corsPost("/api/v1/replays", "k", `{}`))
	assertCORS(t, "keyed POST", rec, http.StatusCreated)
}
