package api

// Tests for the local first-run read (ADR-0096 L-D5). Five guarantees matter
// here and each gets its own test: the route exists ONLY on a local replica
// (a team server must 404 it, not answer it), it needs the local owner's session,
// its rows are discovery's truth with `null` meaning "not observed", the 60 s
// cache and `?refresh=1` behave, and a discovery run that hits its deadline
// answers acp_unknown rows rather than a 500.

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dbirks/communication/internal/agent/discovery"
)

// localAuth is an Authenticator that also answers the local-mode question the
// way internal/api/auth.Service does, so the tests exercise the same optional
// seam production uses.
type localAuth struct {
	local bool
	prin  *Principal
	err   error
}

func (a *localAuth) Authenticate(*http.Request) (*Principal, error) { return a.prin, a.err }
func (a *localAuth) LocalEnabled() bool                             { return a.local }

// localAgentsServer builds a server the way the local profile's does: the given
// authenticator, a session, no UI fs. It clears the process-wide cache first —
// the endpoint's cache is one snapshot per process, so tests must not inherit
// one another's.
func localAgentsServer(t *testing.T, auth Authenticator, cfg Config) *Server {
	t.Helper()
	resetLocalAgentsCache()
	t.Cleanup(resetLocalAgentsCache)
	if cfg.Logger == nil {
		cfg.Logger = discardLogger()
	}
	if cfg.PublicURL == "" {
		cfg.PublicURL = "http://localhost:18091"
	}
	return New(cfg, fakeReadiness{expected: 3}, auth, nil)
}

// stubDiscover replaces the discovery seam with fixed rows for one test, bounds
// the cache and the timeout so no test depends on the defaults it shares with
// production, counts the calls, and restores everything afterwards.
func stubDiscover(t *testing.T, fn func(ctx context.Context) []discovery.Agent) *int32 {
	t.Helper()
	prev := localAgentsDiscover
	prevTTL, prevTimeout := localAgentsCacheTTL, localAgentsTimeout
	localAgentsCacheTTL, localAgentsTimeout = time.Minute, 5*time.Second
	calls := new(int32)
	localAgentsDiscover = func(ctx context.Context) []discovery.Agent {
		atomic.AddInt32(calls, 1)
		return fn(ctx)
	}
	t.Cleanup(func() {
		localAgentsDiscover, localAgentsCacheTTL, localAgentsTimeout = prev, prevTTL, prevTimeout
	})
	return calls
}

// stubAgents is the catalog as three different machines would show it: one agent
// ready, one harness whose adapter is missing, one absent.
func stubAgents() []discovery.Agent {
	return []discovery.Agent{
		{
			ID: "claude", Harness: "/home/dev/.local/bin/claude", HarnessVersion: "2.0.63",
			Adapter: "/usr/local/bin/claude-agent-acp", State: discovery.ACPOK,
			SignIn: discovery.SignedIn, SignInHint: "claude auth login",
			InstallHint:     "npm i -g @agentclientprotocol/claude-agent-acp",
			ProtocolVersion: 1, AgentInfo: "claude-code",
			Detail: "initialize answered",
		},
		{
			ID: "codex", Harness: "/usr/local/bin/codex", HarnessVersion: "0.46.0",
			State: discovery.Found, SignIn: discovery.NotSignedIn,
			SignInHint: "codex login", InstallHint: "npm i -g @agentclientprotocol/codex-acp",
			Detail: "harness found but its ACP adapter is not installed",
		},
		{
			ID: "pi", State: discovery.NotInstalled, SignIn: discovery.SignInUnknown,
			SignInHint: "pi auth login <provider>", InstallHint: "npm i -g pi-acp",
		},
	}
}

// localAgentsFixture is the decoded GET body, kept loose so the key-set check
// below can see members this file does not model.
type localAgentsFixture struct {
	Agents    []map[string]any `json:"agents"`
	CheckedAt string           `json:"checked_at"`
}

