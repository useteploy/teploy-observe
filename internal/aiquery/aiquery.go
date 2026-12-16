// Package aiquery implements the natural-language -> SQL assistant for
// Observe's explorer. The admin configures provider / endpoint / model /
// API key once at /settings/ai; every explorer user can then hit
// POST /api/v1/ai/query with a question and receive a SQL draft.
//
// Safety is layered:
//  1. Admin-supplied API key: Observe never sees user credentials.
//  2. LLM output is post-processed by explorer.classifyReadOnlySQL so
//     write statements are rejected even if the model drafts one.
//  3. Admission applies per verified caller and across all transports (admission.go).
package aiquery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/neutron-build/neutron/go/nucleus"

	"github.com/useteploy/teploy-observe/internal/dbutil"
	"github.com/useteploy/teploy-observe/internal/netsafe"
	"github.com/useteploy/teploy-observe/internal/secretbox"
)

const (
	settingsKey = "ai_query_config"
	defaultURL  = "https://api.openai.com/v1/chat/completions"
)

// EndpointAllowEnv names the operator allowlist for private LLM endpoints (a
// local Ollama, a tailnet gateway). See endpointAllow.
const EndpointAllowEnv = "OBSERVE_AI_ENDPOINT_ALLOW_CIDRS"

var (
	// ErrInvalidEndpoint marks an endpoint refused for what it asks for: not
	// an http(s) URL, or one the SSRF guard would only ever block. Its
	// message is safe to show the admin.
	ErrInvalidEndpoint = errors.New("aiquery: invalid endpoint")
	// ErrKeyRequired marks a save that moved the endpoint to a different
	// origin while leaving the key blank. The stored key is only ever sent
	// to the origin it was entered for; a new origin needs the key typed
	// again (security audit 2026-12, O-4).
	ErrKeyRequired = errors.New("aiquery: api key required")
)

// Config holds the admin-supplied LLM connection settings. Provider is
// informational ("openai", "ollama", "compatible"); every provider must speak
// the OpenAI chat-completions wire format. Anthropic is supported only via an
// OpenAI-compatible proxy, not its native /v1/messages API.
type Config struct {
	Provider string `json:"provider"`
	Endpoint string `json:"endpoint"`
	Model    string `json:"model"`
	APIKey   string `json:"api_key,omitempty"`
	// HasKey is an output-only helper for the UI so we can tell the admin
	// a key is stored without returning the key itself.
	HasKey bool `json:"has_key"`
}

// Service is the AI query assistant service.
type Service struct {
	db     *nucleus.Client
	logger *slog.Logger
	client *http.Client
	// allow is the operator-declared set of private networks the endpoint
	// may live in; the client above was built with it.
	allow netsafe.Allow
	// Typed config seam for bounded provider tests; production loads Nucleus.
	generateConfig func(context.Context) (Config, error)
}

// NewService creates an AI query service.
func NewService(db *nucleus.Client, logger *slog.Logger) *Service {
	return NewServiceWithAllow(db, logger, endpointAllow())
}

// NewServiceWithAllow is NewService with an explicit destination allowlist.
//
// Security audit 2026-12 (O-4): the provider call goes through the SSRF
// guard (netsafe). The endpoint is admin-configured and the stored key rides
// every request to it as a Bearer token, so an endpoint pointed at an
// internal host would hand that key to whatever listens there — and the
// error text made the instance a port-scan oracle. The guard refuses
// loopback, RFC1918, link-local (cloud metadata) and CGNAT addresses at
// DIAL time, so a name that resolves public now and private later is caught
// too. allow is the operator's declared exception for an LLM that genuinely
// lives on a private network; empty is the public-only posture.
func NewServiceWithAllow(db *nucleus.Client, logger *slog.Logger, allow netsafe.Allow) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		db:     db,
		logger: logger,
		allow:  allow,
		client: netsafe.ClientWithAllow(30*time.Second, allow),
	}
}

// endpointAllow reads OBSERVE_AI_ENDPOINT_ALLOW_CIDRS. A malformed value is
// logged and IGNORED (the posture stays public-only), never half-applied.
func endpointAllow() netsafe.Allow {
	raw := strings.TrimSpace(os.Getenv(EndpointAllowEnv))
	if raw == "" {
		return nil
	}
	allow, err := netsafe.ParseAllow(raw)
	if err != nil {
		slog.Error(EndpointAllowEnv+" is malformed and was ignored; the AI endpoint stays limited to public addresses",
			"error", err)
		return nil
	}
	return allow
}

