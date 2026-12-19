package worker

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ADR-0097 § 2: the visuals tool channel. An agent running on a profile that
// opted in gets ONE credential for ONE turn, delivered as a 0400 file under its
// own HOME and named by the launch environment:
//
//   - COMMUNICATION_VISUALS_URL                serve's address, as the sandbox reaches it
//   - COMMUNICATION_VISUALS_TOKEN_FILE         the turn-scoped file holding the token
//   - COMMUNICATION_VISUALS_CONVERSATION_ID    the conversation publish writes into
//
// The secret itself is never in the environment (only its path is), never
// journalled, never echoed into a transcript. What this type keeps is the
// credential's id — which is what revoke names — and the minted string lives only
// as a parameter on the stack of the one function that writes it to disk.
//
// Two facts drive the shape of this file:
//
//  1. The token's life IS the turn's lease. The mint clamps expires_at to the
//     turn's current lease_expires_at in its own statement (the store refuses a
//     mint for a turn that is not live), and Extend raises it no higher than the
//     lease the control plane wrote. So the bound cannot be widened from here:
//     the worst a worker can do by asking is keep the token exactly as alive as
//     the turn already is.
//  2. The file name is turn-scoped (`.communication/visuals-token-<turn id>`),
//     and the launch environment is fixed when the session is created. A chat
//     session can outlive one turn (ADR-0092), so every later turn that rides a
//     live session re-mints its own credential and rewrites the file that
//     session's environment already names — through a tmp file plus an atomic
//     rename, so a reader never sees a half-written token, and only after the
//     previous turn's credential was revoked. No turn overwrites or unlinks
//     another turn's live credential; the ADR's rejection of the orchestrator's
//     fixed-path remove-then-create writer is exactly about that hazard, and
//     atomic replacement is the shape that fits a per-turn credential.
//     Because the reused session's turns share one path, removal is guarded twice
//     over: a turn deletes the file only when its first line still hashes to THAT
//     turn's token (compare-and-remove, so a teardown that arrives after the next
//     turn re-minted leaves the live credential standing), and every read-compare-
//     remove and every tmp-rename holds one process-wide mutex, so the two cannot
//     interleave inside a worker. The token string itself is never kept — only its
//     SHA-256, which is what the guard compares and what the column already holds.
//
// The credential ends on the turn's own every-exit-path signal, not on a caller's
// good intentions: runningTurn.permVoid is closed by runTurn's defer on every
// return — normal completion, failure and a forwarded cancel — and the goroutine
// that watches it does the revoke and the file removal. A panic takes the process
// down with it rather than running that teardown (nothing in this package
// recovers), which is why the credential is not the only thing keeping a dead
// worker's token alive: the bound is the lease, and the row dies with it. A failed
// revoke is logged, and the token still dies at lease expiry, which is the point of
// binding it to the lease in the first place.

// visualsTokenPrefix is the minted credential's prefix. The prefix marks it for
// secret scans (exactly as `cot_` does for the orchestrator's) and the CLI refuses
// a token file whose content is not one, so this writer refuses to write anything
// else: a half-delivered tool is worse than an absent one.
const visualsTokenPrefix = "vis_"

// VisualsMCPPath is serve's MCP endpoint for the visuals tools (ADR-0097 § 2,
// the visuals twin of OrchestratorMCPPath): a launcher that advertises
// mcpCapabilities.http gets the same four operations as tools, authenticated by
// the same per-turn vis_ token the CLI reads from its file, and every tools/call
// dispatches through the bearer visuals routes on serve (internal/api/
// visuals_mcp.go). The worker offers the entry only for a turn that holds a
// credential; the capability gate is the ACP adapter's (sessionMCPServers drops
// the entry when the agent does not advertise mcpCapabilities.http), exactly as
// it is for the orchestrator's entry.
const VisualsMCPPath = "/api/v1/visuals/mcp"

// VisualsMCPName is the mcpServers entry name the visuals door joins the launch
// under — beside the orchestrator's "communication", never replacing it.
const VisualsMCPName = "communication-visuals"

// visualsTokenDir is the agent-HOME subdirectory the credential lives in — the
// same directory the orchestrator token lives in, beside it and never replacing
// it.
const visualsTokenDir = ".communication"

