package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The `sessions` mode is the ADR-0095 orchestrator's tool belt for agents that
// reach tools through their shell (pi). It reads the API address from
// COMMUNICATION_ORCHESTRATOR_URL and the token from the file named by
// COMMUNICATION_ORCHESTRATOR_TOKEN_FILE (default
// $HOME/.communication/orchestrator-token). The token never comes from the
// environment and is never printed.
const sessionsUsage = `usage: communication sessions <command> [args]

commands:
  project                              repositories (with answer levels) and agents
  list [--state S] [--repo R]          sessions in this project (S: running|waiting|idle)
  read ID [--after N]                  transcript as text; prints the cursor for the next read
  send ID TEXT                         send a message (busy sessions refuse: wait first)
  start --repo R --agent A [--title T] TEXT
                                       start a session in repository R with agent A
  wait ID [--timeout SECONDS]          block until the turn ends or a prompt is pending
  prompts ID                           pending permission prompts and their options
  answer ID PROMPT_ID OPTION_ID        answer a prompt (the repository's level decides)

add --json before the command for normalised JSON output.
`

type sessionsClient struct {
	base  string
	token string
	http  *http.Client
	out   *redactWriter
	json  bool
}

func runSessions(args []string, stdout, stderr io.Writer) int {
	asJSON := false
	if len(args) > 0 && args[0] == "--json" {
		asJSON, args = true, args[1:]
	}
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, sessionsUsage)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	cmd, rest := args[0], args[1:]
	// -h/--help anywhere in the arguments of any subcommand is help: exit 0,
	// usage printed, and no request is ever sent (not even `send ID -h`). The
	// check runs before newSessionsClient, so `sessions list -h` shows help
	// even with no environment configured.
	if helpRequested(rest) {
		fmt.Fprint(stdout, sessionsUsage)
		return 0
	}
	// Every byte the command writes (stdout and stderr alike) is buffered and
	// flushed once through the token guard at the end; nothing reaches the
	// terminal until the guard has seen the whole output.
	var stderrBuf bytes.Buffer
	code := 0
	c, err := newSessionsClient(asJSON)
	if err != nil {
		// No client, no request: the error is about the environment (missing URL
		// or unreadable token file) and carries no server-derived string.
		fmt.Fprintln(stderr, "sessions:", err)
		return 1
	}
	switch cmd {
	case "project":
		err = c.project(rest)
	case "list":
		err = c.list(rest)
	case "read":
		err = c.read(rest)
	case "send":
		err = c.send(rest)
	case "start":
		err = c.start(rest)
	case "wait":
		err = c.wait(rest)
	case "prompts":
		err = c.prompts(rest)
	case "answer":
		err = c.answer(rest)
	default:
		// The unknown-command message echoes the argv word: run it through the
		// same first-pass token redaction as every other server/agent-derived
		// string. The guard in sessionsFlush still runs over it below.
		fmt.Fprintf(&stderrBuf, "sessions: unknown command %q\n", redactSessionsToken(cmd, c.token))
		fmt.Fprint(&stderrBuf, sessionsUsage)
		return sessionsFlush(c, &stderrBuf, 2, stdout, stderr)
	}
	if err != nil {
		if errors.Is(err, errSessionsUsage) {
			// Usage errors are constructed locally (no server-derived string):
			// print the message, then the usage block, and exit 2.
			fmt.Fprintln(&stderrBuf, "sessions:", err)
			fmt.Fprint(&stderrBuf, sessionsUsage)
			code = 2
		} else {
			// Every error may carry a server-derived string (problem detail,
			// title, response text): strip control characters, redact tokens and
			// cap it before it joins the buffered stderr.
			fmt.Fprintln(&stderrBuf, "sessions:", sessionsSanitizeError(redactSessionsToken(err.Error(), c.token)))
			code = 1
		}
	}
	return sessionsFlush(c, &stderrBuf, code, stdout, stderr)
}

// sessionsTokenRefusalLine is the only thing printed when the guard finds an
// orchestrator token in the output.
const sessionsTokenRefusalLine = "sessions: the response contained an orchestrator token; not shown"