// privateEndpointHint tells an operator whose LLM is on a private network
// exactly which setting to reach for.
const privateEndpointHint = "to use an LLM endpoint on a private network (a local Ollama or an in-network gateway), list its address or CIDR in " + EndpointAllowEnv

// GetConfig returns the current AI config with the API key redacted
// (HasKey indicates whether one is stored).
func (s *Service) GetConfig(ctx context.Context) (Config, error) {
	raw, err := s.readSetting(ctx, settingsKey)
	if err != nil {
		return Config{}, err
	}
	if raw == "" {
		return Config{}, nil
	}
	var c Config
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return Config{}, fmt.Errorf("aiquery: parse config: %w", err)
	}
	return Config{
		Provider: c.Provider,
		Endpoint: c.Endpoint,
		Model:    c.Model,
		HasKey:   c.APIKey != "",
	}, nil
}

// withDefaults fills the endpoint and model an omitted field means.
func (c Config) withDefaults() Config {
	if c.Endpoint == "" {
		c.Endpoint = defaultURL
	}
	if c.Model == "" {
		c.Model = "gpt-4o-mini"
	}
	return c
}

// validateEndpoint refuses an endpoint that is not a clean http(s) URL, or
// one naming an address the guard would only ever block. A hostname that
// resolves to a private address is the dial-time guard's to catch.
func (s *Service) validateEndpoint(endpoint string) error {
	if err := netsafe.ValidateURL(endpoint); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidEndpoint, err)
	}
	if err := netsafe.ValidateDestination(endpoint, s.allow); err != nil {
		return fmt.Errorf("%w: %v; %s", ErrInvalidEndpoint, err, privateEndpointHint)
	}
	return nil
}

// endpointOrigin is the "scheme://host:port" a key is bound to: the place a
// request actually goes. Default ports are folded in, so "https://h" and
// "https://h:443" are one origin; the path is not part of it.
func endpointOrigin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return strings.ToLower(strings.TrimSpace(raw))
	}
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(strings.TrimSuffix(u.Hostname(), ".")) + ":" + port
}

// endpointOriginChanged reports whether moving the endpoint from stored to
// submitted means sending a stored key somewhere else: a different host, port
// or scheme. A downgrade from https to http on the same host counts — the
// key would start travelling in clear.
func endpointOriginChanged(stored, submitted string) bool {
	return endpointOrigin(Config{Endpoint: stored}.withDefaults().Endpoint) !=
		endpointOrigin(Config{Endpoint: submitted}.withDefaults().Endpoint)
}

// SetConfig persists the AI config.  Admin-only — the caller must enforce
// RBAC.  A blank APIKey preserves the existing key (so the admin can
// re-save the form without retyping it) — but only for the SAME endpoint
// origin. When the endpoint moves and the key field is left blank, the save
// is refused with ErrKeyRequired (security audit 2026-12, O-4): otherwise
// anyone holding an admin session could point the endpoint at a host they
// control and receive the stored LLM key as a Bearer token. R39 (round 4):
// if the existing key cannot be LOADED (read failure, decrypt failure), the
// update fails — the old code ignored the load error and proceeded with an
// empty key, turning a transient backend problem into silent credential
// deletion.
func (s *Service) SetConfig(ctx context.Context, cfg Config) error {
	cfg = cfg.withDefaults()
	if err := s.validateEndpoint(cfg.Endpoint); err != nil {
		return err
	}
	if cfg.APIKey == "" {
		// Preserve existing key on partial update — but only when the
		// existing key is actually loadable.
		existing, err := s.loadFullConfig(ctx)
		if err != nil {
			return fmt.Errorf("aiquery: cannot preserve existing API key: %w", err)
		}
		if existing.APIKey != "" && endpointOriginChanged(existing.Endpoint, cfg.Endpoint) {
			return fmt.Errorf("%w: the endpoint moved from %s to %s; re-enter the API key to confirm it may be sent to the new origin",
				ErrKeyRequired, endpointOrigin(existing.Endpoint), endpointOrigin(cfg.Endpoint))
		}
		cfg.APIKey = existing.APIKey
	}
	// Encrypt the API key at rest. Fail closed: refuse to persist a secret in
	// plaintext rather than silently leaking it into instance_settings.
	if cfg.APIKey != "" {
		enc, err := secretbox.Encrypt(cfg.APIKey)
		if err != nil {
			return fmt.Errorf("aiquery: cannot store API key: %w (set OBSERVE_SECRET_KEY)", err)
		}
		cfg.APIKey = enc
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return s.writeSetting(ctx, settingsKey, string(raw))
}

// loadFullConfig returns the config WITH the API key (for Generate);
// callers outside this package should use GetConfig which redacts it.
func (s *Service) loadFullConfig(ctx context.Context) (Config, error) {
	raw, err := s.readSetting(ctx, settingsKey)
	if err != nil || raw == "" {
		return Config{}, err
	}
	var c Config
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return Config{}, fmt.Errorf("aiquery: parse config: %w", err)
	}
	if c.APIKey != "" {
		dec, err := secretbox.Decrypt(c.APIKey)
		if err != nil {
			return Config{}, fmt.Errorf("aiquery: decrypt API key: %w", err)
		}
		c.APIKey = dec
	}
	return c, nil
}