// visualsTurnIDPattern is the whole path-safety rule of the file name: a uuid
// (what every claim carries, and what the mint requires) and nothing that could
// turn into a traversal.
var visualsTurnIDPattern = regexp.MustCompile(`^[0-9a-fA-F][0-9a-fA-F-]{4,63}$`)

// visualsStaleTimeout bounds the turn-end staleness flip. It is deliberately its
// own small budget rather than the caller's context: the flip runs after the turn's
// terminal write, on a path a killed turn still walks (captureAndRelease's own
// detached-context rule), and an advisory flag is worth a second or two and not one
// millisecond more.
const visualsStaleTimeout = 5 * time.Second

// markTurnStale is the ADR-0097 § 4 flip: it hands the VisualStaleness port the
// paths this turn changed, and the store marks stale the conversation's visual
// revisions an earlier turn drew over them. Best effort is the whole contract —
// the turn's terminal state is already written when this runs, so an error costs
// the flag and not the turn, is logged, and is never journalled (the flip is
// bookkeeping about a diagram, not a fact a transcript promised a reader). An
// unwired port or an empty change set is the silent no-op it must be.
func (l *TurnLoop) markTurnStale(ctx context.Context, c Claim, paths []string) {
	if l.visuals.Staleness == nil || len(paths) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), visualsStaleTimeout)
	defer cancel()
	n, err := l.visuals.Staleness.MarkStaleForChangedPaths(ctx, c.ProjectID, c.ConversationID, c.TurnID, paths)
	if err != nil {
		l.log.Warn("visual staleness flip failed; the flag is advisory and the turn stands",
			slog.String("turn_id", c.TurnID), slog.String("error", err.Error()))
		return
	}
	if n > 0 {
		l.log.Info("visual revisions marked stale by the turn's changes",
			slog.String("turn_id", c.TurnID), slog.Int("revisions", n))
	}
}

// captureChangedPaths flattens the capture outcomes' manifests into the one
// changed-path set ADR-0097 § 4's flip consumes. The manifest is the name list the
// checkpoint artifact already carries (`modified_paths`, ADR-0017 D8's capture-only
// read): dirty paths, untracked additions, deletions, and — via `status`' rename
// entry — the new side of a moved file, which is the side the tree now names. The
// old side of a rename reaches the flip whenever the agent's move still shows as a
// deletion plus an addition; a fully-staged rename is one row of porcelain and one
// path here, exactly as it is one path in the checkpoint the same capture publishes
// — the two consumers of this set cannot disagree because they read the same one.
func captureChangedPaths(outcomes []CaptureOutcome) []string {
	var out []string
	for _, res := range outcomes {
		out = append(out, res.Manifest...)
	}
	return out
}

// ErrVisualsMintRefused is the port's typed "this turn gets no token": the
// stamped profile's visuals flag is off, the turn is not a live-leased turn of
// that conversation, the conversation is archived, or the owner lost the project.
// Every one of those is an ordinary turn without visuals rather than a failure, so
// the caller treats it as "proceed, and tell the agent nothing" — and the mint is
// the ONLY opt-in read on this path: the worker never guesses the flag ahead of
// the store that enforces it.
var ErrVisualsMintRefused = errors.New("worker: the visuals token mint was refused (no visuals on this turn)")

// DefaultVisualsTokenTTL is the requested mint TTL when the wiring names none.
// It is a ceiling and nothing more: the store clamps every visuals mint to the
// turn's live lease (ADR-0097 § 2), so a turn with 30 seconds of lease holds a
// 30-second token however large the request was, and the worker's own clock is
// never consulted — every timestamp is the database's.
const DefaultVisualsTokenTTL = 12 * time.Hour