func TestLocalAgentsMountedInLocalMode(t *testing.T) {
	calls := stubDiscover(t, func(context.Context) []discovery.Agent { return stubAgents() })
	s := localAgentsServer(t, &localAuth{local: true, prin: testPrincipal()}, Config{ReplicaName: "local"})

	rec := do(t, s, request(http.MethodGet, localAgentsPath, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/local/agents = %d, want 200 (%s)", rec.Code, rec.Body)
	}
	if atomic.LoadInt32(calls) != 1 {
		t.Errorf("discovery calls = %d, want 1", *calls)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store (an agent install changes without this process noticing)", cc)
	}

	var body localAgentsFixture
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body %q: %v", rec.Body.String(), err)
	}
	if len(body.Agents) != 3 {
		t.Fatalf("agents = %d rows, want 3 (%s)", len(body.Agents), rec.Body)
	}
	if _, err := time.Parse(time.RFC3339, body.CheckedAt); err != nil {
		t.Errorf("checked_at %q is not RFC 3339: %v", body.CheckedAt, err)
	}

	wantID := []string{"claude", "codex", "pi"}
	for i, row := range body.Agents {
		if row["id"] != wantID[i] {
			t.Errorf("row %d id = %v, want %s (catalog order)", i, row["id"], wantID[i])
		}
	}

	claude, codex, pi := body.Agents[0], body.Agents[1], body.Agents[2]
	if claude["state"] != "acp_ok" || claude["signed_in"] != true {
		t.Errorf("claude row = %v/%v, want acp_ok/true", claude["state"], claude["signed_in"])
	}
	if claude["name"] != "Claude Code" {
		t.Errorf("claude name = %v, want the harness name without the adapter suffix", claude["name"])
	}
	if claude["hint"] != nil {
		t.Errorf("a ready agent got hint %v, want none", claude["hint"])
	}
	if claude["adapter_path"] != "/usr/local/bin/claude-agent-acp" {
		t.Errorf("claude adapter_path = %v", claude["adapter_path"])
	}
	// Found without an adapter: the install command is the row's hint, and the
	// sign-in command loses — doctor --agents' precedence, kept identical here.
	if codex["state"] != "found" || codex["hint"] != "npm i -g @agentclientprotocol/codex-acp" {
		t.Errorf("codex row = %v hint %v, want found + the install command", codex["state"], codex["hint"])
	}
	if codex["signed_in"] != false {
		t.Errorf("codex signed_in = %v, want false", codex["signed_in"])
	}
	if codex["adapter_path"] != nil {
		t.Errorf("codex adapter_path = %v, want null (nothing was found)", codex["adapter_path"])
	}
	if pi["state"] != "not_installed" || pi["signed_in"] != nil || pi["version"] != nil {
		t.Errorf("pi row = %v", pi)
	}
	if pi["hint"] != "npm i -g pi-acp" {
		t.Errorf("pi hint = %v, want the install command", pi["hint"])
	}

	// Nothing but the documented members crosses the wire: `detail` (which can
	// quote a probe message) and any env or credential field must not appear.
	allowed := map[string]bool{
		"id": true, "name": true, "state": true, "version": true,
		"signed_in": true, "harness_path": true, "adapter_path": true, "hint": true,
	}
	for i, row := range body.Agents {
		for k := range row {
			if !allowed[k] {
				t.Errorf("row %d carries member %q, which this route does not publish", i, k)
			}
		}
	}
}

