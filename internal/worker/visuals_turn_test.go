package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dbirks/communication/internal/agent/acp"
	"github.com/dbirks/communication/internal/domain"
	"github.com/dbirks/communication/internal/events"
	"github.com/dbirks/communication/internal/sandbox/nono"
	wsgit "github.com/dbirks/communication/internal/workspace/git"
)

// ADR-0097 § 2's delivery half, tested without a database: the file and its modes,
// the environment that names it, the opt-in refusal that must cost the agent
// exactly nothing, the revoke and removal at turn end, and the rule that the tool
// is only ever mentioned to an agent that actually holds the credential.
//
// The mint's OWN opt-in enforcement (the profile flag, the live lease, the owner's
// membership, the TTL clamp) is SQL and lives in
// internal/store/postgres/visuals_tokens_test.go; what these tests hold is the
// worker's promise about the answer it gets back.

const (
	visTestTurn = "01987a70-1111-7000-8000-abcdef012345"
	// The launch-time tests need a whole claim's worth of ids, and every one of
	// them has to be a uuid: the workspace layout refuses anything else, and the
	// mint fake below refuses a non-uuid the way the store's ::uuid casts do.
	visTestOrg    = "01987a6b-0000-7000-8000-abcdef012345"
	visTestWorker = "01987a75-6666-7000-8000-abcdef012345"
	visTestRepo   = "01987a76-7777-7000-8000-abcdef012345"
	visTestConv   = "01987a71-2222-7000-8000-abcdef012345"
	visTestProj   = "01987a6c-4d5e-7f1a-9b2c-3d4e5f6a7b80"
	visTestUser   = "01987a72-3333-7000-8000-abcdef012345"
	visTestProf   = "01987a73-4444-7000-8000-abcdef012345"
	visTestTok    = "vis_" + "ABCDEFGHabcdefghIJKLMNOPQRSTUV0" // vis_ + 31 payload chars: shape-checked
)

// visTokens is the VisualsTokens port with counters and a switch for each answer
// the store can give: mint granted, mint refused (the profile is off), or a datastore
// failure. Revoke failures are switchable too, because the ADR's rule — a failed
// revoke is a log line, the token dies at lease expiry — is a promise about this
// file's behaviour.
//
// It is a strict fake rather than a permissive one, because the port's arguments ARE
// the credential's authority: it refuses a malformed id shape (not merely an empty
// one), refuses a ttl that is not a positive duration, records the whole argument
// tuple it was called with, and refuses to revoke a turn it never minted. A fake that
// accepted a swapped project and conversation would let exactly the bug it should
// catch walk free — the claim fields are positionally similar strings.
type visTokens struct {
	mu       sync.Mutex
	mints    int
	ttls     []time.Duration
	ids      []string
	claims   []visMintArgs
	mintErr  error
	extends  int
	extEnd   int // extends after which the answer is "nothing was extended"
	extErr   error
	revokes  []string
	revokeEr error
	// distinct makes every mint answer with a different token, which is the real
	// store's shape and what the reused-session tests need to tell two turns' files
	// apart. The default is the one fixed token, so the tests about a single delivery
	// can compare the content byte for byte.
	distinct bool
	// revokeDelay blocks RevokeVisualsToken, modelling the round trip a real
	// revoke is (the overlap test needs a teardown that is in flight).
	revokeDelay time.Duration
}

type visMintArgs struct {
	project, conversation, turn, user, profile string
}

// visUUIDShape is the argument contract: every one of the port's five identity
// fields is a uuid, and the fake says so rather than accepting "non-empty".
var visUUIDShape = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func (f *visTokens) MintVisualsToken(_ context.Context, projectID, conversationID, turnID, userID, profileID string,
	ttl time.Duration) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mints++
	f.ttls = append(f.ttls, ttl)
	if f.mintErr != nil {
		return "", "", f.mintErr
	}
	if ttl <= 0 {
		return "", "", fmt.Errorf("visuals mint: ttl %v is not a positive duration", ttl)
	}
	for name, got := range map[string]string{
		"project": projectID, "conversation": conversationID, "turn": turnID,
		"user": userID, "profile": profileID,
	} {
		if !visUUIDShape.MatchString(got) {
			return "", "", fmt.Errorf("visuals mint: %s id %q is not a uuid", name, got)
		}
	}
	f.claims = append(f.claims, visMintArgs{projectID, conversationID, turnID, userID, profileID})
	id := fmt.Sprintf("vtok-%d", f.mints)
	f.ids = append(f.ids, id)
	tok := visTestTok
	if f.distinct {
		// vis_ + 43 characters, the CLI's own shape rule, with the sequence in the
		// clear so a test can say which turn's token it found on disk.
		tok = "vis_" + fmt.Sprintf("%043d", f.mints*7)
	}
	return tok, id, nil
}

func (f *visTokens) ExtendVisualsToken(_ context.Context, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.extends++
	if f.extErr != nil {
		return false, f.extErr
	}
	return f.extEnd == 0 || f.extends <= f.extEnd, nil
}

func (f *visTokens) RevokeVisualsToken(_ context.Context, turnID string) error {
	// The round trip is the whole reason the overlap test can be deterministic: a
	// revoke that takes time is a teardown that can be IN FLIGHT while the next
	// turn's credential is written. The sleep is outside the lock, because a fake
	// that held its mutex while "talking to the store" would hide the very
	// interleaving it is meant to expose.
	if f.revokeDelay > 0 {
		time.Sleep(f.revokeDelay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	// The port's contract is revoke-by-turn, and a turn this fake never minted is
	// a call that should not happen: recording it as a revocation would let a wrong
	// turn id look like clean teardown.
	minted := false
	for _, c := range f.claims {
		if c.turn == turnID {
			minted = true
		}
	}
	if !minted {
		return fmt.Errorf("visuals revoke for turn %s, which was never minted here", turnID)
	}
	f.revokes = append(f.revokes, turnID)
	return f.revokeEr
}

func (f *visTokens) counts() (mints, extends int, revokes []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mints, f.extends, append([]string(nil), f.revokes...)
}

// minted returns the argument tuples in call order.
func (f *visTokens) minted() []visMintArgs {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]visMintArgs(nil), f.claims...)
}

func visLoop(tokens VisualsTokens, url string) *TurnLoop {
	return &TurnLoop{
		log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		visuals: VisualsConfig{URL: url, Tokens: tokens},
		cfg:     TurnConfig{RenewInterval: time.Minute},
		live:    map[string]*liveSession{},
	}
}

func visClaim() Claim {
	return Claim{
		TurnID: visTestTurn, ConversationID: visTestConv, ProjectID: visTestProj,
		OwnerID: visTestUser, AgentProfileID: visTestProf,
	}
}

