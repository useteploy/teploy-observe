// Package mcp implements teploy-observe's Model Context Protocol server: a
// bearer-token-authenticated JSON-RPC endpoint exposing a curated set of
// read tools to AI clients (Claude Code, Cursor, any MCP client).
//
// The protocol plumbing — the JSON-RPC handler, the token store, the Tool
// struct and dispatch — is a PORT of teploy-dash's internal/mcp, which was
// already written and tested. Two things change on the port: the token prefix
// is `tpo_`, and the Backend is Observe's own services rather than Dash's CLI
// delegate. A third follows from the product: Dash stores its tokens in a JSON
// file beside auth.json, and Observe has no local data directory — everything
// it owns lives in Nucleus, so the store is a table.
//
// Dash's invariant carries over verbatim: TOOLS NEVER GROW THEIR OWN STATE OR
// BYPASS THE EXISTING SERVICE LAYER. Every tool wraps a method that already
// exists and is already tested. The only state owned here is the token table —
// auth material, not product data.
//
// What is different in kind from Dash is the data boundary. Dash's worst case
// is an env var name; Observe holds personal data, so every query path goes
// through the allowlist in allowlist.go, and every call lands in the audit
// trail. See docs/mcp.md.
package mcp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/neutron-build/neutron/go/nucleus"

	"github.com/useteploy/teploy-observe/internal/dbutil"
)

// Roles an MCP token can hold. They are the canonical Teploy roles (see the
// RBAC contract): read -> viewer, mutation -> editor. `admin` is deliberately
// not mintable — MCP has no configuration or credential surface, and a token
// that cannot be granted admin cannot be tricked into using it.
//
// The role is stored as a role NAME rather than a capability bit precisely so
// it maps 1:1 onto an OIDC `teploy_role` claim if MCP ever federates.
const (
	RoleViewer = "viewer"
	RoleEditor = "editor"
)

// Explicit MCP token scopes.
//
// ScopeIncidentsAck grants `observe_incident_ack`; it is NEVER implied by
// viewer, editor, empty scopes, or incidents:read.
// ScopeIncidentsRead narrows the MCP read surface to incidents only
// (`observe_list_incidents`), refusing all other aggregate reads.
const (
	ScopeIncidentsRead = "incidents:read"
	ScopeIncidentsAck  = "incidents:ack"
)

var validScopes = map[string]bool{
	ScopeIncidentsRead: true,
	ScopeIncidentsAck:  true,
}

// NormalizeScopes validates and canonicalizes an optional MCP token scope list.
// An empty list preserves legacy default access (all aggregate read tools, no
// incidents:ack). Any unrecognized scope is rejected.
func NormalizeScopes(requested []string) ([]string, error) {
	if len(requested) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]bool, len(requested))
	out := make([]string, 0, len(requested))
	for _, raw := range requested {
		s := strings.TrimSpace(raw)
		if !validScopes[s] {
			return nil, fmt.Errorf("unknown MCP token scope %q", raw)
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out, nil
}

// normalizeRole returns a mintable role, defaulting to viewer — least
// privilege — for anything unrecognized.
func normalizeRole(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case RoleEditor:
		return RoleEditor
	default:
		return RoleViewer
	}
}

// Token is one MCP access token. Only the SHA-256 of the secret is stored; the
// plaintext is shown once at creation and is not recoverable afterwards.
type Token struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Hash       string   `json:"-"` // hex sha256; never serialized to a client
	Role       string   `json:"role"`
	Scopes     []string `json:"scopes"`
	CreatedAt  int64    `json:"created_at"`
	LastUsedAt int64    `json:"last_used_at"`
	ExpiresAt  int64    `json:"expires_at"`
	Expired    bool     `json:"expired"`
	RevokedAt  int64    `json:"revoked_at"`
	// UpdatedAt is the row's version (updated_at doubles as it on this plain
	// mergetree) from the collapsed read; a rewrite stamps
	// max(now, UpdatedAt+1) so same-millisecond writes cannot tie.
	UpdatedAt int64 `json:"-"`
}

// CreateOptions configures optional scopes and expiry when minting an MCP token.
type CreateOptions struct {
	Scopes    []string
	ExpiresAt int64 // epoch milliseconds; 0 means no expiry
}