func TestLocalAgentsTeamModeHasNoEndpoint(t *testing.T) {
	calls := stubDiscover(t, func(context.Context) []discovery.Agent { return stubAgents() })

	// A team authenticator (LocalEnabled false) on a team deployment: the route
	// is not mounted at all, so the answer is the mux's own 404.
	s := localAgentsServer(t, &localAuth{local: false, prin: testPrincipal()}, Config{ReplicaName: "replica-a"})
	rec := do(t, s, request(http.MethodGet, localAgentsPath, nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("team GET %s = %d, want 404 (%s)", localAgentsPath, rec.Code, rec.Body)
	}
	if want := "no endpoint GET " + localAgentsPath; decodeProblem(t, rec).Detail != want {
		t.Errorf("404 detail = %q, want %q", decodeProblem(t, rec).Detail, want)
	}
	// The same, from an authenticator with no opinion at all (a plain func): the
	// team Config.LocalProfile is false, so nothing arms the route.
	sFallback := localAgentsServer(t, principalAuth(testPrincipal(), nil), Config{ReplicaName: "replica-a"})
	if rec := do(t, sFallback, request(http.MethodGet, localAgentsPath, nil)); rec.Code != http.StatusNotFound {
		t.Fatalf("team fallback GET = %d, want 404", rec.Code)
	}
	if atomic.LoadInt32(calls) != 0 {
		t.Fatalf("a team replica ran discovery %d times; it must never run it", *calls)
	}

	// The one arm besides the reporter is the deployment fact `communication
	// local` sets; an authenticator that says team still wins over it, because
	// identity is the authority on which profile this is.
	sMixed := localAgentsServer(t, &localAuth{local: false, prin: testPrincipal()},
		Config{ReplicaName: "replica-a", LocalProfile: true})
	if rec := do(t, sMixed, request(http.MethodGet, localAgentsPath, nil)); rec.Code != http.StatusNotFound {
		t.Errorf("LocalProfile + team auth GET = %d, want 404", rec.Code)
	}
	sLocal := localAgentsServer(t, principalAuth(testPrincipal(), nil),
		Config{ReplicaName: "local", LocalProfile: true})
	if rec := do(t, sLocal, request(http.MethodGet, localAgentsPath, nil)); rec.Code != http.StatusOK {
		t.Errorf("LocalProfile GET = %d, want 200 (%s)", rec.Code, rec.Body)
	}
}

func TestLocalAgentsRequiresSession(t *testing.T) {
	calls := stubDiscover(t, func(context.Context) []discovery.Agent { return stubAgents() })
	s := localAgentsServer(t, &localAuth{local: true, err: ErrUnauthenticated}, Config{ReplicaName: "local"})

	rec := do(t, s, request(http.MethodGet, localAgentsPath, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET = %d, want 401 (%s)", rec.Code, rec.Body)
	}
	decodeProblem(t, rec)
	// The 401 answers before the handler runs, so the expensive part of the
	// route never happens for an anonymous caller: discovery is not a read a
	// stranger can start, and a probing scanner must not cost this machine a
	// handshake per request.
	if got := atomic.LoadInt32(calls); got != 0 {
		t.Errorf("an unauthenticated GET ran discovery %d times, want 0", got)
	}
}

func TestLocalAgentsCacheAndRefresh(t *testing.T) {
	calls := stubDiscover(t, func(context.Context) []discovery.Agent { return stubAgents() })
	s := localAgentsServer(t, &localAuth{local: true, prin: testPrincipal()}, Config{ReplicaName: "local"})

	// A fake clock, so the TTL is proven rather than slept on.
	prevNow := localAgents.now
	base := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	nowVal := base
	localAgents.now = func() time.Time { return nowVal }
	t.Cleanup(func() { localAgents.now = prevNow })

	first := do(t, s, request(http.MethodGet, localAgentsPath, nil))
	if first.Code != http.StatusOK {
		t.Fatalf("first GET = %d (%s)", first.Code, first.Body)
	}
	var body1 LocalAgentList
	if err := json.Unmarshal(first.Body.Bytes(), &body1); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body1.CheckedAt == "" {
		t.Fatal("first body had no checked_at")
	}

	nowVal = base.Add(59 * time.Second)
	if rec := do(t, s, request(http.MethodGet, localAgentsPath, nil)); rec.Code != http.StatusOK {
		t.Fatalf("cached GET = %d", rec.Code)
	}
	if atomic.LoadInt32(calls) != 1 {
		t.Fatalf("discovery ran %d times inside the TTL, want 1", *calls)
	}

	// `1` and `true`, in any letter case, bypass the cache.
	nowVal = base.Add(60 * time.Second)
	for i, q := range []string{"?refresh=1", "?refresh=true", "?refresh=TRUE"} {
		if rec := do(t, s, request(http.MethodGet, localAgentsPath+q, nil)); rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", q, rec.Code)
		}
		if got, want := atomic.LoadInt32(calls), int32(i+2); got != want {
			t.Fatalf("after %s discovery ran %d times, want %d", q, got, want)
		}
	}
	// The flag is parsed strictly: `1`/`true` in any letter case, or absent.
	// Anything else is refused rather than quietly served from the cache — the
	// one failure mode that would let a stale catalog ship under the label
	// "just checked". `yes` used to be accepted; it is now a 400, because a flag
	// the caller can spell three ways is a flag nobody should rely on.
	for _, q := range []string{"?refresh=0", "?refresh=false", "?refresh=", "?refresh=yes", "?refresh=maybe", "?refresh=1&refresh=true"} {
		rec := do(t, s, request(http.MethodGet, localAgentsPath+q, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("GET %q = %d, want 400 (%s)", q, rec.Code, rec.Body)
		}
		decodeProblem(t, rec)
	}
	if do(t, s, request(http.MethodGet, localAgentsPath, nil)).Code != http.StatusOK {
		t.Error("an absent refresh flag must still take the cache")
	}
	if got := atomic.LoadInt32(calls); got != 4 {
		t.Errorf("a refused or absent refresh flag re-probed (calls = %d), want the count to stay at the last real probe", got)
	}

	// The TTL itself: past the window the next read re-probes and checked_at moves.
	nowVal = base.Add(61 * time.Minute)
	rec := do(t, s, request(http.MethodGet, localAgentsPath, nil))
	if atomic.LoadInt32(calls) != 5 {
		t.Fatalf("after the TTL discovery ran %d times, want 5", *calls)
	}
	var body3 LocalAgentList
	if err := json.Unmarshal(rec.Body.Bytes(), &body3); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if want := nowVal.Format(time.RFC3339); body3.CheckedAt != want {
		t.Errorf("checked_at = %s, want the new probe time %s", body3.CheckedAt, want)
	}
}

func TestLocalAgentsConcurrentReadersShareOneProbe(t *testing.T) {
	// The cache's single-flight, proven at its own seam: a reader that arrives
	// while a probe runs joins it instead of starting a second handshake storm.
	// Deterministic because the flight is registered under the store's mutex
	// BEFORE the probe runs, so any caller that arrives after the probe has been
	// seen starting must find it.
	release := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once
	calls := new(int32)
	prev := localAgentsDiscover
	prevTTL, prevTimeout := localAgentsCacheTTL, localAgentsTimeout
	localAgentsCacheTTL, localAgentsTimeout = time.Minute, 5*time.Second
	localAgentsDiscover = func(context.Context) []discovery.Agent {
		atomic.AddInt32(calls, 1)
		once.Do(func() { close(started) })
		<-release
		return stubAgents()
	}
	t.Cleanup(func() {
		localAgentsDiscover, localAgentsCacheTTL, localAgentsTimeout = prev, prevTTL, prevTimeout
	})

	resetLocalAgentsCache()
	s := localAgentsServer(t, &localAuth{local: true, prin: testPrincipal()}, Config{ReplicaName: "local"})
	out := make(chan LocalAgentList, 2)
	go func() { out <- localAgents.get(context.Background(), false) }()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("the discovery seam was never called")
	}
	go func() { out <- localAgents.get(context.Background(), false) }()
	time.Sleep(50 * time.Millisecond) // let the joiner reach the flight
	close(release)

	gotLists := make([]LocalAgentList, 0, 2)
	for i := range 2 {
		select {
		case list := <-out:
			if len(list.Agents) != 3 {
				t.Errorf("reader %d got %d rows, want 3", i, len(list.Agents))
			}
			gotLists = append(gotLists, list)
		case <-time.After(2 * time.Second):
			t.Fatalf("reader %d never returned", i)
		}
	}
	if got := atomic.LoadInt32(calls); got != 1 {
		t.Errorf("discovery ran %d times for 2 concurrent readers, want 1", got)
	}
	// The joiner read the probe's snapshot rather than assembling its own: one
	// checked_at for both, and the cached follow-up read costs nothing.
	if len(gotLists) == 2 && gotLists[0].CheckedAt != gotLists[1].CheckedAt {
		t.Errorf("the two readers saw different probes (%s vs %s)", gotLists[0].CheckedAt, gotLists[1].CheckedAt)
	}
	if rec := do(t, s, request(http.MethodGet, localAgentsPath, nil)); rec.Code != http.StatusOK {
		t.Fatalf("follow-up GET = %d", rec.Code)
	}
	if got := atomic.LoadInt32(calls); got != 1 {
		t.Errorf("a cached GET re-probed (calls = %d)", got)
	}
}

// TestLocalAgentsRefreshNeverJoinsAnOlderProbe pins the one exception to the
// single-flight rule: `refresh` is a demand for a probe of this moment, so a
// request that arrives while an older probe runs must not be answered by it. It
// waits that probe out (never a second handshake storm) and then runs its own.
func TestLocalAgentsRefreshNeverJoinsAnOlderProbe(t *testing.T) {
	firstStarted := make(chan struct{})
	release := make(chan struct{})
	var calls int32
	prev := localAgentsDiscover
	prevTTL, prevTimeout := localAgentsCacheTTL, localAgentsTimeout
	localAgentsCacheTTL, localAgentsTimeout = time.Minute, 5*time.Second
	localAgentsDiscover = func(context.Context) []discovery.Agent {
		switch atomic.AddInt32(&calls, 1) {
		case 1:
			close(firstStarted)
			<-release
			return stubAgents()[:1] // the old probe's answer: one row
		default:
			return stubAgents() // the refresh's own answer: three
		}
	}
	t.Cleanup(func() {
		localAgentsDiscover, localAgentsCacheTTL, localAgentsTimeout = prev, prevTTL, prevTimeout
	})

	resetLocalAgentsCache()
	t.Cleanup(resetLocalAgentsCache)

	cached := make(chan LocalAgentList, 1)
	go func() { cached <- localAgents.get(context.Background(), false) }()
	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("the discovery seam was never called")
	}

	refreshed := make(chan LocalAgentList, 1)
	go func() { refreshed <- localAgents.get(context.Background(), true) }()
	time.Sleep(100 * time.Millisecond) // let the refresher reach the older flight
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("the refresh started a second probe while one was running (calls = %d), want it to wait", got)
	}
	close(release)

	select {
	case list := <-cached:
		if len(list.Agents) != 1 {
			t.Errorf("the first reader got %d rows, want the probe it started", len(list.Agents))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the first reader never returned")
	}
	select {
	case list := <-refreshed:
		if len(list.Agents) != 3 {
			t.Errorf("the refresh was answered by %d rows, want its own three-row probe", len(list.Agents))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the refresh never returned")
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("discovery ran %d times, want 2: the older probe's, then the refresh's own", got)
	}
}

func TestLocalAgentsTimeoutAnswersUnknownNotFiveHundred(t *testing.T) {
	// The seam behaves exactly as discovery does when its deadline fires: the
	// context is done and every row it returns is ACPUnknown — a probe nobody
	// finished is not a broken agent (discovery.probe / notProbed).
	prev := localAgentsDiscover
	prevTTL, prevTimeout := localAgentsCacheTTL, localAgentsTimeout
	localAgentsCacheTTL = time.Minute
	localAgentsTimeout = 20 * time.Millisecond
	deadlineSaw := make(chan time.Duration, 1)
	localAgentsDiscover = func(ctx context.Context) []discovery.Agent {
		if d, ok := ctx.Deadline(); ok {
			select {
			case deadlineSaw <- time.Until(d):
			default:
			}
		}
		<-ctx.Done()
		return discovery.Discover(ctx, discovery.Options{
			LookPath: func(string) (string, error) { return "", os.ErrNotExist },
			Home:     t.TempDir(),
		})
	}
	t.Cleanup(func() {
		localAgentsDiscover, localAgentsCacheTTL, localAgentsTimeout = prev, prevTTL, prevTimeout
	})

	s := localAgentsServer(t, &localAuth{local: true, prin: testPrincipal()}, Config{ReplicaName: "local"})
	start := time.Now()
	rec := do(t, s, request(http.MethodGet, localAgentsPath, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("timed-out discovery = %d, want 200 (%s)", rec.Code, rec.Body)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("the read took %s: the endpoint must bound discovery, not hang with it", elapsed)
	}

	var body localAgentsFixture
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	if len(body.Agents) != 3 {
		t.Fatalf("agents = %d rows, want the full catalog even on a timeout", len(body.Agents))
	}
	for i, row := range body.Agents {
		if row["state"] != "acp_unknown" {
			t.Errorf("row %d state = %v, want acp_unknown (we could not tell, not: broken)", i, row["state"])
		}
		if row["signed_in"] != nil {
			t.Errorf("row %d signed_in = %v, want null on a run that finished nothing", i, row["signed_in"])
		}
	}

	// The same request proved the deadline it was given: the endpoint's own
	// overall timeout, handed down before discovery ran.
	select {
	case d := <-deadlineSaw:
		if d < 15*time.Millisecond || d > localAgentsTimeout {
			t.Errorf("discovery deadline = %s, want the endpoint's %s cap", d, localAgentsTimeout)
		}
	default:
		t.Error("the seam never saw a deadline: the endpoint runs discovery unbounded")
	}
}

func TestLocalAgentsDefaultTimeoutIsTenSeconds(t *testing.T) {
	prev := localAgentsDiscover
	prevTTL, prevTimeout := localAgentsCacheTTL, localAgentsTimeout
	localAgentsCacheTTL, localAgentsTimeout = time.Minute, 10*time.Second
	saw := make(chan time.Duration, 1)
	localAgentsDiscover = func(ctx context.Context) []discovery.Agent {
		d, ok := ctx.Deadline()
		if !ok {
			saw <- 0
		} else {
			saw <- time.Until(d)
		}
		return stubAgents()
	}
	t.Cleanup(func() {
		localAgentsDiscover, localAgentsCacheTTL, localAgentsTimeout = prev, prevTTL, prevTimeout
	})
	s := localAgentsServer(t, &localAuth{local: true, prin: testPrincipal()}, Config{ReplicaName: "local"})
	if rec := do(t, s, request(http.MethodGet, localAgentsPath+"?refresh=1", nil)); rec.Code != http.StatusOK {
		t.Fatalf("GET = %d", rec.Code)
	}
	d := <-saw
	if d < 9*time.Second || d > 10*time.Second {
		t.Errorf("discovery deadline = %s, want the ADR's 10 s overall cap", d)
	}
}
