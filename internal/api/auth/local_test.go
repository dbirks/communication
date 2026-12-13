package auth

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dbirks/communication/internal/api"
	"github.com/dbirks/communication/internal/store/postgres"
)

// fakeIdentity is the in-memory stand-in for *postgres.IdentityStore: enough of
// the (issuer, subject) mapping and of the session table for the identity path to
// be exercised without a database. It mirrors the real store's refusals (empty
// keys, grant-only admin, hash-only sessions) rather than waving them through, so
// a test that is green here is not green because the fake is friendlier than
// Postgres.
type fakeIdentity struct {
	mu         sync.Mutex
	org        postgres.Organization
	users      map[string]postgres.User // keyed issuer|subject
	sessions   map[string]fakeSession   // keyed hex(tokenHash)
	next       int
	upserts    int
	lastUpsert upsertCall
}

type fakeSession struct {
	userID  string
	csrf    string
	expires time.Time
}

type upsertCall struct {
	orgID, issuer, subject, displayName, email, avatarURL string
	makeAdmin                                             bool
}

func newFakeIdentity() *fakeIdentity {
	return &fakeIdentity{
		org:      postgres.Organization{ID: "org-1", Slug: "default", Name: "Default"},
		users:    map[string]postgres.User{},
		sessions: map[string]fakeSession{},
	}
}

func (f *fakeIdentity) DefaultOrganization(context.Context) (postgres.Organization, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.org, nil
}

func (f *fakeIdentity) UpsertOIDCUser(_ context.Context, orgID, issuer, subject,
	displayName, email, avatarURL string, makeAdmin bool) (postgres.User, error) {
	if orgID == "" || issuer == "" || subject == "" || displayName == "" {
		return postgres.User{}, errors.New("fake: UpsertOIDCUser requires org, issuer, subject and display name")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.upserts++
	f.lastUpsert = upsertCall{orgID: orgID, issuer: issuer, subject: subject,
		displayName: displayName, email: email, avatarURL: avatarURL, makeAdmin: makeAdmin}
	key := issuer + "|" + subject
	u, ok := f.users[key]
	if !ok {
		f.next++
		u = postgres.User{ID: fmt.Sprintf("user-%d", f.next), OrganizationID: orgID}
	}
	// is_org_admin is grant-only, exactly as the real upsert writes it.
	u.DisplayName, u.Email, u.AvatarURL = displayName, email, avatarURL
	u.IsOrgAdmin = u.IsOrgAdmin || makeAdmin
	f.users[key] = u
	return u, nil
}

func (f *fakeIdentity) CreateSession(_ context.Context, tokenHash []byte,
	userID, csrf string, expires time.Time) error {
	if len(tokenHash) != 32 || userID == "" || csrf == "" || expires.IsZero() {
		return errors.New("fake: CreateSession requires token hash, user, csrf and expiry")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions[hex.EncodeToString(tokenHash)] = fakeSession{userID: userID, csrf: csrf, expires: expires}
	return nil
}

func (f *fakeIdentity) SessionUser(_ context.Context, tokenHash []byte) (postgres.User, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sessions[hex.EncodeToString(tokenHash)]
	if !ok || s.expires.Before(time.Now()) {
		return postgres.User{}, "", postgres.ErrNotFound
	}
	for _, u := range f.users {
		if u.ID == s.userID {
			return u, s.csrf, nil
		}
	}
	return postgres.User{}, "", postgres.ErrNotFound
}

func (f *fakeIdentity) DeleteSession(_ context.Context, tokenHash []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.sessions, hex.EncodeToString(tokenHash))
	return nil
}

func (f *fakeIdentity) ListOrgUsers(_ context.Context, orgID string) ([]postgres.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []postgres.User
	for _, u := range f.users {
		if u.OrganizationID == orgID {
			out = append(out, u)
		}
	}
	return out, nil
}

// The login-state and avatar methods are on no path these tests take; they exist
// so the fake satisfies the same interface production's store does, and they fail
// loudly the moment a test starts depending on one.
func (f *fakeIdentity) SaveLoginState(context.Context, postgres.LoginState) error {
	return errors.New("fake: SaveLoginState is not reachable without an OIDC handshake")
}

func (f *fakeIdentity) TakeLoginState(context.Context, string) (postgres.LoginState, error) {
	return postgres.LoginState{}, errors.New("fake: TakeLoginState is not reachable without an OIDC handshake")
}

func (f *fakeIdentity) SaveUserAvatar(context.Context, string, string, []byte) (postgres.UserAvatar, error) {
	return postgres.UserAvatar{}, errors.New("fake: SaveUserAvatar is unused here")
}

func (f *fakeIdentity) EnsureUserAvatarURL(context.Context, string) (bool, error) {
	return false, errors.New("fake: EnsureUserAvatarURL is unused here")
}

func (f *fakeIdentity) GetUserAvatar(context.Context, string) (postgres.UserAvatar, error) {
	return postgres.UserAvatar{}, postgres.ErrNotFound
}

func (f *fakeIdentity) sessionCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sessions)
}