// ReadOnly reports whether the token may only call read-only tools. Read-only
// is about MUTATION, not sensitivity: no token of any role reaches personal
// data, because that boundary is enforced separately by allowlist.go.
func (t Token) ReadOnly() bool { return t.Role != RoleEditor }

// Revoked reports whether the token has been revoked.
func (t Token) Revoked() bool { return t.RevokedAt > 0 }

// ExpiredAt reports whether the token has expired at epoch-millisecond time now.
// A zero ExpiresAt means the token never expires (preserving existing tokens).
func (t Token) ExpiredAt(now int64) bool { return t.ExpiresAt > 0 && now >= t.ExpiresAt }

// HasScope reports whether the token was explicitly granted scope.
func (t Token) HasScope(scope string) bool {
	for _, s := range t.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// AllowsTool reports whether the token may discover and invoke tool t.
func (t Token) AllowsTool(tool Tool) bool {
	if tool.RequiredScope != "" {
		return t.HasScope(tool.RequiredScope)
	}
	if t.HasScope(ScopeIncidentsRead) {
		return tool.ReadOnly && tool.IncidentRead
	}
	if !tool.ReadOnly && t.ReadOnly() {
		return false
	}
	return true
}

// TokenActor formats the actor string stored on mutated records (e.g.
// acknowledged_by) so both the token id and human-readable name are recorded.
func TokenActor(tok Token) string {
	if tok.Name != "" {
		return fmt.Sprintf("mcp:%s (%s)", tok.ID, tok.Name)
	}
	return fmt.Sprintf("mcp:%s", tok.ID)
}

// TokenPrefix distinguishes an Observe MCP token from Dash's `tpd_`.
const TokenPrefix = "tpo_"

const tokenColumns = "token_id, tenant_id, name, hash, role, scopes, created_at, last_used_at, expires_at, revoked_at, updated_at"

// lastUsedInterval throttles the last-used write. `mcp_tokens` is an
// append-only MergeTree, so persisting last-used on every verify would add a
// row per tool call; an agent's usage is legible at five-minute resolution and
// the audit trail carries the per-call record anyway.
const lastUsedInterval = 5 * time.Minute

// TokenStore persists MCP tokens in Nucleus.
//
// `mcp_tokens` is a plain MergeTree with no version column, so every write is
// an append and reads collapse to the newest row per token_id with argMax over
// updated_at — the same shape internal/incidents uses, and for the same reason:
// a ReplacingMergeTree's collapse is not something this codebase can rely on.
type TokenStore struct {
	db         *nucleus.Client
	mu         sync.Mutex
	repository tokenRepository
	now        func() time.Time
}

// NewTokenStore wires the token store to the shared Nucleus client.
func NewTokenStore(db *nucleus.Client) *TokenStore { return &TokenStore{db: db} }

func (s *TokenStore) nowMs() int64 {
	if s.now != nil {
		return s.now().UTC().UnixMilli()
	}
	return time.Now().UTC().UnixMilli()
}

// Create mints a new token with no extra scopes and no expiry, returning its
// plaintext — shown once, never again — alongside the stored record.
func (s *TokenStore) Create(ctx context.Context, name, role string) (string, Token, error) {
	return s.CreateWithOptions(ctx, name, role, CreateOptions{})
}

// CreateWithOptions mints a new MCP token with optional explicit scopes and an
// optional future expiry timestamp (epoch milliseconds; 0 means no expiry).
func (s *TokenStore) CreateWithOptions(ctx context.Context, name, role string, opts CreateOptions) (string, Token, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", Token{}, fmt.Errorf("token name is required")
	}
	scopes, err := NormalizeScopes(opts.Scopes)
	if err != nil {
		return "", Token{}, err
	}
	now := s.nowMs()
	if opts.ExpiresAt < 0 {
		return "", Token{}, fmt.Errorf("expires_at must not be negative")
	}
	if opts.ExpiresAt > 0 && opts.ExpiresAt <= now {
		return "", Token{}, fmt.Errorf("expires_at must be in the future")
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", Token{}, err
	}
	plaintext := TokenPrefix + base64.RawURLEncoding.EncodeToString(raw)

	id := make([]byte, 8)
	if _, err := rand.Read(id); err != nil {
		return "", Token{}, err
	}
	t := Token{
		ID:        hex.EncodeToString(id),
		Name:      name,
		Hash:      hashToken(plaintext),
		Role:      normalizeRole(role),
		Scopes:    scopes,
		CreatedAt: now,
		ExpiresAt: opts.ExpiresAt,
	}
	if err := s.write(ctx, t, 0, now); err != nil {
		return "", Token{}, err
	}
	return plaintext, t, nil
}