// TestStartVisualsTurnWritesProtectedTurnScopedFile is the file contract: 0400 in
// a 0700 directory, under the agent HOME, named for the turn, with the secret on
// disk and nowhere in the environment the worker hands the agent.
func TestStartVisualsTurnWritesProtectedTurnScopedFile(t *testing.T) {
	home := t.TempDir()
	tokens := &visTokens{}
	v, _, _ := visLoop(tokens, "http://serve.internal:8080/").startVisualsTurn(context.Background(), visClaim(), home, nil)
	if v == nil {
		t.Fatal("startVisualsTurn returned no credential with a working store")
	}

	wantPath := filepath.Join(home, ".communication", "visuals-token-"+visTestTurn)
	if v.files.TokenPath != wantPath {
		t.Errorf("token path = %q, want %q", v.files.TokenPath, wantPath)
	}
	if insideRepo(wantPath) {
		t.Errorf("the token file path %q is under the repository worktree", wantPath)
	}
	fi, err := os.Stat(v.files.TokenPath)
	if err != nil {
		t.Fatalf("token file: %v", err)
	}
	if fi.Mode().Perm() != 0o400 {
		t.Errorf("token file mode = %o, want 0400", fi.Mode().Perm())
	}
	if di, err := os.Stat(filepath.Dir(v.files.TokenPath)); err != nil {
		t.Fatalf("token dir: %v", err)
	} else if di.Mode().Perm() != 0o700 {
		t.Errorf("token dir mode = %o, want 0700", di.Mode().Perm())
	}
	raw, err := os.ReadFile(v.files.TokenPath)
	if err != nil || string(raw) != visTestTok+"\n" {
		t.Errorf("token file content = %q, %v; want the token and a newline", raw, err)
	}
	// A published write leaves no tmp sibling behind.
	if _, err := os.Stat(wantPath + ".tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the tmp file survived the publish: %v", err)
	}

	want := map[string]string{
		"COMMUNICATION_VISUALS_URL":             "http://serve.internal:8080",
		"COMMUNICATION_VISUALS_TOKEN_FILE":      wantPath,
		"COMMUNICATION_VISUALS_CONVERSATION_ID": visTestConv,
	}
	got := map[string]string{}
	for _, e := range v.files.Env {
		k, val, ok := strings.Cut(e, "=")
		if !ok {
			t.Fatalf("env entry %q is not NAME=value", e)
		}
		got[k] = val
	}
	if len(got) != len(want) {
		t.Errorf("env = %v, want exactly the three visuals entries", got)
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("env %s = %q, want %q", k, got[k], w)
		}
	}
	for _, e := range v.files.Env {
		if strings.Contains(e, visTestTok) {
			t.Errorf("the launch env carries the secret, not just its path: %q", e)
		}
	}
	if v.files.EgressHost != "serve.internal" {
		t.Errorf("egress host = %q, want serve.internal", v.files.EgressHost)
	}
	if _, err := os.Stat(filepath.Join(home, ".communication", "orchestrator-token")); err == nil {
		t.Error("the visuals writer touched the orchestrator token file")
	}
	if _, _, revokes := tokens.counts(); len(revokes) != 0 {
		t.Errorf("a live credential was revoked at delivery: %v", revokes)
	}
}

func insideRepo(path string) bool {
	cwd, err := os.Getwd()
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(cwd, path)
	return err == nil && !strings.HasPrefix(rel, "..")
}

// TestStartVisualsTurnNoTokenWhenProfileOff is the opt-in rule as the worker
// experiences it: the store refuses the mint (that is where agent_profiles.
// visuals_enabled is enforced, in the one statement that would have written the
// row), and the turn proceeds with no token, no file, no environment entry and no
// paragraph in the prompt.
func TestStartVisualsTurnNoTokenWhenProfileOff(t *testing.T) {
	home := t.TempDir()
	tokens := &visTokens{mintErr: fmt.Errorf("%w: profile visuals_enabled is false", ErrVisualsMintRefused)}
	l := visLoop(tokens, "http://serve.internal:8080")
	if v, _, _ := l.startVisualsTurn(context.Background(), visClaim(), home, nil); v != nil {
		t.Fatalf("a refused mint produced a credential: %+v", v)
	}
	if mints, _, revokes := tokens.counts(); mints != 1 || len(revokes) != 0 {
		t.Errorf("mints = %d, revokes = %v; want one attempted mint and nothing to revoke", mints, revokes)
	}
	// Nothing was written under the HOME for a turn that has no tool.
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Errorf("a refused mint still wrote under the agent HOME: %v (%v)", entries, err)
	}
	// And the prompt says nothing about it.
	if got := l.visualsPrompt(visClaim(), "do the thing"); got != "do the thing" {
		t.Errorf("prompt = %q, want it untouched", got)
	}
}

// TestStartVisualsTurnStoreFailureCostsTheToolNotTheTurn: a datastore that cannot
// answer is a warning and a turn without visuals, never a failed turn.
func TestStartVisualsTurnStoreFailureCostsTheToolNotTheTurn(t *testing.T) {
	tokens := &visTokens{mintErr: errors.New("dial tcp: connection refused")}
	l := visLoop(tokens, "http://serve.internal:8080")
	if v, _, _ := l.startVisualsTurn(context.Background(), visClaim(), t.TempDir(), nil); v != nil {
		t.Fatalf("a store failure produced a credential: %+v", v)
	}
}

// TestStartVisualsTurnWithoutWiringOrHome covers the three silent offs: no URL, no
// port, and a turn with no execution unit to hold the file. Each is "no visuals",
// and none of them is allowed to reach the store.
func TestStartVisualsTurnWithoutWiringOrHome(t *testing.T) {
	tokens := &visTokens{}
	l := visLoop(tokens, "")
	if v, _, _ := l.startVisualsTurn(context.Background(), visClaim(), t.TempDir(), nil); v != nil {
		t.Error("a worker with no visuals URL produced a credential")
	}
	l2 := &TurnLoop{log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		visuals: VisualsConfig{URL: "http://serve.internal:8080"}, live: map[string]*liveSession{}}
	if v, _, _ := l2.startVisualsTurn(context.Background(), visClaim(), t.TempDir(), nil); v != nil {
		t.Error("a worker with no token port produced a credential")
	}
	l3 := visLoop(tokens, "http://serve.internal:8080")
	if v, _, _ := l3.startVisualsTurn(context.Background(), visClaim(), "", nil); v != nil {
		t.Error("a turn with no HOME produced a credential")
	}
	if mints, _, _ := tokens.counts(); mints != 0 {
		t.Errorf("mints = %d, want 0: an unwired worker must not reach the store", mints)
	}
}