func (f *fakeIdentity) hasSession(token string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.sessions[hex.EncodeToString(sessionHash(token))]
	return ok
}

func (f *fakeIdentity) onlySessionCSRF() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sessions {
		return s.csrf
	}
	return ""
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// --- configuration -------------------------------------------------------

func TestValidateLocalProfile(t *testing.T) {
	enabled := func(l *LocalConfig) Config {
		return Config{PublicURL: "http://127.0.0.1:34567", CookieSecure: false, Local: l}
	}
	valid := &LocalConfig{Secret: "s3cret", Subject: "local", Issuer: "local://communication"}

	t.Run("local with no issuer or client id is the point", func(t *testing.T) {
		if err := enabled(valid).Validate(); err != nil {
			t.Fatalf("Validate() = %v, want nil", err)
		}
	})
	t.Run("local still needs PublicURL", func(t *testing.T) {
		c := enabled(valid)
		c.PublicURL = ""
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), EnvPublicURL) {
			t.Fatalf("Validate() = %v, want a PublicURL refusal", err)
		}
	})
	t.Run("local needs a launch secret", func(t *testing.T) {
		c := enabled(&LocalConfig{Subject: "local", Issuer: "local://communication"})
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "launch secret") {
			t.Fatalf("Validate() = %v, want a secret refusal", err)
		}
	})
	t.Run("local needs a subject and an identity key", func(t *testing.T) {
		c := enabled(&LocalConfig{Secret: "s"})
		if err := c.Validate(); err == nil ||
			!strings.Contains(err.Error(), "local subject") || !strings.Contains(err.Error(), "local issuer") {
			t.Fatalf("Validate() = %v, want subject and issuer refusals", err)
		}
	})
	t.Run("local with a Secure cookie is a broken login", func(t *testing.T) {
		c := enabled(valid)
		c.CookieSecure = true
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "CookieSecure") {
			t.Fatalf("Validate() = %v, want a CookieSecure refusal", err)
		}
	})
	t.Run("local cannot also name OIDC providers", func(t *testing.T) {
		c := enabled(valid)
		c.Providers = []Provider{{ID: "work", Issuer: "https://idp.example", ClientID: "cid"}}
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "providers") {
			t.Fatalf("Validate() = %v, want a provider-list refusal", err)
		}
	})
	t.Run("local PublicURL must be absolute", func(t *testing.T) {
		c := enabled(valid)
		c.PublicURL = "127.0.0.1:34567"
		if err := c.Validate(); err == nil {
			t.Fatal("Validate() = nil, want an absolute-URL refusal")
		}
	})
	t.Run("team mode is unchanged", func(t *testing.T) {
		// The pre-ADR-0096 contract, spelled out: no issuer or no client id is
		// still a refusal, and so is a missing PublicURL.
		if err := (Config{}).Validate(); err == nil {
			t.Fatal("Validate() = nil, want the team-mode refusal")
		} else if !strings.Contains(err.Error(), EnvIssuer) || !strings.Contains(err.Error(), EnvClientID) {
			t.Fatalf("Validate() = %v, want issuer and client id named", err)
		}
		team := Config{Issuer: "https://idp.example", ClientID: "cid"}
		if err := team.Validate(); err == nil || !strings.Contains(err.Error(), EnvPublicURL) {
			t.Fatalf("Validate() = %v, want PublicURL named", err)
		}
		if err := (Config{Issuer: "https://idp.example", ClientID: "cid",
			PublicURL: "https://app.example"}).Validate(); err != nil {
			t.Fatalf("team Validate() = %v, want nil", err)
		}
		// A team config that merely carries an empty Providers list behaves as
		// today too (providers are validated by the same rules as before).
		if err := (Config{PublicURL: "https://app.example",
			Providers: []Provider{{ID: "bad id", Issuer: "https://i", ClientID: "c"}}}).Validate(); err == nil {
			t.Fatal("bad provider id accepted, want the pre-existing refusal")
		}
	})
}

