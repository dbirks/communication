package main

// The `visuals` mode is the agent's door of ADR-0097: it publishes, revises,
// reads and lists the typed visual documents (internal/visuals,
// visual-doc/v1) of the conversation this agent session belongs to. It is a
// sibling of `sessions` and follows the same delivery discipline: the API
// address comes from COMMUNICATION_VISUALS_URL, the credential comes from the
// file named by COMMUNICATION_VISUALS_TOKEN_FILE (never from an environment
// variable), the file is re-read on every call, and the token is never
// printed — every byte this command writes goes through the same token guard
// `sessions` uses.
//
// The server stays the authority: it re-validates, redacts and fences the
// write on the turn's lease. The CLI's local visuals.Parse is only a cheap
// round-trip saver for the agent, never a replacement for the server's verdict.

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
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dbirks/communication/internal/visuals"
)

const visualsUsage = `usage: communication visuals <command> [args]

commands:
  publish [--conversation ID] [--file doc.json|-]
                                       draw a new document (revision 1); "-" or
                                       no --file reads the document on stdin
  revise <document-id> --base N [--file doc.json|-]
                                       append revision N+1 to an existing
                                       document (never overwrite: a stale base
                                       is refused, see the exit codes below)
  get <document-id> [--revision N]     print one revision's body as JSON
  list                                 this conversation's documents
  help                                 the guide below

add --json once, before or after the command, for raw JSON output.

environment:
  COMMUNICATION_VISUALS_URL                    the API this command talks to
  COMMUNICATION_VISUALS_TOKEN_FILE             REQUIRED: file holding this
                                       turn's visuals token — a regular file
                                       no one but its owner can read (0400).
                                       The worker always passes it, pointing
                                       at the turn-scoped file; there is no
                                       default path, because a fixed file
                                       cannot be turn-scoped.
  COMMUNICATION_VISUALS_CONVERSATION_ID        the conversation publish writes
                                       into when --conversation is absent

exit codes: 0 ok · 1 transport/server error · 2 usage, or the token file and
URL are not there · 3 the base revision is stale (rebase on the head it
prints) · 4 the document was refused (validation problems, or larger than
256 KiB).

Run "communication visuals help" for when to draw and how to keep a picture
up to date.
`

// visualsGuide is the agent-facing how-to: when a picture is worth publishing,
// and the two rules that keep the rail usable (propose what is not built,
// revise rather than republish). It carries one minimal graph and one minimal
// tree example, both of which parse (TestVisualsHelpExamplesParse).
const visualsGuide = `visuals — draw the structure you just described (ADR-0097)

Publish a document when the chat has produced a structure worth *seeing*
rather than reading: a flow, an architecture or domain map, an auth map, a
rule set, a test map, or a folder tree of what your change added. Text stays
the place for reasoning; a document is for shape. Not built yet? Set state
"proposed" on the node, edge or entry — the app draws it dashed against what
exists, so the picture never claims work you did not do.

The conversation keeps one document per picture: run "revise" on the same id
instead of publishing a second copy of the same flow, and keep node, group,
edge and entry ids stable across revisions so the reader sees what moved
rather than a redraw. Read the head first ("visuals get <id>"), merge your
change into it, and revise with --base <head>; a rejected base (exit 3) tells
you the head to rebase on. Bodies are validated before they are stored:
unknown fields, duplicate keys, absolute paths and control characters are
refused, and the server refuses a document that names an API token.

A minimal graph (publish it as-is to see the shape):

` + visualsExampleGraphJSON + `

A minimal tree of what changed:

` + visualsExampleTreeJSON + `

Pipe either one in: cat doc.json | communication visuals publish
`

