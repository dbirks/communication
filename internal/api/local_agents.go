package api

// GET /api/v1/local/agents — the local first-run card's read (ADR-0096 L-D5).
//
// `communication local` runs on the machine the agents live on, so it is the
// only deployment that can answer "which coding agents does THIS computer have,
// and are they signed in?" — a team replica answering that question would be
// reporting about whichever host happened to serve the request, which is worse
// than silence. So the route is not merely refused outside local mode, it is
// never mounted there: a team server 404s the path exactly as it 404s any path
// nobody registered, and the UI's card therefore never renders on a team
// deployment.
//
// The answer is internal/agent/discovery's, verbatim. That package already owns
// the states (not_installed / found / acp_ok / acp_failed / acp_unknown), the
// orthogonal sign-in fact, and the hint strings `communication doctor --agents`
// prints; this file maps them onto JSON and adds nothing to them, so the card
// and the doctor lane can never disagree. In particular the hint is the same
// command doctor would print under that row, chosen by the same precedence
// (install the missing adapter first, sign in second), and the honest "we could
// not tell" of acp_unknown survives the trip — the endpoint has no failure mode
// that would let it claim an agent is broken when nobody proved it.
//
// Nothing secret crosses this route: no environment value, no credential file
// contents, no home directory path. The only paths published are the two
// binaries discovery resolved, which are the same paths the doctor lane already
// prints to a terminal. Session authentication is the shared RequireAuth, so the
// caller is the local owner (ADR-0096 L-D4) and nothing else.
//
// Discovery is expensive (a handshake per adapter) and this is a page the UI
// may redraw, so one result is cached in process memory for
// localAgentsCacheTTL. `refresh` is the one query flag this route honours and it
// is parsed strictly: `1` or `true`, in any letter case, bypasses the cache; the
// absent flag takes it; every other value is a `400`, because serving a cache
// the caller believes it skipped would make a stale read look like a fresh one.
// Concurrent callers share one in-flight probe instead of each starting their
// own — with one exception: a refresh request never joins a probe that began
// before the request arrived, since an answer to nobody's question is not the
// answer this caller asked for.

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/dbirks/communication/internal/agent/acp"
	"github.com/dbirks/communication/internal/agent/discovery"
)

// localAgentsPath is the route's full path, spelled once.
const localAgentsPath = "/api/v1/local/agents"

// Seam values, vars so a test can bound what the endpoint must bound: a 20 ms
// overall timeout proves the deadline path without making the suite wait, and a
// stub cache proves the TTL and the single-flight rule without probing the
// developer's machine.
var (
	// localAgentsTimeout bounds ALL probes of one discovery run — the whole
	// endpoint's worst case, not each probe's. The handler applies it, so every
	// caller of the seam below (a test's included) receives it on its context.
	localAgentsTimeout = 10 * time.Second
	// localAgentsCacheTTL is how long a discovered catalog may be reused.
	localAgentsCacheTTL = 60 * time.Second
	// localAgentsDiscover is the discovery seam, the sibling of
	// cmd/communication's agentsDiscover for the doctor lane.
	localAgentsDiscover = func(ctx context.Context) []discovery.Agent {
		return discovery.Discover(ctx, discovery.Options{})
	}
)

// serverLocalModeReporter is the optional seam on an Authenticator that says
// whether this replica is the local profile. internal/api/auth implements it
// (auth.Service.LocalEnabled reports its Config.Local != nil); api must not
// import auth — auth imports api — so the fact arrives as an interface, the
// same shape agent_profiles.go's optional deployment seam uses.
type serverLocalModeReporter interface {
	LocalEnabled() bool
}

// localMode reports whether this replica is ADR-0096's local profile. The
// authenticator is the authority (it is the one that cannot be talked into local
// mode by an environment variable); a server whose authenticator says nothing
// falls back to the deployment fact Config.LocalProfile, which has exactly one
// writer in production, `communication local`.
func (s *Server) localMode() bool {
	if r, ok := s.auth.(serverLocalModeReporter); ok {
		return r.LocalEnabled()
	}
	return s.cfg.LocalProfile
}