// VisualsConfig is the worker's ADR-0097 § 2 wiring. The zero value turns the
// tool off: no mint, no token file, no egress host, and — the part the agent
// notices — no word about it in the prompt.
type VisualsConfig struct {
	// URL is serve's address as the agent's sandbox reaches it
	// (COMMUNICATION_VISUALS_URL on the worker). Same door
	// COMMUNICATION_ORCHESTRATOR_URL names for the session tools, and the worker
	// defaults one to the other: a sandbox that can reach the API for one tool can
	// reach it for the other, and the egress allowlist is derived from whichever
	// this field ends up holding.
	URL string
	// Tokens is the credential port. nil means this worker cannot mint, which is
	// a configuration fact stated once rather than a per-turn error.
	Tokens VisualsTokens
	// TokenTTL is the requested mint TTL; 0 is DefaultVisualsTokenTTL. The
	// store's lease clamp, not this number, bounds what an agent actually holds.
	TokenTTL time.Duration
	// Heartbeat is how often a live credential is extended. Zero takes the loop's
	// RenewInterval, because the extension is meant to ride the lease, not to
	// outpace it.
	Heartbeat time.Duration
	// Staleness is the ADR-0097 § 4 flip — the turn-end call that marks this
	// conversation's earlier-turn visual revisions stale when this turn changed a
	// path they ref. It is deliberately NOT part of `enabled()`: the credential is
	// the agent's door and gated by the profile flag, the flip is the worker's own
	// bookkeeping and runs for every turn that changed paths, visual tool wired or
	// not. nil means this worker never writes the flag — every read then serves
	// whatever the store already holds.
	Staleness VisualStaleness
}

// enabled reports whether the wiring can serve visuals at all. A URL with no
// token port (or the reverse) answers "off" rather than half-on: an environment
// that names a token file nothing can authorize against is a trap for the agent,
// and the CLI's refusal line says the tool is unavailable, which is the truth.
func (c VisualsConfig) enabled() bool {
	return strings.TrimSpace(c.URL) != "" && c.Tokens != nil
}

// WithVisuals wires ADR-0097's per-turn visuals credential.
func WithVisuals(cfg VisualsConfig) TurnOption {
	return func(l *TurnLoop) { l.visuals = cfg }
}

// VisualsURLParts validates the serve address and returns it without a trailing
// slash plus its bare hostname for the sandbox's egress allowlist. It is the
// orchestrator tool's rule with the visuals variable named in the error, because
// the operator reading a startup refusal needs to know which knob to turn; the
// worker validates it at startup and the writer validates it again at the mint.
func VisualsURLParts(raw string) (url, host string, err error) {
	u, err := orchestratorURLParts(raw)
	if err != nil {
		return "", "", errors.New("worker: COMMUNICATION_VISUALS_URL must be an http(s) URL with a host and no credentials, query or fragment")
	}
	return u.url, u.host, nil
}

// VisualsTurnFiles is a delivered credential: where the file is, and the launch
// environment that points at it. The token string is deliberately absent from the
// type — nothing that holds one of these can print the secret by accident.
type VisualsTurnFiles struct {
	// TokenPath is the absolute path the agent reads.
	TokenPath string
	// Home is the agent HOME the file lives under; every later operation on the
	// file goes through an os.Root at this path, never a plain join.
	Home string
	// Env is the three entries the CLI reads. Paths only, never a credential.
	Env []string
	// EgressHost is the URL's bare hostname: the one host the sandbox must admit
	// for the tool to be reachable at all.
	EgressHost string
	// rel is TokenPath relative to Home, which is how the root-anchored
	// operations address the file.
	rel string
	// tokenDigest is the SHA-256 hex of the token this delivery wrote. It is what
	// makes removal safe on a reused session, whose turns all address one path: a
	// turn unlinks the file only when the file still holds its own credential, and
	// the secret itself never stays in memory to be compared.
	tokenDigest string
}

// visualsFileMu serializes every credential-file operation in this process. The
// compare-and-remove below is only decisive if nothing renames over the file
// between the read and the unlink, and a worker's turns share one process.
var visualsFileMu sync.Mutex