// visualsExampleGraphJSON and visualsExampleTreeJSON are the help examples,
// kept as separate constants so a test can parse them straight from the guide.
const visualsExampleGraphJSON = `{
  "schema": "visual-doc/v1",
  "lens": "graph",
  "title": "Sign-in flow",
  "graph": {
    "kind": "auth",
    "nodes": [
      { "id": "browser", "label": "Browser", "state": "existing" },
      { "id": "api", "label": "API", "group": "server", "state": "existing" },
      { "id": "refresh", "label": "Silent refresh", "group": "server", "state": "proposed" }
    ],
    "edges": [
      { "id": "browser-api", "from": "browser", "to": "api", "label": "signs in", "state": "existing" },
      { "id": "api-refresh", "from": "api", "to": "refresh", "label": "would call", "state": "proposed" }
    ],
    "groups": [ { "id": "server", "label": "Server" } ]
  }
}`

const visualsExampleTreeJSON = `{
  "schema": "visual-doc/v1",
  "lens": "tree",
  "title": "What this change added",
  "tree": {
    "root": "communication",
    "entries": [
      { "path": "cmd/communication/visuals.go", "type": "file", "state": "added" },
      { "path": "cmd/communication/visuals_test.go", "type": "file", "state": "added" }
    ]
  }
}`

// visTokenShape is the whole-file shape of a visuals token: `vis_` plus 32
// random bytes in base64url (RawURL) = 43 characters from [A-Za-z0-9_-]
// (ADR-0097 § 2's credential bullet, mirroring the orchestrator token's shape).
// A file that does not match is refused before any request is sent.
var visTokenShape = regexp.MustCompile(`^vis_[A-Za-z0-9_-]{43}$`)

// visTokenPattern redacts WHOLE vis_-shaped tokens found anywhere in the
// output, exactly as sessionsTokenPattern does for cot_ tokens. Partial-shaped
// text is left alone: an orphaned suffix is not a credential.
var visTokenPattern = regexp.MustCompile(`vis_[A-Za-z0-9_-]{43}`)

// visBodyCap is the document limit the CLI will even read off disk or stdin;
// it is internal/visuals' own cap, so a document over it is refused locally
// instead of costing a request.
const visBodyCap = int64(visuals.MaxBytes)

// visResponseCap bounds one response body; a visual document is at most
// visuals.MaxBytes, so anything larger than this slack is not ours to print.
const visResponseCap = 1 << 20

// Exit codes this command answers with. They are documented in the usage text
// and asserted by the tests, because an agent acts on them without reading prose.
const (
	visOK           = 0
	visErrTransport = 1
	visErrUsage     = 2
	visErrStale     = 3
	visErrRefused   = 4
)

// visualsClient is one command's worth of connection: the base URL, the token
// read from the token file at construction time, and the buffered output the
// token guard runs over before anything reaches the terminal.
type visualsClient struct {
	base  string
	token string
	http  *http.Client
	out   *redactWriter
	json  bool
}

// visTokenFileRefusal names the rule ADR-0097 § 2 sets for the credential file:
// a regular file with no group or other bits (0400 as the worker writes it).
// The check is cheap defence against a token left world-readable in a shared
// workspace; it is not a boundary against an attacker who already owns HOME.
const visTokenFileRefusal = "the visuals token file %s must be a regular file no one but its owner can read (0400)"

// newVisualsClient reads the environment and the token file. The token file is
// read fresh on every call, so a worker that rotates the credential between
// two commands is picked up without restarting the agent.
func newVisualsClient(asJSON bool) (*visualsClient, error) {
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("COMMUNICATION_VISUALS_URL")), "/")
	if base == "" {
		return nil, errors.New("COMMUNICATION_VISUALS_URL is not set (this command runs inside an agent session with visuals enabled)")
	}
	// There is no default path: the credential is scoped to one turn, so only
	// the worker that minted it can say which file holds it.
	path := strings.TrimSpace(os.Getenv("COMMUNICATION_VISUALS_TOKEN_FILE"))
	if path == "" {
		return nil, errors.New("COMMUNICATION_VISUALS_TOKEN_FILE is not set (visuals are available only inside an agent session that has them enabled)")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("read the visuals token file: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf(visTokenFileRefusal, path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the visuals token file: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return nil, fmt.Errorf("the visuals token file %s is empty", path)
	}
	// The message names the file path and never its content, and no request is
	// sent for a file that does not hold a token.
	if !visTokenShape.MatchString(token) {
		return nil, fmt.Errorf("the visuals token file %s does not contain a valid visuals token", path)
	}
	return &visualsClient{
		base:  base,
		token: token,
		json:  asJSON,
		out:   &redactWriter{token: token},
		// CheckRedirect: never follow a redirect. Go forwards the Authorization
		// header to the same hostname on another port, so a 3xx could hand the
		// visuals token to a different listener; the >= 300 guard in do reports
		// it as an error instead.
		http: &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}, nil
}

