package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/neutron-build/neutron/go/neutronauth"
	"github.com/neutron-build/neutron/go/nucleus"

	"github.com/useteploy/teploy-observe/internal/principals"
)

// AuthService handles JWT token management, local principal authentication,
// and API key validation.
//
// Since audit F03/F05 (migration 040) every identity - the bootstrap admin,
// managed users, and issuer-namespaced OIDC subjects - lives in the single
// principals store; this service mints and validates tokens against it.
type AuthService struct {
	db          *nucleus.Client
	store       *principals.Store
	jwtSecret   string
	logger      *slog.Logger
	oidcEnabled bool
	// credentialMu serializes credential mutations (bootstrap, password
	// change, administrative reset). AUD-005 (round 2): the read-verify-write
	// sequences derived token_version+1 from a row read outside any
	// serialization boundary, so two concurrent changes could both write the
	// same version — a token minted between them then survived the second
	// revocation. A process-wide mutex is the documented single-writer
	// mitigation; observe runs one instance per database.
	credentialMu sync.Mutex
	// keysChanged (OnAPIKeysChanged) runs after an API key is minted or
	// revoked, so an in-memory key index can reload.
	keysChanged func(context.Context)
	// localCount and bootstrapClaimSet are the two reads that decide an
	// install's bootstrap state: accessState (hence every dashboard gate),
	// the startup reconciliation, and the guards in EnsureAdmin and
	// RecoverAdmin. They are fields so that this decision table runs without
	// an engine. A store-backed test only executes in the integration jobs,
	// which leaves a gate that can only be tested there unverified by a
	// plain `go test ./...` — and this gate is what stands between an
	// anonymous caller and the dashboard.
	localCount        func(context.Context) (int64, error)
	bootstrapClaimSet func(context.Context) (bool, error)
	// lockedSeen hands the locked-state log to the first caller that
	// observes it in this process (noteLocked).
	lockedSeen sync.Once
}

// Principals exposes the shared principal store so services that manage user
// records (platform user management) mutate the same store, under the same
// write serialization, that authentication reads from.
func (s *AuthService) Principals() *principals.Store { return s.store }

// SetOIDCEnabled records whether OIDC SSO is configured. When it is, the
// first-run grace period (open access while the install has never been set
// up) is disabled — SSO provides a way to authenticate, so the surface must
// not be left open.
func (s *AuthService) SetOIDCEnabled(v bool) { s.oidcEnabled = v }

// OIDCEnabled reports whether OIDC SSO is configured.
func (s *AuthService) OIDCEnabled() bool { return s.oidcEnabled }

// Role constants.
const (
	RoleAdmin  = "admin"
	RoleEditor = "editor"
	RoleViewer = "viewer"
)

// normalizeRole returns a known role or RoleViewer if unrecognized.
func normalizeRole(r string) string {
	switch r {
	case RoleAdmin, RoleEditor, RoleViewer:
		return r
	default:
		return RoleViewer
	}
}

// countRow is used for COUNT queries.
type countRow struct {
	Count int64 `db:"count"`
}

// NewAuthService creates a new AuthService. If jwtSecret is empty, a random
// 32-byte hex secret is generated.
func NewAuthService(db *nucleus.Client, jwtSecret string, logger *slog.Logger) *AuthService {
	if jwtSecret == "" {
		b := make([]byte, 32)
		rand.Read(b)
		jwtSecret = hex.EncodeToString(b)
		// Observe has no production-mode switch to refuse start on, so this
		// is a loud warning rather than a hard failure: every restart signs
		// out every user, and replicas cannot verify each other's tokens.
		logger.Warn("SECURITY: OBSERVE_JWT_SECRET is not set — using a random per-process JWT secret. Every restart invalidates all sessions and multiple instances will reject each other's tokens. Set OBSERVE_JWT_SECRET (32+ random characters, e.g. `openssl rand -hex 32`) for any real deployment.")
	}
	store := principals.NewStore(db)
	return &AuthService{
		db:         db,
		store:      store,
		jwtSecret:  jwtSecret,
		logger:     logger,
		localCount: store.CountLocal,
		bootstrapClaimSet: func(ctx context.Context) (bool, error) {
			return kvBootstrapClaimSet(ctx, db)
		},
	}
}