// sessionsFlush applies the token guard to the whole buffered output (the
// first-pass per-line redaction applied to stdout, plus buffered stderr) and
// prints it once. When the guard fires, the output is dropped and only the
// refusal line is printed on stderr with exit 1.
func sessionsFlush(c *sessionsClient, stderrBuf *bytes.Buffer, code int, stdoutW, stderrW io.Writer) int {
	firstPass := c.out.String()
	if sessionsGuardedOutput(firstPass, stderrBuf.String(), c.token, stderrW) {
		return 1
	}
	_, _ = stdoutW.Write([]byte(firstPass))
	_, _ = stderrW.Write(stderrBuf.Bytes())
	return code
}

// sessionsGuardWindow is the length of the token windows the guard slides
// over the normalised output. 16 characters of a cot_ token carry enough
// entropy that a coincidence in ordinary text (prose, titles, JSON values)
// is negligible, yet short enough that a clipped echo of the token — a 46- or
// 47-character truncation, or any split half (the halves of a 47-character
// token are 23/24 characters, each well over the window) — always contains at
// least one whole window and is caught.
const sessionsGuardWindow = 16

// sessionsGuardedOutput is the token guard: it looks at the COMPLETE output,
// never at a single line or a single write. stdout and stderr are each
// checked on their own, and both join orders (stdout+stderr, stderr+stdout),
// so a token split across the stream boundary is refused whichever stream
// wrote which half.
//
// Each string is normalised before the check: JSON \uXXXX escapes and the
// two-character escapes (\n, \r, \t, \b, \f, \", \\, \/) are decoded, then
// ASCII controls and space, every non-ASCII rune (token characters are ASCII)
// and the JSON structural punctuation (" , : { } [ ]) are deleted. That
// copy is what a consumer reconstructing the text sees, so the file token
// split across a line break, a CRLF pair, two Write calls, a JSON "\n"
// escape, a zero-width space, adjacent JSON array elements or split JSON
// fields collapses into one string here.
//
// The guard refuses when the normalised output contains ANY 16-character
// window of the token from the token file (sessionsNormLeaksToken): the one
// secret this process holds, caught even when it is clipped, truncated or
// only half printed. Whole cot_-shaped tokens from anywhere are redacted by
// the first-pass replacement in redactSessionsToken; no length or prefix
// heuristic runs here, so ordinary prose about `cot_` is never refused.
//
// When the guard fires the output is dropped entirely and only the refusal
// line goes to stderr.
func sessionsGuardedOutput(stdout, stderr, token string, w io.Writer) bool {
	return sessionsGuardedOutputLine(stdout, stderr, token, w, sessionsTokenRefusalLine)
}

// sessionsGuardedOutputLine is sessionsGuardedOutput with the refusal line as a
// parameter. The guard itself is shared with the sibling `visuals` command, but
// an agent acting on a refusal has to be told WHICH command refused and WHICH
// credential leaked, so a caller passes its own line rather than printing the
// orchestrator one.
func sessionsGuardedOutputLine(stdout, stderr, token string, w io.Writer, refusalLine string) bool {
	if token == "" {
		return false
	}
	normToken := sessionsNormalise(token)
	for _, joined := range []string{stdout, stderr, stdout + stderr, stderr + stdout} {
		if sessionsNormLeaksToken(sessionsNormalise(joined), normToken) {
			sessionsRefuseLine(w, refusalLine)
			return true
		}
	}
	return false
}

// sessionsNormLeaksToken reports whether the normalised output norm contains
// any sessionsGuardWindow-character window of the normalised token. Windows
// are byte slices of normToken (token bytes are ASCII in practice; a window
// that could split a rune simply never matches a valid reassembly).
func sessionsNormLeaksToken(norm, normToken string) bool {
	if normToken == "" {
		return false
	}
	if len(normToken) <= sessionsGuardWindow {
		// Defensive: a token shorter than the window is checked whole.
		return strings.Contains(norm, normToken)
	}
	for i := 0; i+sessionsGuardWindow <= len(normToken); i++ {
		if strings.Contains(norm, normToken[i:i+sessionsGuardWindow]) {
			return true
		}
	}
	return false
}

