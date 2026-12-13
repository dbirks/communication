package discovery

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// maxLineBytes bounds one JSON-RPC line we are willing to buffer. Adapters
// print one object per line; anything longer than this is not a handshake we
// can truthfully parse, so it is reported as a failed probe rather than
// reassembled.
const maxLineBytes = 4 << 20

// probe runs every check for one catalog row.
func (o Options) probe(ctx context.Context, c candidate) Agent {
	a := Agent{
		ID:          c.id,
		SignInHint:  c.signInHint,
		InstallHint: c.installHint,
		State:       NotInstalled,
		SignIn:      o.signIn(ctx, c.id),
	}
	if err := ctx.Err(); err != nil {
		notProbed(&a, "cancelled before anything could be checked")
		return a
	}

	a.Harness = o.resolve(ctx, c.harnessBin)
	a.Adapter = o.resolve(ctx, c.adapterExec)
	if a.Harness == "" && a.Adapter == "" {
		a.Detail = "neither " + c.harnessBin + " nor " + c.adapterExec + " found on PATH or in the known install locations"
		if a.InstallHint != "" {
			a.Detail += "; " + a.InstallHint
		}
		return a
	}

	// The harness version is a property of the CLI, so it is read whenever the
	// CLI is on disk — even when the ACP probe below dominates State.
	if a.Harness != "" {
		a.HarnessVersion = o.version(ctx, a.Harness)
	}

	if a.Adapter == "" {
		a.State = Found
		a.Detail = "harness found but its ACP adapter is not installed; " + a.InstallHint
		return a
	}
	o.handshake(ctx, &a)
	return a
}

// notProbed is the answer when we could not look at all: a cancelled run has
// not established that the agent is missing, only that nobody checked.
func notProbed(a *Agent, why string) {
	a.State = ACPUnknown
	a.Detail = why
}

// resolve finds an executable: PATH through the injectable LookPath seam (the
// same seam internal/agent/acp/factory.go uses), then the fixed known
// locations and opt.Extra. Directories are stat'd for the exact name — the
// process PATH is never walked looking for candidate binaries.
func (o Options) resolve(ctx context.Context, name string) string {
	if err := ctx.Err(); err != nil {
		return ""
	}
	if p, err := o.LookPath(name); err == nil && p != "" {
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
		return p
	}
	for _, dir := range o.searchDirs() {
		if err := ctx.Err(); err != nil {
			return ""
		}
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0o111 != 0 {
			return p
		}
	}
	return ""
}

// version runs `<exe> --version` under a bounded timeout and returns the first
// semver-like token it printed, or "" when the CLI said nothing parseable in
// time. stderr is discarded on purpose: a CLI that echoes its environment in
// a failure message must not have it copied into Agent detail.
func (o Options) version(ctx context.Context, exe string) string {
	vt := defaultVersionCap
	if half := o.Timeout / 2; half > 0 && half < vt {
		vt = half
	}
	cctx, cancel := context.WithTimeout(ctx, vt)
	defer cancel()

	// The same throwaway cwd rule the handshake follows: a `--version` shim may
	// write into its working directory (caches, first-run state, lockfiles),
	// and discovery has no business leaving that in the user's home or in the
	// control plane's launch directory. No temp dir means no version at all —
	// a probe that cannot sandbox the child does not run the child.
	cwd, err := throwawayCwd()
	if err != nil {
		return ""
	}
	defer os.RemoveAll(cwd)

	cmd := exec.CommandContext(cctx, exe, "--version") //nolint:gosec // resolved path, no shell
	cmd.Dir = cwd
	cmd.Env = o.Env
	setNewGroup(cmd)
	// A `<bin> --version` that shells out and keeps the pipe open must not make
	// the probe wait for its grandchild: kill the group at the deadline and
	// bound the reap the same way the handshake probe does.
	cmd.Cancel = func() error { killGroup(cmd); return nil }
	cmd.WaitDelay = teardownGrace
	var out syncBuffer
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	_ = cmd.Run()
	return firstVersion(out.String())
}

// versionRe matches the first semver-ish token in a `--version` line.
var versionRe = regexp.MustCompile(`v?\d+\.\d+(?:\.\d+)?(?:[-+][0-9A-Za-z.\-]+)?`)

// firstVersion returns the first version token in s, without a leading "v".
func firstVersion(s string) string {
	return strings.TrimPrefix(versionRe.FindString(s), "v")
}