// kvBootstrapClaimSet is the production read behind bootstrapClaimSet: the
// claim key's presence. KV.Get answers nil for a missing key; anything else
// — including a store that cannot answer — is an error, so an unreadable KV
// store is never mistaken for "never set up".
func kvBootstrapClaimSet(ctx context.Context, db *nucleus.Client) (bool, error) {
	value, err := db.KV().Get(ctx, bootstrapClaimKey)
	if err != nil {
		return false, fmt.Errorf("auth: read bootstrap claim: %w", err)
	}
	return value != nil, nil
}

// SessionTTL is the lifetime of a browser session token. Sessions are
// idle-sliding: JWTAuthMiddleware re-mints a token older than
// SessionRenewAfter on use, so an active user is never logged out and an
// idle one expires SessionTTL after their last renewal.
const SessionTTL = 30 * 24 * time.Hour

// SessionRenewAfter bounds renewal to roughly once a day per session.
const SessionRenewAfter = 24 * time.Hour

// GenerateToken creates a signed JWT with a SessionTTL expiry. role is stored
// in the token so middleware can enforce RBAC without hitting the database
// on every request. tokenVersion is embedded so JWTAuthMiddleware can detect
// revocation: any credential or role change on the principal bumps its
// token_version in the principals store, and any token minted before that
// bump is rejected on its next use even though it hasn't expired. Every
// principal - local and OIDC - is versioned since migration 040 (F05).
func (s *AuthService) GenerateToken(userID, username, role string, tokenVersion int64) (string, error) {
	claims := neutronauth.Claims{
		"sub":      userID,
		"username": username,
		"role":     normalizeRole(role),
		"tv":       tokenVersion,
	}
	return neutronauth.GenerateToken(claims, s.jwtSecret, SessionTTL)
}

// RenewToken mints a fresh session token for a principal from its CURRENT
// row (role and token_version), or "" when the principal no longer exists.
func (s *AuthService) RenewToken(ctx context.Context, userID string) (string, error) {
	p, err := s.store.ByID(ctx, userID)
	if err != nil || p == nil {
		return "", err
	}
	return s.GenerateToken(p.ID, p.Username, p.Role, p.TokenVersion)
}

// CurrentTokenVersion returns the live token_version for a principal. Used by
// JWTAuthMiddleware to check a token's embedded "tv" claim against current
// state on every request — the actual revocation check. A principal with no
// row (a pre-040 "oidc:<sub>" token) is an error, i.e. revoked.
func (s *AuthService) CurrentTokenVersion(ctx context.Context, userID string) (int64, error) {
	return s.store.TokenVersionByID(ctx, userID)
}

// ValidateToken verifies a JWT and returns the claims.
func (s *AuthService) ValidateToken(tokenStr string) (neutronauth.Claims, error) {
	return neutronauth.ParseToken(tokenStr, s.jwtSecret)
}

// StreamTicketTTL is how long a minted stream ticket lives. Tickets are
// accepted at connection-open time only, so the TTL has to cover a user
// clicking "export" or opening a log tail - not the duration of the stream
// or download itself. Two minutes is deliberately far under the general
// session token lifetime: a ticket leaking into a URL is compromised material for
// minutes, not a day (AUD-008).
const StreamTicketTTL = 2 * time.Minute

// StreamTicketAudience marks a token as a single-purpose stream ticket.
// Tokens carrying it are rejected everywhere except the ?ticket= query
// parameter on their bound route prefix; and ONLY tokens carrying it are
// accepted there (a normal access JWT in a query string is rejected - the
// AUD-008 fix proper).
const StreamTicketAudience = "observe-stream"

// StreamTicketRoutes lists the route prefixes a ticket may be minted for
// and accepted on: the EventSource and download paths that cannot set
// Authorization headers. Keep in sync with queryTicketAllowedPaths.
var StreamTicketRoutes = []string{
	"/api/v1/export",
	"/api/v1/logs/stream",
	"/api/v1/live",
	"/api/v1/stats/live",
	// F38: the replay player's <img> elements cannot carry headers; they
	// ride a per-snapshot ticket minted for the asset proxy route.
	"/api/v1/replay-assets",
}

// StreamTicketRouteValid reports whether route is a mintable stream route.
func StreamTicketRouteValid(route string) bool {
	for _, r := range StreamTicketRoutes {
		if r == route {
			return true
		}
	}
	return false
}