// sessionsRefuseLine prints one refusal line and drops the output it stands in
// for. The line is a parameter because the guard below is shared with the
// sibling `visuals` command, whose refusal must name itself.
func sessionsRefuseLine(w io.Writer, line string) {
	_, _ = fmt.Fprintln(w, line)
}

// sessionsEscapeDecodeRounds caps the repeated escape decoding in
// sessionsNormalise: each round strips one escape layer, and a value can
// hide the token behind several layers (a --json re-encode escapes the
// backslashes of an already \u-escaped value again). Four rounds cover any
// realistic nesting; the cap keeps the decode bounded.
const sessionsEscapeDecodeRounds = 4

// sessionsNormalise decodes the escapes a token may hide behind and deletes
// every whitespace, control and format/separator character plus the JSON
// structural punctuation (" , : { } [ ]), so splits stop mattering —
// including a token split across JSON array elements or fields.
//
// Escapes are decoded repeatedly until the text stops changing (capped at
// sessionsEscapeDecodeRounds): one round only strips one layer, so a token
// escaped twice — as a --json re-encode of a \u-escaped transcript line
// produces — stays hidden after a single decode.
func sessionsNormalise(s string) string {
	for round := 0; round < sessionsEscapeDecodeRounds; round++ {
		next := sessionsDecodeEscapes(s)
		if next == s {
			break
		}
		s = next
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if sessionsInvisible(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// sessionsInvisible reports whether r is deleted by sessionsNormalise: ASCII
// controls and space, the JSON structural punctuation (" , : { } [ ]) so a
// token split across JSON array elements or fields rejoins, and every
// non-ASCII rune. None of these can be a cot_ token character, and an ordinary
// ASCII letter inside a split token survives so the reassembled token
// reappears.
func sessionsInvisible(r rune) bool {
	switch r {
	case '"', ',', ':', '{', '}', '[', ']':
		return true
	}
	// Token characters are ASCII, so every non-ASCII rune (zero-width, blank,
	// unassigned, private-use or visible) is deleted: that only ever rejoins a
	// split token and can never hide one.
	return r >= 0x80 || unicode.Is(unicode.Cc, r) || r == ' '
}

// sessionsDecodeEscapes turns JSON escape sequences into the characters they
// denote: \uXXXX (and \u00xx for the two-character escapes) as well as the
// \n, \r, \t, \" \\ and \/ short forms. An unrecognised escape keeps the
// backslash so nothing is silently dropped.
func sessionsDecodeEscapes(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		switch s[i+1] {
		case 'n':
			b.WriteByte('\n')
			i++
		case 'r':
			b.WriteByte('\r')
			i++
		case 't':
			b.WriteByte('\t')
			i++
		case 'b':
			b.WriteByte('\b')
			i++
		case 'f':
			b.WriteByte('\f')
			i++
		case '"':
			b.WriteByte('"')
			i++
		case '\\':
			b.WriteByte('\\')
			i++
		case '/':
			b.WriteByte('/')
			i++
		case 'u':
			if i+5 < len(s) && isSessionsHex(s[i+2]) && isSessionsHex(s[i+3]) && isSessionsHex(s[i+4]) && isSessionsHex(s[i+5]) {
				n, err := strconv.ParseUint(s[i+2:i+6], 16, 32)
				if err == nil {
					b.WriteRune(rune(n))
					i += 5
					continue
				}
			}
			b.WriteByte(s[i])
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func isSessionsHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// errSessionsUsage marks a bad command line: the run exits 2 and prints the
// usage, like flag's own parse errors.
var errSessionsUsage = errors.New("usage")

func newSessionsClient(asJSON bool) (*sessionsClient, error) {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("COMMUNICATION_ORCHESTRATOR_URL")), "/")
	if base == "" {
		return nil, errors.New("COMMUNICATION_ORCHESTRATOR_URL is not set (this command runs inside an orchestrator session)")
	}
	path := strings.TrimSpace(os.Getenv("COMMUNICATION_ORCHESTRATOR_TOKEN_FILE"))
	if path == "" {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, ".communication", "orchestrator-token")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the orchestrator token file: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return nil, errors.New("the orchestrator token file is empty")
	}
	// Shape: the file must hold exactly cot_ plus 43 base64url characters.
	// Anything else is refused with a message that names the file path and
	// never its content, and no request is sent.
	if !sessionsTokenShape.MatchString(token) {
		return nil, fmt.Errorf("the orchestrator token file %s does not contain a valid orchestrator token", path)
	}
	// CheckRedirect: never follow a redirect. Go forwards the Authorization
	// header to the same hostname on another port, so following a 3xx could
	// leak the orchestrator token to a different listener; a 3xx is reported
	// as an error by the >= 300 guard in do.
	httpClient := &http.Client{Timeout: 11 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return &sessionsClient{base: base, token: token, http: httpClient, out: &redactWriter{token: token}, json: asJSON}, nil
}

// sessionsBodyCap is the read limit for a response body; a body that hits it
// is an error rather than something to print truncated.
const sessionsBodyCap = 4 << 20

// sessionsErrorCap is the byte limit for one printed error message; longer
// messages are cut rune-safely and end with an ellipsis.
const sessionsErrorCap = 512

// Orchestrator-token shape copied from internal/worker
// (redactOrchestratorTokens) and the mint code in
// internal/store/postgres/orchestrator_tokens.go: `cot_` plus 32 random
// bytes in base64url (RawURL) = 43 characters from [A-Za-z0-9_-]. cmd/
// communication must not import internal/worker, so the regexp lives here.
// WHOLE tokens only: partial-shaped text is never redacted (an orphaned
// suffix is not the token), and the guard in sessionsFlush is the backstop
// for the file token in any split, escaped or truncated form.
var sessionsTokenPattern = regexp.MustCompile(`cot_[A-Za-z0-9_-]{43}`)

// sessionsTokenShape is the whole-file shape of a token file: anchored,
// exactly cot_ plus 43 base64url characters. A file that does not match is
// refused before any request is sent.
var sessionsTokenShape = regexp.MustCompile(`^cot_[A-Za-z0-9_-]{43}$`)

// redactWriter buffers everything a command writes and never passes it on by
// itself: sessionsFlush runs the buffer through the token guard once the
// command has finished. Buffering is what makes the guard split-proof: a
// token split across two Write calls, or across a line break, is only whole
// once the whole output is there.
type redactWriter struct {
	token string
	buf   bytes.Buffer
}

func (rw *redactWriter) Write(p []byte) (int, error) {
	return rw.buf.Write(p)
}

// String returns the buffered output with the first-pass whole-token
// redaction applied. The redaction is only the first pass; the guard in
// sessionsFlush is the last line.
func (rw *redactWriter) String() string {
	return redactSessionsToken(rw.buf.String(), rw.token)
}

// redactSessionsToken replaces the exact orchestrator token from the token
// file and every WHOLE cot_-shaped token (cot_ plus exactly the 43 token
// characters) with "[REDACTED]". Text that merely looks like part of a token
// (a cot_ head, an orphaned suffix, prose about `cot_`) is left alone: the
// guard in sessionsFlush is the only thing that refuses, and only for the
// exact file token.
func redactSessionsToken(s, token string) string {
	if token != "" {
		s = strings.ReplaceAll(s, token, "[REDACTED]")
	}
	return sessionsTokenPattern.ReplaceAllString(s, "cot_[REDACTED]")
}

// stripControlChars removes control characters from s. In multiline output
// (transcript lines) \n and \t survive; error messages keep none.
// sessionsHiddenRune: C0, DEL, C1 (0x80-0x9f: 8-bit terminal escapes), format
// characters (bidi overrides, zero-width) except the zero-width joiner that
// emoji sequences need, and the line/paragraph separators. The guard deletes
// every Cf rune itself, so keeping U+200D here costs it nothing.
func sessionsHiddenRune(r rune) bool {
	return r < 0x20 || (r >= 0x7f && r <= 0x9f) || (unicode.Is(unicode.Cf, r) && r != '\u200d') || r == '\u2028' || r == '\u2029'
}

func stripControlChars(s string, multiline bool) string {
	if !strings.ContainsFunc(s, sessionsHiddenRune) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if sessionsHiddenRune(r) {
			if multiline && (r == '\n' || r == '\t') {
				b.WriteRune(r)
			}
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// sessionsSanitizeError prepares one error message for printing: control
// characters are stripped and the message is capped at sessionsErrorCap bytes
// (rune-safe, with an ellipsis).
func sessionsSanitizeError(s string) string {
	s = stripControlChars(s, false)
	if len(s) <= sessionsErrorCap {
		return s
	}
	cut := sessionsErrorCap
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// sessionsPlain prepares a server-derived string for plain output: control
// characters are stripped and tokens are redacted. multiline keeps \n and \t
// for transcript lines.
func (c *sessionsClient) sessionsPlain(s string, multiline bool) string {
	return redactSessionsToken(stripControlChars(s, multiline), c.token)
}

// do sends one request; a problem+json answer becomes an error carrying its
// detail (never the token).
func (c *sessionsClient) do(method, path string, body any, into any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, sessionsBodyCap+1))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if len(data) > sessionsBodyCap {
		return resp.StatusCode, nil, fmt.Errorf("the response body exceeds the %d MiB read cap", sessionsBodyCap>>20)
	}
	if resp.StatusCode >= 300 {
		var prob struct {
			Title  string `json:"title"`
			Detail string `json:"detail"`
		}
		_ = json.Unmarshal(data, &prob)
		msg := strings.TrimSpace(prob.Detail)
		if msg == "" {
			msg = strings.TrimSpace(prob.Title)
		}
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return resp.StatusCode, data, fmt.Errorf("%s (HTTP %d)", msg, resp.StatusCode)
	}
	if resp.StatusCode == http.StatusNoContent {
		// A 204 carries no body: success everywhere. Commands whose plain-mode
		// output needs a body (into != nil) report the same error under --json
		// so both modes agree; send/answer take no body and simply succeed.
		if into != nil {
			return resp.StatusCode, nil, fmt.Errorf("empty response (HTTP %d)", resp.StatusCode)
		}
		return resp.StatusCode, nil, nil
	}
	if c.json {
		// --json prints normalised JSON: a 2xx body that is not valid JSON is an
		// error, reported without the body (it could carry anything).
		if !json.Valid(data) {
			return resp.StatusCode, nil, fmt.Errorf("the response body is not valid JSON (HTTP %d)", resp.StatusCode)
		}
		// Normalise escapes before redaction: \uXXXX escapes a cot_ token's
		// characters so the raw-byte regexp misses them. Decode (numbers kept
		// exact via UseNumber) and re-encode with SetEscapeHTML(false), then
		// redact the canonical form so every escape spelling is caught.
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err == nil {
			var pretty bytes.Buffer
			enc := json.NewEncoder(&pretty)
			enc.SetEscapeHTML(false)
			enc.SetIndent("", "  ")
			if enc.Encode(v) == nil {
				// enc.Encode already ends the output with exactly one newline:
				// no extra Fprintln, so --json has no trailing blank line.
				fmt.Fprint(c.out, pretty.String())
				return resp.StatusCode, data, nil
			}
		}
		var pretty bytes.Buffer
		if json.Indent(&pretty, data, "", "  ") == nil {
			fmt.Fprintln(c.out, pretty.String())
		} else {
			fmt.Fprintln(c.out, string(data))
		}
		return resp.StatusCode, data, nil
	}
	if into != nil {
		if err := json.Unmarshal(data, into); err != nil {
			return resp.StatusCode, data, fmt.Errorf("decode %s: %w", path, err)
		}
	}
	return resp.StatusCode, data, nil
}

type sessProject struct {
	Repositories []struct {
		Name    string `json:"name"`
		Answers string `json:"orchestrator_answers"`
	} `json:"repositories"`
	Agents []struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Launcher string `json:"launcher"`
	} `json:"agents"`
}

func (c *sessionsClient) project(args []string) error {
	fs := sessFlagSet("project")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(c.out, sessionsUsage)
			return nil
		}
		return fmt.Errorf("%w: %v", errSessionsUsage, err)
	}
	if err := sessNoExtraArgs("project", fs); err != nil {
		return err
	}
	var p sessProject
	if _, _, err := c.do("GET", "/api/v1/orchestrator/project", nil, &p); err != nil || c.json {
		return err
	}
	fmt.Fprintln(c.out, "Repositories (name — prompts the orchestrator may answer):")
	for _, r := range p.Repositories {
		fmt.Fprintf(c.out, "  %s — %s\n", c.sessionsPlain(r.Name, false), c.sessionsPlain(r.Answers, false))
	}
	fmt.Fprintln(c.out, "Agents (use the name with start --agent):")
	for _, a := range p.Agents {
		fmt.Fprintf(c.out, "  %s (%s)\n", c.sessionsPlain(a.Name, false), c.sessionsPlain(a.Launcher, false))
	}
	return nil
}

func (c *sessionsClient) list(args []string) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	state := fs.String("state", "", "running|waiting|idle")
	repo := fs.String("repo", "", "repository name")
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(c.out, sessionsUsage)
			return nil
		}
		return fmt.Errorf("%w: %v", errSessionsUsage, err)
	}
	if err := sessNoExtraArgs("list", fs); err != nil {
		return err
	}
	q := url.Values{}
	if *state != "" {
		q.Set("state", *state)
	}
	if *repo != "" {
		q.Set("repo", *repo)
	}
	path := "/api/v1/orchestrator/sessions"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var out struct {
		Sessions []struct {
			ID            string `json:"id"`
			Title         string `json:"title"`
			Repository    string `json:"repository"`
			State         string `json:"state"`
			PendingPrompt bool   `json:"pending_prompt"`
			StartedBy     string `json:"started_by"`
		} `json:"sessions"`
	}
	if _, _, err := c.do("GET", path, nil, &out); err != nil || c.json {
		return err
	}
	if len(out.Sessions) == 0 {
		fmt.Fprintln(c.out, "No sessions.")
		return nil
	}
	for _, s := range out.Sessions {
		repo := s.Repository
		if repo == "" {
			repo = "-"
		}
		fmt.Fprintf(c.out, "%s  %-8s %-20s %s\n", c.sessionsPlain(s.ID, false), c.sessionsPlain(s.State, false), c.sessionsPlain(repo, false), c.sessionsPlain(s.Title, false))
	}
	return nil
}