func TestSessionTTLOrDefaultLocal(t *testing.T) {
	local := Config{PublicURL: "http://127.0.0.1:1",
		Local: &LocalConfig{Secret: "s", Subject: "local", Issuer: "local://x"}}
	if got := local.SessionTTLOrDefault(); got != DefaultLocalSessionTTL {
		t.Errorf("local default = %v, want %v", got, DefaultLocalSessionTTL)
	}
	// Config.SessionTTL is not consulted in local mode: a caller that pastes the
	// team defaults into a local Config must not shorten a local session.
	if got := (Config{PublicURL: "http://127.0.0.1:1", SessionTTL: 12 * time.Hour,
		Local: &LocalConfig{Secret: "s", Subject: "local", Issuer: "local://x"}}).SessionTTLOrDefault(); got != DefaultLocalSessionTTL {
		t.Errorf("local with Config.SessionTTL = %v, want %v", got, DefaultLocalSessionTTL)
	}
	local.Local.SessionTTL = time.Hour
	if got := local.SessionTTLOrDefault(); got != time.Hour {
		t.Errorf("local SessionTTL = %v, want 1h", got)
	}
	// Team mode keeps today's numbers exactly.
	team := Config{PublicURL: "https://x", Issuer: "https://i", ClientID: "c"}
	if got := team.SessionTTLOrDefault(); got != DefaultSessionTTL {
		t.Errorf("team default = %v, want %v", got, DefaultSessionTTL)
	}
	team.SessionTTL = 2 * time.Hour
	if got := team.SessionTTLOrDefault(); got != 2*time.Hour {
		t.Errorf("team SessionTTL = %v, want 2h", got)
	}
}

func TestConfigFromEnvNeverBuildsLocalMode(t *testing.T) {
	for _, k := range []string{EnvIssuer, EnvBrowserIssuer, EnvClientID, EnvClientSecret,
		EnvPublicURL, EnvCookieSecure, EnvBootstrapAdminSubjects, EnvProvidersFile} {
		t.Setenv(k, "")
	}
	// Every env var cleared: today's refusal, and no local mode.
	cfg, err := ConfigFromEnv()
	if err == nil {
		t.Fatalf("ConfigFromEnv() = %+v, want the missing-configuration error", cfg)
	}
	if cfg.Local != nil {
		t.Fatalf("ConfigFromEnv().Local = %+v, want nil", cfg.Local)
	}
	if !strings.Contains(err.Error(), EnvIssuer) || !strings.Contains(err.Error(), EnvClientID) {
		t.Fatalf("ConfigFromEnv() error = %v, want issuer and client id named", err)
	}

	// And a fully-populated team environment still cannot reach it.
	t.Setenv(EnvIssuer, "https://idp.example/default")
	t.Setenv(EnvClientID, "cid")
	t.Setenv(EnvPublicURL, "https://app.example")
	t.Setenv(EnvCookieSecure, "false")
	cfg, err = ConfigFromEnv()
	if err != nil {
		t.Fatalf("ConfigFromEnv() = %v", err)
	}
	if cfg.Local != nil {
		t.Fatalf("ConfigFromEnv().Local = %+v, want nil: env must never build local mode", cfg.Local)
	}
	if cfg.LocalEnabled() {
		t.Fatal("LocalEnabled() disagreed with a nil Local")
	}
}

func TestLocalLoginURL(t *testing.T) {
	c := Config{PublicURL: "http://127.0.0.1:34567",
		Local: &LocalConfig{Secret: "s", Subject: "local", Issuer: "local://x"}}
	got, err := c.LocalLoginURL("abc123")
	if err != nil {
		t.Fatalf("LocalLoginURL: %v", err)
	}
	if want := "http://127.0.0.1:34567/auth/local?secret=abc123"; got != want {
		t.Fatalf("LocalLoginURL() = %q, want %q", got, want)
	}
	if _, err := (Config{Local: &LocalConfig{}}).LocalLoginURL("x"); err == nil {
		t.Fatal("LocalLoginURL with no PublicURL = nil error")
	}
	if _, err := c.LocalLoginURL("  "); err == nil {
		t.Fatal("LocalLoginURL with no secret = nil error")
	}
}

// --- the exchange --------------------------------------------------------

// loopbackPeer is the address a local server is reached from. httptest.NewRequest
// defaults the peer to TEST-NET-1 (192.0.2.1:1234), which the local profile now
// refuses outright, so the request helpers below stand in for the loopback
// connection production has. A test that wants to arrive from elsewhere names its
// own peer (see TestLocalHandlersRefuse...).
const loopbackPeer = "127.0.0.1:55555"

// overLoopback fills in the peer address for a request the caller did not set one
// on, which is how every ordinary local-mode test reaches the server.
func overLoopback(req *http.Request) *http.Request {
	if req.RemoteAddr == "" || strings.HasPrefix(req.RemoteAddr, "192.0.2.") {
		req.RemoteAddr = loopbackPeer
	}
	return req
}

// localService builds a Service in local mode around a fake store, plus the
// production handler chain it is mounted on. Note the chain: it is built with
// LoopbackPort zero, so api restrictLoopback is off and what answers these requests
// is the handler's own guard (TestLocalHandlersRefuse...). Production turns the
// outer guard on too.
func localService(t *testing.T, secret string, mintToken string) (*Service, *fakeIdentity, *api.Server) {
	t.Helper()
	fake := newFakeIdentity()
	svc, srv := localServiceWith(t, secret, mintToken, fake)
	return svc, fake, srv
}

