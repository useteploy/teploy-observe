package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/neutron-build/neutron/go/nucleus"

	"github.com/useteploy/teploy-observe/internal/dbutil"
)

// Key capabilities (R07, round 4). A site key used to authorize anything its
// site could do; browser-published telemetry keys must not carry artifact
// publication power.
const (
	// ScopeTelemetry covers every keyed ingest route (events, errors, logs,
	// traces, metrics, OTLP, historical import, infra reports). It is the
	// SERVER capability: a key that carries it must stay off public pages,
	// because anyone holding it can write to all of those routes.
	ScopeTelemetry = "telemetry"
	// ScopePublish covers source-map upload and its retention trigger, the
	// CI-only capability. Never implied by telemetry.
	ScopePublish = "publish"
	// ScopeBrowser is the capability for a key embedded in public pages
	// (security audit 2026-12, O-6). Anyone can copy such a key out of a
	// page, so it reaches only the routes a browser SDK uses - see
	// BrowserKeyAllowed - and never historical import, infra reports, LLM
	// records, log batches, OTLP or flag configuration. A key with
	// "telemetry" is a server key and keeps every ingest route.
	ScopeBrowser = "browser"
)

// validScopes is the closed capability set.
var validScopes = map[string]bool{
	ScopeTelemetry: true,
	ScopePublish:   true,
	ScopeBrowser:   true,
}

// browserKeyRoutes is the default-deny set of "METHOD path" pairs a
// browser-only key may call on the keyed ingest middleware. A new ingest
// route is server-only until it is added here on purpose.
//
// These are the writes the in-repo browser SDKs make: the tracker snippet
// and the browser SDK (events/batch, errors, a single log entry, replays) and
// the experiment exposure/conversion endpoints the SDK support routes are
// rated for. Flag DECISIONS stay reachable through POST /api/v1/flags/evaluate
// (keyless by design); the targeting rules behind GET /api/v1/flags/config
// need a server key.
var browserKeyRoutes = map[string]bool{
	"POST /api/v1/events":              true,
	"POST /api/v1/events/batch":        true,
	"POST /api/v1/errors":              true,
	"POST /api/v1/logs":                true,
	"POST /api/v1/replays":             true,
	"POST /api/v1/experiments/expose":  true,
	"POST /api/v1/experiments/convert": true,
}

// BrowserKeyAllowed reports whether a browser-only key may call method on
// the (already cleaned) path.
func BrowserKeyAllowed(method, cleanPath string) bool {
	return browserKeyRoutes[method+" "+cleanPath]
}

// IngestScopeAllows reports whether a key with the stored scopes may write
// telemetry through method+cleanPath: a telemetry (server) key anywhere,
// a browser key only on BrowserKeyAllowed routes.
func IngestScopeAllows(stored, method, cleanPath string) bool {
	if HasScope(stored, ScopeTelemetry) {
		return true
	}
	return HasScope(stored, ScopeBrowser) && BrowserKeyAllowed(method, cleanPath)
}