// List returns the token records, oldest first. It never returns the hash (the
// `json:"-"` tag keeps it off the wire) and there is no path that returns the
// plaintext — RBAC rule 3: secret values never cross a read boundary.
func (s *TokenStore) List(ctx context.Context) ([]Token, error) {
	rows, err := s.read(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("mcp: listing tokens: %w", err)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].CreatedAt != rows[j].CreatedAt {
			return rows[i].CreatedAt < rows[j].CreatedAt
		}
		return rows[i].ID < rows[j].ID
	})
	now := s.nowMs()
	for i := range rows {
		rows[i].Hash = ""
		if rows[i].Scopes == nil {
			rows[i].Scopes = []string{}
		}
		rows[i].Expired = rows[i].ExpiredAt(now)
	}
	return rows, nil
}

// Revoke marks a token revoked. The row stays: a revoked token that vanished
// would take its audit-trail identity with it, and the trail has to be able to
// name what acted.
func (s *TokenStore) Revoke(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.read(ctx, "token_id = $1", id)
	if err != nil {
		return fmt.Errorf("mcp: revoking token: %w", err)
	}
	if len(rows) == 0 {
		return fmt.Errorf("token not found")
	}
	t := rows[0]
	now := s.nowMs()
	t.RevokedAt = now
	// Prior version carried from the collapsed read: a create+revoke inside
	// one millisecond must not tie, or argMax resolves the pre-revoke row
	// and a revoked token surfaces as live.
	return s.write(ctx, t, t.UpdatedAt, now)
}

// Verify checks a presented plaintext token and reports the matching record.
//
// It fails closed: a store read error, a revoked row, an expired row, or no
// match all return (Token{}, false). Brute force is not a practical concern —
// 256-bit secrets compared in constant time — so there is no lockout.
func (s *TokenStore) Verify(ctx context.Context, plaintext string) (Token, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !strings.HasPrefix(plaintext, TokenPrefix) {
		return Token{}, false
	}
	rows, err := s.read(ctx, "")
	if err != nil {
		return Token{}, false
	}
	now := s.nowMs()
	tok, ok := matchAt(rows, plaintext, now)
	if !ok {
		return Token{}, false
	}
	if now-tok.LastUsedAt >= lastUsedInterval.Milliseconds() {
		used := tok
		used.LastUsedAt = now
		// The 5-minute throttle means the clock has always advanced past
		// the prior row here, but the monotonic stamp is kept anyway — the
		// invariant is cheap and uniform across every rewrite.
		if err := s.write(ctx, used, tok.UpdatedAt, now); err == nil {
			tok.LastUsedAt = now
		}
	}
	tok.Hash = ""
	if tok.Scopes == nil {
		tok.Scopes = []string{}
	}
	tok.Expired = false
	return tok, true
}

// match is the pure selection step of Verify: constant-time hash comparison
// against every stored token, skipping revoked and expired rows. Split out so
// the refusal of a revoked, expired, or unknown token is testable without a database.
func match(rows []Token, plaintext string) (Token, bool) {
	return matchAt(rows, plaintext, time.Now().UTC().UnixMilli())
}

func matchAt(rows []Token, plaintext string, now int64) (Token, bool) {
	want := []byte(hashToken(plaintext))
	for _, t := range rows {
		if subtle.ConstantTimeCompare([]byte(t.Hash), want) != 1 {
			continue
		}
		if t.Revoked() || t.ExpiredAt(now) {
			return Token{}, false
		}
		return t, true
	}
	return Token{}, false
}