// localServiceWith is the same mount over a caller-supplied store.
func localServiceWith(t *testing.T, secret string, mintToken string,
	store IdentityStore) (*Service, *api.Server) {
	t.Helper()
	cfg := Config{
		PublicURL:    "http://127.0.0.1:34567",
		CookieSecure: false,
		Local: &LocalConfig{
			Secret:        secret,
			Subject:       "local",
			Issuer:        "local://communication",
			MintTokenHash: mintHashFor(t, mintToken),
		},
	}
	svc := New(cfg, store, nil)
	srv := api.New(api.Config{ReplicaName: "local", Version: "test",
		PublicURL: cfg.PublicURL, Logger: discardLogger()}, nil, svc, nil)
	svc.Register(srv)
	return svc, srv
}

func mintHashFor(t *testing.T, mintToken string) []byte {
	t.Helper()
	if mintToken == "" {
		return nil
	}
	return secretHash(mintToken)
}

func get(t *testing.T, h http.Handler, target string) *httptest.ResponseRecorder {
	t.Helper()
	return doReq(t, h, httptest.NewRequest(http.MethodGet, target, nil))
}

// doReq is the same round trip with a request the caller built itself, for the
// routes that are not plain GETs. It arrives over loopback unless the caller named
// another peer (see overLoopback).
func doReq(t *testing.T, h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, overLoopback(req))
	return rec
}

func TestLocalLoginExchangesSecretForSession(t *testing.T) {
	const secret = "launch-secret-value"
	svc, fake, srv := localService(t, secret, "")

	rec := get(t, srv, "http://127.0.0.1:34567/auth/local?secret="+secret)
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302 (body %s)", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Location"); got != "/" {
		t.Errorf("Location = %q, want /", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("Set-Cookie count = %d, want 1", len(cookies))
	}
	ck := cookies[0]
	if ck.Name != CookieName {
		t.Fatalf("cookie = %q, want %q", ck.Name, CookieName)
	}
	if !ck.HttpOnly {
		t.Error("cookie is not HttpOnly")
	}
	if ck.Secure {
		t.Error("cookie has Secure: local mode speaks plain http on loopback")
	}
	if ck.SameSite != http.SameSiteLaxMode {
		t.Errorf("SameSite = %v, want Lax", ck.SameSite)
	}
	if ck.Path != "/" {
		t.Errorf("Path = %q, want /", ck.Path)
	}
	if ck.MaxAge != int(DefaultLocalSessionTTL.Seconds()) {
		t.Errorf("MaxAge = %d, want %d (30 days)", ck.MaxAge, int(DefaultLocalSessionTTL.Seconds()))
	}
	if raw := rec.Header().Get("Set-Cookie"); strings.Contains(strings.ToLower(raw), "secure") {
		t.Errorf("Set-Cookie carries Secure: %q", raw)
	}

	// The store saw only the hash, and the identity upsert used the local keys with
	// an admin grant.
	if fake.sessionCount() != 1 {
		t.Fatalf("session rows = %d, want 1", fake.sessionCount())
	}
	if !fake.hasSession(ck.Value) {
		t.Error("the stored session row is not sha256(cookie token)")
	}
	if fake.lastUpsert.issuer != "local://communication" || fake.lastUpsert.subject != "local" ||
		fake.lastUpsert.displayName != DefaultLocalDisplayName || !fake.lastUpsert.makeAdmin ||
		fake.lastUpsert.orgID != "org-1" {
		t.Fatalf("upsert = %+v, want the local principal as an org admin", fake.lastUpsert)
	}
	if fake.upserts != 1 {
		t.Fatalf("upsert calls = %d, want 1", fake.upserts)
	}

	// The cookie is an ordinary session from here on: Authenticate resolves it to an
	// org-admin principal carrying the stored CSRF token.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:34567/api/v1/me", nil)
	req.AddCookie(ck)
	p, err := svc.Authenticate(req)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if !p.IsOrgAdmin || p.UserID != "user-1" || p.CSRFToken == "" {
		t.Fatalf("principal = %+v, want the local org admin with a csrf token", p)
	}
	if p.CSRFToken != fake.onlySessionCSRF() {
		t.Error("the csrf token the principal carries is not the stored one")
	}
	if got := svc.issuerHost(); got != "" {
		t.Errorf("issuerHost = %q, want \"\": a local session names no provider", got)
	}
}