func (c *sessionsClient) read(args []string) error {
	if helpRequested(args) {
		fmt.Fprint(c.out, sessionsUsage)
		return nil
	}
	id, rest, err := sessID(args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("read", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	after := fs.Int64("after", 0, "cursor from a previous read")
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(c.out, sessionsUsage)
			return nil
		}
		return fmt.Errorf("%w: %v", errSessionsUsage, err)
	}
	if err := sessNoExtraArgs("read", fs); err != nil {
		return err
	}
	if *after < 0 {
		return fmt.Errorf("%w: --after must not be negative", errSessionsUsage)
	}
	var out struct {
		Lines     []string `json:"lines"`
		After     int64    `json:"after"`
		Truncated bool     `json:"truncated"`
	}
	path := "/api/v1/orchestrator/sessions/" + url.PathEscape(id) + "/transcript"
	if *after > 0 {
		path += "?after=" + strconv.FormatInt(*after, 10)
	}
	if _, _, err := c.do("GET", path, nil, &out); err != nil || c.json {
		return err
	}
	if len(out.Lines) == 0 {
		fmt.Fprintln(c.out, "(nothing new)")
	}
	for _, l := range out.Lines {
		// Transcript lines are multi-line text: \n and \t survive.
		fmt.Fprintln(c.out, c.sessionsPlain(l, true))
	}
	more := ""
	if out.Truncated {
		more = " (more remains)"
	}
	fmt.Fprintf(c.out, "-- next: communication sessions read %s --after %d%s\n", id, out.After, more)
	return nil
}