// initRequest is the single ACP message discovery ever sends: the documented
// initialize call at protocolVersion 1 with every client capability off, so
// the adapter never tries to read a file, write one, or open a terminal in our
// throwaway cwd. session/new and session/prompt are never sent — those are the
// calls that reach a model or fail on auth.
var initRequest = []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{"fs":{"readTextFile":false,"writeTextFile":false},"terminal":false}}}` + "\n")

// handshake spawns the adapter, sends initialize, and records the observed
// verdict in a.
func (o Options) handshake(ctx context.Context, a *Agent) {
	ptctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()

	// A disposable cwd: adapters write session state, logs and lockfiles
	// relative to their working directory, and a discovery probe must not
	// leave files in the user's checkout or home.
	cwd, err := throwawayCwd()
	if err != nil {
		a.State = ACPUnknown
		a.Detail = "no throwaway working directory available: handshake not attempted"
		return
	}
	defer os.RemoveAll(cwd)

	cmd := exec.Command(a.Adapter) //nolint:gosec // resolved path, no args, no shell
	cmd.Dir = cwd
	cmd.Env = o.Env
	setNewGroup(cmd)
	cmd.Stderr = nil // never surfaced: an adapter's stderr may echo its env

	stdin, err := cmd.StdinPipe()
	if err != nil {
		a.State = ACPFailed
		a.Detail = "adapter stdin: " + truncate(err.Error())
		return
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		a.State = ACPFailed
		a.Detail = "adapter stdout: " + truncate(err.Error())
		return
	}
	cmd.Stdout = pw
	startErr := cmd.Start()
	// The parent's copy of the write end goes away immediately: EOF on stdout
	// then means "the adapter is gone", not "we have not forked yet".
	_ = pw.Close()
	if startErr != nil {
		_ = pr.Close()
		a.State = ACPFailed
		a.Detail = "spawn failed: " + truncate(startErr.Error())
		return
	}

	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()

	readDone := make(chan readOutcome, 1)
	go func() {
		resp, err := readInitializeResponse(pr)
		readDone <- readOutcome{resp: resp, err: err}
	}()

	// The deadline is enforced by tearing the child down and closing our read
	// end, which is what unblocks the reader goroutine: a killed adapter's
	// stdout reaches EOF.
	if _, err := stdin.Write(initRequest); err != nil {
		_ = teardown(stdin, cmd, waited)
		_ = pr.Close()
		a.State = ACPFailed
		a.Detail = "adapter stdin write: " + truncate(err.Error())
		return
	}

	var got readOutcome
	select {
	case got = <-readDone:
	case <-ptctx.Done():
		killGroup(cmd)
		_ = pr.Close()
		got = <-readDone
	}
	waitErr := teardown(stdin, cmd, waited)
	_ = pr.Close()
	a.State, a.Detail = verdict(got, waitErr, ptctx.Err(), o.Timeout)
	if got.resp != nil {
		a.ProtocolVersion = got.resp.protocolVersion()
		a.AgentInfo = got.resp.agentInfo()
	}
}

// throwawayCwd creates the disposable working directory every probe child runs
// in, and returns it for the caller to remove when the child is gone.
func throwawayCwd() (string, error) {
	return os.MkdirTemp("", "communication-discovery-")
}

// readOutcome is one stdout-reader result.
type readOutcome struct {
	resp *initResponse
	err  error
}

// verdict turns a probe's observations into a State and a short reason. A
// deadline is always ACPUnknown: an adapter that did not answer in time has
// not been shown to be broken.
func verdict(got readOutcome, waitErr error, ctxErr error, timeout time.Duration) (State, string) {
	if got.resp != nil {
		if e := got.resp.rpcError(); e != "" {
			return ACPFailed, "initialize returned an error: " + truncate(e)
		}
		return ACPOK, "initialize answered"
	}
	if ctxErr != nil {
		return ACPUnknown, "no initialize response within " + durationString(timeout) +
			": timed out, not reported as broken"
	}
	if got.err != nil {
		return ACPFailed, "adapter output unreadable: " + truncate(got.err.Error())
	}
	exit := "adapter exited without answering initialize"
	if waitErr != nil {
		exit += ": " + truncate(waitErr.Error())
	}
	return ACPFailed, exit
}

// teardown closes the adapter's stdin, gives it grace to exit on its own, then
// kills its process group and reaps it. It returns the reap error, if any.
func teardown(stdin io.WriteCloser, cmd *exec.Cmd, waited <-chan error) error {
	_ = stdin.Close()
	err, ok := peek(waited, teardownGrace)
	if !ok {
		killGroup(cmd)
		err, _ = peek(waited, teardownGrace)
	}
	return err
}

// peek waits for a channel value up to d, reporting whether one arrived.
func peek(ch <-chan error, d time.Duration) (error, bool) {
	select {
	case err := <-ch:
		return err, true
	case <-time.After(d):
		return nil, false
	}
}

// readInitializeResponse reads stdout lines until the response with id 1
// arrives. Everything else — notifications, server-initiated requests,
// non-JSON banner lines — is ignored, because discovery answers nothing.
func readInitializeResponse(r io.Reader) (*initResponse, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), maxLineBytes)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var resp initResponse
		if err := json.Unmarshal(line, &resp); err != nil {
			continue
		}
		if !resp.isResponseTo(1) {
			continue
		}
		return &resp, nil
	}
	if err := sc.Err(); err != nil && !errors.Is(err, os.ErrClosed) && !errors.Is(err, io.ErrClosedPipe) {
		return nil, err
	}
	return nil, nil
}

// initResponse is the subset of an ACP initialize response discovery records.
type initResponse struct {
	ID     json.RawMessage `json:"id"`
	Error  *rpcError       `json:"error"`
	Result *initResult     `json:"result"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type initResult struct {
	ProtocolVersion int       `json:"protocolVersion"`
	AgentInfo       agentInfo `json:"agentInfo"`
}

type agentInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// isResponseTo reports whether this message answers request id want. Adapters
// may echo the id as a number or a string, so both forms are accepted.
func (r *initResponse) isResponseTo(want int) bool {
	if len(r.ID) == 0 {
		return false
	}
	var num float64
	if err := json.Unmarshal(r.ID, &num); err == nil {
		return int(num) == want
	}
	var s string
	if err := json.Unmarshal(r.ID, &s); err == nil {
		return s == strconv.Itoa(want)
	}
	return false
}

func (r *initResponse) protocolVersion() int {
	if r.Result == nil {
		return 0
	}
	return r.Result.ProtocolVersion
}

func (r *initResponse) agentInfo() string {
	if r.Result == nil {
		return ""
	}
	return strings.TrimSpace(r.Result.AgentInfo.Name + " " + r.Result.AgentInfo.Version)
}

func (r *initResponse) rpcError() string {
	if r.Error == nil {
		return ""
	}
	return fmt.Sprintf("code %d: %s", r.Error.Code, r.Error.Message)
}

// setNewGroup puts the child in its own process group so teardown can take the
// adapter and everything it spawned: an npm shim forks, and killing only the
// shim leaves the real server holding our pipes.
func setNewGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killGroup signals the child's whole process group.
func killGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

// truncate keeps Detail short and single-line.
func truncate(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 180 {
		s = s[:180] + "…"
	}
	return s
}

// durationString prints a timeout the way a human wrote it.
func durationString(d time.Duration) string {
	if d >= time.Second {
		return strconv.FormatFloat(d.Seconds(), 'f', -1, 64) + "s"
	}
	return d.String()
}

// syncBuffer is a mutex-guarded, size-capped buffer for child output, which
// exec may write from its own goroutine while we read it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() < 8*1024 {
		b.buf.Write(p)
	}
	return len(p), nil
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// signIn answers the credential question without a model call, without the
// network, and without reading any secret value: it checks that the harness's
// own credential store exists, and for claude's `.claude.json` only whether the
// top-level `oauthAccount` key is present.
//
// TODO(L3+): `claude auth status --json`, `codex login status` and
// `pi auth check --json` all report this directly (subcommand shapes verified
// on the installed CLIs, 2026-12-13), and would also see an expired token —
// but each may refresh over the network, so none of them is safe here.
// Do not add them to this path without observing a --local / offline mode.
func (o Options) signIn(ctx context.Context, id string) SignIn {
	if err := ctx.Err(); err != nil {
		return SignInUnknown
	}
	switch id {
	case "claude":
		// Claude Code keeps its OAuth store under the config dir; the launcher
		// registry names CLAUDE_CONFIG_DIR as that location
		// (internal/agent/acp/launchers.go). Presence of the file is the whole
		// answer — its contents are never opened.
		if fileExists(o.configDir("CLAUDE_CONFIG_DIR", ".claude"), ".credentials.json") {
			return SignedIn
		}
		if hasJSONKey(filepath.Join(o.Home, ".claude.json"), "oauthAccount") {
			return SignedIn
		}
		return SignInUnknown
	case "codex":
		if fileExists(o.configDir("CODEX_HOME", ".codex"), "auth.json") {
			return SignedIn
		}
		return NotSignedIn
	case "pi":
		if fileExists(o.configDir("PI_CODING_AGENT_DIR", ".pi/agent"), "models.json") {
			return SignedIn
		}
		return SignInUnknown
	default:
		return SignInUnknown
	}
}

// configDir resolves a harness credential directory from its env override or
// its default (slash-separated) under Home, returning "" when neither is
// available.
func (o Options) configDir(envVar, rel string) string {
	if v := strings.TrimSpace(os.Getenv(envVar)); v != "" {
		return v
	}
	if o.Home == "" {
		return ""
	}
	return filepath.Join(o.Home, filepath.FromSlash(rel))
}

// fileExists reports whether dir/name is a regular file. dir may be "".
func fileExists(dir, name string) bool {
	if dir == "" {
		return false
	}
	st, err := os.Stat(filepath.Join(dir, name))
	return err == nil && st.Mode().IsRegular()
}

// hasJSONKey reports whether the JSON object at path has key, without
// materialising or returning any value: it walks top-level keys and skips the
// ones it does not need, so a multi-megabyte config file is not loaded into
// the probe and no value can leak into detail.
func hasJSONKey(path, key string) bool {
	if path == "" {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	dec := json.NewDecoder(f)
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return false
	}
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return false
		}
		name, ok := k.(string)
		if !ok {
			return false
		}
		if name == key {
			return true
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return false
		}
	}
	return false
}
