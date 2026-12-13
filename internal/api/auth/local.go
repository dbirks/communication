package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/dbirks/communication/internal/api"
)

// This file is the local profile's identity path (ADR-0096 L-D4): one stable
// principal, no account, no identity provider. A launch secret minted by
// `communication local` is exchanged, once, for the same HttpOnly session cookie
// the OIDC callback issues — the exchange is the only new thing here, and
// everything downstream of it (sessions, CSRF, authorization) is today's code
// unchanged.
//
// The secret is deliberately single-use and short-lived: it rides a query string,
// so browser history and any log that prints a full URL can see it. Hashing it,
// consuming it on first redemption, expiring the window and adding `secret` to
// the log-redaction pattern are what keep that URL worth one login and nothing
// more.

// LocalLaunchSecretTTL bounds the redemption window of a launch secret: from the
// moment the Service is created, or from the last re-mint. Ten minutes is long
// enough for a browser to be launched and hand the URL over, and short enough
// that a printed URL nobody opened stops being a login.
const LocalLaunchSecretTTL = 10 * time.Minute

// LocalConfig is the identity of a local install: the one principal it signs in,
// and the secret that signs it in once. It is a field of Config that
// ConfigFromEnv never sets, which is the whole point — team mode cannot be
// talked into it by an environment variable.
type LocalConfig struct {
	// Secret is the one-use launch secret in plaintext: 32 random bytes as
	// base64url, minted by the caller. Only its sha256 is kept in memory, and
	// the copy in the URL this secret came from is dead once redeemed.
	Secret string
	// Subject is the stable local subject (ADR-0096 L-D4: derived from the
	// install, so "local" for a fresh data dir). It is an identity key, paired
	// with Issuer.
	Subject string
	// Issuer is the synthetic identity key this principal is stored under
	// ("local://communication"). It names no discoverable provider: nothing here
	// ever goes looking for a discovery document at it.
	Issuer string
	// DisplayName is what the profile shows; empty means DefaultLocalDisplayName.
	DisplayName string
	// SessionTTL is the local session lifetime; zero means
	// DefaultLocalSessionTTL (30 days), because a local browser has no IdP to be
	// sent back to when a session ends.
	SessionTTL time.Duration
	// MintTokenHash is sha256 of the bearer token `POST /auth/local/mint` accepts
	// to get a fresh launch URL from a running server. nil disables re-minting.
	// The command keeps the token itself in the data dir at 0600, so a second
	// `communication local` invocation can ask the first for a new link instead
	// of starting a second server.
	MintTokenHash []byte
}

// LocalEnabled reports whether a Service runs the local profile.
func (s *Service) LocalEnabled() bool { return s.cfg.LocalEnabled() }

// LocalLoginURL is the browser URL that redeems a launch secret: the exact string
// `communication local` prints and hands to the browser, built from the same
// PublicURL every other redirect in this package uses.
func (c Config) LocalLoginURL(secret string) (string, error) {
	if c.Local == nil {
		return "", errors.New("auth: no local configuration")
	}
	if strings.TrimSpace(secret) == "" {
		return "", errors.New("auth: local login URL needs a secret")
	}
	if err := c.Validate(); err != nil {
		return "", err
	}
	return strings.TrimSuffix(c.PublicURL, "/") + "/auth/local?secret=" +
		url.QueryEscape(secret), nil
}

// localDisplayName is the users.display_name the local principal is stored with.
func (l LocalConfig) displayName() string {
	if v := strings.TrimSpace(l.DisplayName); v != "" {
		return v
	}
	return DefaultLocalDisplayName
}

// newLocalState hashes the configured launch secret and starts its redemption
// window, which begins at Service creation: the secret was minted moments before
// the command built this Service, so the window covers exactly the time between
// printing the URL and the browser presenting it.
func newLocalState(l *LocalConfig) *localState {
	now := time.Now
	return &localState{
		secretHash: secretHash(l.Secret),
		expiresAt:  now().Add(LocalLaunchSecretTTL),
		mintHash:   copyHash(l.MintTokenHash),
		now:        now,
	}
}

// setLocalClock replaces the clock the redemption window is read against. It is
// unexported and exists for tests: expiring a ten-minute window must be provable
// without waiting for one.
func (s *Service) setLocalClock(now func() time.Time) {
	if s.local != nil {
		s.local.mu.Lock()
		s.local.now = now
		s.local.mu.Unlock()
	}
}