// GenerateStreamTicket mints a short-lived single-purpose ticket bound to
// one route prefix (AUD-008). base must be the validated claims of an
// authenticated principal; the ticket copies sub/username/role and the
// CURRENT token_version so the standard revocation check applies to ticket
// use as well (a revoked session cannot keep streaming on an old ticket).
func (s *AuthService) GenerateStreamTicket(base neutronauth.Claims, route string, tokenVersion int64) (string, error) {
	sub, _ := base["sub"].(string)
	username, _ := base["username"].(string)
	role, _ := base["role"].(string)
	claims := neutronauth.Claims{
		"aud":      StreamTicketAudience,
		"sub":      sub,
		"username": username,
		"role":     normalizeRole(role),
		"tv":       tokenVersion,
		"route":    route,
	}
	return neutronauth.GenerateToken(claims, s.jwtSecret, StreamTicketTTL)
}

// bootstrapClaimKey is the durable record that this install has been set
// up. EnsureAdmin takes it atomically before inserting the first admin row,
// MarkBootstrapped takes it for an account created any other way, and
// nothing deletes it. accessState reads it next to the principal count,
// because the count alone cannot tell a never-set-up install from a set-up
// one whose account rows are gone. Backups do not carry it (they carry the
// tables), which is why startup backfills it for a restored install.
const bootstrapClaimKey = "auth:bootstrap_admin_claimed"

// EnsureAdmin creates the initial admin principal if the install has never
// been set up: no local principal exists and the claim is free. It returns
// true if it created one. On a set-up install it returns false whether or
// not account rows remain — the setup wizard calls this, and a wizard that
// could re-run on an install that lost its rows would hand it to whoever
// arrived first. (RecoverAdmin is the startup-only way back into that
// state.) The caller is responsible for surfacing a generated password —
// EnsureAdmin never logs the password itself. The id is freshly generated
// (pre-040 admin_users ids were carried across by the migration's backfill;
// this path only runs on an unclaimed install, so there is nothing to carry).
func (s *AuthService) EnsureAdmin(ctx context.Context, username, password string) (bool, error) {
	s.credentialMu.Lock()
	defer s.credentialMu.Unlock()

	count, err := s.localCount(ctx)
	if err != nil {
		return false, fmt.Errorf("auth: check admin users: %w", err)
	}
	if count > 0 {
		return false, nil
	}

	if err := ValidatePassword(password); err != nil {
		return false, err
	}

	// The COUNT-then-INSERT above is a classic check-then-act race: two
	// concurrent first-run requests can both observe zero rows and both
	// insert, creating two initial admins. KV.SetNX is the real atomicity
	// boundary — only the request that wins the claim proceeds. Released on
	// insert failure so a transient error doesn't permanently brick
	// bootstrap; a hard crash between the claim and the insert (a narrow
	// window around one fast INSERT) would leave the claim set with no row
	// created. That is the locked state of accessState: the install stays
	// closed until it is restarted with OBSERVE_ADMIN_PASSWORD set, which
	// recreates the admin (ReconcileBootstrap) — rare enough for a
	// once-ever bootstrap operation not to warrant a TTL-based auto-release,
	// which SetNX doesn't support anyway.
	claimed, err := s.db.KV().SetNX(ctx, bootstrapClaimKey, []byte("1"))
	if err != nil {
		return false, fmt.Errorf("auth: claim bootstrap: %w", err)
	}
	if !claimed {
		return false, nil
	}

	hash, err := hashPassword(password)
	if err != nil {
		// Never insert an empty hash — that would create an admin nobody can
		// log into (and that fails open in any "no real hash" check).
		s.releaseBootstrapClaim("hash failure")
		return false, err
	}

	if err := s.insertAdminRow(ctx, username, hash); err != nil {
		s.releaseBootstrapClaim("insert failure")
		return false, err
	}

	s.logger.Info("created initial admin user", "username", username)
	return true, nil
}

// insertAdminRow writes the one account shape both bootstrap paths create
// (first run in EnsureAdmin, recovery in RecoverAdmin): a local principal
// with the admin role and the bootstrap origin.
func (s *AuthService) insertAdminRow(ctx context.Context, username, passwordHash string) error {
	if _, err := s.store.CreateLocal(ctx, username, "", passwordHash, RoleAdmin, "", principals.OriginAdmin); err != nil {
		return fmt.Errorf("auth: create default admin: %w", err)
	}
	return nil
}