// TestVisualsTurnCloseRevokesAndRemoves is the turn end: revoke by turn id, remove
// the file, and — the ADR's own hedge made testable — a revoke that fails is a log
// line and the file still goes.
func TestVisualsTurnCloseRevokesAndRemoves(t *testing.T) {
	home := t.TempDir()
	tokens := &visTokens{}
	v, _, _ := visLoop(tokens, "http://serve.internal:8080").startVisualsTurn(context.Background(), visClaim(), home, nil)
	if v == nil {
		t.Fatal("no credential")
	}
	if !v.alive() {
		t.Fatal("a fresh credential reports itself closed")
	}
	v.Close(context.Background())
	if v.alive() {
		t.Error("Close did not mark the credential closed")
	}
	if _, _, revokes := tokens.counts(); len(revokes) != 1 || revokes[0] != visTestTurn {
		t.Errorf("revokes = %v, want the one turn id %s", revokes, visTestTurn)
	}
	if _, err := os.Stat(v.files.TokenPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the token file survived the turn end: %v", err)
	}
	// Idempotent: the beat's exit and closeSession both call it.
	v.Close(context.Background())
	if _, _, revokes := tokens.counts(); len(revokes) != 1 {
		t.Errorf("revokes = %v, want the revoke to land once", revokes)
	}

	// A failed revoke does not keep the file, and does not panic on a cancelled
	// context either (the teardown is detached by design).
	home2 := t.TempDir()
	fail := &visTokens{revokeEr: errors.New("connection reset")}
	v2, _, _ := visLoop(fail, "http://serve.internal:8080").startVisualsTurn(context.Background(), visClaim(), home2, nil)
	if v2 == nil {
		t.Fatal("no credential")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	v2.Close(ctx)
	if _, err := os.Stat(v2.files.TokenPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a failed revoke left the token file: %v", err)
	}
	if v2.alive() {
		t.Error("Close must mark the handle closed even when the revoke failed")
	}
}

// TestVisualsTurnFileWriteFailureRevokesTheToken: a credential the agent cannot
// read must not stay alive.
func TestVisualsTurnFileWriteFailureRevokesTheToken(t *testing.T) {
	// A HOME that is a file, not a directory: every write path under it refuses.
	path := filepath.Join(t.TempDir(), "home")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	tokens := &visTokens{}
	if v, _, _ := visLoop(tokens, "http://serve.internal:8080").startVisualsTurn(context.Background(), visClaim(), path, nil); v != nil {
		t.Fatal("a HOME that is not a directory produced a credential")
	}
	if _, _, revokes := tokens.counts(); len(revokes) != 1 || revokes[0] != visTestTurn {
		t.Errorf("revokes = %v, want the undeliverable token revoked by its turn id", revokes)
	}
}

// TestWriteVisualsTurnFileRefusesJunk holds the writer's input rules: the token
// shape, the turn id's path safety, and a relative HOME. A malformed delivery is
// refused rather than half-done.
func TestWriteVisualsTurnFileRefusesJunk(t *testing.T) {
	home := t.TempDir()
	cases := []struct{ name, home, conv, turn, token string }{
		{"wrong prefix", home, visTestConv, visTestTurn, "cot_abcdefghijklmnop"},
		{"token with whitespace", home, visTestConv, visTestTurn, "vis_abc def"},
		{"traversal turn id", home, visTestConv, "../escape", visTestTok},
		{"path turn id", home, visTestConv, "a/b", visTestTok},
		{"empty turn id", home, visTestConv, "", visTestTok},
		{"relative home", "relative/home", visTestConv, visTestTurn, visTestTok},
		{"no conversation", home, "", visTestTurn, visTestTok},
	}
	for _, tc := range cases {
		if _, err := WriteVisualsTurnFile(tc.home, "http://serve.internal:8080", tc.conv, tc.turn, tc.token); err == nil {
			t.Errorf("%s: WriteVisualsTurnFile accepted junk", tc.name)
		}
	}
	if _, err := WriteVisualsTurnFile(home, "not a url", visTestConv, visTestTurn, visTestTok); err == nil {
		t.Error("an unparseable serve URL was accepted")
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Errorf("a refused write left something behind: %v (%v)", entries, err)
	}
}

// TestVisualsTokenFileReplacesALiveCredentialOnlyAtomically is the ADR's rejection
// of the fixed-path remove-then-create writer, run through the refresh path a reused
// session takes: the previous turn's file is replaced in one rename (a reader never
// observes a missing or half-written token), the new content is the new turn's, and
// the older turn's file in the same HOME is untouched.
func TestVisualsTokenFileReplacesALiveCredentialOnlyAtomically(t *testing.T) {
	home := t.TempDir()
	first, err := WriteVisualsTurnFile(home, "http://serve.internal:8080", visTestConv, visTestTurn, visTestTok)
	if err != nil {
		t.Fatalf("first write: %v", err)
	}
	// A second turn's own file coexists with the first: no EEXIST, no clobber.
	secondTurn := "01987a70-5555-7000-8000-abcdef012345"
	second, err := WriteVisualsTurnFile(home, "http://serve.internal:8080", visTestConv, secondTurn,
		"vis_0123456789abcdefghij0123456789AB")
	if err != nil {
		t.Fatalf("second turn's write: %v", err)
	}
	if second.TokenPath == first.TokenPath {
		t.Fatal("two turns shared one token file")
	}
	if raw, err := os.ReadFile(first.TokenPath); err != nil || string(raw) != visTestTok+"\n" {
		t.Errorf("the first turn's file changed: %q (%v)", raw, err)
	}

	// The refresh path a reused session takes: the new token lands at the OLD path.
	tokens := &visTokens{}
	l := visLoop(tokens, "http://serve.internal:8080")
	nextTurn := visClaim()
	nextTurn.TurnID = secondTurn
	v, _, _ := l.startVisualsTurn(context.Background(), nextTurn, home, &first)
	if v == nil {
		t.Fatal("the refresh produced no credential")
	}
	if v.files.TokenPath != first.TokenPath {
		t.Errorf("refreshed token path = %q, want the slot the session's env names (%q)", v.files.TokenPath, first.TokenPath)
	}
	if raw, err := os.ReadFile(first.TokenPath); err != nil || strings.TrimSpace(string(raw)) != visTestTok {
		t.Errorf("refreshed file content = %q (%v)", raw, err)
	}
	if _, err := os.Stat(first.TokenPath + ".tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refresh left a tmp file: %v", err)
	}
	// The slot's Env was carried forward: it is what the launched process already
	// has, so the file's location must not drift from it.
	if len(v.files.Env) != 3 || !strings.HasSuffix(envVal(v.files.Env, "COMMUNICATION_VISUALS_TOKEN_FILE"), first.TokenPath) {
		t.Errorf("refreshed env = %v, want it to keep naming %q", v.files.Env, first.TokenPath)
	}
}

func envVal(env []string, name string) string {
	for _, e := range env {
		if k, v, ok := strings.Cut(e, "="); ok && k == name {
			return v
		}
	}
	return ""
}

// TestWriteVisualsTurnFileReplacesAPlungedSymlink is the ADR-0095 planted-symlink
// discipline applied to a credential the agent's HOME may already point somewhere
// else: a .communication that is not a real directory is replaced, and the token
// lands inside the HOME.
func TestWriteVisualsTurnFileReplacesAPlungedSymlink(t *testing.T) {
	home := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(home, ".communication")); err != nil {
		t.Fatal(err)
	}
	files, err := WriteVisualsTurnFile(home, "http://serve.internal:8080", visTestConv, visTestTurn, visTestTok)
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	fi, err := os.Lstat(filepath.Dir(files.TokenPath))
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		t.Fatalf("the token directory is not a real directory: %v (%v)", fi, err)
	}
	if leaked, _ := filepath.Glob(filepath.Join(outside, "*")); len(leaked) != 0 {
		t.Errorf("the token escaped the HOME into %v", leaked)
	}
}

// TestVisualsBeatEndsWithTheTurn is the whole lifecycle on the chat path: a session
// carries the credential, the prompt mentions the tool, the turn's every-exit-path
// signal ends it (revoked, file gone) and the prompt goes quiet again.
func TestVisualsBeatEndsWithTheTurn(t *testing.T) {
	home := t.TempDir()
	tokens := &visTokens{}
	l := visLoop(tokens, "http://serve.internal:8080")
	v, _, _ := l.startVisualsTurn(context.Background(), visClaim(), home, nil)
	if v == nil {
		t.Fatal("no credential")
	}
	rt := &runningTurn{permVoid: make(chan struct{}), voidOnce: sync.Once{}, loop: l, claim: visClaim()}
	s := &liveSession{loop: l, conversationID: visTestConv, done: make(chan struct{}), turn: rt}
	s.vis.Store(v)
	l.live[visTestConv] = s

	if !s.visualsLive(visTestTurn) {
		t.Fatal("the session does not report its live credential")
	}
	if s.visualsLive("01987a70-9999-7000-8000-abcdef012345") {
		t.Error("another turn rode on this turn's credential")
	}
	if got := l.visualsPrompt(visClaim(), "do the thing"); !strings.Contains(got, "communication visuals publish") ||
		!strings.Contains(got, "do the thing") {
		t.Errorf("prompt = %q, want the tool brief before the turn's own words", got)
	}
	if !strings.Contains(visualsBrief, "visual-doc/v1") || !strings.Contains(visualsBrief, "keep it small") {
		t.Errorf("the brief paragraph drifted from ADR-0097 § 2's text: %q", visualsBrief)
	}

	permVoid := rt.permVoid
	go func() {
		time.Sleep(50 * time.Millisecond)
		close(permVoid)
	}()
	v.beatUntil(context.Background(), permVoid) // returns when permVoid closes
	if _, _, revokes := tokens.counts(); len(revokes) != 1 {
		t.Errorf("revokes = %v, want the credential ended at the turn's exit", revokes)
	}
	if _, err := os.Stat(v.files.TokenPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file survived the turn's exit: %v", err)
	}
	if s.visualsLive(visTestTurn) {
		t.Error("a closed credential is still advertised")
	}
	if got := l.visualsPrompt(visClaim(), "do the thing"); got != "do the thing" {
		t.Errorf("prompt after the turn end = %q, want it untouched", got)
	}
}