// redeem consumes the live launch secret if secret presents it. It is one-use by
// construction: the hash is cleared under the mutex in the same critical section
// as the comparison, so two concurrent requests carrying the same URL open at
// most one session.
func (st *localState) redeem(secret string) bool {
	if st == nil || secret == "" {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.secretHash) == 0 {
		return false // already redeemed
	}
	if !st.now().Before(st.expiresAt) {
		return false // expired; the hash stays put, so nothing is revealed about it
	}
	if subtle.ConstantTimeCompare(st.secretHash, secretHash(secret)) != 1 {
		return false
	}
	st.secretHash = nil
	return true
}

// remint replaces the launch secret with a freshly minted one and restarts the
// redemption window. It returns the new plaintext, which is the only moment it
// exists outside a hash.
func (st *localState) remint() (string, error) {
	if st == nil {
		return "", errors.New("auth: local mode is not configured")
	}
	secret, err := randomToken(32)
	if err != nil {
		return "", err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.secretHash = secretHash(secret)
	st.expiresAt = st.now().Add(LocalLaunchSecretTTL)
	return secret, nil
}

// allowMint reports whether a bearer token may ask for a new launch secret.
func (st *localState) allowMint(token string) bool {
	if st == nil || len(st.mintHash) == 0 || token == "" {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return subtle.ConstantTimeCompare(st.mintHash, secretHash(token)) == 1
}

// handleLocalLogin exchanges a one-use launch secret for a session. Success is a
// 302 to the (sanitized) return path with the session cookie set; every failure
// is a 401 that says what to do next, and never says whether the secret was
// wrong, used or merely old — those are the same fact to whoever is asking.
//
// The whole-server guard is api restrictLoopback (Config.LoopbackPort), which covers
// every route of a local server and additionally matches the bound port. This
// handler still repeats the port-independent half of it (api.RequestOverLoopback)
// because that guard is opt-in and this route is the one that turns a URL into an
// admin session: a local-mode Service mounted on a Server built without
// LoopbackPort — a test harness, a future caller, a mis-wired command — must not
// answer a launch-secret exchange arriving from a LAN peer under a hostile Host.
func (s *Service) handleLocalLogin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	// Nothing here is cacheable, and a cached redirect would replay a dead
	// secret: this response carries a Set-Cookie and a one-time URL.
	w.Header().Set("Cache-Control", "no-store")
	if !localPeerAllowed(w, r, s) {
		return
	}
	if s.cfg.Local == nil {
		// Registered only in local mode; refuse rather than 500 if a caller
		// mounts the route on a team-mode Service.
		localLoginRefused(w, r, s)
		return
	}
	if !s.local.redeem(r.URL.Query().Get("secret")) {
		localLoginRefused(w, r, s)
		return
	}
	// From here the secret is spent. If the store cannot be reached, no session
	// exists and the URL in the browser can never work again, so the answer says
	// to go get a new one rather than leaving the user on a dead link.
	userID, err := s.localPrincipal(ctx)
	if err != nil {
		localSignInFailed(w, r, s, err)
		return
	}
	if err := s.startSession(ctx, w, userID); err != nil {
		localSignInFailed(w, r, s, err)
		return
	}
	s.log.InfoContext(ctx, "local login succeeded", "user_id", userID)
	http.Redirect(w, r, SanitizeReturnTo(r.URL.Query().Get("return_to")), http.StatusFound)
}

// handleLocalMint answers a running local server's one authorized re-mint: prove
// the bearer mint token, get a fresh launch URL. It exists because the launch
// secret is single-use and the session outlives it — without it, a second
// `communication local` invocation could only fail or start a competing server.
//
// The caller proves a 0600 file in the data dir, not a session, so this route is
// public (no session, no CSRF): a mint URL is a login URL, so it is answered only
// over loopback (the same half-guard handleLocalLogin applies, and restrictLoopback
// on top of it), and a process on the same machine without that file still cannot
// mint a login.
func (s *Service) handleLocalMint(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !localPeerAllowed(w, r, s) {
		return
	}
	token, ok := bearerToken(r.Header.Get("Authorization"))
	if !ok || !s.local.allowMint(token) {
		// Debug, not Warn: this route is deliberately unthrottled (a per-IP throttle
		// on loopback throttles the whole machine, and a 32-byte bearer is not
		// guessable), so a Warn here would let any local process flood the log.
		s.log.DebugContext(r.Context(), "local mint refused", "reason", "bad bearer token")
		api.WriteProblem(w, http.StatusUnauthorized, "Mint Token Invalid",
			"Expected the local profile's mint token.")
		return
	}
	secret, err := s.local.remint()
	if err != nil {
		s.serverError(w, r, "local mint", err)
		return
	}
	loginURL, err := s.cfg.LocalLoginURL(secret)
	if err != nil {
		s.serverError(w, r, "local mint", err)
		return
	}
	s.log.InfoContext(r.Context(), "local launch secret re-minted")
	api.WriteJSON(w, http.StatusOK, map[string]string{"url": loginURL})
}

// localPrincipal resolves the one local user, idempotently: the row is created by
// the command before serve starts, and this path only ever reads it — through
// UpsertOIDCUser, because that is the existing (issuer, subject) mapping, it is
// grant-only on admin, and it keeps the audit trail (users.last_login_at) and
// GET /api/v1/me working untouched.
func (s *Service) localPrincipal(ctx context.Context) (string, error) {
	l := s.cfg.Local
	if l == nil {
		return "", errors.New("auth: no local configuration")
	}
	if s.store == nil {
		return "", errors.New("auth: no session store configured")
	}
	org, err := s.store.DefaultOrganization(ctx)
	if err != nil {
		return "", fmt.Errorf("auth: default organization: %w", err)
	}
	user, err := s.store.UpsertOIDCUser(ctx, org.ID, l.Issuer, l.Subject,
		l.displayName(), "", "", true)
	if err != nil {
		return "", fmt.Errorf("auth: local user: %w", err)
	}
	return user.ID, nil
}

// localPeerAllowed is the handler's own copy of the local guard's port-independent
// half. It answers exactly what restrictLoopback answers — 421 Misdirected
// Request, no body, nothing echoed — and reports false so the caller stops. The
// port match restrictLoopback adds is not available here: a Service does not know
// the port its Server bound.
//
// A refusal is logged at Debug, not Warn: reaching this line means either a probe
// (free, and this route is deliberately unthrottled) or a server mounted without
// the real guard, which its owner sees as a 421 on every route anyway.
func localPeerAllowed(w http.ResponseWriter, r *http.Request, s *Service) bool {
	if api.RequestOverLoopback(r) {
		return true
	}
	s.log.DebugContext(r.Context(), "local auth refused outside the loopback guard")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusMisdirectedRequest)
	return false
}