// Login validates credentials and returns a JWT token. Any local principal —
// the bootstrap admin and, since migration 040, managed users too — can
// authenticate here (audit F03: managed users previously landed in a separate
// table no login path read).
func (s *AuthService) Login(ctx context.Context, username, password string) (string, error) {
	p, err := s.store.LocalByUsername(ctx, username)
	if err != nil || p == nil {
		// Run a bcrypt comparison against a fixed dummy hash even when the
		// user doesn't exist, so the response time doesn't leak username
		// existence.
		checkPassword(password, missHash())
		if err != nil {
			// The store could not answer: not a wrong password, so the
			// caller must not count it against the account.
			return "", fmt.Errorf("%w: %w", ErrAuthUnavailable, err)
		}
		return "", fmt.Errorf("auth: invalid credentials")
	}

	if !checkPassword(password, p.PasswordHash) {
		return "", fmt.Errorf("auth: invalid credentials")
	}
	s.upgradeHash(ctx, p.ID, p.PasswordHash, password)

	return s.GenerateToken(p.ID, p.Username, p.Role, p.TokenVersion)
}

// LoginDeviceStamp returns a fingerprint of username's current credential:
// its principal id, token_version and stored password hash. It changes when
// the password is changed or reset and when the account's sessions are
// revoked (both bump token_version), so a sign-in device cookie bound to it
// stops being honoured then. "" with a nil error means no such local
// account. The value is a digest; it does not reveal the hash.
func (s *AuthService) LoginDeviceStamp(ctx context.Context, username string) (string, error) {
	p, err := s.store.LocalByUsername(ctx, username)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrAuthUnavailable, err)
	}
	if p == nil {
		return "", nil
	}
	h := sha256.New()
	fmt.Fprintf(h, "observe login device stamp v1\x00%s\x00%d\x00%s", p.ID, p.TokenVersion, p.PasswordHash)
	return hex.EncodeToString(h.Sum(nil)), nil
}

// upgradeHash rehashes a just-verified password whose stored hash is below
// principals.BcryptCost. Best effort: a failure only logs (the old hash keeps
// working and the next login retries), and token_version is left alone so no
// session is revoked.
func (s *AuthService) upgradeHash(ctx context.Context, id, oldHash, password string) {
	cost, err := bcrypt.Cost([]byte(oldHash))
	if err != nil || cost >= principals.BcryptCost {
		return
	}
	newHash, err := hashPassword(password)
	if err != nil {
		s.logger.Warn("auth: password rehash failed", "err", err)
		return
	}
	s.credentialMu.Lock()
	defer s.credentialMu.Unlock()
	if err := s.store.RehashPassword(ctx, id, oldHash, newHash); err != nil {
		s.logger.Warn("auth: storing rehashed password failed", "err", err)
		return
	}
	s.logger.Info("auth: upgraded password hash", "from_cost", cost, "to_cost", principals.BcryptCost)
}

// accessState is what an auth gate concluded about the install.
type accessState int

const (
	// accessEnforced is the normal state: a request must carry a valid
	// session. Every install with a local account is in it, and so is every
	// install with SSO configured.
	accessEnforced accessState = iota
	// accessGrace is the first-run grace period: the install has never been
	// set up (no local account, no bootstrap claim), so unauthenticated
	// requests are admitted while the operator runs the setup wizard.
	accessGrace
	// accessLocked is an install that was set up but has no local account
	// left. Nobody can hold a valid session, so nothing is admitted.
	accessLocked
)

// accessState decides how the dashboard gates treat a request. It is the
// only place the first-run grace period is decided.
//
// Two facts are read because either alone is wrong. The gates used to ask
// only whether a local account row existed, which made "never set up"
// indistinguishable from "set up, then lost every account row" (a manual
// DELETE, a restore that dropped them): the second silently reopened the
// dashboard to whoever arrived first, and offered the setup wizard again. A
// count that briefly reads zero did the same. The bootstrap claim is the
// durable record that setup happened, and it outlives the rows.
//
// The count is read first in every case, so a store that cannot answer
// stops the request before any credential is looked at. With SSO configured
// the answer is enforced whatever the count says — SSO is a way to
// authenticate, so such an install is never open, and never locked either —
// and an install with accounts is enforced too; neither consults the claim,
// so only an install that reads zero accounts pays for the second read.
//
// Any read failure is returned alongside accessEnforced. An unreadable store
// must never read as grace; callers refuse on the error, and one that
// ignored it would still land on the closed state.
func (s *AuthService) accessState(ctx context.Context) (accessState, error) {
	if s.localCount == nil || s.bootstrapClaimSet == nil {
		// Only an AuthService built without NewAuthService lacks its reads.
		// Refuse, rather than panic inside the gate.
		return accessEnforced, fmt.Errorf("auth: gate reads are not wired")
	}
	count, err := s.localCount(ctx)
	if err != nil {
		return accessEnforced, fmt.Errorf("auth: count local principals: %w", err)
	}
	if count > 0 || s.OIDCEnabled() {
		return accessEnforced, nil
	}
	claimed, err := s.bootstrapClaimSet(ctx)
	if err != nil {
		return accessEnforced, err
	}
	if !claimed {
		return accessGrace, nil
	}
	return accessLocked, nil
}