func (c *sessionsClient) send(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("%w: send ID TEXT", errSessionsUsage)
	}
	id, text := args[0], strings.Join(args[1:], " ")
	code, data, err := c.do("POST", "/api/v1/orchestrator/sessions/"+url.PathEscape(id)+"/messages", map[string]string{"text": text}, nil)
	if code == http.StatusConflict && data != nil { // a read-cap or transport error keeps its own message
		// serve answers 409 with several problem types (turn_in_progress,
		// not_controller, conversation_archived, ...). The busy hint is only
		// right for turn_in_progress; anything else reports the problem's own
		// detail so the orchestrator can tell its owner why.
		var prob struct {
			Type   string `json:"type"`
			Title  string `json:"title"`
			Detail string `json:"detail"`
		}
		_ = json.Unmarshal(data, &prob)
		typ := strings.ToLower(strings.TrimSpace(prob.Type))
		if i := strings.IndexAny(typ, "#?"); i >= 0 {
			typ = typ[:i] // drop a #fragment or ?query before the path split
		}
		if i := strings.LastIndex(typ, "/"); i >= 0 {
			typ = typ[i+1:] // the type URI's last segment, compared whole
		}
		if typ == "turn-in-progress" || typ == "turn_in_progress" {
			return fmt.Errorf("session %s is busy (a turn is running); run `communication sessions wait %s` first", id, id)
		}
		msg := strings.TrimSpace(prob.Detail)
		if msg == "" {
			msg = strings.TrimSpace(prob.Title)
		}
		if msg == "" {
			msg = http.StatusText(code)
		}
		return fmt.Errorf("%s (HTTP %d)", msg, code)
	}
	if err != nil || c.json {
		return err
	}
	fmt.Fprintf(c.out, "Sent to %s.\n", c.sessionsPlain(id, false))
	return nil
}