// localSignInFailed answers the failure that is not the caller's fault and not
// retryable with the same URL: the secret was good, is now spent, and the store did
// not answer, so no session exists. The generic problem+json 500 would leave the
// user staring at a link that can never work; this names the thing to run.
func localSignInFailed(w http.ResponseWriter, r *http.Request, s *Service, err error) {
	s.log.ErrorContext(r.Context(), "local login failed after the secret was consumed",
		"detail", redactErr(err))
	const msg = "Sign-in failed. Run `communication local` again to get a new link."
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = w.Write([]byte(msg))
}

// localLoginRefused is the one failure answer of the local login route: plain
// text, no detail about why, and the instruction that actually resolves it.
func localLoginRefused(w http.ResponseWriter, r *http.Request, s *Service) {
	s.log.WarnContext(r.Context(), "local login refused", "reason", "used, wrong or expired secret")
	const msg = "This sign-in link was already used or has expired. " +
		"Run `communication local` again to get a new one."
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(msg))
}

// secretHash is the only form of a launch or mint secret this package keeps.
func secretHash(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

// copyHash clones a configured hash so a caller mutating its own slice later
// cannot change what the server compares against.
func copyHash(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

// bearerToken splits an `Authorization: Bearer <token>` header, case-insensitively
// on the scheme as RFC 7235 requires.
func bearerToken(header string) (string, bool) {
	const prefix = "bearer "
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return "", false
	}
	token := strings.TrimSpace(header[len(prefix):])
	return token, token != ""
}