func TestLocalLoginRefusals(t *testing.T) {
	const secret = "launch-secret-value"
	const wantBody = "This sign-in link was already used or has expired. " +
		"Run `communication local` again to get a new one."

	t.Run("wrong secret", func(t *testing.T) {
		_, fake, srv := localService(t, secret, "")
		rec := get(t, srv, "http://127.0.0.1:34567/auth/local?secret=not-it")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
		if rec.Body.String() != wantBody {
			t.Errorf("body = %q, want the fixed sentence", rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
			t.Errorf("content-type = %q, want text/plain", ct)
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		if fake.sessionCount() != 0 {
			t.Errorf("sessions = %d, want 0", fake.sessionCount())
		}
	})

	t.Run("no secret at all", func(t *testing.T) {
		_, fake, srv := localService(t, secret, "")
		rec := get(t, srv, "http://127.0.0.1:34567/auth/local")
		if rec.Code != http.StatusUnauthorized || fake.sessionCount() != 0 {
			t.Fatalf("status = %d, sessions = %d; want 401 and no session", rec.Code, fake.sessionCount())
		}
	})

	t.Run("second use of the same secret", func(t *testing.T) {
		_, fake, srv := localService(t, secret, "")
		if rec := get(t, srv, "http://127.0.0.1:34567/auth/local?secret="+secret); rec.Code != http.StatusFound {
			t.Fatalf("first use status = %d, want 302", rec.Code)
		}
		rec := get(t, srv, "http://127.0.0.1:34567/auth/local?secret="+secret)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("second use status = %d, want 401", rec.Code)
		}
		if fake.sessionCount() != 1 {
			t.Fatalf("sessions = %d, want the one the first use opened", fake.sessionCount())
		}
	})

	t.Run("concurrent double redemption opens one session", func(t *testing.T) {
		_, fake, srv := localService(t, secret, "")
		var found int32
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if get(t, srv, "http://127.0.0.1:34567/auth/local?secret="+secret).Code == http.StatusFound {
					atomic.AddInt32(&found, 1)
				}
			}()
		}
		wg.Wait()
		if found != 1 {
			t.Errorf("302 responses = %d, want exactly 1", found)
		}
		if n := fake.sessionCount(); n != 1 {
			t.Errorf("sessions = %d, want 1", n)
		}
	})

	t.Run("expired window", func(t *testing.T) {
		svc, fake, srv := localService(t, secret, "")
		base := time.Now()
		svc.setLocalClock(func() time.Time { return base.Add(LocalLaunchSecretTTL + time.Second) })
		rec := get(t, srv, "http://127.0.0.1:34567/auth/local?secret="+secret)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 after the window", rec.Code)
		}
		if fake.sessionCount() != 0 {
			t.Fatalf("sessions = %d, want 0", fake.sessionCount())
		}
		// Inside the window it works, which proves the refusal above was the clock and
		// not a broken comparison.
		svc.setLocalClock(func() time.Time { return base.Add(time.Second) })
		if rec := get(t, srv, "http://127.0.0.1:34567/auth/local?secret="+secret); rec.Code != http.StatusFound {
			t.Fatalf("status = %d inside the window, want 302", rec.Code)
		}
	})

	t.Run("return_to is sanitized", func(t *testing.T) {
		for _, tc := range []struct{ in, want string }{
			{"//evil.example", "/"},
			{`/\evil.example`, "/"},
			{"https://evil.example/x", "/"},
			{"", "/"},
			{"/projects/1", "/projects/1"},
		} {
			_, _, srv := localService(t, secret, "")
			rec := get(t, srv, "http://127.0.0.1:34567/auth/local?secret="+secret+
				"&return_to="+url.QueryEscape(tc.in))
			if rec.Code != http.StatusFound {
				t.Fatalf("return_to %q status = %d, want 302", tc.in, rec.Code)
			}
			if got := rec.Header().Get("Location"); got != tc.want {
				t.Errorf("return_to %q -> Location %q, want %q", tc.in, got, tc.want)
			}
		}
	})

	t.Run("team mode registers no local route", func(t *testing.T) {
		srv := teamServer(t)
		if rec := get(t, srv, "https://app.example/auth/local?secret=x"); rec.Code != http.StatusNotFound {
			t.Fatalf("team mode GET /auth/local status = %d, want 404", rec.Code)
		}
	})
}

// --- the guard the handlers own -----------------------------------------