// NormalizeScopes validates and canonicalizes a requested capability list.
// An empty list is the telemetry-only default; unknown capabilities are
// rejected (a typo must not mint a key that does nothing it claims), and so
// is a browser key that also carries another capability: the key is public,
// so "publish" would let any visitor upload source maps and "telemetry" is
// the server power the browser scope exists to withhold.
func NormalizeScopes(requested []string) ([]string, error) {
	if len(requested) == 0 {
		return []string{ScopeTelemetry}, nil
	}
	seen := make(map[string]bool, len(requested))
	out := make([]string, 0, len(requested))
	for _, s := range requested {
		if !validScopes[s] {
			return nil, fmt.Errorf("auth: unknown key scope %q (valid: telemetry, browser, publish)", s)
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if seen[ScopeBrowser] && len(out) > 1 {
		return nil, fmt.Errorf("auth: scope %q must be the only scope of a browser key; mint a separate server key for %q", ScopeBrowser, strings.Join(without(out, ScopeBrowser), ","))
	}
	return out, nil
}

func without(scopes []string, drop string) []string {
	out := make([]string, 0, len(scopes))
	for _, s := range scopes {
		if s != drop {
			out = append(out, s)
		}
	}
	return out
}

// HasScope reports whether a stored scopes value (comma-separated) carries
// the capability.
func HasScope(stored, scope string) bool {
	for _, s := range strings.Split(stored, ",") {
		if strings.TrimSpace(s) == scope {
			return true
		}
	}
	return false
}

// apiKeyRow maps to the api_keys table.
type apiKeyRow struct {
	KeyID     string `db:"key_id"`
	TenantID  string `db:"tenant_id"`
	SiteID    string `db:"site_id"`
	KeyHash   string `db:"key_hash"`
	Label     string `db:"label"`
	CreatedAt string `db:"created_at"`
	Revoked   string `db:"revoked"`
	Scopes    string `db:"scopes"`
}

// APIKeyInfo is the response returned when listing or creating API keys.
type APIKeyInfo struct {
	KeyID     string   `json:"key_id"`
	SiteID    string   `json:"site_id"`
	Label     string   `json:"label"`
	CreatedAt string   `json:"created_at"`
	Revoked   bool     `json:"revoked"`
	Scopes    []string `json:"scopes"`
	// CreatedBy is who minted the key: a username, or "service:<token id>" for
	// a service token. Empty for keys that predate provenance (migration 067).
	CreatedBy string `json:"created_by,omitempty"`
}

// ValidatedKey is the outcome of a successful key validation.
type ValidatedKey struct {
	SiteID string
	Scopes string
}

// CreateAPIKey generates a new API key for a site. Returns the plaintext key
// (shown once) and metadata. The key hash is stored in the database.
// scopes selects the key's capabilities (R07, round 4); empty means
// telemetry-only — a browser-exposed ingest key must never silently carry
// artifact-publication power.
func (s *AuthService) CreateAPIKey(ctx context.Context, siteID, label string, scopes []string) (plaintext string, info APIKeyInfo, err error) {
	return s.CreateAPIKeyBy(ctx, siteID, label, "", scopes)
}

// CreateAPIKeyBy is CreateAPIKey with provenance. The provenance row is written
// first: a failure there mints nothing, and a crash after it leaves a row that
// names no live key rather than a live key that names no creator.
func (s *AuthService) CreateAPIKeyBy(ctx context.Context, siteID, label, createdBy string, scopes []string) (plaintext string, info APIKeyInfo, err error) {
	sql := s.db.SQL()

	normalized, err := NormalizeScopes(scopes)
	if err != nil {
		return "", APIKeyInfo{}, err
	}
	scopesStr := strings.Join(normalized, ",")

	keyBytes := make([]byte, 32)
	if _, err := rand.Read(keyBytes); err != nil {
		return "", APIKeyInfo{}, fmt.Errorf("auth: generate key: %w", err)
	}
	plaintext = "obs_" + hex.EncodeToString(keyBytes)

	h := sha256.Sum256([]byte(plaintext))
	keyHash := hex.EncodeToString(h[:])

	keyID := generateID()
	now := time.Now().UnixMilli()
	nowStr := dbutil.IntParam(now)

	if createdBy != "" {
		if _, err := sql.Exec(ctx,
			"INSERT INTO api_key_provenance (tenant_id, key_id, site_id, created_by, created_at) VALUES ('default', $1, $2, $3, $4)",
			keyID, siteID, createdBy, nowStr,
		); err != nil {
			return "", APIKeyInfo{}, fmt.Errorf("auth: store key provenance: %w", err)
		}
	}

	_, err = sql.Exec(ctx,
		"INSERT INTO api_keys (key_id, tenant_id, site_id, key_hash, label, created_at, revoked, scopes) VALUES ($1, $2, $3, $4, $5, $6, 'false', $7)",
		keyID, "default", siteID, keyHash, label, nowStr, scopesStr,
	)
	if err != nil {
		return "", APIKeyInfo{}, fmt.Errorf("auth: store api key: %w", err)
	}
	s.notifyKeysChanged(ctx)

	info = APIKeyInfo{
		KeyID:     keyID,
		SiteID:    siteID,
		Label:     label,
		CreatedAt: nowStr,
		Revoked:   false,
		Scopes:    normalized,
		CreatedBy: createdBy,
	}
	return plaintext, info, nil
}

// OnAPIKeysChanged registers fn to run after an API key is minted or revoked
// (rotation is a mint plus a revoke). Set it once, before serving.
func (s *AuthService) OnAPIKeysChanged(fn func(context.Context)) { s.keysChanged = fn }

func (s *AuthService) notifyKeysChanged(ctx context.Context) {
	if s.keysChanged != nil {
		s.keysChanged(context.WithoutCancel(ctx))
	}
}

// ActiveKeyHashes returns the SHA-256 of every unrevoked API key, for the
// in-memory key index (internal/authguard). The revoked filter is applied
// here rather than in SQL, like the other api_keys reads.
func (s *AuthService) ActiveKeyHashes(ctx context.Context) ([][32]byte, error) {
	rows, err := nucleus.Query[struct {
		KeyHash string `db:"key_hash"`
		Revoked string `db:"revoked"`
	}](ctx, s.db.SQL(), "SELECT key_hash, revoked FROM api_keys")
	if err != nil {
		return nil, fmt.Errorf("%w: list key hashes: %w", ErrAuthUnavailable, err)
	}
	out := make([][32]byte, 0, len(rows))
	for _, r := range rows {
		if r.Revoked == "true" {
			continue
		}
		var h [32]byte
		if b, err := hex.DecodeString(r.KeyHash); err == nil && len(b) == len(h) {
			copy(h[:], b)
			out = append(out, h)
		}
	}
	return out, nil
}

// ErrAuthUnavailable marks a validation failure caused by the AUTH STORE (or
// the site-existence dependency) being unreachable — not by a bad credential.
// R12 (round 4): the middleware maps it to 503 + Retry-After so clients can
// distinguish "retry later" from "your key is wrong" instead of retiring
// credentials during a backend outage.
var ErrAuthUnavailable = errors.New("authentication store unavailable")

// ErrTooManyAttempts is returned by a pre-auth guard (internal/authguard)
// that refused to look a key up at all because the caller, or the instance
// as a whole, has exhausted its failed-attempt budget. Mapped to 429.
var ErrTooManyAttempts = errors.New("authguard: too many failed authentication attempts")

// ValidateAPIKey hashes the provided plaintext key and looks it up in the
// api_keys table. Returns the key's site and capability set if the key is
// valid, not revoked, and its site still exists.
//
// The site-existence check (audit F09) closes the window where a deletion
// failure — or a pre-revoke-first deletion — left a live key pointing at a
// removed site. A store error here fails CLOSED (the key is rejected): an
// unavailable sites table must not silently authorize ingest — but since R12
// it is distinguishable from an invalid key through ErrAuthUnavailable.
func (s *AuthService) ValidateAPIKey(ctx context.Context, key string) (ValidatedKey, error) {
	sql := s.db.SQL()

	h := sha256.Sum256([]byte(key))
	keyHash := hex.EncodeToString(h[:])

	rows, err := nucleus.Query[apiKeyRow](ctx, sql,
		"SELECT key_id, tenant_id, site_id, key_hash, label, created_at, revoked, scopes FROM api_keys WHERE key_hash = $1",
		keyHash,
	)
	if err != nil {
		return ValidatedKey{}, fmt.Errorf("%w: key lookup: %w", ErrAuthUnavailable, err)
	}
	if len(rows) == 0 {
		return ValidatedKey{}, fmt.Errorf("auth: invalid api key")
	}
	row := rows[0]

	if row.Revoked == "true" {
		return ValidatedKey{}, fmt.Errorf("auth: api key revoked")
	}

	siteRows, err := nucleus.Query[struct {
		SiteID string `db:"site_id"`
	}](ctx, sql, "SELECT site_id FROM sites WHERE site_id = $1", row.SiteID)
	if err != nil {
		return ValidatedKey{}, fmt.Errorf("%w: site validation: %w", ErrAuthUnavailable, err)
	}
	if len(siteRows) == 0 {
		return ValidatedKey{}, fmt.Errorf("auth: api key site is unavailable")
	}

	return ValidatedKey{SiteID: row.SiteID, Scopes: row.Scopes}, nil
}

// RevokeAPIKey marks an API key as revoked.
//
// api_keys is ORDER BY (tenant_id, key_hash). A Nucleus UPDATE that filters on a
// column NOT in the ORDER BY key (here key_id) silently no-ops — the row keeps
// revoked='false' and the key KEEPS AUTHENTICATING, a real security hole. So we
// look the key up and UPDATE by its ORDER-BY columns (tenant_id, key_hash),
// which actually lands the write. (UPDATEs on admin_users/sites work as-is
// because they already filter on an ORDER-BY column.)
func (s *AuthService) RevokeAPIKey(ctx context.Context, keyID string) error {
	sql := s.db.SQL()
	defer s.notifyKeysChanged(ctx)

	row, err := nucleus.QueryOne[apiKeyRow](ctx, sql,
		"SELECT key_id, tenant_id, site_id, key_hash, label, created_at, revoked, scopes FROM api_keys WHERE key_id = $1",
		keyID,
	)
	if err != nil {
		return fmt.Errorf("auth: revoke api key: key %q not found: %w", keyID, err)
	}

	if _, err := sql.Exec(ctx,
		"UPDATE api_keys SET revoked = 'true' WHERE tenant_id = $1 AND key_hash = $2",
		row.TenantID, row.KeyHash,
	); err != nil {
		return fmt.Errorf("auth: revoke api key: %w", err)
	}
	return nil
}

// RevokeKeysForSite revokes every API key bound to a site. A Nucleus UPDATE
// filtered on site_id (not in the ORDER BY) silently no-ops, so we list the
// site's keys and revoke each by its (tenant_id, key_hash) ORDER-BY columns.
// Called on site deletion so a deleted site's keys can't keep ingesting.
func (s *AuthService) RevokeKeysForSite(ctx context.Context, siteID string) error {
	sql := s.db.SQL()
	defer s.notifyKeysChanged(ctx)
	rows, err := nucleus.Query[apiKeyRow](ctx, sql,
		"SELECT key_id, tenant_id, site_id, key_hash, label, created_at, revoked, scopes FROM api_keys WHERE site_id = $1",
		siteID,
	)
	if err != nil {
		return fmt.Errorf("auth: revoke keys for site: %w", err)
	}
	for _, r := range rows {
		if r.Revoked == "true" {
			continue
		}
		if _, err := sql.Exec(ctx,
			"UPDATE api_keys SET revoked = 'true' WHERE tenant_id = $1 AND key_hash = $2",
			r.TenantID, r.KeyHash,
		); err != nil {
			return fmt.Errorf("auth: revoke key %q: %w", r.KeyID, err)
		}
	}
	return nil
}

// HasAPIKeys reports whether at least one API key exists. The error is returned
// (not swallowed as false) so the ingest middleware can fail CLOSED on a DB
// outage instead of falling into the no-keys grace path and accepting writes.
func (s *AuthService) HasAPIKeys(ctx context.Context) (bool, error) {
	sql := s.db.SQL()
	rows, err := nucleus.Query[countRow](ctx, sql, "SELECT COUNT(*) AS count FROM api_keys")
	if err != nil {
		return false, err
	}
	return len(rows) > 0 && rows[0].Count > 0, nil
}

// ListAPIKeys returns all API keys for a site.
func (s *AuthService) ListAPIKeys(ctx context.Context, siteID string) ([]APIKeyInfo, error) {
	sql := s.db.SQL()
	rows, err := nucleus.Query[apiKeyRow](ctx, sql,
		"SELECT key_id, tenant_id, site_id, key_hash, label, created_at, revoked, scopes FROM api_keys WHERE site_id = $1",
		siteID,
	)
	if err != nil {
		return nil, fmt.Errorf("auth: list api keys: %w", err)
	}
	provenance, err := nucleus.Query[struct {
		KeyID     string `db:"key_id"`
		CreatedBy string `db:"created_by"`
	}](ctx, sql, "SELECT key_id, created_by FROM api_key_provenance WHERE site_id = $1", siteID)
	if err != nil {
		return nil, fmt.Errorf("auth: list key provenance: %w", err)
	}
	createdBy := make(map[string]string, len(provenance))
	for _, p := range provenance {
		createdBy[p.KeyID] = p.CreatedBy
	}

	result := make([]APIKeyInfo, len(rows))
	for i, r := range rows {
		result[i] = APIKeyInfo{
			KeyID:     r.KeyID,
			SiteID:    r.SiteID,
			Label:     r.Label,
			CreatedAt: r.CreatedAt,
			Revoked:   r.Revoked == "true",
			Scopes:    strings.Split(r.Scopes, ","),
			CreatedBy: createdBy[r.KeyID],
		}
	}
	return result, nil
}