// visJSONFlag is the raw-output switch, and visValueFlags are the flags that
// consume the argument after them: the --json pre-pass never strips a token
// sitting in one of those slots, so `revise id --file --json` reports the file
// named `--json` instead of inventing a document.
const visJSONFlag = "--json"

var visValueFlags = map[string]bool{"--conversation": true, "--file": true, "--base": true, "--revision": true}

// visTakeJSON removes the single --json from anywhere in the command line and
// reports whether it was asked for. A second --json is a usage error rather
// than a flag to quietly ignore, so an agent never wonders which of two
// spellings it gave won.
func visTakeJSON(args []string) (rest []string, asJSON, duplicate bool) {
	rest = make([]string, 0, len(args))
	for i, a := range args {
		if a == visJSONFlag && !visFlagValueSlot(args, i) {
			if asJSON {
				return args, asJSON, true
			}
			asJSON = true
			continue
		}
		rest = append(rest, a)
	}
	return rest, asJSON, false
}

// visFlagValueSlot reports whether args[i] is the value of the flag in
// args[i-1] (a bare `-flag` / `--flag` name that takes an argument).
func visFlagValueSlot(args []string, i int) bool {
	if i == 0 {
		return false
	}
	prev := args[i-1]
	if !strings.HasPrefix(prev, "-") || strings.Contains(prev, "=") {
		return false
	}
	return visValueFlags["--"+strings.TrimLeft(prev, "-")]
}

// runVisuals dispatches one `communication visuals …` invocation. Like
// runSessions it buffers stdout and stderr and flushes them once through the
// token guard, so no byte leaves this process unexamined.
func runVisuals(args []string, stdout, stderr io.Writer, stdin io.Reader) int {
	var stderrBuf bytes.Buffer
	args, asJSON, duplicateJSON := visTakeJSON(args)

	// usage prints the usage block wherever the caller needs it: on stdout for
	// `-h` (exit 0), on stderr after the message for every usage error (exit 2),
	// exactly like sessions.
	usage := func(w io.Writer) { fmt.Fprint(w, visualsUsage) }
	// envFailure is the exit-2 path taken before a client exists: the message
	// and the usage block both land in the one buffer visualsFlush writes whole.
	envFailure := func(msg string) int {
		fmt.Fprintf(&stderrBuf, "visuals: %s\n", visualsSanitizeError(msg))
		usage(&stderrBuf)
		return visualsFlush(nil, &stderrBuf, visErrUsage, stdout, stderr)
	}
	if duplicateJSON {
		return envFailure("--json given more than once")
	}
	if len(args) == 0 {
		usage(stdout)
		return visErrUsage
	}
	cmd, rest := args[0], args[1:]
	if cmd == "help" || cmd == "-h" || cmd == "--help" {
		fmt.Fprint(stdout, visualsGuide)
		return visOK
	}
	// -h/--help anywhere in the arguments is help: exit 0, usage printed, no
	// environment needed and no request sent.
	if helpRequested(rest) {
		usage(stdout)
		return visOK
	}

	c, err := newVisualsClient(asJSON)
	if err != nil {
		// The error is about the environment (missing URL, missing or unusable
		// token file): it names the file path, never its content, and carries no
		// server-derived string.
		return envFailure(err.Error())
	}

	var code int
	switch cmd {
	case "publish":
		code = c.publish(rest, stdin, &stderrBuf)
	case "revise":
		code = c.revise(rest, stdin, &stderrBuf)
	case "get":
		code = c.get(rest, &stderrBuf)
	case "list":
		code = c.list(rest, &stderrBuf)
	default:
		// The unknown-command word is argv, not server output: run it through
		// the same first-pass redaction `sessions` applies and let the guard
		// have the last word below.
		fmt.Fprintf(&stderrBuf, "visuals: unknown command %q\n", redactVisToken(cmd, c.token))
		code = visErrUsage
	}
	if code == visErrUsage {
		usage(&stderrBuf)
	}
	return visualsFlush(c, &stderrBuf, code, stdout, stderr)
}