// visualsTokenDigest is the guard's whole memory of a credential: the SHA-256 of
// the minted token, hex. Not a secret — the column stores the same digest, and
// finding it says only which token was here.
func visualsTokenDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// WriteVisualsTurnFile writes token to
// <home>/.communication/visuals-token-<turnID> — directory 0700, file 0400, both
// steps through an os.Root at the HOME so a symlink the agent planted there can
// never lead the write out of it (the discipline ADR-0095's review established
// and ADR-0097 § 2 inherits).
//
// The write is tmp-then-rename rather than the orchestrator's remove-then-create:
// this file may be a live credential's home at this moment, and a rename replaces
// it in one step. The token never appears in a returned error.
func WriteVisualsTurnFile(home, serveURL, conversationID, turnID, token string) (VisualsTurnFiles, error) {
	if !filepath.IsAbs(home) {
		return VisualsTurnFiles{}, errors.New("worker: the visuals token's home must be an absolute path")
	}
	if !strings.HasPrefix(token, visualsTokenPrefix) || strings.ContainsAny(token, " \t\r\n") ||
		len(token) < len(visualsTokenPrefix)+8 {
		return VisualsTurnFiles{}, errors.New("worker: refusing to write a malformed visuals token")
	}
	if !visualsTurnIDPattern.MatchString(turnID) {
		return VisualsTurnFiles{}, fmt.Errorf("worker: refusing a visuals token file name for turn id %q", turnID)
	}
	visURL, visHost, err := VisualsURLParts(serveURL)
	if err != nil {
		return VisualsTurnFiles{}, err
	}
	if strings.TrimSpace(conversationID) == "" {
		return VisualsTurnFiles{}, errors.New("worker: the visuals credential needs the conversation it speaks for")
	}
	if fi, err := os.Lstat(home); err != nil || !fi.IsDir() {
		return VisualsTurnFiles{}, errors.New("worker: the visuals token's home is not a directory")
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return VisualsTurnFiles{}, fmt.Errorf("worker: open the agent home: %w", err)
	}
	defer root.Close()

	dir := visualsTokenDir
	if fi, err := root.Lstat(dir); err == nil && !fi.IsDir() {
		if err := root.Remove(dir); err != nil {
			return VisualsTurnFiles{}, fmt.Errorf("worker: replace a non-directory at the visuals token directory: %w", err)
		}
	}
	if err := root.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return VisualsTurnFiles{}, fmt.Errorf("worker: create the visuals token directory: %w", err)
	}
	// The mode is asserted on every pass, not only at creation: the agent owns its
	// HOME, and a directory the agent made first with a looser umask must still be
	// 0700 before a credential goes into it.
	if err := root.Chmod(dir, 0o700); err != nil {
		return VisualsTurnFiles{}, fmt.Errorf("worker: protect the visuals token directory: %w", err)
	}
	rel := filepath.Join(dir, "visuals-token-"+turnID)
	if err := writeVisualsTokenFile(root, rel, token); err != nil {
		return VisualsTurnFiles{}, err
	}
	return VisualsTurnFiles{
		TokenPath:   filepath.Join(home, rel),
		Home:        home,
		rel:         rel,
		tokenDigest: visualsTokenDigest(token),
		Env: []string{
			"COMMUNICATION_VISUALS_URL=" + visURL,
			"COMMUNICATION_VISUALS_TOKEN_FILE=" + filepath.Join(home, rel),
			"COMMUNICATION_VISUALS_CONVERSATION_ID=" + strings.TrimSpace(conversationID),
		},
		EgressHost: visHost,
	}, nil
}

// writeVisualsTokenFile is the one write path, shared by the first delivery
// (WriteVisualsTurnFile) and by every later turn that rides a live session and has
// to refresh the file that session's environment names.
func writeVisualsTokenFile(root *os.Root, rel, token string) error {
	visualsFileMu.Lock()
	defer visualsFileMu.Unlock()
	tmp := rel + ".tmp"
	// A leftover tmp from a writer that died mid-write is not a credential, and it
	// must not be allowed to block this one.
	if err := root.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("worker: clear the visuals token tmp file: %w", err)
	}
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("worker: create the visuals token file: %w", err)
	}
	_, werr := f.WriteString(token + "\n")
	cerr := f.Close()
	if werr != nil || cerr != nil {
		_ = root.Remove(tmp)
		return errors.New("worker: write the visuals token file failed")
	}
	// 0400 BEFORE the name a reader can find: the CLI refuses any token file that
	// group or other can read, so a file that landed 0600 would be refused by the
	// tool anyway, and renaming a file that is already 0400 is what makes the
	// publication atomic.
	if err := root.Chmod(tmp, 0o400); err != nil {
		_ = root.Remove(tmp)
		return fmt.Errorf("worker: protect the visuals token file: %w", err)
	}
	if err := root.Rename(tmp, rel); err != nil {
		_ = root.Remove(tmp)
		return fmt.Errorf("worker: publish the visuals token file: %w", err)
	}
	return nil
}