// mountLocalAgents registers GET /api/v1/local/agents, and only in local mode:
// on a team replica the path stays unregistered, so the request gets the same
// problem+json 404 the mux gives any unknown endpoint.
func (s *Server) mountLocalAgents() {
	if !s.localMode() {
		return
	}
	s.HandleAuthed("GET "+localAgentsPath, http.HandlerFunc(s.handleLocalAgents))
}

// LocalAgentRow is the LocalAgent schema of api/openapi.yaml: one catalog entry
// as discovery observed it. `null` is load-bearing here and always means "not
// observed", never "no": a missing version is an adapter that did not answer in
// time, and a null signed_in is a harness discovery has no probe for.
type LocalAgentRow struct {
	ID string `json:"id"`
	// Name is the launcher registry's human name for the harness, with the
	// adapter suffix the registry adds for two of them trimmed off: the card
	// names the agent, not the bridge process.
	Name string `json:"name"`
	// State is discovery's state: not_installed | found | acp_ok | acp_failed |
	// acp_unknown.
	State       string  `json:"state"`
	Version     *string `json:"version"`
	SignedIn    *bool   `json:"signed_in"`
	HarnessPath *string `json:"harness_path"`
	AdapterPath *string `json:"adapter_path"`
	Hint        *string `json:"hint"`
}

// LocalAgentList is the LocalAgentList schema of api/openapi.yaml.
type LocalAgentList struct {
	Agents    []LocalAgentRow `json:"agents"`
	CheckedAt string          `json:"checked_at"`
}

// localAgentHint picks the one command the card should offer for a row, by the
// precedence `communication doctor --agents` prints its hint lines in: a
// harness without its ACP adapter gets the install command, anything else that
// cannot sign in gets the sign-in command. Discovery owns both strings; this
// chooses, and the doctor lane's output is unchanged by its choice.
func localAgentHint(a discovery.Agent) *string {
	if a.Adapter == "" && a.InstallHint != "" {
		return &a.InstallHint
	}
	if a.SignIn == discovery.NotSignedIn && a.SignInHint != "" {
		return &a.SignInHint
	}
	return nil
}

// localAgentName is the card's label for one launcher id, read from the
// launcher registry so a renamed harness cannot drift into this file.
func localAgentName(id string) string {
	l, ok := acp.LookupLauncher(id)
	if !ok {
		return id
	}
	name := strings.TrimSuffix(l.DisplayName, " ACP adapter")
	if name == "" {
		return l.DisplayName
	}
	return name
}

func nonEmptyPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// localAgentRowOf maps one observed agent onto the response row.
func localAgentRowOf(a discovery.Agent) LocalAgentRow {
	var signedIn *bool
	switch a.SignIn {
	case discovery.SignedIn:
		signedIn = boolptr(true)
	case discovery.NotSignedIn:
		signedIn = boolptr(false)
	default:
		// SignInUnknown: no probe, no claim.
	}
	return LocalAgentRow{
		ID:          a.ID,
		Name:        localAgentName(a.ID),
		State:       string(a.State),
		Version:     nonEmptyPtr(a.HarnessVersion),
		SignedIn:    signedIn,
		HarnessPath: nonEmptyPtr(a.Harness),
		AdapterPath: nonEmptyPtr(a.Adapter),
		Hint:        localAgentHint(a),
	}
}

func boolptr(b bool) *bool { return &b }

// localAgentsSnapshot is one cached discovery run.
type localAgentsSnapshot struct {
	list      LocalAgentList
	checkedAt time.Time
}

// localAgentsFlight is one in-flight discovery run other callers may join. The
// snapshot is written before done closes, so a joiner never reads it unlocked.
//
// startedAt is when THIS probe began, and it is what a refresh caller compares
// against its own arrival time: "check again" is a question only a probe started
// after the question was asked can answer, so a refresh request may join a
// flight that started at or after it arrived and no older one.
type localAgentsFlight struct {
	done      chan struct{}
	startedAt time.Time
	snap      localAgentsSnapshot
}

// localAgentsStore is the endpoint's in-memory cache. One snapshot for the whole
// process is the right shape for the local profile: there is one machine, one
// owner and one catalog, and a second browser tab must not cause a second
// handshake storm.
type localAgentsStore struct {
	mu     sync.Mutex
	ttl    func() time.Duration
	now    func() time.Time
	snap   *localAgentsSnapshot
	flight *localAgentsFlight
}