// TestVisualsBeatExtendsOnCadenceAndStopsWhenTheLeaseGoes: the extension rides the
// lease, and when the store reports nothing left to extend the handle ends itself
// rather than keep advertising a dead tool.
func TestVisualsBeatExtendsOnCadenceAndStopsWhenTheLeaseGoes(t *testing.T) {
	tokens := &visTokens{extEnd: 2}
	v, _, _ := visLoop(tokens, "http://serve.internal:8080").startVisualsTurn(context.Background(), visClaim(), t.TempDir(), nil)
	if v == nil {
		t.Fatal("no credential")
	}
	v.beat = 5 * time.Millisecond
	stop := make(chan struct{})
	go func() {
		time.Sleep(200 * time.Millisecond)
		close(stop)
	}()
	v.beatUntil(context.Background(), stop)
	mints, extends, revokes := tokens.counts()
	if mints != 1 {
		t.Fatalf("mints = %d", mints)
	}
	if extends < 3 {
		t.Errorf("extends = %d, want the beat to have run several ticks", extends)
	}
	if len(revokes) != 1 {
		t.Errorf("revokes = %v, want the dead-lease exit to end the credential", revokes)
	}
	if v.alive() {
		t.Error("a credential whose lease died must not stay advertised")
	}
}

// TestVisualsBeatSurvivesATransientStoreError: one failed renewal blip must not
// cost a working agent its tool.
func TestVisualsBeatSurvivesATransientStoreError(t *testing.T) {
	tokens := &visTokens{extErr: errors.New("connection reset")}
	v, _, _ := visLoop(tokens, "http://serve.internal:8080").startVisualsTurn(context.Background(), visClaim(), t.TempDir(), nil)
	if !v.extend(context.Background()) {
		t.Error("a store error ended the beat; the turn's lease may still be live")
	}
}

// TestRefreshVisualsTurnLeavesASessionWithoutAToolAlone: the launch environment is
// fixed at session/new, so a session that was started without the visuals door
// cannot be given one mid-life — and its prompt must not mention the tool.
func TestRefreshVisualsTurnLeavesASessionWithoutAToolAlone(t *testing.T) {
	tokens := &visTokens{}
	l := visLoop(tokens, "http://serve.internal:8080")
	s := &liveSession{loop: l, conversationID: visTestConv, done: make(chan struct{})}
	l.live[visTestConv] = s
	rt := &runningTurn{permVoid: make(chan struct{}), loop: l, claim: visClaim()}
	l.refreshVisualsTurn(context.Background(), visClaim(), s, rt)
	if mints, _, _ := tokens.counts(); mints != 0 {
		t.Errorf("mints = %d, want 0: no slot, no mint", mints)
	}
	if got := l.visualsPrompt(visClaim(), "x"); got != "x" {
		t.Errorf("prompt = %q, want it untouched", got)
	}
}

// TestVisualsTokenTTLIsRequestedNotClaimed: the worker asks with the wiring's
// number (or the default) and nothing else — the store's lease clamp, not this
// call, is what bounds the token, and no worker clock enters the request.
func TestVisualsTokenTTLIsRequestedNotClaimed(t *testing.T) {
	tokens := &visTokens{}
	l := visLoop(tokens, "http://serve.internal:8080")
	l.visuals.TokenTTL = 90 * time.Second
	_, _, _ = l.startVisualsTurn(context.Background(), visClaim(), t.TempDir(), nil)
	l2 := visLoop(tokens, "http://serve.internal:8080")
	_, _, _ = l2.startVisualsTurn(context.Background(), visClaim(), t.TempDir(), nil)
	tokens.mu.Lock()
	defer tokens.mu.Unlock()
	if len(tokens.ttls) != 2 {
		t.Fatalf("ttls = %v", tokens.ttls)
	}
	if tokens.ttls[0] != 90*time.Second || tokens.ttls[1] != DefaultVisualsTokenTTL {
		t.Errorf("requested ttls = %v, want the configured value and then the default", tokens.ttls)
	}
}

// TestVisualsConfigEnabledIsAllOrNothing documents the off states, including the
// half-wired one that must read as off.
func TestVisualsConfigEnabledIsAllOrNothing(t *testing.T) {
	tokens := &visTokens{}
	for _, tc := range []struct {
		name string
		cfg  VisualsConfig
		want bool
	}{
		{"zero", VisualsConfig{}, false},
		{"url only", VisualsConfig{URL: "http://x.internal"}, false},
		{"tokens only", VisualsConfig{Tokens: tokens}, false},
		{"both", VisualsConfig{URL: "http://x.internal", Tokens: tokens}, true},
		{"blank url", VisualsConfig{URL: "   ", Tokens: tokens}, false},
	} {
		if got := tc.cfg.enabled(); got != tc.want {
			t.Errorf("%s: enabled() = %v, want %v", tc.name, got, tc.want)
		}
	}
	if _, _, err := VisualsURLParts("https://user:pass@serve.internal/p?x=1"); err == nil {
		t.Error("VisualsURLParts accepted credentials, a path and a query")
	}
	u, host, err := VisualsURLParts("http://serve.internal:18080/")
	if err != nil || u != "http://serve.internal:18080" || host != "serve.internal" {
		t.Errorf("VisualsURLParts = %q, %q, %v", u, host, err)
	}
}

// TestRemoveVisualsTurnFilesIsQuietAboutAbsence: turn teardown runs on trees that
// may already be gone, and must not turn a cleanup into a failure.
func TestRemoveVisualsTurnFilesIsQuietAboutAbsence(t *testing.T) {
	if err := RemoveVisualsTurnFiles(VisualsTurnFiles{}); err != nil {
		t.Errorf("empty files: %v", err)
	}
	if err := RemoveVisualsTurnFiles(VisualsTurnFiles{Home: filepath.Join(t.TempDir(), "gone"), rel: ".communication/x"}); err != nil {
		t.Errorf("vanished home: %v", err)
	}
}