// InGracePeriod reports whether the install is in its first-run grace
// period (accessGrace): it has never been set up, and SSO is off. The setup
// wizard is offered in this state and no other. The error is returned, not
// swallowed as false, for the same reason accessState returns it: callers
// fail CLOSED on a store outage — treating a query failure as "no accounts
// → grace period" once let a store outage bypass authentication entirely.
func (s *AuthService) InGracePeriod(ctx context.Context) (bool, error) {
	state, err := s.accessState(ctx)
	return state == accessGrace, err
}

// LockedMessage is what a locked install answers every dashboard request
// with, and the way out. Recovery is a restart with a password in the
// environment, so it needs access to the host and can never be triggered by
// a request.
const LockedMessage = "no accounts exist on a configured install; restart with OBSERVE_ADMIN_PASSWORD set to recreate the admin"

// noteLocked logs the locked state the first time this process observes it.
// Startup calls it when the install is already locked at boot; the gates
// call it when the account rows disappear under a running process, which no
// boot log would mention until the next restart.
func (s *AuthService) noteLocked() {
	s.lockedSeen.Do(func() {
		s.logger.Error("auth: install is locked — it was set up before but has no local account, so every dashboard request is refused",
			"recovery", LockedMessage)
	})
}

// MarkBootstrapped takes the bootstrap claim unless it is already taken. A
// path that creates a local account outside EnsureAdmin calls it once the
// row exists, so "an account exists" and "the install is marked as set up"
// cannot drift apart: an install with accounts but no claim is exactly what
// the old gate took for a fresh one once the rows were gone. Startup calls
// it for installs that predate the claim, and for restores.
//
// A failure is logged here as well as returned: the handlers that call it
// answer with a fixed message, and the cause belongs in the server log.
func (s *AuthService) MarkBootstrapped(ctx context.Context) error {
	if _, err := s.db.KV().SetNX(ctx, bootstrapClaimKey, []byte("1")); err != nil {
		err = fmt.Errorf("auth: claim bootstrap: %w", err)
		s.logger.Error("auth: could not mark the install as set up — an account exists without the setup claim; "+
			"startup backfills it at the next restart", "err", err)
		return err
	}
	return nil
}

// RecoverAdmin recreates the admin on a locked install — set up before (the
// claim is taken) but with no local account left — and returns true if it
// created one. It returns false on any other install: with accounts there
// is nothing to recover, and one that was never set up is EnsureAdmin's.
//
// Only startup calls it, with the password the operator put in the
// environment. The setup wizard keeps going through EnsureAdmin, which
// refuses a claimed install, so losing the account rows never reopens
// public setup; this is the one way back, and it runs before the listener
// is open. A password change on a live account is ChangePassword's job and
// is untouched here.
func (s *AuthService) RecoverAdmin(ctx context.Context, username, password string) (bool, error) {
	s.credentialMu.Lock()
	defer s.credentialMu.Unlock()

	if err := ValidatePassword(password); err != nil {
		return false, err
	}
	count, err := s.localCount(ctx)
	if err != nil {
		return false, fmt.Errorf("auth: check admin users: %w", err)
	}
	if count > 0 {
		return false, nil
	}
	claimed, err := s.bootstrapClaimSet(ctx)
	if err != nil {
		return false, err
	}
	if !claimed {
		return false, nil
	}

	hash, err := hashPassword(password)
	if err != nil {
		return false, err
	}
	if err := s.insertAdminRow(ctx, username, hash); err != nil {
		return false, err
	}

	s.logger.Warn("auth: re-provisioned the admin on a locked install (it was set up before but had no local account)",
		"username", username)
	return true, nil
}