// visualsTokenRefusalLine is the only thing printed when the guard finds this
// turn's token in the output. It names this command and this credential kind:
// an agent reading it must know which token to go and rotate, so reusing the
// orchestrator line would point it at the wrong file.
const visualsTokenRefusalLine = "visuals: the output contained this turn's visuals token; not shown"

// visualsFlush applies the token guard to the whole buffered output (stdout
// plus buffered stderr) and prints it once. When the guard fires the output is
// dropped and only the refusal line is printed on stderr with exit 1.
func visualsFlush(c *visualsClient, stderrBuf *bytes.Buffer, code int, stdoutW, stderrW io.Writer) int {
	if c == nil {
		// No client, so no token was ever read: the guard has nothing to match
		// (it returns false for an empty token) and the whole buffer is text
		// this process wrote itself — an environment error naming a path, plus
		// the fixed usage block. It is printed as it stands.
		_, _ = stderrW.Write(stderrBuf.Bytes())
		return code
	}
	firstPass := c.out.String()
	if sessionsGuardedOutputLine(firstPass, stderrBuf.String(), c.token, stderrW, visualsTokenRefusalLine) {
		return visErrTransport
	}
	_, _ = stdoutW.Write([]byte(firstPass))
	_, _ = stderrW.Write(stderrBuf.Bytes())
	return code
}

// redactVisToken replaces the exact token from the token file and every whole
// vis_-shaped token with "[REDACTED]". It is the first pass; the guard in
// visualsFlush is the last line and the one that refuses.
func redactVisToken(s, token string) string {
	if token != "" {
		s = strings.ReplaceAll(s, token, "[REDACTED]")
	}
	return visTokenPattern.ReplaceAllString(s, "vis_[REDACTED]")
}

// visualsPlain prepares a server-derived string for plain output: control
// characters stripped, tokens redacted. Titles and lenses are one-line fields,
// so multiline is false everywhere it is used here.
func (c *visualsClient) visualsPlain(s string) string {
	return redactVisToken(stripControlChars(s, false), c.token)
}

// visualsSanitizeError prepares an error message for printing: control
// characters stripped and the message capped, exactly as sessions does.
func visualsSanitizeError(s string) string {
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

// visResponse is one HTTP answer: the status, the raw body, and an error for
// every non-2xx (or for transport trouble) carrying the problem's own detail.
type visResponse struct {
	status int
	body   []byte
	err    error
}

// do sends one request with the bearer token and reads the answer. A 3xx or
// worse becomes an error naming the problem detail, never the token.
func (c *visualsClient) do(method, path string, body any) visResponse {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return visResponse{err: err}
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, rd)
	if err != nil {
		return visResponse{err: err}
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return visResponse{err: fmt.Errorf("%s %s: %w", method, path, err)}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, visResponseCap+1))
	if err != nil {
		return visResponse{status: resp.StatusCode, err: err}
	}
	if len(data) > visResponseCap {
		return visResponse{status: resp.StatusCode, err: errors.New("the response body exceeds the 1 MiB read cap")}
	}
	if resp.StatusCode >= 300 {
		return visResponse{status: resp.StatusCode, body: data, err: fmt.Errorf("%s (HTTP %d)", visProblemDetail(data, resp.StatusCode), resp.StatusCode)}
	}
	return visResponse{status: resp.StatusCode, body: data}
}

// visProblemDetail pulls the human line out of a problem+json answer without
// echoing anything else of it.
func visProblemDetail(data []byte, status int) string {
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
		msg = http.StatusText(status)
	}
	return msg
}