// TestVisualsMintCarriesTheClaimsStampedScope is the port's argument contract,
// which is the credential's whole authority: the five identity fields travel in
// their own positions, with the profile the TURN was stamped with rather than the
// conversation's current one (ADR-0068 lets a chat change agent between turns, and
// ADR-0097 § 2's opt-in is read for the profile this turn runs on). A fake that only
// checked non-emptiness would pass a call that swapped project and conversation.
func TestVisualsMintCarriesTheClaimsStampedScope(t *testing.T) {
	tokens := &visTokens{}
	c := visClaim()
	c.WorkerID = "01987a74-5555-7000-8000-abcdef012345"
	if _, _, err := visLoop(tokens, "http://serve.internal:8080").
		startVisualsTurn(context.Background(), c, t.TempDir(), nil); err != nil {
		t.Fatalf("startVisualsTurn: %v", err)
	}
	want := visMintArgs{c.ProjectID, c.ConversationID, c.TurnID, c.OwnerID, c.AgentProfileID}
	got := tokens.minted()
	if len(got) != 1 || got[0] != want {
		t.Fatalf("mint args = %v, want exactly %+v", got, want)
	}
	// A field swap is the failure this exists to see: the fake would refuse a
	// non-uuid, and the real store would refuse a mint whose conversation does not
	// belong to the project it names.
	swapped := visMintArgs{c.ConversationID, c.ProjectID, c.TurnID, c.OwnerID, c.AgentProfileID}
	if swapped == want {
		t.Fatal("the fixture's ids are not distinct; the test cannot see a swap")
	}
}

// TestRemoveVisualsTurnFilesNeverRemovesAnotherTurnsCredential is ADR-0097 § 2's
// "no turn unlinks another turn's live credential" as one mechanical rule: a
// teardown removes the file only while it still holds the token THIS delivery wrote,
// compared on the digest the handle carries. Two turns of one reused session share
// the path their launch environment names, so a bare remove is the bug.
func TestRemoveVisualsTurnFilesNeverRemovesAnotherTurnsCredential(t *testing.T) {
	home := t.TempDir()
	first, err := WriteVisualsTurnFile(home, "http://serve.internal:8080", visTestConv, visTestTurn, visTestTok)
	if err != nil {
		t.Fatalf("first write: %v", err)
	}
	// The same path, another turn's token: what the refresh of a reused session
	// does, and what the previous turn's late teardown must not undo.
	replacement := "vis_" + strings.Repeat("b", 42) + "c"
	second, err := WriteVisualsTurnFile(home, "http://serve.internal:8080", visTestConv, visTestTurn, replacement)
	if err != nil {
		t.Fatalf("second write over the same path: %v", err)
	}
	if err := RemoveVisualsTurnFiles(first); err != nil {
		t.Fatalf("RemoveVisualsTurnFiles (the displaced turn): %v", err)
	}
	raw, err := os.ReadFile(second.TokenPath)
	if err != nil || strings.TrimSpace(string(raw)) != replacement {
		t.Fatalf("a late teardown removed or changed the live credential: %q (%v)", raw, err)
	}
	// The owner of the credential that IS there still gets its cleanup.
	if err := RemoveVisualsTurnFiles(second); err != nil {
		t.Fatalf("RemoveVisualsTurnFiles (the owning turn): %v", err)
	}
	if _, err := os.Stat(second.TokenPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the owning turn's teardown left the file standing: %v", err)
	}
	// A hand-built delivery with nothing to compare on removes nothing: guessing
	// whose credential a shared path holds is exactly what this guard is for.
	handBuilt := VisualsTurnFiles{Home: home, TokenPath: second.TokenPath, rel: second.rel}
	if _, err := WriteVisualsTurnFile(home, "http://serve.internal:8080", visTestConv, visTestTurn, visTestTok); err != nil {
		t.Fatal(err)
	}
	if err := RemoveVisualsTurnFiles(handBuilt); err == nil {
		t.Error("RemoveVisualsTurnFiles removed a file it had no digest for")
	}
}

// TestVisualsReusedSessionRidesPastThePreviousTurnsTeardown is the race the review
// measured, as one deterministic case: turn N's teardown is in flight (its revoke
// takes a round trip) when turn N+1 rides the same live session. Before the fix, the
// refresh wrote N+1's credential into the path and N's teardown — deleting the file it
// believed it owned — took the live tool away: the agent was told the tool existed and
// the CLI then refused a missing token file.
func TestVisualsReusedSessionRidesPastThePreviousTurnsTeardown(t *testing.T) {
	home := t.TempDir()
	tokens := &visTokens{distinct: true, revokeDelay: 150 * time.Millisecond}
	l := visLoop(tokens, "http://serve.internal:8080")

	first := visClaim()
	v1, _, err := l.startVisualsTurn(context.Background(), first, home, nil)
	if err != nil || v1 == nil {
		t.Fatalf("turn one's credential: %v (%v)", v1, err)
	}
	s := &liveSession{loop: l, conversationID: visTestConv, done: make(chan struct{})}
	s.vis.Store(v1)
	permVoid := make(chan struct{})
	go v1.beatUntil(context.Background(), permVoid)
	close(permVoid)                   // turn one is over: its teardown starts
	time.Sleep(20 * time.Millisecond) // …and is inside the revoke
	second := visClaim()              // turn two rides the same session
	second.TurnID = "01987a70-7777-7000-8000-abcdef012345"
	rt2 := &runningTurn{permVoid: make(chan struct{}), voidOnce: sync.Once{}, loop: l, claim: second}
	l.refreshVisualsTurn(context.Background(), second, s, rt2)

	raw, err := os.ReadFile(v1.files.TokenPath)
	if err != nil {
		t.Fatalf("the reused session's token file is gone: %v", err)
	}
	if got := strings.TrimSpace(string(raw)); got != visTokenOf(tokens, 2) {
		t.Errorf("the path the session's env names holds %q, want turn two's token %q", got, visTokenOf(tokens, 2))
	}
	if !s.visualsLive(second.TurnID) {
		t.Error("the session does not advertise the credential its current turn holds")
	}
	if s.visualsLive(first.TurnID) {
		t.Error("the displaced turn's credential is still advertised")
	}
	if v1.alive() {
		t.Error("the displaced handle was never closed: its revoke never ran")
	}
	if _, _, revokes := tokens.counts(); len(revokes) != 1 || revokes[0] != first.TurnID {
		t.Errorf("revokes = %v, want turn one's id exactly once", revokes)
	}
	v2 := s.vis.Load()
	close(rt2.permVoid) // turn two ends the same way
	<-v2.stopped
	if _, _, revokes := tokens.counts(); len(revokes) != 2 || revokes[1] != second.TurnID {
		t.Errorf("revokes = %v, want both turns' ids", revokes)
	}
	if _, err := os.Stat(v1.files.TokenPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("turn two's file survived its own turn end: %v", err)
	}
}

// visTokenOf names the nth distinct token visTokens hands out.
func visTokenOf(f *visTokens, n int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return "vis_" + fmt.Sprintf("%043d", n*7)
}

// TestRefreshVisualsTurnKeepsTheToolSlotAfterABlip: one dropped connection is a fact
// about the network, not about the profile's opt-in, so it must cost this turn and
// not the session. The slot stands (with a handle of another turn's, which
// visualsLive therefore never advertises), the prompt stays quiet, and the next turn
// asks the store again.
func TestRefreshVisualsTurnKeepsTheToolSlotAfterABlip(t *testing.T) {
	home := t.TempDir()
	tokens := &visTokens{distinct: true}
	l := visLoop(tokens, "http://serve.internal:8080")
	first := visClaim()
	v1, _, _ := l.startVisualsTurn(context.Background(), first, home, nil)
	s := &liveSession{loop: l, conversationID: visTestConv, done: make(chan struct{})}
	s.vis.Store(v1)
	l.live[visTestConv] = s

	second := visClaim()
	second.TurnID = "01987a70-8888-7000-8000-abcdef012345"
	rt2 := &runningTurn{permVoid: make(chan struct{}), voidOnce: sync.Once{}, loop: l, claim: second}
	tokens.mu.Lock()
	tokens.mintErr = errors.New("dial tcp: connection refused")
	tokens.mu.Unlock()
	l.refreshVisualsTurn(context.Background(), second, s, rt2)

	if s.visualsLive(second.TurnID) {
		t.Error("a turn with no credential advertised the tool")
	}
	if got := l.visualsPrompt(second, "x"); got != "x" {
		t.Errorf("prompt = %q, want it quiet while the mint is failing", got)
	}
	if s.vis.Load() == nil {
		t.Fatal("a dropped connection cleared the session's tool slot: only a profile change may do that")
	}
	tokens.mu.Lock()
	tokens.mintErr = nil
	tokens.mu.Unlock()

	third := visClaim()
	third.TurnID = "01987a70-9999-7000-8000-abcdef012345"
	rt3 := &runningTurn{permVoid: make(chan struct{}), voidOnce: sync.Once{}, loop: l, claim: third}
	l.refreshVisualsTurn(context.Background(), third, s, rt3)
	if !s.visualsLive(third.TurnID) {
		t.Fatal("the session never asked again after the blip cleared")
	}
	if got := l.visualsPrompt(third, "x"); !strings.Contains(got, "communication visuals publish") {
		t.Errorf("prompt = %q, want the tool brief once the credential is back", got)
	}
	close(rt3.permVoid)
}