// bootstrapAction is what startup does about an install's accounts, decided
// from what it read by bootstrapPlan.
type bootstrapAction int

const (
	bootstrapNothing  bootstrapAction = iota // accounts exist and the install is marked
	bootstrapBackfill                        // accounts exist, the mark is missing
	bootstrapSeed                            // never set up, a password was supplied
	bootstrapWizard                          // never set up, the wizard will create it
	bootstrapRecover                         // locked, a password was supplied
	bootstrapLocked                          // locked, and nothing can create an account
)

// bootstrapPlan is the startup decision as a pure function of what was read,
// so every branch is testable without an engine.
func bootstrapPlan(localCount int64, claimed, passwordSet bool) bootstrapAction {
	switch {
	case localCount > 0:
		if claimed {
			return bootstrapNothing
		}
		return bootstrapBackfill
	case !claimed:
		if passwordSet {
			return bootstrapSeed
		}
		return bootstrapWizard
	case passwordSet:
		return bootstrapRecover
	default:
		return bootstrapLocked
	}
}

// ReconcileBootstrap runs once at startup, before the listener opens, and
// leaves the install in a state accessState can trust:
//
//   - accounts exist but the claim is missing — an install that predates the
//     claim, or one rebuilt from a backup (archives carry the tables, not
//     the key): take the claim. Unmarked, the install would be taken for
//     never set up the moment its account rows went missing.
//   - never set up: create the admin when a password was supplied, else
//     leave it to the setup wizard — the only state the wizard is offered in.
//   - locked: recreate the admin when a password was supplied, otherwise log
//     the recovery. The password comes from the process environment, so this
//     is a host-level action, not something a request can reach.
//
// username and password are the OBSERVE_ADMIN_USER / OBSERVE_ADMIN_PASSWORD
// settings; an empty password means unset. Every failure is returned:
// startup exits on it rather than serve with the install's state unknown.
func (s *AuthService) ReconcileBootstrap(ctx context.Context, username, password string) error {
	count, err := s.localCount(ctx)
	if err != nil {
		return fmt.Errorf("auth: count local principals: %w", err)
	}
	claimed, err := s.bootstrapClaimSet(ctx)
	if err != nil {
		return err
	}

	switch bootstrapPlan(count, claimed, password != "") {
	case bootstrapBackfill:
		if err := s.MarkBootstrapped(ctx); err != nil {
			return err
		}
		s.logger.Info("auth: marked an existing install as set up (its accounts predate the setup claim)")
	case bootstrapSeed:
		if _, err := s.EnsureAdmin(ctx, username, password); err != nil {
			return err
		}
	case bootstrapRecover:
		created, err := s.RecoverAdmin(ctx, username, password)
		if err != nil {
			return err
		}
		if !created {
			// RecoverAdmin re-reads what was just read here. Disagreeing
			// means the store answered differently twice in a row: do not
			// guess which answer was right.
			return fmt.Errorf("auth: the install read as locked and then as not locked during startup")
		}
	case bootstrapLocked:
		if !s.OIDCEnabled() {
			s.noteLocked()
		}
	}
	// bootstrapNothing and bootstrapWizard need no action.
	return nil
}

// ChangePassword updates the password for the given principal ID and revokes
// every outstanding token (the version bump). OIDC principals have no
// password and are refused.
func (s *AuthService) ChangePassword(ctx context.Context, userID, currentPassword, newPassword string) error {
	// AUD-005: the whole read-verify-write sequence runs under the shared
	// credential mutex so a concurrent change/reset cannot derive its
	// replacement from the same prior row.
	s.credentialMu.Lock()
	defer s.credentialMu.Unlock()

	p, err := s.store.ByID(ctx, userID)
	if err != nil || p == nil || p.Kind != principals.KindLocal {
		return fmt.Errorf("user not found")
	}
	if !checkPassword(currentPassword, p.PasswordHash) {
		return fmt.Errorf("current password is incorrect")
	}
	if err := ValidatePassword(newPassword); err != nil {
		return err
	}
	newHash, err := hashPassword(newPassword)
	if err != nil {
		return err
	}

	// The store's DELETE+INSERT replacement runs in one transaction with a
	// monotonic version stamp and bumps token_version, so JWTs issued before
	// this change stop working on their next use (OBS-011) and an insert
	// failure can no longer leave the account deleted (the sole admin locked
	// out of the entire instance). expectHash is the row this change
	// verified against; a concurrent writer that moved it is refused loudly
	// instead of being silently overwritten.
	_, err = s.store.ReplacePassword(ctx, userID, p.PasswordHash, newHash)
	return err
}