func (c *sessionsClient) start(args []string) error {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	repo := fs.String("repo", "", "repository name (see `project`)")
	agent := fs.String("agent", "", "agent profile name (see `project`)")
	title := fs.String("title", "", "optional title")
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(c.out, sessionsUsage)
			return nil
		}
		return fmt.Errorf("%w: %v", errSessionsUsage, err)
	}
	// An unbound chat is not a thing: start always needs a repository.
	if strings.TrimSpace(*repo) == "" {
		return fmt.Errorf("%w: start --repo R --agent A [--title T] TEXT (--repo is required)", errSessionsUsage)
	}
	text := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if text == "" || *agent == "" {
		return fmt.Errorf("%w: start --repo R --agent A [--title T] TEXT", errSessionsUsage)
	}
	var out struct {
		ID    string `json:"id"`
		Agent string `json:"agent"`
	}
	if _, _, err := c.do("POST", "/api/v1/orchestrator/sessions",
		map[string]string{"repository": *repo, "agent": *agent, "prompt": text, "title": *title}, &out); err != nil || c.json {
		return err
	}
	fmt.Fprintf(c.out, "Started %s (%s). Next: communication sessions wait %s\n", c.sessionsPlain(out.ID, false), c.sessionsPlain(out.Agent, false), c.sessionsPlain(out.ID, false))
	return nil
}