// visPrintJSON writes a value as indented JSON through the buffered stdout,
// with the same no-HTML-escaping and exactly-one-trailing-newline discipline
// --json uses in `sessions`. The first-pass redaction runs over the text, so
// raw server JSON can never carry a credential out the same way a title can.
func (c *visualsClient) visPrintJSON(v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	fmt.Fprint(c.out, redactVisToken(buf.String(), c.token))
	return nil
}

// visRawJSON prints raw server JSON indented (used for --json of a get, whose
// body must survive as the server wrote it).
func (c *visualsClient) visRawJSON(data []byte) {
	var buf bytes.Buffer
	if err := json.Indent(&buf, data, "", "  "); err == nil {
		// The indent is verbatim JSON, so without this pass `--json` would be
		// the one output mode that skips the first-pass redaction. Whole tokens
		// are replaced here; a clipped or split token is left for the guard in
		// visualsFlush, which refuses instead.
		fmt.Fprint(c.out, strings.TrimRight(redactVisToken(buf.String(), c.token), "\n"), "\n")
		return
	}
	fmt.Fprintln(c.out, c.visualsPlain(string(data)))
}

// visReadDoc reads the document from --file (or "-" for stdin), enforces the
// size cap locally, and validates it with internal/visuals before any request.
// It returns the bytes to send, or an exit code with the refusals on stderr.
func (c *visualsClient) visReadDoc(file string, stdin io.Reader, stderrBuf *bytes.Buffer) ([]byte, int) {
	var (
		raw []byte
		err error
	)
	if file == "-" {
		if stdin == nil {
			err = errors.New("no stdin to read the document from")
		} else {
			raw, err = io.ReadAll(io.LimitReader(stdin, visBodyCap+1))
			if err == nil && int64(len(raw)) > visBodyCap {
				err = errVisTooLarge
			}
		}
	} else {
		var f *os.File
		f, err = os.Open(file)
		if err == nil {
			raw, err = io.ReadAll(io.LimitReader(f, visBodyCap+1))
			closeErr := f.Close()
			if err == nil {
				err = closeErr
			}
			if err == nil && int64(len(raw)) > visBodyCap {
				err = errVisTooLarge
			}
		}
	}
	if err != nil {
		if errors.Is(err, errVisTooLarge) {
			fmt.Fprintln(stderrBuf, visTooLargeLine)
			return nil, visErrRefused
		}
		fmt.Fprintf(stderrBuf, "visuals: %s\n", visualsSanitizeError(redactVisToken(err.Error(), c.token)))
		return nil, visErrUsage
	}
	return c.visCheckDoc(raw, stderrBuf)
}

// errVisTooLarge marks a document that already broke the size cap on the way in.
var errVisTooLarge = errors.New("visuals: document larger than the read cap")

// visTooLargeLine is the single line printed for an oversized document; the
// server answers the same thing with 413 if it ever sees one.
const visTooLargeLine = "document larger than 256 KiB"

// visCheckDoc validates a document locally. The server stays the authority —
// this only saves the round trip an agent would otherwise spend on a typo.
func (c *visualsClient) visCheckDoc(raw []byte, stderrBuf *bytes.Buffer) ([]byte, int) {
	if int64(len(raw)) > visBodyCap {
		fmt.Fprintln(stderrBuf, visTooLargeLine)
		return nil, visErrRefused
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		fmt.Fprintln(stderrBuf, "document is empty: expected a visual-doc/v1 JSON object")
		return nil, visErrRefused
	}
	if _, problems := visuals.Parse(raw); len(problems) > 0 {
		visPrintProblems(stderrBuf, problems)
		return nil, visErrRefused
	}
	return raw, visOK
}

// visPrintProblems prints one `<path>: <message>` line per validation problem,
// locally or from the server's 422, so an agent sees pointers it can act on.
func visPrintProblems(w io.Writer, problems []visuals.Problem) {
	for _, p := range problems {
		path := p.Path
		if path == "" {
			path = "/"
		}
		fmt.Fprintf(w, "%s: %s\n", stripControlChars(path, false), visualsSanitizeError(stripControlChars(p.Message, false)))
	}
}