// GenerateResult is the shape returned to the UI.
type GenerateResult struct {
	SQL       string `json:"sql"`
	Model     string `json:"model"`
	LatencyMs int64  `json:"latency_ms"`
	TokensIn  int    `json:"tokens_in,omitempty"`
	TokensOut int    `json:"tokens_out,omitempty"`
}

// Generate asks the configured LLM to translate question into SQL,
// using schemaCard as context. The returned SQL has been stripped of
// markdown fences but has NOT been validated — callers must run it
// through the explorer lexer before executing.
func (s *Service) Generate(ctx context.Context, question, schemaCard string) (GenerateResult, error) {
	release, err := admit(ctx, question)
	if err != nil {
		return GenerateResult{}, err
	}
	defer release()
	loadConfig := s.generateConfig
	if loadConfig == nil {
		loadConfig = s.loadFullConfig
	}
	cfg, err := loadConfig(ctx)
	if err != nil {
		return GenerateResult{}, err
	}
	if cfg.APIKey == "" {
		return GenerateResult{}, fmt.Errorf("aiquery: not configured (set AI provider + key at /settings/ai)")
	}
	cfg = cfg.withDefaults()
	// A stored endpoint predates this check (it was never validated before
	// security audit 2026-12, O-4), so it is checked here too: no userinfo,
	// no non-http(s) scheme. The address itself is the dial-time guard's.
	if err := netsafe.ValidateURL(cfg.Endpoint); err != nil {
		return GenerateResult{}, fmt.Errorf("%w: %v", ErrInvalidEndpoint, err)
	}

	systemPrompt := BuildSystemPrompt(schemaCard)
	reqBody := chatRequest{
		Model: cfg.Model,
		Messages: []chatMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: question},
		},
		Temperature: 0.2,
	}
	buf, err := json.Marshal(reqBody)
	if err != nil {
		return GenerateResult{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.Endpoint, bytes.NewReader(buf))
	if err != nil {
		return GenerateResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	// All supported providers speak the OpenAI chat-completions wire format
	// (Anthropic is reached via an OpenAI-compatible proxy, not directly), so
	// only the Bearer header is sent. Sending Anthropic-only headers here was
	// misleading: this code can neither build nor parse Anthropic's native API.
	req.Header.Set("Authorization", "Bearer "+cfg.APIKey)

	start := time.Now()
	resp, err := s.client.Do(req)
	if err != nil {
		if errors.Is(err, netsafe.ErrBlocked) {
			// Name the setting, never the address class detail: the error
			// is shown to every editor who asks a question.
			return GenerateResult{}, fmt.Errorf("aiquery: the configured endpoint is on a non-public network the SSRF guard refuses; %s", privateEndpointHint)
		}
		return GenerateResult{}, fmt.Errorf("aiquery: request: %w", err)
	}
	defer resp.Body.Close()

	// Bound the upstream body and do not reflect raw upstream content to the
	// caller (it can contain the provider's own error detail / echoed input).
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode >= 400 {
		// R40 (round 4): log status only. The bounded body can echo the
		// user's question or other provider-side sensitive detail; it is not
		// written to operational logs by default.
		s.logger.Error("aiquery upstream error", "status", resp.StatusCode)
		return GenerateResult{}, fmt.Errorf("aiquery: upstream returned %d", resp.StatusCode)
	}

	var parsed chatResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return GenerateResult{}, fmt.Errorf("aiquery: parse response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return GenerateResult{}, fmt.Errorf("aiquery: empty response")
	}

	raw := parsed.Choices[0].Message.Content
	sql := PostProcess(raw)

	return GenerateResult{
		SQL:       sql,
		Model:     cfg.Model,
		LatencyMs: time.Since(start).Milliseconds(),
		TokensIn:  parsed.Usage.PromptTokens,
		TokensOut: parsed.Usage.CompletionTokens,
	}, nil
}

// ---- OpenAI chat-completions wire types ----

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Temperature float32       `json:"temperature,omitempty"`
}

type chatUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

type chatResponse struct {
	Choices []struct {
		Message chatMessage `json:"message"`
	} `json:"choices"`
	Usage chatUsage `json:"usage"`
}

// PostProcess strips markdown code fences and surrounding prose so only
// raw SQL remains. Defensive against providers that ignore the
// "SQL only" instruction.
func PostProcess(raw string) string {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	s = strings.TrimPrefix(s, "```")
	// Strip the trailing fence.
	if idx := strings.LastIndex(s, "```"); idx != -1 {
		s = s[:idx]
	}
	s = strings.TrimSpace(s)
	// Strip a leading "sql" language tag (the only tag we emit/expect),
	// whether the code follows on the same line or the next. We don't strip an
	// arbitrary leading word because "```SELECT 1```" has no language tag and
	// SELECT must survive.
	if low := strings.ToLower(s); strings.HasPrefix(low, "sql") {
		rest := s[3:]
		if rest == "" || rest[0] == ' ' || rest[0] == '\t' || rest[0] == '\n' || rest[0] == '\r' {
			s = strings.TrimSpace(rest)
		}
	}
	return strings.TrimSpace(s)
}

// WarnRefusedEndpoint logs, once at startup, when the stored endpoint is one
// the guard will refuse (an endpoint saved before the guard existed, on a
// private network that is not allowlisted). Without it the first sign would
// be an editor's failed question. It only reports; the guard is unchanged.
func (s *Service) WarnRefusedEndpoint(ctx context.Context) {
	cfg, err := s.GetConfig(ctx)
	if err != nil || cfg.Endpoint == "" {
		return
	}
	if err := s.validateEndpoint(cfg.withDefaults().Endpoint); err != nil {
		s.logger.Warn("AI query endpoint will be refused by the SSRF guard; fix it at /settings or allow its network",
			"endpoint", endpointOrigin(cfg.Endpoint), "err", err.Error())
	}
}

// ---- settings persistence ----

func (s *Service) readSetting(ctx context.Context, key string) (string, error) {
	type row struct {
		Value string `db:"value"`
	}
	rows, err := nucleus.Query[row](ctx, s.db.SQL(),
		"SELECT value FROM instance_settings WHERE key = $1 ORDER BY updated_at DESC LIMIT 1",
		key)
	if err != nil {
		return "", fmt.Errorf("aiquery: read setting: %w", err)
	}
	if len(rows) == 0 {
		return "", nil
	}
	return rows[0].Value, nil
}

func (s *Service) writeSetting(ctx context.Context, key, value string) error {
	now := time.Now().UnixMilli()
	// MergeTree append-style upsert: insert a new version; read side
	// picks the newest row by updated_at. updated_at doubles as the
	// version, so the stamp is strictly-monotonic per key (the 70f6eff
	// version-tie defect): two writes to the same key inside one
	// millisecond must not tie, or the newest-row read resolves the older
	// value. The prior is read first; a first insert gets the clock
	// verbatim.
	type row struct {
		UpdatedAt int64 `db:"updated_at"`
	}
	prior := int64(0)
	rows, err := nucleus.Query[row](ctx, s.db.SQL(),
		"SELECT updated_at FROM instance_settings WHERE key = $1 ORDER BY updated_at DESC LIMIT 1",
		key)
	if err != nil {
		return fmt.Errorf("aiquery: write setting lookup: %w", err)
	}
	if len(rows) > 0 {
		prior = rows[0].UpdatedAt
	}
	next := now
	if prior+1 > next {
		next = prior + 1
	}
	_, err = s.db.SQL().Exec(ctx,
		"INSERT INTO instance_settings (key, value, updated_at) VALUES ($1, $2, $3)",
		key, value, dbutil.IntParam(next))
	if err != nil {
		return fmt.Errorf("aiquery: write setting: %w", err)
	}
	return nil
}