type sessView struct {
	ID             string `json:"id"`
	Title          string `json:"title"`
	Repository     string `json:"repository"`
	Agent          string `json:"agent"`
	State          string `json:"state"`
	PendingPrompts []struct {
		ID        string `json:"id"`
		ToolTitle string `json:"tool_title"`
		ToolKind  string `json:"tool_kind"`
		Options   []struct {
			OptionID string `json:"option_id"`
			Label    string `json:"label"`
		} `json:"options"`
	} `json:"pending_prompts"`
}

func (c *sessionsClient) printPrompts(v sessView) {
	if len(v.PendingPrompts) == 0 {
		fmt.Fprintln(c.out, "No pending prompts.")
		return
	}
	for _, p := range v.PendingPrompts {
		var opts []string
		for _, o := range p.Options {
			opts = append(opts, c.sessionsPlain(o.OptionID, false)+" ("+c.sessionsPlain(o.Label, false)+")")
		}
		fmt.Fprintf(c.out, "prompt %s [%s] %s\n  options: %s\n  answer: communication sessions answer %s %s <option>\n",
			c.sessionsPlain(p.ID, false), c.sessionsPlain(p.ToolKind, false), c.sessionsPlain(p.ToolTitle, false), strings.Join(opts, ", "), c.sessionsPlain(v.ID, false), c.sessionsPlain(p.ID, false))
	}
}