// visFlagSet builds a ContinueOnError FlagSet whose parse errors never reach
// os.Stderr: the command prints the visuals usage itself.
func visFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// visDocView mirrors the api package's document view, minus updated_at: the
// CLI prints identity, head, lens and title, and a field it never shows must
// not become a decode failure over a timestamp format it does not read.
type visDocView struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	Lens         string `json:"lens"`
	HeadRevision int    `json:"head_revision"`
}

type visWriteResponse struct {
	Document visDocView `json:"document"`
	Revision int        `json:"revision"`
}

type visRevisionView struct {
	Revision int             `json:"revision"`
	Body     json.RawMessage `json:"body"`
	Stale    bool            `json:"stale"`
}

type visReadResponse struct {
	Document visDocView      `json:"document"`
	Revision visRevisionView `json:"revision"`
}

type visListResponse struct {
	Visuals []visDocView `json:"visuals"`
}

// visProblem is the 409/422 answer the CLI reads: the head to rebase on, and
// the validator's diagnostics when the document was refused.
type visProblem struct {
	Type         string `json:"type"`
	Title        string `json:"title"`
	Detail       string `json:"detail"`
	Code         string `json:"code"`
	HeadRevision int    `json:"head_revision"`
	Problems     []struct {
		Path    string `json:"path"`
		Message string `json:"message"`
	} `json:"problems"`
}

// publish writes a new document into the conversation this token belongs to.
func (c *visualsClient) publish(args []string, stdin io.Reader, stderrBuf *bytes.Buffer) int {
	fs := visFlagSet("publish")
	conversation := fs.String("conversation", "", "conversation id (default: COMMUNICATION_VISUALS_CONVERSATION_ID)")
	file := fs.String("file", "-", "document json, or - for stdin")
	if err := fs.Parse(args); err != nil {
		return c.visFailUsage(stderrBuf, err)
	}
	if extra := fs.Args(); len(extra) > 0 {
		return c.visFailUsage(stderrBuf, fmt.Errorf("publish takes no extra arguments (got %q)", strings.Join(extra, " ")))
	}
	conv := strings.TrimSpace(*conversation)
	if conv == "" {
		conv = strings.TrimSpace(os.Getenv("COMMUNICATION_VISUALS_CONVERSATION_ID"))
	}
	if conv == "" {
		return c.visFailUsage(stderrBuf, errors.New("publish needs a conversation: --conversation ID or COMMUNICATION_VISUALS_CONVERSATION_ID"))
	}
	body, code := c.visReadDoc(*file, stdin, stderrBuf)
	if code != visOK {
		return code
	}
	resp := c.do("POST", "/api/v1/visuals/publish", map[string]any{"conversation_id": conv, "body": json.RawMessage(body)})
	if resp.err != nil {
		return c.visFailServer(stderrBuf, resp)
	}
	var out visWriteResponse
	if err := json.Unmarshal(resp.body, &out); err != nil || out.Document.ID == "" {
		fmt.Fprintf(stderrBuf, "visuals: could not read the publish response\n")
		return visErrTransport
	}
	if c.json {
		_ = c.visRawOrPrint(resp.body, out)
		return visOK
	}
	fmt.Fprintf(c.out, "published %s revision %d\n", c.visualsPlain(out.Document.ID), out.Revision)
	return visOK
}