// TestLocalHandlersRefuseRequestsThatDidNotArriveOverLoopback is finding 1: the
// whole-server guard is opt-in (api.Config.LoopbackPort) and the Service is not, so
// a local-mode Service mounted on a Server with LoopbackPort zero — this mount, a
// test harness, a future caller that wires it wrong — must still refuse the
// launch-secret exchange and the mint to anyone who did not arrive over loopback
// under a loopback name. The concrete attack from the review: local-mode Service on
// :8080, POST /auth/local/mint with a guessed bearer from a LAN peer, throttled by
// nothing. Here it never reaches the token comparison.
func TestLocalHandlersRefuseRequestsThatDidNotArriveOverLoopback(t *testing.T) {
	const secret = "launch-secret-value"
	const mintToken = "mint-token-from-the-data-dir"

	probes := []struct {
		name       string
		method     string
		target     string
		host       string
		remoteAddr string
		authz      string // a valid mint bearer, to prove it is not consulted
	}{
		{name: "login from a routable peer", method: http.MethodGet,
			target: "http://127.0.0.1:34567/auth/local?secret=" + secret,
			host:   "127.0.0.1:34567", remoteAddr: "10.0.0.5:55555"},
		{name: "login from a peer that is not an address", method: http.MethodGet,
			target: "http://127.0.0.1:34567/auth/local?secret=" + secret,
			host:   "127.0.0.1:34567", remoteAddr: "not-an-address"},
		{name: "login under a rebound Host", method: http.MethodGet,
			target: "http://evil.example:34567/auth/local?secret=" + secret,
			host:   "evil.example:34567", remoteAddr: loopbackPeer},
		{name: "login under a non-loopback loopback address", method: http.MethodGet,
			target: "http://127.0.0.53:34567/auth/local?secret=" + secret,
			host:   "127.0.0.53:34567", remoteAddr: loopbackPeer},
		{name: "mint with the right bearer from a routable peer", method: http.MethodPost,
			target: "http://127.0.0.1:34567/auth/local/mint",
			host:   "127.0.0.1:34567", remoteAddr: "203.0.113.9:44444",
			authz: "Bearer " + mintToken},
		{name: "mint with the right bearer under a rebound Host", method: http.MethodPost,
			target: "http://evil.example:34567/auth/local/mint",
			host:   "evil.example:34567", remoteAddr: loopbackPeer,
			authz: "Bearer " + mintToken},
	}

	for _, p := range probes {
		t.Run(p.name, func(t *testing.T) {
			_, fake, srv := localService(t, secret, mintToken)
			req := httptest.NewRequest(p.method, p.target, nil)
			req.Host = p.host
			req.RemoteAddr = p.remoteAddr
			if p.authz != "" {
				req.Header.Set("Authorization", p.authz)
			}
			rec := doReq(t, srv, req)

			if rec.Code != http.StatusMisdirectedRequest {
				t.Fatalf("status = %d, want 421 (body %q)", rec.Code, rec.Body)
			}
			// The same answer the middleware gives: nothing echoed, nothing set.
			if rec.Body.Len() != 0 {
				t.Errorf("a 421 carried a body: %q", rec.Body.String())
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
			if rec.Header().Get("Set-Cookie") != "" {
				t.Errorf("a refused probe still got a session cookie: %q",
					rec.Header().Get("Set-Cookie"))
			}
			if n := fake.sessionCount(); n != 0 {
				t.Errorf("sessions = %d, want 0", n)
			}
			// A refusal must not spend the launch secret and must not rotate it: the
			// real user still has exactly one login left in the same URL.
			if got := get(t, srv, "http://127.0.0.1:34567/auth/local?secret="+secret); got.Code != http.StatusFound {
				t.Errorf("the secret died on a refused probe: status = %d, want 302", got.Code)
			}
		})
	}
}

// --- store outage after the secret was spent ----------------------------

// storeOutage is the transient failure the fake can be made to answer with.
var storeOutage = errors.New("fake: datastore unavailable")

// failingIdentity is a fakeIdentity whose reads or writes fail, standing in for the
// outage that can land between consuming the launch secret and writing the session.
type failingIdentity struct {
	*fakeIdentity
	failUpsert bool
	failCreate bool
}

func (f *failingIdentity) UpsertOIDCUser(ctx context.Context, orgID, issuer, subject,
	displayName, email, avatarURL string, makeAdmin bool) (postgres.User, error) {
	if f.failUpsert {
		return postgres.User{}, storeOutage
	}
	return f.fakeIdentity.UpsertOIDCUser(ctx, orgID, issuer, subject,
		displayName, email, avatarURL, makeAdmin)
}

func (f *failingIdentity) CreateSession(ctx context.Context, tokenHash []byte,
	userID, csrf string, expires time.Time) error {
	if f.failCreate {
		return storeOutage
	}
	return f.fakeIdentity.CreateSession(ctx, tokenHash, userID, csrf, expires)
}

// TestLocalLoginStoreFailurePointsAtTheCommand is finding 5: the secret is consumed
// before the store is consulted, so when the store fails the URL in the browser is
// already dead. The generic problem+json 500 left the user on a link that can never
// work; the answer now names the thing to run.
func TestLocalLoginStoreFailurePointsAtTheCommand(t *testing.T) {
	const secret = "launch-secret-value"
	const wantBody = "Sign-in failed. Run `communication local` again to get a new link."

	for _, tc := range []struct {
		name       string
		failUpsert bool
		failCreate bool
	}{
		{name: "user upsert fails", failUpsert: true},
		{name: "session write fails", failCreate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner := newFakeIdentity()
			broken := &failingIdentity{fakeIdentity: inner,
				failUpsert: tc.failUpsert, failCreate: tc.failCreate}
			_, srv := localServiceWith(t, secret, "", broken)

			rec := get(t, srv, "http://127.0.0.1:34567/auth/local?secret="+secret)
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500 (body %q)", rec.Code, rec.Body)
			}
			if rec.Body.String() != wantBody {
				t.Errorf("body = %q, want the sentence naming `communication local`",
					rec.Body.String())
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
				t.Errorf("content-type = %q, want text/plain", ct)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
			if rec.Header().Get("Set-Cookie") != "" {
				t.Errorf("a failed sign-in set a cookie: %q", rec.Header().Get("Set-Cookie"))
			}
			if n := inner.sessionCount(); n != 0 {
				t.Errorf("sessions = %d, want 0", n)
			}
			// The outage is not logged as a secret: redactErr runs on the detail.
			// And the secret really was spent, so the retry is the used-or-expired
			// answer rather than the outage one.
			rec = get(t, srv, "http://127.0.0.1:34567/auth/local?secret="+secret)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("retry status = %d, want 401: the spent secret was restored", rec.Code)
			}
		})
	}
}