// RemoveVisualsTurnFiles deletes the turn's token file (and any tmp a writer that
// died left behind) — but only while the file still holds THIS turn's credential.
// A missing file or a HOME that is already gone is success: this is a turn-end
// cleanup, not a claim that the tree must exist.
//
// The condition is not belt-and-braces. A reused session's later turns re-mint into
// the path its launch environment names, so a teardown that arrives late would
// otherwise unlink a credential its own turn did not mint — the failure ADR-0097
// § 2 forbids, and the reason a turn-end Close cannot be a bare remove. The
// comparison is against the digest this delivery recorded, under the process-wide
// file mutex, so no rename can slip between reading and removing.
func RemoveVisualsTurnFiles(files VisualsTurnFiles) error {
	if files.Home == "" || files.rel == "" {
		return nil
	}
	visualsFileMu.Lock()
	defer visualsFileMu.Unlock()
	root, err := os.OpenRoot(files.Home)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("worker: open the agent home: %w", err)
	}
	defer root.Close()
	_ = root.Remove(files.rel + ".tmp")
	if files.tokenDigest == "" {
		// A hand-built VisualsTurnFiles with nothing to compare: removing it would
		// be a guess about whose credential stands there, so this cleanup does
		// nothing and says so rather than deleting a live token.
		return errVisualsNoDigest
	}
	if owned, err := visualsFileHolds(root, files.rel, files.tokenDigest); err != nil {
		return err
	} else if !owned {
		// Another turn owns the path now. Its own teardown removes the file; this
		// one leaves a live credential of somebody else standing.
		return nil
	}
	if err := root.Remove(files.rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("worker: remove the visuals token file: %w", err)
	}
	return nil
}

// errVisualsNoDigest names the one cleanup this function refuses to guess about.
var errVisualsNoDigest = errors.New("worker: a visuals token file with no recorded digest is not removed")

// visualsFileHolds reports whether the file's first line hashes to digest. An
// unreadable or missing file is "not ours": there is nothing to remove either way,
// and refusing to remove on a read failure can only ever leave a stale file whose
// own turn (or the lease) ends it.
func visualsFileHolds(root *os.Root, rel, digest string) (bool, error) {
	f, err := root.Open(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("worker: read the visuals token file before removing it: %w", err)
	}
	defer f.Close()
	line, err := bufio.NewReader(f).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("worker: read the visuals token file before removing it: %w", err)
	}
	return visualsTokenDigest(strings.TrimRight(line, "\r\n")) == digest, nil
}

// visualsTurn is one turn's live visuals credential. It owns the file it wrote,
// the id it must revoke, and the goroutine that keeps it alive for exactly as long
// as the turn's lease does.
type visualsTurn struct {
	cfg   VisualsConfig
	log   *slog.Logger
	claim Claim
	files VisualsTurnFiles
	// tokenID is the minted row's id. The token string is not here by design.
	tokenID string
	// beat is the extension cadence.
	beat time.Duration

	stopOnce sync.Once
	stopped  chan struct{}
}