// revise appends base+1 to an existing document.
func (c *visualsClient) revise(args []string, stdin io.Reader, stderrBuf *bytes.Buffer) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return c.visFailUsage(stderrBuf, errors.New("revise needs a document id"))
	}
	id, rest := args[0], args[1:]
	fs := visFlagSet("revise")
	base := fs.Int("base", 0, "the revision this change is against (required)")
	file := fs.String("file", "-", "document json, or - for stdin")
	if err := fs.Parse(rest); err != nil {
		return c.visFailUsage(stderrBuf, err)
	}
	if extra := fs.Args(); len(extra) > 0 {
		return c.visFailUsage(stderrBuf, fmt.Errorf("revise takes no extra arguments (got %q)", strings.Join(extra, " ")))
	}
	if *base < 1 {
		return c.visFailUsage(stderrBuf, errors.New("revise needs --base N, the revision you read (at least 1)"))
	}
	body, code := c.visReadDoc(*file, stdin, stderrBuf)
	if code != visOK {
		return code
	}
	resp := c.do("POST", "/api/v1/visuals/"+url.PathEscape(id)+"/revise",
		map[string]any{"base_revision": *base, "body": json.RawMessage(body)})
	if resp.err != nil {
		return c.visFailServer(stderrBuf, resp)
	}
	var out visWriteResponse
	if err := json.Unmarshal(resp.body, &out); err != nil || out.Document.ID == "" {
		fmt.Fprintf(stderrBuf, "visuals: could not read the revise response\n")
		return visErrTransport
	}
	if c.json {
		_ = c.visRawOrPrint(resp.body, out)
		return visOK
	}
	fmt.Fprintf(c.out, "revised %s revision %d\n", c.visualsPlain(out.Document.ID), out.Revision)
	return visOK
}

// get prints one revision's body so an agent can edit it and revise it back.
func (c *visualsClient) get(args []string, stderrBuf *bytes.Buffer) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return c.visFailUsage(stderrBuf, errors.New("get needs a document id (see `communication visuals list`)"))
	}
	id, rest := args[0], args[1:]
	fs := visFlagSet("get")
	revision := fs.Int("revision", 0, "revision to read (default: the head)")
	if err := fs.Parse(rest); err != nil {
		return c.visFailUsage(stderrBuf, err)
	}
	if extra := fs.Args(); len(extra) > 0 {
		return c.visFailUsage(stderrBuf, fmt.Errorf("get takes no extra arguments (got %q)", strings.Join(extra, " ")))
	}
	// An explicit --revision is a revision number; only an absent one means
	// "the head". `--revision 0` must not silently mean head while `--revision
	// -1` is refused: both are usage errors.
	if visFlagProvided(fs, "revision") && *revision < 1 {
		return c.visFailUsage(stderrBuf, errors.New("--revision must be at least 1"))
	}
	path := "/api/v1/visuals/" + url.PathEscape(id)
	if *revision > 0 {
		path += "?revision=" + strconv.Itoa(*revision)
	}
	resp := c.do("GET", path, nil)
	if resp.err != nil {
		return c.visFailServer(stderrBuf, resp)
	}
	var out visReadResponse
	if err := json.Unmarshal(resp.body, &out); err != nil || len(out.Revision.Body) == 0 {
		fmt.Fprintf(stderrBuf, "visuals: could not read the document\n")
		return visErrTransport
	}
	if c.json {
		_ = c.visRawOrPrint(resp.body, out)
		return visOK
	}
	// The body first and raw, so `visuals get id > doc.json` is a document an
	// agent can edit and hand straight back to revise; the context line that
	// names it goes to stderr and never pollutes the redirect.
	if err := c.visPrintRawJSON(out.Revision.Body); err != nil {
		fmt.Fprintf(stderrBuf, "visuals: could not print the document\n")
		return visErrTransport
	}
	stale := ""
	if out.Revision.Stale {
		stale = "  stale"
	}
	fmt.Fprintf(stderrBuf, "# %s revision %d%s\n", c.visualsPlain(out.Document.ID), out.Revision.Revision, stale)
	return visOK
}

// visPrintRawJSON indents a server-supplied JSON value through the buffer.
func (c *visualsClient) visPrintRawJSON(raw json.RawMessage) error {
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		return err
	}
	red := redactVisToken(buf.String(), c.token)
	fmt.Fprint(c.out, strings.TrimRight(red, "\n"), "\n")
	return nil
}