// teamServer is today's deployment on the same fake store.
func teamServer(t *testing.T) *api.Server {
	t.Helper()
	svc := New(Config{Issuer: "https://idp.example", ClientID: "cid",
		PublicURL: "https://app.example"}, newFakeIdentity(), nil)
	srv := api.New(api.Config{PublicURL: "https://app.example", Logger: discardLogger()}, nil, svc, nil)
	svc.Register(srv)
	return srv
}

// --- the surface a local server exposes ---------------------------------

func TestLocalSurfaceReplacesTheOIDCOne(t *testing.T) {
	_, _, srv := localService(t, "launch-secret-value", "")

	for _, path := range []string{"/auth/login", "/auth/callback", "/auth/callback/default"} {
		rec := get(t, srv, "http://127.0.0.1:34567"+path)
		if rec.Code != http.StatusNotFound {
			t.Errorf("local mode GET %s status = %d, want 404 (not registered)", path, rec.Code)
		}
	}
	rec := get(t, srv, "http://127.0.0.1:34567/auth/providers")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /auth/providers status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	var body struct {
		Providers []providerListItem `json:"providers"`
		Local     *bool              `json:"local"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	if body.Local == nil || !*body.Local {
		t.Fatalf("body = %q, want local:true", rec.Body.String())
	}
	if body.Providers == nil || len(body.Providers) != 0 {
		t.Fatalf("providers = %v, want an empty list (never null: the UI maps it)", body.Providers)
	}
}

func TestTeamProvidersResponseIsUnchanged(t *testing.T) {
	// Today's contract is a bare JSON array (api/openapi.yaml pins it), so team mode
	// must keep answering with exactly that: no object wrapper, no new field.
	srv := teamServer(t)
	rec := get(t, srv, "https://app.example/auth/providers")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := strings.TrimSpace(rec.Body.String())
	if !strings.HasPrefix(body, "[") {
		t.Fatalf("body = %q, want the bare array team mode has always returned", body)
	}
	var items []providerListItem
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(items) != 1 || items[0].ID != DefaultProviderID {
		t.Fatalf("items = %+v, want the one synthesized default provider", items)
	}
	if strings.Contains(body, `"local"`) {
		t.Errorf("body = %q, want no local field in team mode", body)
	}
	// The local routes are absent, so there is nothing to probe.
	if rec := get(t, srv, "https://app.example/auth/local?secret=x"); rec.Code != http.StatusNotFound {
		t.Errorf("team GET /auth/local = %d, want 404", rec.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "https://app.example/auth/local/mint", nil)
	if rec := doReq(t, srv, req); rec.Code != http.StatusNotFound {
		t.Errorf("team POST /auth/local/mint = %d, want 404", rec.Code)
	}
}

// --- re-minting ---------------------------------------------------------

func TestLocalMint(t *testing.T) {
	const secret = "first-launch-secret"
	const mintToken = "mint-token-from-the-data-dir"
	const urlPrefix = "http://127.0.0.1:34567/auth/local?secret="

	post := func(t *testing.T, srv *api.Server, header map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:34567/auth/local/mint", nil)
		for k, v := range header {
			req.Header.Set(k, v)
		}
		return doReq(t, srv, req)
	}
	mintedSecret := func(t *testing.T, rec *httptest.ResponseRecorder) string {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("mint status = %d, want 200 (body %s)", rec.Code, rec.Body)
		}
		var body map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode %q: %v", rec.Body.String(), err)
		}
		if !strings.HasPrefix(body["url"], urlPrefix) {
			t.Fatalf("url = %q, want the local login URL", body["url"])
		}
		return strings.TrimPrefix(body["url"], urlPrefix)
	}

	t.Run("wrong or missing bearer token", func(t *testing.T) {
		_, fake, srv := localService(t, secret, mintToken)
		for _, h := range []map[string]string{
			{},
			{"Authorization": "Bearer nope"},
			{"Authorization": "Bearer " + mintToken + "x"},
			{"Authorization": mintToken},
			{"Authorization": "Basic " + mintToken},
			{"Authorization": "Bearer "},
		} {
			rec := post(t, srv, h)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("header %v status = %d, want 401", h, rec.Code)
			}
		}
		// A refused mint must not consume the live secret, and must not answer with
		// anything that hints at the mint token.
		if rec := get(t, srv, urlPrefix+secret); rec.Code != http.StatusFound {
			t.Fatalf("the original secret died: status = %d", rec.Code)
		}
		if fake.sessionCount() != 1 {
			t.Fatalf("sessions = %d, want 1", fake.sessionCount())
		}
	})

	t.Run("a fresh secret replaces the old one", func(t *testing.T) {
		_, fake, srv := localService(t, secret, mintToken)
		newSecret := mintedSecret(t, post(t, srv, map[string]string{"Authorization": "Bearer " + mintToken}))

		// The old secret is dead: it was replaced, not supplemented.
		if rec := get(t, srv, urlPrefix+secret); rec.Code != http.StatusUnauthorized {
			t.Fatalf("old secret status = %d, want 401", rec.Code)
		}
		if newSecret == "" || newSecret == secret {
			t.Fatalf("minted secret = %q, want a new one", newSecret)
		}
		if rec := get(t, srv, urlPrefix+newSecret); rec.Code != http.StatusFound {
			t.Fatalf("new secret status = %d, want 302", rec.Code)
		}
		// Once, like the first one.
		if rec := get(t, srv, urlPrefix+newSecret); rec.Code != http.StatusUnauthorized {
			t.Fatalf("second use status = %d, want 401", rec.Code)
		}
		// Exactly one session: the new secret's. The dead one opened none.
		if n := fake.sessionCount(); n != 1 {
			t.Fatalf("sessions = %d, want 1 (the new secret's redemption only)", n)
		}
		// The scheme is case-insensitive, and a second mint mints again.
		second := mintedSecret(t, post(t, srv, map[string]string{"Authorization": "bearer " + mintToken}))
		if second == newSecret {
			t.Fatal("two mints returned the same secret")
		}
	})

	t.Run("re-minting restarts the window", func(t *testing.T) {
		svc, _, srv := localService(t, secret, mintToken)
		base := time.Now()
		svc.setLocalClock(func() time.Time { return base.Add(time.Hour) })
		rec := post(t, srv, map[string]string{"Authorization": "Bearer " + mintToken})
		newSecret := mintedSecret(t, rec)
		// The clock is an hour ahead of the window the secret was minted in, so a
		// window that was not restarted would already have closed.
		if got := get(t, srv, urlPrefix+newSecret); got.Code != http.StatusFound {
			t.Fatalf("freshly minted secret status = %d, want 302", got.Code)
		}
	})

	t.Run("no mint token configured disables the route", func(t *testing.T) {
		_, _, srv := localService(t, secret, "")
		if rec := post(t, srv, map[string]string{"Authorization": "Bearer anything"}); rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 with MintTokenHash unset", rec.Code)
		}
	})
}

// --- redaction ---------------------------------------------------------

func TestRedactErrHidesLaunchSecret(t *testing.T) {
	err := errors.New(`Get "http://127.0.0.1:34567/auth/local?secret=abc123def456": dial tcp: refused`)
	got := redactErr(err)
	if strings.Contains(got, "abc123def456") {
		t.Fatalf("redactErr() = %q, want the launch secret gone", got)
	}
	if !strings.Contains(got, "secret=[redacted]") {
		t.Fatalf("redactErr() = %q, want secret=[redacted]", got)
	}
	// client_secret keeps redacting as client_secret, not as the new alternative,
	// and every other name on the list still matches.
	got = redactErr(errors.New(`upstream said: client_secret=hunter2&code=xyz789&state=st1`))
	for _, leak := range []string{"hunter2", "xyz789", "st1"} {
		if strings.Contains(got, leak) {
			t.Fatalf("redactErr() = %q, want %q gone", got, leak)
		}
	}
	if !strings.Contains(got, "client_secret=[redacted]") {
		t.Fatalf("redactErr() = %q, want client_secret named", got)
	}
}