func (c *sessionsClient) wait(args []string) error {
	id, rest, err := sessID(args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("wait", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	timeout := fs.Int("timeout", 300, "seconds (max 600)")
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(c.out, sessionsUsage)
			return nil
		}
		return fmt.Errorf("%w: %v", errSessionsUsage, err)
	}
	if err := sessNoExtraArgs("wait", fs); err != nil {
		return err
	}
	// The timeout bounds are checked before any request: serve refuses
	// timeout=0/negative and anything above its 600-second ceiling, and the
	// CLI must not send what it knows will be refused (or block the default
	// 300 s on a mistyped line).
	if *timeout > 600 {
		return fmt.Errorf("%w: --timeout is at most 600 seconds", errSessionsUsage)
	}
	if *timeout <= 0 {
		return fmt.Errorf("%w: --timeout must be at least 1 second", errSessionsUsage)
	}
	var out struct {
		Reason  string   `json:"reason"`
		Session sessView `json:"session"`
	}
	if _, _, err := c.do("GET", "/api/v1/orchestrator/sessions/"+url.PathEscape(id)+"/wait?timeout="+strconv.Itoa(*timeout), nil, &out); err != nil || c.json {
		return err
	}
	switch out.Reason {
	case "turn_ended":
		fmt.Fprintf(c.out, "Session %s finished its turn (state %s). Read it: communication sessions read %s\n", c.sessionsPlain(id, false), c.sessionsPlain(out.Session.State, false), c.sessionsPlain(id, false))
	case "prompt_pending":
		fmt.Fprintf(c.out, "Session %s is waiting on a prompt.\n", c.sessionsPlain(id, false))
		c.printPrompts(out.Session)
	default:
		fmt.Fprintf(c.out, "Still %s after %ds; wait again or read it.\n", c.sessionsPlain(out.Session.State, false), *timeout)
	}
	return nil
}

func (c *sessionsClient) prompts(args []string) error {
	id, rest, err := sessID(args)
	if err != nil {
		return err
	}
	fs := sessFlagSet("prompts")
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(c.out, sessionsUsage)
			return nil
		}
		return fmt.Errorf("%w: %v", errSessionsUsage, err)
	}
	if err := sessNoExtraArgs("prompts", fs); err != nil {
		return err
	}
	var v sessView
	if _, _, err := c.do("GET", "/api/v1/orchestrator/sessions/"+url.PathEscape(id), nil, &v); err != nil || c.json {
		return err
	}
	c.printPrompts(v)
	return nil
}

func (c *sessionsClient) answer(args []string) error {
	// runSessions answers -h/--help anywhere before dispatch, so a 3-argument
	// answer here never contains a help flag.
	if len(args) != 3 {
		return fmt.Errorf("%w: answer ID PROMPT_ID OPTION_ID", errSessionsUsage)
	}
	if _, _, err := c.do("POST", "/api/v1/orchestrator/sessions/"+url.PathEscape(args[0])+"/prompts/"+url.PathEscape(args[1]),
		map[string]string{"option_id": args[2]}, nil); err != nil || c.json {
		return err
	}
	fmt.Fprintf(c.out, "Answered %s with %s.\n", args[1], args[2])
	return nil
}

// sessFlagSet builds a ContinueOnError FlagSet whose parse errors never
// reach os.Stderr (the command prints the sessions usage itself).
func sessFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// sessNoExtraArgs refuses any positional argument the FlagSet left over:
// extra words after the session ID are a usage error (exit 2, no request).
// Flags are parsed before this check, so they are accepted in every position
// the FlagSet supports.
func sessNoExtraArgs(cmd string, fs *flag.FlagSet) error {
	if extra := fs.Args(); len(extra) > 0 {
		return fmt.Errorf("%w: %s takes no extra arguments (got %q)", errSessionsUsage, cmd, strings.Join(extra, " "))
	}
	return nil
}

func sessID(args []string) (string, []string, error) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return "", nil, fmt.Errorf("%w: a session ID is required (see `communication sessions list`)", errSessionsUsage)
	}
	return args[0], args[1:], nil
}

// helpRequested reports whether any argument is -h/--help: help anywhere in
// the command line is help (runSessions checks it before dispatch, so no
// request is sent), exiting 0 like the top-level `sessions -h`.
func helpRequested(args []string) bool {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			return true
		}
	}
	return false
}