// TestRefreshVisualsTurnStopsAskingWhenTheMintIsRefused is the other half of the same
// rule: the typed refusal is the profile's flag, which does not flicker, so the
// session stops minting — and does not spend a round trip per turn on a tool its
// profile does not have.
func TestRefreshVisualsTurnStopsAskingWhenTheMintIsRefused(t *testing.T) {
	home := t.TempDir()
	tokens := &visTokens{distinct: true}
	l := visLoop(tokens, "http://serve.internal:8080")
	first := visClaim()
	v1, _, _ := l.startVisualsTurn(context.Background(), first, home, nil)
	s := &liveSession{loop: l, conversationID: visTestConv, done: make(chan struct{})}
	s.vis.Store(v1)
	l.live[visTestConv] = s

	tokens.mu.Lock()
	tokens.mintErr = fmt.Errorf("%w: profile visuals_enabled is false", ErrVisualsMintRefused)
	tokens.mu.Unlock()
	second := visClaim()
	second.TurnID = "01987a70-aaaa-7000-8000-abcdef012345"
	l.refreshVisualsTurn(context.Background(), second, s,
		&runningTurn{permVoid: make(chan struct{}), voidOnce: sync.Once{}, loop: l, claim: second})
	if s.vis.Load() != nil {
		t.Error("a refused mint left the tool slot standing")
	}
	// The flag stays off: a later turn of the same session does not re-ask.
	tokens.mu.Lock()
	tokens.mintErr = nil
	tokens.mu.Unlock()
	third := visClaim()
	third.TurnID = "01987a70-bbbb-7000-8000-abcdef012345"
	l.refreshVisualsTurn(context.Background(), third, s,
		&runningTurn{permVoid: make(chan struct{}), voidOnce: sync.Once{}, loop: l, claim: third})
	// Two attempts: the launch's own mint and the refused refresh. A third would
	// mean the session kept asking for a tool its profile says no to.
	if mints, _, _ := tokens.counts(); mints != 2 {
		t.Errorf("mints = %d, want 2 (the launch, then the refusal, then nothing): a session off stays off until it relaunches", mints)
	}
	if got := l.visualsPrompt(third, "x"); got != "x" {
		t.Errorf("prompt = %q, want it untouched", got)
	}
}

// ---------------------------------------------------- the launch-time arm (finding 2)
//
// Everything above tests the credential's life. What this section tests is the one
// thing that makes it usable: the mint, the launch environment and the egress host
// all join the launch, before the sandbox chain runs (turnloop.go's sessionFor). No
// test covered that seam before this file existed — the call site could be deleted
// and the package stayed green, which is how a launch-time guarantee turns into a
// comment.
//
// The fixture is real where the guarantee is real: a real workspace manager over
// lab scratch, a real git repository to mirror, and a real *Unit that Prepare
// produced — because the seam under test is "what joined the launch of an actual
// unit", and a hand-built Unit would only assert the test's own shape. The sandbox
// is the fake the package already uses (Verify answers, nothing execs), so the
// assertions run on the spec the unit handed it: the adapter environment and the
// policy profile, which are exactly the two artifacts the visuals tool needs at
// launch time.

// visLaunchStore is the loop's persistence port for these tests, with only the
// reads and appends sessionFor makes. Like turnegress_test.go's fake it embeds the
// interface, so a call to any other method panics loudly rather than quietly
// succeeding: the arm must not grow a second persistence dependency unnoticed.
type visLaunchStore struct {
	TurnStore
	mu       sync.Mutex
	repos    []Repo
	events   []TurnEvent
	status   string
	bindings int
}

func (s *visLaunchStore) ProjectRepos(context.Context, string) ([]Repo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Repo(nil), s.repos...), nil
}

func (s *visLaunchStore) WorkspaceEvent(_ context.Context, _ Claim, ev TurnEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, ev)
	return nil
}

func (s *visLaunchStore) AppendConversationEvent(_ context.Context, _ string, ev TurnEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, ev)
	return nil
}

func (s *visLaunchStore) ResumableSession(context.Context, string, string, string) (domain.SessionInfo, bool, error) {
	return domain.SessionInfo{}, false, nil
}

func (s *visLaunchStore) RecordBinding(context.Context, Claim, domain.SessionInfo) (string, []string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bindings++
	return "binding-1", nil, nil
}

func (s *visLaunchStore) SetConversationStatus(_ context.Context, _, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = status
	return nil
}

// visTopoStore is the WorkspaceStore the unit service needs: enough topology to
// claim a workspace and record its repositories, and nothing else.
type visTopoStore struct {
	WorkspaceStore
	mu      sync.Mutex
	volumes []VolumeRecord
	repos   []WorkspaceRepo
}

func (s *visTopoStore) RecordVolume(_ context.Context, v VolumeRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.volumes = append(s.volumes, v)
	return nil
}

func (s *visTopoStore) ClaimWorkspace(_ context.Context, req WorkspaceClaim) (WorkspaceDecision, error) {
	return WorkspaceDecision{Kind: DecisionCreated, WorkspaceID: "01visworkspace", RootPath: req.RootPath}, nil
}

func (s *visTopoStore) RecordRepos(_ context.Context, _ string, rows []WorkspaceRepo, _ bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.repos = append(s.repos, rows...)
	return nil
}

func (s *visTopoStore) WorkspaceRepos(context.Context, string) ([]WorkspaceRepoState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]WorkspaceRepoState, 0, len(s.repos))
	for i, r := range s.repos {
		out = append(out, WorkspaceRepoState{
			RowID: fmt.Sprintf("row-%d", i), RepositoryID: r.RepositoryID, CheckoutPath: r.CheckoutPath,
			MirrorPath: r.MirrorPath, AdminDir: r.AdminDir, RunRef: r.RunRef, BaseCommit: r.BaseCommit,
		})
	}
	return out, nil
}

// visRecorderSandbox is the AgentSandbox seam: it records the spec it was asked to
// verify and answers "verified". Nothing execs; the assertions read the spec, which
// is where the launch-time facts live.
type visRecorderSandbox struct {
	mu    sync.Mutex
	specs []nono.LaunchSpec
}

func (s *visRecorderSandbox) Verify(_ context.Context, spec nono.LaunchSpec) (*nono.VerificationResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.specs = append(s.specs, spec)
	return &nono.VerificationResult{
		Backend: "nono", Version: nono.PinnedVersion, PolicyDigest: "sha256:vis-fake",
		PolicyRef: spec.Profile.Path, AfUnixMediation: "closed", Verified: true,
	}, nil
}