// localAgents is the process-wide store. Its ttl reads the seam var per call so
// a test that shortens localAgentsCacheTTL shortens the cache too.
var localAgents = &localAgentsStore{
	ttl: func() time.Duration { return localAgentsCacheTTL },
	now: time.Now,
}

// resetLocalAgentsCache drops the cached snapshot; between tests that share the
// process.
func resetLocalAgentsCache() {
	localAgents.mu.Lock()
	defer localAgents.mu.Unlock()
	localAgents.snap = nil
	localAgents.flight = nil
}

// get returns a fresh-enough snapshot, or runs one.
//
// A non-refresh caller joins an already-running probe: it asked for "whatever
// this machine looks like", and the probe in flight is about to say exactly
// that. A refresh caller may only join a probe started at or after its own
// arrival; finding an older one, it waits that probe out (so the machine is
// never holding two handshake storms) and then runs the fresh probe it asked
// for. Every iteration of the loop either returns or waits on a flight that is
// already finishing, so the wait cannot livelock.
func (st *localAgentsStore) get(ctx context.Context, refresh bool) LocalAgentList {
	arrival := st.now()
	for {
		st.mu.Lock()
		if !refresh && st.snap != nil && st.now().Sub(st.snap.checkedAt) < st.ttl() {
			snap := *st.snap
			st.mu.Unlock()
			return snap.list
		}
		if f := st.flight; f != nil {
			joinable := !refresh || !f.startedAt.Before(arrival)
			st.mu.Unlock()
			<-f.done
			if joinable {
				return f.snap.list
			}
			// The flight this request refused has finished and cleared the slot,
			// so the next look either finds a newer flight or takes it.
			continue
		}
		f := &localAgentsFlight{done: make(chan struct{}), startedAt: st.now()}
		st.flight = f
		st.mu.Unlock()

		snap := st.probe(ctx)

		st.mu.Lock()
		st.snap = &snap
		st.flight = nil
		st.mu.Unlock()
		f.snap = snap
		close(f.done)
		return snap.list
	}
}

// probe runs discovery once and stamps the result. The endpoint owns the
// deadline rather than the seam: L-D5's promise is that one read of this route
// costs at most localAgentsTimeout in total, whatever the seam underneath is.
// The caller's request context is deliberately not the probe's parent either — a
// browser that reloads the Home page mid-probe must not leave the cache holding
// the acp_unknown rows a cancelled request produced.
func (st *localAgentsStore) probe(ctx context.Context) localAgentsSnapshot {
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), localAgentsTimeout)
	defer cancel()
	agents := localAgentsDiscover(pctx)
	checkedAt := st.now().UTC()
	list := LocalAgentList{
		Agents:    make([]LocalAgentRow, 0, len(agents)),
		CheckedAt: checkedAt.Format(time.RFC3339),
	}
	for _, a := range agents {
		list.Agents = append(list.Agents, localAgentRowOf(a))
	}
	return localAgentsSnapshot{list: list, checkedAt: checkedAt}
}

// wantsRefresh reads the one query flag this route honours, strictly: `1` or
// `true` in any letter case refreshes, an absent flag does not, and anything
// else — `0`, `false`, `yes`, an empty value, the parameter twice — returns a
// non-empty detail the handler answers `400` with. Guessing at a malformed
// refresh flag is the one way this route could report a stale catalog under the
// label "just checked", which is the whole honesty of the card.
func wantsRefresh(r *http.Request) (refresh bool, bad string) {
	values, present := r.URL.Query()["refresh"]
	if !present {
		return false, ""
	}
	if len(values) != 1 {
		return false, "refresh may be given once."
	}
	switch strings.ToLower(values[0]) {
	case "1", "true":
		return true, ""
	default:
		return false, "refresh must be 1 or true, or left off entirely."
	}
}

// handleLocalAgents answers the card. It cannot fail: discovery reports its own
// unknowns, so the worst honest outcome is a 200 full of acp_unknown rows and a
// card that says "could not tell" rather than an error the user cannot act on.
func (s *Server) handleLocalAgents(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	refresh, bad := wantsRefresh(r)
	if bad != "" {
		WriteProblem(w, http.StatusBadRequest, "Bad Request", bad)
		return
	}
	WriteJSON(w, http.StatusOK, localAgents.get(r.Context(), refresh))
}