// startVisualsTurn mints this turn's credential and delivers it, or returns nil —
// no token and no word about the tool in the prompt — for every case where the turn
// simply has no visuals:
//
//   - this worker is not wired for it at all (no URL, or no token port), or the turn
//     has no unit to hold the file: (nil, "", nil), a configuration fact;
//   - the mint was refused, which is ADR-0097 § 2's opt-in doing its job (the
//     stamped profile has the flag off; the store, not the worker, is the authority
//     on that): (nil, "", an ErrVisualsMintRefused). This is the answer that says "off
//     until the profile changes";
//   - the store could not answer, or the file could not be written: (nil, "", the
//     store's or the filesystem's error). A credential the agent cannot read is
//     worse than none, so it is revoked immediately. The caller decides what the
//     blip costs — the launch path says "this session has no tool", and a reused
//     session's refresh keeps the slot so the next turn asks again (ADR-0097 § 2's
//     opt-in is a profile fact, and a connection that blinked is not one).
//
// The second return value is the minted token string, and it exists for exactly
// one consumer: the launch site builds the MCP entry's Authorization header with
// it (an MCP header is fixed at session/new, so this is the one place a token is
// needed in memory — ADR-0095's orchestrator entry is the same shape). The
// handle still keeps no credential: the file is the agent's copy, the digest is
// the guard's, and the token ends here, once the session is up.
//
// slot is the file a session that is already running was launched with; nil means
// create the turn-scoped file for a launch that has not happened yet.
func (l *TurnLoop) startVisualsTurn(ctx context.Context, c Claim, home string, slot *VisualsTurnFiles) (*visualsTurn, string, error) {
	if !l.visuals.enabled() {
		return nil, "", nil
	}
	if home == "" {
		// No unit means no sandbox HOME, and ADR-0097 § 2 puts the file under the
		// agent's HOME — never in the repository worktree, never in the
		// environment. A worker running turns without units runs them without
		// visuals, which is also what the prompt then honestly says.
		l.log.Debug("visuals not delivered: this turn has no execution unit to hold the token file",
			slog.String("turn_id", c.TurnID))
		return nil, "", nil
	}
	return l.visuals.start(ctx, l.log, c, home, slot, l.visualsBeatInterval())
}

// visualsBeatInterval resolves the extension cadence: an explicit heartbeat, else
// the loop's own lease renewal interval (which is the cadence the bound is
// written for), else the shipped default.
func (l *TurnLoop) visualsBeatInterval() time.Duration {
	if l.visuals.Heartbeat > 0 {
		return l.visuals.Heartbeat
	}
	if l.cfg.RenewInterval > 0 {
		return l.cfg.RenewInterval
	}
	return DefaultRenewInterval
}

// start is the same lifecycle with no TurnLoop in reach, so the conversation path
// and the pipeline agent-turn path share one credential (ADR-0097 § 2's file
// layout, TTL bound and revoke discipline are identical; only the HOME, the claim
// facts and the lease cadence differ).
func (cfg VisualsConfig) start(ctx context.Context, log *slog.Logger, c Claim, home string, slot *VisualsTurnFiles, beat time.Duration) (*visualsTurn, string, error) {
	if log == nil {
		log = slog.Default()
	}
	ttl := cfg.TokenTTL
	if ttl <= 0 {
		ttl = DefaultVisualsTokenTTL
	}
	if beat <= 0 {
		beat = DefaultRenewInterval
	}
	token, tokenID, err := cfg.Tokens.MintVisualsToken(ctx, c.ProjectID, c.ConversationID, c.TurnID, c.OwnerID, c.AgentProfileID, ttl)
	if err != nil {
		if errors.Is(err, ErrVisualsMintRefused) {
			log.Debug("no visuals token for this turn", slog.String("turn_id", c.TurnID))
			return nil, "", err
		}
		log.Warn("visuals token mint failed; the turn runs without the tool",
			slog.String("turn_id", c.TurnID), slog.String("error", err.Error()))
		return nil, "", err
	}
	files, err := deliverVisualsToken(cfg.URL, c, home, slot, token)
	if err != nil {
		log.Warn("visuals token file could not be written; the token was revoked",
			slog.String("turn_id", c.TurnID), slog.String("error", err.Error()))
		if rerr := cfg.Tokens.RevokeVisualsToken(context.WithoutCancel(ctx), c.TurnID); rerr != nil {
			log.Warn("visuals token revoke after a failed file write also failed; it dies at lease expiry",
				slog.String("turn_id", c.TurnID), slog.String("error", rerr.Error()))
		}
		return nil, "", err
	}
	return &visualsTurn{
		cfg:     cfg,
		log:     log,
		claim:   c,
		files:   files,
		tokenID: tokenID,
		beat:    beat,
		stopped: make(chan struct{}),
	}, token, nil
}