func (s *visRecorderSandbox) Probe(context.Context) (domain.SandboxCapabilities, error) {
	return domain.SandboxCapabilities{Backend: "nono", Filesystem: true, Network: true, Verified: true}, nil
}

func (s *visRecorderSandbox) last() nono.LaunchSpec {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.specs[len(s.specs)-1]
}

type visAxesSource struct{ axes ProfileAxes }

func (a visAxesSource) ProfileFor(context.Context, string) (ProfileAxes, error) { return a.axes, nil }

type visNoWorkPrep struct{}

func (visNoWorkPrep) Prepare(context.Context, string, []Repo) (string, []string, error) {
	return "", nil, errors.New("worker: this fixture prepares units, not the M2 workdir")
}

// visLabScratch is the lab convention for a test scratch directory: the workspace
// package refuses a root under $TMPDIR, so a fixture that needs a real tree builds
// under ~/.cache/communication-lab/go-test and skips when that location is itself
// unusable (unit_fixture_test.go's rule, restated because the fixture there lives in
// the external test package and this file is the internal one).
func visLabScratch(t *testing.T, name string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git binary required for a real workspace: %v", err)
	}
	base := os.Getenv("COMMUNICATION_LAB_SCRATCH")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Skipf("no home directory for lab scratch: %v", err)
		}
		base = filepath.Join(home, ".cache", "communication-lab", "go-test")
	}
	dir := filepath.Join(base, name, t.Name(), time.Now().Format("150405.000"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create lab scratch: %v", err)
	}
	if err := wsgit.RefuseTempPath(dir); err != nil {
		t.Skipf("lab scratch location: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// visSeedBareRepo is one commit on one branch, pushed to a bare repository, as a
// clone URL. The mirror clone refuses a directory that is not a repository, so the
// seed is real git and not a mkdir.
func visSeedBareRepo(t *testing.T, root string) string {
	t.Helper()
	bare := filepath.Join(root, "seed.git")
	work := filepath.Join(root, "seed-work")
	for _, d := range []string{bare, work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...) //nolint:gosec // fixture argv
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Seed", "GIT_AUTHOR_EMAIL=seed@communication.test",
			"GIT_COMMITTER_NAME=Seed", "GIT_COMMITTER_EMAIL=seed@communication.test",
			"GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run(bare, "init", "--bare", "--initial-branch=main")
	run(work, "init", "--initial-branch=main")
	run(work, "config", "user.name", "Seed")
	run(work, "config", "user.email", "seed@communication.test")
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("# seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(work, "add", "-A")
	run(work, "commit", "-qm", "seed")
	run(work, "remote", "add", "origin", bare)
	run(work, "push", "origin", "main")
	return bare
}

// visLaunchFixture wires the loop the worker builds on a sandboxed chat turn: real
// unit service over a real repository, a recorded sandbox, and the visuals config.
// Enforcement is `required` because that is the mode whose launch has a policy
// profile to carry an egress host.
func visLaunchFixture(t *testing.T, tokens VisualsTokens) (*TurnLoop, *visRecorderSandbox, *UnitService, string) {
	t.Helper()
	root := visLabScratch(t, "visuals-launch")
	seed := visSeedBareRepo(t, root)
	for _, d := range []string{"workspaces", "repos", "launcher-home", "policy"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mgr, err := wsgit.NewManager(filepath.Join(root, "workspaces"), filepath.Join(root, "repos"),
		&wsgit.Runner{NeutralDir: root})
	if err != nil {
		t.Fatalf("workspace manager: %v", err)
	}
	topo := &visTopoStore{}
	sandbox := &visRecorderSandbox{}
	svc := &UnitService{
		Store:        topo,
		Workspaces:   mgr,
		Sandbox:      sandbox,
		Profiles:     visAxesSource{ProfileAxes{AgentProfileID: visTestProf, LauncherID: "claude", WorkspaceMode: "clone"}},
		LauncherHome: filepath.Join(root, "launcher-home"),
		PolicyDir:    filepath.Join(root, "policy"),
		GitIdentity:  acp.GitIdentityEnv{Name: "Communication Test", Email: "test@communication.test"},
		Enforcement:  domain.EnforceRequired,
		// The binary is named, never run: this fixture asserts the SPEC the unit
		// handed the sandbox, and the sandbox here answers without exec'ing.
		SandboxPath: filepath.Join(root, "nono-not-installed"),
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	store := &visLaunchStore{repos: []Repo{{
		ID: visTestRepo, Name: "seed", GitURL: seed, DefaultBranch: "main",
	}}}
	spawn := &spawnStub{}
	spawn.queue(newAgentSessionStub(domain.SessionInfo{ACPSessionID: "acp-vis-1", LauncherID: "claude",
		Origin: events.SessionOriginNew}))
	l, err := NewTurnLoop(TurnConfig{
		LeaseTTL:      30 * time.Second,
		RenewInterval: time.Minute, // the visuals beat rides it (visualsBeatInterval)
		AskModeID:     func(string) string { return "default" },
	}, store, spawn, visNoWorkPrep{}, func() string { return visTestWorker },
		WithUnits(svc), WithVisuals(VisualsConfig{URL: "http://serve.internal:8080", Tokens: tokens}),
		WithTurnLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatalf("new turn loop: %v", err)
	}
	l.mailBox = nil
	return l, sandbox, svc, root
}

// visLaunchClaim is a chat turn in the shape the loop expects: an explicit asking
// mode with a known prompting mode id, a profile, and a fenced lease.
func visLaunchClaim(turnID string) Claim {
	return Claim{
		TurnID: turnID, ConversationID: visTestConv, ProjectID: visTestProj,
		OrganizationID: visTestOrg, WorkerID: visTestWorker, FencingToken: 3,
		LauncherID: "claude", PermissionMode: "deny", AgentProfileID: visTestProf,
		OwnerID: visTestUser,
	}
}

// TestSessionForArmsTheVisualsLaunch is ADR-0097 § 2's launch-time half, seen from the
// one place both of its delivery facts are knowable at once: after the unit was
// prepared, before the sandbox chain. It asserts all three — the mint happened, the
// three COMMUNICATION_VISUALS_* entries joined the adapter environment the launch
// actually carries, and serve's host joined the policy profile's egress allowlist the
// policy digest commits to. Delete any one of them and this test fails; deleting the
// call site fails it at the mint count.
func TestSessionForArmsTheVisualsLaunch(t *testing.T) {
	tokens := &visTokens{}
	l, sandbox, _, _ := visLaunchFixture(t, tokens)
	c := visLaunchClaim(visTestTurn)
	rt := &runningTurn{loop: l, claim: c, permVoid: make(chan struct{}), voidOnce: sync.Once{}}

	s, err := l.sessionFor(context.Background(), c, rt)
	if err != nil {
		t.Fatalf("sessionFor: %v", err)
	}
	t.Cleanup(func() { rt.voidPermissions() })
	if s == nil || s.unit == nil {
		t.Fatal("sessionFor returned no session or no unit: the fixture prepared nothing")
	}
	if mints, _, _ := tokens.counts(); mints != 1 {
		t.Fatalf("mints = %d, want the one credential this turn's launch was armed with", mints)
	}

	spec := sandbox.last()
	env := strings.Join(spec.AdapterEnv, "\n")
	for _, want := range []string{
		"COMMUNICATION_VISUALS_URL=http://serve.internal:8080",
		"COMMUNICATION_VISUALS_CONVERSATION_ID=" + visTestConv,
	} {
		if !strings.Contains(env, want) {
			t.Errorf("the adapter environment has no %q:\n%s", want, env)
		}
	}
	tfFile := envVal(spec.AdapterEnv, "COMMUNICATION_VISUALS_TOKEN_FILE")
	if tfFile == "" {
		t.Fatalf("the adapter environment names no token file:\n%s", env)
	}
	if !strings.HasPrefix(tfFile, s.unit.Layout.Home+"/") {
		t.Errorf("COMMUNICATION_VISUALS_TOKEN_FILE = %q, want a path under the agent HOME %q",
			tfFile, s.unit.Layout.Home)
	}
	if _, err := os.Stat(tfFile); err != nil {
		t.Errorf("the env names a token file that does not exist: %v", err)
	}
	if strings.Contains(env, visTestTok) {
		t.Error("the launch environment carries the credential itself, not only its path")
	}
	// The other half of the arm: without the host in the profile the tool is
	// unreachable, which is a launch-time fact because the digest commits to it.
	if !slices.Contains(spec.Profile.EgressHosts, "serve.internal") {
		t.Errorf("the unit's policy profile egress hosts = %v, want serve.internal in the allowlist",
			spec.Profile.EgressHosts)
	}
	// And the credential is this turn's, advertised to this turn and no other.
	if !s.visualsLive(visTestTurn) {
		t.Error("the session does not report the credential its launch armed")
	}
	if got := l.visualsPrompt(c, "draw it"); !strings.Contains(got, "communication visuals publish") {
		t.Errorf("prompt = %q, want the tool brief the credential entitles", got)
	}
}

// TestSessionForLaunchesQuietlyWithoutTheTool is the same seam with the opt-in closed:
// a worker with no visuals wiring, or a profile the store refuses a mint for, launches
// with none of the three entries, no egress host beyond the defaults, and not one word
// about a tool in the prompt (ADR-0097 § 2: an advertised tool the agent cannot use is
// a trap).
func TestSessionForLaunchesQuietlyWithoutTheTool(t *testing.T) {
	tokens := &visTokens{mintErr: fmt.Errorf("%w: profile visuals_enabled is false", ErrVisualsMintRefused)}
	l, sandbox, _, _ := visLaunchFixture(t, tokens)
	c := visLaunchClaim("01987a70-cccc-7000-8000-abcdef012345")
	rt := &runningTurn{loop: l, claim: c, permVoid: make(chan struct{}), voidOnce: sync.Once{}}
	s, err := l.sessionFor(context.Background(), c, rt)
	if err != nil {
		t.Fatalf("sessionFor with the tool off: %v", err)
	}
	t.Cleanup(func() { rt.voidPermissions() })
	spec := sandbox.last()
	for _, name := range []string{"COMMUNICATION_VISUALS_URL", "COMMUNICATION_VISUALS_TOKEN_FILE",
		"COMMUNICATION_VISUALS_CONVERSATION_ID"} {
		if v := envVal(spec.AdapterEnv, name); v != "" {
			t.Errorf("a turn with no credential still carries %s=%q", name, v)
		}
	}
	if slices.Contains(spec.Profile.EgressHosts, "serve.internal") {
		t.Error("a turn with no credential still opened its egress allowlist to serve")
	}
	if got := l.visualsPrompt(c, "draw it"); got != "draw it" {
		t.Errorf("prompt = %q, want the turn's own words and nothing about a tool", got)
	}
	entries, err := os.ReadDir(filepath.Join(s.unit.Layout.Home, ".communication"))
	if err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "visuals-token") {
				t.Errorf("a refused mint still wrote %s under the agent HOME", e.Name())
			}
		}
	}
}

// ---------------------------------------------------- the MCP arm (ADR-0097 § 2)
//
// The visuals door joins the launch beside the CLI's: a turn that holds a
// credential also offers serve's MCP endpoint as an mcpServers entry, the
// orchestrator's entry shape exactly (name, URL, Authorization header). The
// worker's contract is the OFFER — the SessionRequest carries the entry — and
// the ACP adapter's is the GATE: sessionMCPServers delivers the entry to
// session/new only to an agent that advertises mcpCapabilities.http, which the
// acp package pins with TestHandshakeSendsMCPWhenAgentSupportsHTTP and
// TestHandshakeDropsMCPWithoutCap. What these tests hold is the half the worker
// owns: with the credential, the entry; without it, nothing at all — an MCP
// server that always 401s is a trap.

// TestSessionForCarriesTheVisualsMCPServer is the launch-time seam with the
// tool armed: the spawn receives exactly one mcpServers entry, named
// "communication-visuals", pointing at VisualsMCPPath on the wiring's URL and
// carrying THIS turn's minted token in its Authorization header — the same
// credential the token file holds, and the only place the token string is
// needed in memory.
func TestSessionForCarriesTheVisualsMCPServer(t *testing.T) {
	tokens := &visTokens{}
	l, _, _, _ := visLaunchFixture(t, tokens)
	c := visLaunchClaim(visTestTurn)
	rt := &runningTurn{loop: l, claim: c, permVoid: make(chan struct{}), voidOnce: sync.Once{}}
	s, err := l.sessionFor(context.Background(), c, rt)
	if err != nil {
		t.Fatalf("sessionFor: %v", err)
	}
	t.Cleanup(func() { rt.voidPermissions() })
	if s == nil {
		t.Fatal("sessionFor returned no session: the fixture prepared nothing")
	}
	spawn, ok := l.spawn.(*spawnStub)
	if !ok {
		t.Fatal("the fixture's spawn is not a spawnStub")
	}
	req := spawn.lastReq()
	if len(req.MCPServers) != 1 {
		t.Fatalf("MCPServers = %+v, want exactly the one visuals entry", req.MCPServers)
	}
	entry := req.MCPServers[0]
	if entry.Name != VisualsMCPName {
		t.Errorf("mcp server name = %q, want %q", entry.Name, VisualsMCPName)
	}
	if want := "http://serve.internal:8080" + VisualsMCPPath; entry.URL != want {
		t.Errorf("mcp server URL = %q, want %q", entry.URL, want)
	}
	if len(entry.Headers) != 1 {
		t.Errorf("headers = %v, want only the Authorization pair", entry.Headers)
	}
	if got := entry.Headers["Authorization"]; got != "Bearer "+visTestTok {
		t.Errorf("Authorization = %q, want this turn's minted token", got)
	}
}

// TestSessionForOffersNoVisualsMCPServerWithoutTheCredential is the same seam
// with the opt-in closed: no mint, no entry, no MCP server on the wire — the
// launch the CLI arm also runs quiet (TestSessionForLaunchesQuietlyWithoutTheTool
// holds that half).
func TestSessionForOffersNoVisualsMCPServerWithoutTheCredential(t *testing.T) {
	tokens := &visTokens{mintErr: fmt.Errorf("%w: profile visuals_enabled is false", ErrVisualsMintRefused)}
	l, _, _, _ := visLaunchFixture(t, tokens)
	c := visLaunchClaim("01987a70-cccc-7000-8000-abcdef012345")
	rt := &runningTurn{loop: l, claim: c, permVoid: make(chan struct{}), voidOnce: sync.Once{}}
	if _, err := l.sessionFor(context.Background(), c, rt); err != nil {
		t.Fatalf("sessionFor with the tool off: %v", err)
	}
	t.Cleanup(func() { rt.voidPermissions() })
	spawn, ok := l.spawn.(*spawnStub)
	if !ok {
		t.Fatal("the fixture's spawn is not a spawnStub")
	}
	if got := spawn.lastReq().MCPServers; len(got) != 0 {
		t.Errorf("a turn with no credential offered mcpServers = %+v", got)
	}
}