// nextUpdatedAt is the strictly-monotonic version stamp for mcp_tokens (the
// 70f6eff version-tie defect): updated_at doubles as the version this table's
// reads collapse by, so a rewrite must strictly exceed the prior row's
// updated_at even when the wall clock has not ticked (or has moved
// backwards). A first insert passes prior = 0 and gets the clock verbatim.
func nextUpdatedAt(prior, now int64) int64 {
	if prior+1 > now {
		return prior + 1
	}
	return now
}

func (s *TokenStore) write(ctx context.Context, t Token, priorUpdatedAt, now int64) error {
	if s.repository != nil {
		return s.repository.write(ctx, t, nextUpdatedAt(priorUpdatedAt, now))
	}
	_, err := s.db.SQL().Exec(ctx,
		`INSERT INTO mcp_tokens (`+tokenColumns+`)
		 VALUES ($1, 'default', $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		t.ID, t.Name, t.Hash, t.Role, strings.Join(t.Scopes, ","),
		dbutil.IntParam(t.CreatedAt), dbutil.IntParam(t.LastUsedAt),
		dbutil.IntParam(t.ExpiresAt), dbutil.IntParam(t.RevokedAt),
		dbutil.IntParam(nextUpdatedAt(priorUpdatedAt, now)))
	if err != nil {
		return fmt.Errorf("mcp: writing token: %w", err)
	}
	return nil
}

type tokenRow struct {
	ID         string `db:"token_id"`
	Name       string `db:"name"`
	Hash       string `db:"hash"`
	Role       string `db:"role"`
	Scopes     string `db:"scopes"`
	CreatedAt  int64  `db:"created_at"`
	LastUsedAt int64  `db:"last_used_at"`
	ExpiresAt  int64  `db:"expires_at"`
	RevokedAt  int64  `db:"revoked_at"`
	UpdatedAt  int64  `db:"updated_at"`
}

func parseStoredScopes(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []string{}
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// latestTokens collapses mcp_tokens to one row per token_id, keeping the
// highest-updated_at version of each mutable column. Revocation uses MAX so
// it can never be undone by a newer stale last-used append. See internal/incidents for the
// same shape and the reasoning: FINAL parses but is silently ignored by
// Nucleus, so an explicit argMax is the only form that collapses.
//
// The ORDER BY a caller wraps this in must name the OUTPUT aliases — Nucleus
// resolves ORDER BY against the select list's output names only — which is why
// List sorts in Go instead.
func latestTokens(whereFrag string) string {
	if strings.TrimSpace(whereFrag) == "" {
		whereFrag = "1 = 1"
	}
	return `SELECT token_id,
	               argMax(name, updated_at)         AS name,
	               argMax(hash, updated_at)         AS hash,
	               argMax(role, updated_at)         AS role,
	               argMax(scopes, updated_at)       AS scopes,
	               argMax(created_at, updated_at)   AS created_at,
	               argMax(last_used_at, updated_at) AS last_used_at,
	               argMax(expires_at, updated_at)   AS expires_at,
	               MAX(revoked_at)                  AS revoked_at,
	               MAX(updated_at)                  AS updated_at
	        FROM mcp_tokens WHERE ` + whereFrag + `
	        GROUP BY token_id`
}

func hashToken(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

// Narrow persistence seam keeps credential lifecycle concurrency testable without
// relying on a database scheduler. The production path always uses Nucleus.
type tokenRepository interface {
	read(context.Context, string, ...any) ([]Token, error)
	write(context.Context, Token, int64) error
}

func (s *TokenStore) read(ctx context.Context, where string, args ...any) ([]Token, error) {
	if s.repository != nil {
		return s.repository.read(ctx, where, args...)
	}
	rows, err := nucleus.Query[tokenRow](ctx, s.db.SQL(), latestTokens(where), args...)
	if err != nil {
		return nil, err
	}
	out := make([]Token, len(rows))
	for i, r := range rows {
		out[i] = Token{
			ID:         r.ID,
			Name:       r.Name,
			Hash:       r.Hash,
			Role:       r.Role,
			Scopes:     parseStoredScopes(r.Scopes),
			CreatedAt:  r.CreatedAt,
			LastUsedAt: r.LastUsedAt,
			ExpiresAt:  r.ExpiresAt,
			RevokedAt:  r.RevokedAt,
			UpdatedAt:  r.UpdatedAt,
		}
	}
	return out, nil
}