// deliverVisualsToken writes the minted token where this session's agent will find
// it: the turn-scoped file for a session being launched now (whose launch
// environment is then assembled from the result), or the file an already-running
// session's environment names, for a turn that rides a live process.
func deliverVisualsToken(serveURL string, c Claim, home string, slot *VisualsTurnFiles, token string) (VisualsTurnFiles, error) {
	if slot == nil {
		return WriteVisualsTurnFile(home, serveURL, c.ConversationID, c.TurnID, token)
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return VisualsTurnFiles{}, fmt.Errorf("worker: open the agent home: %w", err)
	}
	defer root.Close()
	if err := writeVisualsTokenFile(root, slot.rel, token); err != nil {
		return VisualsTurnFiles{}, err
	}
	// The launch environment was assembled at session/new and still points at this
	// exact path; carry it forward so the credential's bookkeeping stays complete.
	out := *slot
	out.Home = home
	// The digest is this mint's, not the slot's: the guard that lets this turn's
	// teardown remove the file must speak for the credential now standing in it.
	out.tokenDigest = visualsTokenDigest(token)
	return out, nil
}

// extend raises the credential to the turn's current lease and reports whether the
// beat should go on. A store error says "retry next tick" (a blip must not kill a
// working agent's tool), and zero rows extended says the honest opposite: this is
// no longer a live-leased turn, so nothing may keep its credential alive.
func (v *visualsTurn) extend(ctx context.Context) bool {
	extended, err := v.cfg.Tokens.ExtendVisualsToken(ctx, v.claim.TurnID)
	if err != nil {
		v.log.Warn("visuals token extend failed (retrying next tick)",
			slog.String("turn_id", v.claim.TurnID), slog.String("error", err.Error()))
		return true
	}
	return extended
}

// Close ends the credential: revoke by turn id, then remove the file — and it does
// not report done until that teardown ran, for this caller or for whoever else got
// there first. Idempotence alone would let a racing second caller walk away while
// the revoke was still in flight, and the one place that matters is the reused
// session: refreshVisualsTurn swaps the outgoing handle and closes it before it
// re-mints, so "the previous turn's credential was revoked first" (ADR-0097 § 2)
// is a claim about this function returning, not about it being called.
//
// The teardown runs on a detached deadline because a turn that is being cancelled
// or drained must still be able to put its credential away (runner.go's finish path
// is the precedent for the detached teardown).
func (v *visualsTurn) Close(ctx context.Context) {
	defer func() { <-v.stopped }()
	v.stopOnce.Do(func() {
		defer close(v.stopped)
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := v.cfg.Tokens.RevokeVisualsToken(ctx, v.claim.TurnID); err != nil {
			// ADR-0097 § 2: the revoke is the eager half. When it fails the token
			// still dies at lease expiry, which is the whole reason the mint is
			// bounded by the lease — so this is a warning, never a failure.
			v.log.Warn("visuals token revoke failed; it dies at lease expiry",
				slog.String("turn_id", v.claim.TurnID), slog.String("error", err.Error()))
		}
		if err := RemoveVisualsTurnFiles(v.files); err != nil {
			v.log.Warn("visuals token file removal failed",
				slog.String("turn_id", v.claim.TurnID), slog.String("error", err.Error()))
		}
	})
}

// beatUntil keeps the credential alive until stop closes, then ends it. It is the
// lease heartbeat's twin: it ticks at the loop's renewal interval and asks for the
// same extension a successful renewal earns. It lives here rather than inline in
// renewLoop/attemptRenewLoop because those are not this credential's business — and
// it cannot widen anything the lease does not already grant, because Extend moves
// expires_at to the turn's CURRENT lease_expires_at and touches no row at all once
// the lease is gone (internal/store/postgres/visuals_tokens.go's Extend).
func (v *visualsTurn) beatUntil(ctx context.Context, stop <-chan struct{}) {
	ticker := time.NewTicker(v.beat)
	defer ticker.Stop()
	for {
		select {
		case <-v.stopped:
			return
		case <-stop:
			v.Close(ctx)
			return
		case <-ticker.C:
			if !v.extend(ctx) {
				// Zero rows extended is the store saying this is no longer a live-leased
				// turn. The credential is already dead as far as any request can tell
				// (its expires_at was the lease, and the lease is gone), but it is ended
				// here all the same: revoked, the file removed, and the handle marked
				// closed — so a session that lives on does not go on advertising a tool
				// its agent can no longer use.
				v.log.Warn("visuals token found no live lease; the credential ends with the turn it was minted for",
					slog.String("turn_id", v.claim.TurnID))
				v.Close(ctx)
				return
			}
		}
	}
}