// list prints this conversation's documents, one per line.
func (c *visualsClient) list(args []string, stderrBuf *bytes.Buffer) int {
	fs := visFlagSet("list")
	if err := fs.Parse(args); err != nil {
		return c.visFailUsage(stderrBuf, err)
	}
	if extra := fs.Args(); len(extra) > 0 {
		return c.visFailUsage(stderrBuf, fmt.Errorf("list takes no extra arguments (got %q)", strings.Join(extra, " ")))
	}
	resp := c.do("GET", "/api/v1/visuals", nil)
	if resp.err != nil {
		return c.visFailServer(stderrBuf, resp)
	}
	var out visListResponse
	if err := json.Unmarshal(resp.body, &out); err != nil {
		fmt.Fprintf(stderrBuf, "visuals: could not read the list\n")
		return visErrTransport
	}
	if c.json {
		_ = c.visRawOrPrint(resp.body, out)
		return visOK
	}
	if len(out.Visuals) == 0 {
		fmt.Fprintln(c.out, "No visual documents in this conversation.")
		return visOK
	}
	for _, d := range out.Visuals {
		fmt.Fprintf(c.out, "%s  r%d  %s  %s\n", c.visualsPlain(d.ID), d.HeadRevision,
			c.visualsPlain(d.Lens), c.visualsPlain(d.Title))
	}
	return visOK
}

// visRawOrPrint prints the server's own JSON for --json, falling back to a
// re-encode of the decoded value when the body was not valid JSON.
func (c *visualsClient) visRawOrPrint(raw []byte, v any) error {
	if json.Valid(raw) {
		c.visRawJSON(raw)
		return nil
	}
	return c.visPrintJSON(v)
}

// visFlagProvided reports whether the named flag was actually given, so a
// flag whose zero value means "not set" can still refuse an explicit zero.
func visFlagProvided(fs *flag.FlagSet, name string) bool {
	found := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			found = true
		}
	})
	return found
}

// visFailUsage reports a bad command line: exit 2; runVisuals prints the usage
// block after the message once the guard has run.
func (c *visualsClient) visFailUsage(stderrBuf *bytes.Buffer, err error) int {
	fmt.Fprintf(stderrBuf, "visuals: %s\n", visualsSanitizeError(redactVisToken(err.Error(), c.token)))
	return visErrUsage
}

// visFailServer maps a refused request onto the answers an agent acts on. The
// 409 names the head to rebase on, the 422 lists the validator's pointers, and
// the 413 states the size limit; anything else keeps the server's own detail.
func (c *visualsClient) visFailServer(stderrBuf *bytes.Buffer, resp visResponse) int {
	var prob visProblem
	if len(resp.body) > 0 {
		_ = json.Unmarshal(resp.body, &prob)
	}
	switch {
	case resp.status == http.StatusConflict:
		head := prob.HeadRevision
		if head < 1 {
			// A 409 without a head number tells the agent nothing it can act
			// on; say so rather than printing "revision 0".
			fmt.Fprintln(stderrBuf, "stale: the document moved; run `communication visuals get` to read the current head")
			return visErrStale
		}
		fmt.Fprintf(stderrBuf, "stale: head is revision %d; get it, merge your change, revise with --base %d\n", head, head)
		return visErrStale
	case resp.status == http.StatusUnprocessableEntity && len(prob.Problems) > 0:
		printed := make([]visuals.Problem, 0, len(prob.Problems))
		for _, p := range prob.Problems {
			printed = append(printed, visuals.Problem{Path: p.Path, Message: p.Message})
		}
		visPrintProblems(stderrBuf, printed)
		return visErrRefused
	case resp.status == http.StatusRequestEntityTooLarge:
		fmt.Fprintln(stderrBuf, visTooLargeLine)
		return visErrRefused
	}
	msg := resp.err
	if msg == nil {
		msg = errors.New(visProblemDetail(resp.body, resp.status))
	}
	fmt.Fprintf(stderrBuf, "visuals: %s\n", visualsSanitizeError(redactVisToken(msg.Error(), c.token)))
	if resp.status == http.StatusUnprocessableEntity {
		// A 422 with no problems array (a malformed ?revision=, say) is still a
		// refusal, not a transport hiccup: an agent that retried on exit 1 would
		// send the same request again.
		return visErrRefused
	}
	return visErrTransport
}