// ForceResetAdminPassword replaces the first local admin's password. Used by
// the OBSERVE_RESET_ADMIN_PASSWORD startup escape hatch. Token revocation
// (token_version bump) comes with the replacement, as in ChangePassword.
func (s *AuthService) ForceResetAdminPassword(ctx context.Context, password string) error {
	// AUD-005: serialized against ChangePassword/EnsureAdmin for the same
	// lost-update reason.
	s.credentialMu.Lock()
	defer s.credentialMu.Unlock()

	if err := ValidatePassword(password); err != nil {
		return err
	}
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}

	p, err := s.store.FirstLocalAdmin(ctx)
	if err != nil {
		return fmt.Errorf("auth: first-admin lookup failed: %w", err)
	}
	if p == nil {
		return fmt.Errorf("auth: no admin user found to reset")
	}

	_, err = s.store.ReplacePassword(ctx, p.ID, "", hash)
	return err
}

// RevokeSessions retires every outstanding JWT for a principal — local or
// OIDC — by bumping its token_version (audit F05's admin operation; before
// the principal store there was no row behind an SSO session to revoke).
func (s *AuthService) RevokeSessions(ctx context.Context, userID string) error {
	return s.store.RevokeSessions(ctx, userID)
}

// maxPasswordBytes is bcrypt's hard input ceiling — GenerateFromPassword errors
// beyond it. Callers must reject longer passwords rather than store the empty
// hash the error path used to produce (which silently locked accounts out).
const maxPasswordBytes = 72

// minPasswordBytes is the shared minimum. AUD-009 (round 2): the setup
// handler enforced a minimum EnsureAdmin did not, so env-provisioned and
// startup-reset paths accepted weaker passwords than the wizard. One
// policy function now backs every password entry point.
const minPasswordBytes = 8

// ValidatePassword is the single password policy for setup, environment
// provisioning, password changes, administrative reset, and (since F03 made
// them login-capable) user-management invites (AUD-009).
func ValidatePassword(password string) error {
	if len(password) < minPasswordBytes {
		return fmt.Errorf("password must be at least %d characters", minPasswordBytes)
	}
	if len(password) > maxPasswordBytes {
		return fmt.Errorf("password must be at most %d bytes", maxPasswordBytes)
	}
	return nil
}

// releaseBootstrapClaim deletes the bootstrap claim key with a context
// detached from the caller's. AUD-003 (round 2): the error paths used to
// delete with the request context, which may already be canceled by the
// time the insert fails — leaving the claim set with no admin row, which
// locks a never-used install out of its own setup (accessLocked). The full
// atomic fix (claim record containing the account) stays deferred with the
// F03 principal store's follow-ups.
func (s *AuthService) releaseBootstrapClaim(reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := s.db.KV().Delete(ctx, bootstrapClaimKey); err != nil {
		s.logger.Error("auth: releasing the bootstrap claim failed — the install is locked until it is restarted with "+
			"OBSERVE_ADMIN_PASSWORD set, or the `auth:bootstrap_admin_claimed` KV key is deleted by hand",
			"reason", reason, "err", err)
	}
}

// missHash returns a bcrypt hash (of a random string) at the current
// principals.BcryptCost, compared against on a nonexistent-user login so it
// spends the same CPU as a real one, removing the timing side-channel that
// would otherwise reveal which usernames exist. Built once, lazily.
var missHash = sync.OnceValue(func() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	h, err := bcrypt.GenerateFromPassword([]byte(hex.EncodeToString(b)), principals.BcryptCost)
	if err != nil {
		return "$2a$10$N9qo8uLOickgx2ZMRZoMye1J7.6FkVqI3rR0pQ1bQ8XfQ9qK0e2C"
	}
	return string(h)
})

func hashPassword(password string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), principals.BcryptCost)
	if err != nil {
		return "", fmt.Errorf("auth: hash password: %w", err)
	}
	return string(hash), nil
}

func checkPassword(password, hash string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
}

func generateID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// RandomSecret returns a 48-hex-char (24-byte) random string, for generating a
// secret/salt/password that wasn't supplied via config.
func RandomSecret() string {
	b := make([]byte, 24)
	rand.Read(b)
	return hex.EncodeToString(b)
}