// alive reports whether this credential is still a live authority for its turn —
// the one question the launch brief asks before it tells an agent about a tool it
// may not have (ADR-0097 § 2: an advertised tool that always 401s is a trap).
func (v *visualsTurn) alive() bool {
	select {
	case <-v.stopped:
		return false
	default:
		return true
	}
}

// visualsBrief is the paragraph the agent is told when — and only when — its turn
// holds the credential. It names the two commands, the two lenses and the size
// rule, and leaves the detail to the CLI's own guide.
const visualsBrief = "You can show the user a diagram: write a visual-doc/v1 JSON file and run " +
	"`communication visuals publish --file <f>` (graph: nodes/edges/groups, dashed proposed edges; " +
	"tree: files with added/changed/removed). Revise with " +
	"`communication visuals revise <id> --base <rev> --file <f>`. " +
	"Use it for architecture, flows and folder changes; keep it small."

// visualsPrompt returns the turn's prompt with the visuals paragraph prepended when
// the conversation's live session holds a credential minted for THIS turn. Between
// turns, on a session that was launched without the tool, or after the credential
// closed, it returns the prompt untouched.
func (l *TurnLoop) visualsPrompt(c Claim, prompt string) string {
	l.mu.Lock()
	s := l.live[c.ConversationID]
	l.mu.Unlock()
	if s == nil || !s.visualsLive(c.TurnID) {
		return prompt
	}
	return visualsBrief + "\n\n---\n\n" + prompt
}

// refreshVisualsTurn is the reuse half of one rule: a turn that rides a live agent
// session mints its own credential and writes it into the file that session's
// environment already names, because the environment is fixed at session/new. A
// session launched WITHOUT the tool stays without it — the agent cannot be handed
// an unreachable door, and the next launch picks the profile's flag up.
//
// A turn that rides the session does not have to succeed at this for the session to
// keep the tool. The two ways the mint can come back empty are different facts and
// get different answers: a refusal is the profile's opt-in being off, which is true
// until the profile changes, so the slot goes empty and the session stops asking;
// a blip (the pool blinking, a write failing) says nothing about the profile, so the
// slot stands with its previous handle in it — a handle of another turn's, which
// visualsLive therefore never advertises — and the next turn mints again. Disabling
// the tool for a whole session on one dropped connection was the bug here.
func (l *TurnLoop) refreshVisualsTurn(ctx context.Context, c Claim, s *liveSession, rt *runningTurn) {
	prev := s.vis.Load()
	if prev == nil {
		return
	}
	if prev.claim.TurnID == c.TurnID && prev.alive() {
		// This turn's credential is already in place. Minting again would revoke it
		// by turn id on the way out — the one ordering that could take a live token
		// down while its own turn still runs.
		return
	}
	// The displaced handle is ended BEFORE the new mint, so the ADR's "only after
	// the previous turn's credential was revoked" is true of the write rather than
	// only of the intent — and Swap+Close is what makes that happen at all: without
	// it the displaced handle's revoke never runs, and its deferred teardown is the
	// race that used to delete the new credential.
	if old := s.vis.Swap(nil); old != nil {
		old.Close(ctx)
	}
	vis, _, err := l.startVisualsTurn(ctx, c, prev.files.Home, &prev.files)
	if vis == nil {
		if errors.Is(err, ErrVisualsMintRefused) {
			// The flag went off since the session launched: the tool is gone, the
			// prompt says nothing about it, and later turns do not re-ask.
			s.vis.Store(nil)
			return
		}
		if err != nil {
			// The tool is gone for THIS turn — the slot still names the credential of
			// a turn that is over, so visualsLive answers false and the brief stays
			// quiet — and it is retried on the next turn of this session.
			l.log.Warn("visuals could not be refreshed for this turn; the session keeps its tool slot and asks again next turn",
				slog.String("turn_id", c.TurnID),
				slog.String("conversation_id", c.ConversationID),
				slog.String("error", err.Error()))
			s.vis.Store(prev)
		}
		return
	}
	s.vis.Store(vis)
	go vis.beatUntil(context.WithoutCancel(ctx), rt.permVoid)
}
