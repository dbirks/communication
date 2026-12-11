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
	"strconv"
	"strings"
	"time"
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

add --json before the command for raw JSON output.
`

type sessionsClient struct {
	base  string
	token string
	http  *http.Client
	out   io.Writer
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
	c, err := newSessionsClient(stdout, asJSON)
	if err != nil {
		fmt.Fprintln(stderr, "sessions:", err)
		return 1
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "project":
		err = c.project()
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
		fmt.Fprintf(stderr, "sessions: unknown command %q\n", cmd)
		fmt.Fprint(stderr, sessionsUsage)
		return 2
	}
	if err != nil {
		fmt.Fprintln(stderr, "sessions:", err)
		return 1
	}
	return 0
}

func newSessionsClient(out io.Writer, asJSON bool) (*sessionsClient, error) {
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
	return &sessionsClient{base: base, token: token, http: &http.Client{Timeout: 11 * time.Minute}, out: out, json: asJSON}, nil
}

// do sends one request; a problem+json answer becomes an error carrying its
// detail (never the token).
func (c *sessionsClient) do(method, path string, body any, into any) (int, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.base+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, err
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
		return resp.StatusCode, fmt.Errorf("%s (HTTP %d)", msg, resp.StatusCode)
	}
	if c.json {
		var pretty bytes.Buffer
		if json.Indent(&pretty, data, "", "  ") == nil {
			fmt.Fprintln(c.out, pretty.String())
		} else {
			fmt.Fprintln(c.out, string(data))
		}
		return resp.StatusCode, nil
	}
	if into != nil {
		if err := json.Unmarshal(data, into); err != nil {
			return resp.StatusCode, fmt.Errorf("decode %s: %w", path, err)
		}
	}
	return resp.StatusCode, nil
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

func (c *sessionsClient) project() error {
	var p sessProject
	if _, err := c.do("GET", "/api/v1/orchestrator/project", nil, &p); err != nil || c.json {
		return err
	}
	fmt.Fprintln(c.out, "Repositories (name — prompts the orchestrator may answer):")
	for _, r := range p.Repositories {
		fmt.Fprintf(c.out, "  %s — %s\n", r.Name, r.Answers)
	}
	fmt.Fprintln(c.out, "Agents (use the name with start --agent):")
	for _, a := range p.Agents {
		fmt.Fprintf(c.out, "  %s (%s)\n", a.Name, a.Launcher)
	}
	return nil
}

func (c *sessionsClient) list(args []string) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	state := fs.String("state", "", "running|waiting|idle")
	repo := fs.String("repo", "", "repository name")
	if err := fs.Parse(args); err != nil {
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
	if _, err := c.do("GET", path, nil, &out); err != nil || c.json {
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
		fmt.Fprintf(c.out, "%s  %-8s %-20s %s\n", s.ID, s.State, repo, s.Title)
	}
	return nil
}

func (c *sessionsClient) read(args []string) error {
	id, rest, err := sessID(args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("read", flag.ContinueOnError)
	after := fs.Int64("after", 0, "cursor from a previous read")
	if err := fs.Parse(rest); err != nil {
		return err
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
	if _, err := c.do("GET", path, nil, &out); err != nil || c.json {
		return err
	}
	if len(out.Lines) == 0 {
		fmt.Fprintln(c.out, "(nothing new)")
	}
	for _, l := range out.Lines {
		fmt.Fprintln(c.out, l)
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
		return errors.New("usage: send ID TEXT")
	}
	id, text := args[0], strings.Join(args[1:], " ")
	code, err := c.do("POST", "/api/v1/orchestrator/sessions/"+url.PathEscape(id)+"/messages", map[string]string{"text": text}, nil)
	if code == http.StatusConflict {
		return fmt.Errorf("session %s is busy (a turn is running); run `communication sessions wait %s` first", id, id)
	}
	if err != nil || c.json {
		return err
	}
	fmt.Fprintf(c.out, "Sent to %s.\n", id)
	return nil
}

func (c *sessionsClient) start(args []string) error {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	repo := fs.String("repo", "", "repository name (see `project`)")
	agent := fs.String("agent", "", "agent profile name (see `project`)")
	title := fs.String("title", "", "optional title")
	if err := fs.Parse(args); err != nil {
		return err
	}
	text := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if text == "" || *agent == "" {
		return errors.New("usage: start --repo R --agent A [--title T] TEXT")
	}
	var out struct {
		ID    string `json:"id"`
		Agent string `json:"agent"`
	}
	if _, err := c.do("POST", "/api/v1/orchestrator/sessions",
		map[string]string{"repository": *repo, "agent": *agent, "prompt": text, "title": *title}, &out); err != nil || c.json {
		return err
	}
	fmt.Fprintf(c.out, "Started %s (%s). Next: communication sessions wait %s\n", out.ID, out.Agent, out.ID)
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
			opts = append(opts, o.OptionID+" ("+o.Label+")")
		}
		fmt.Fprintf(c.out, "prompt %s [%s] %s\n  options: %s\n  answer: communication sessions answer %s %s <option>\n",
			p.ID, p.ToolKind, p.ToolTitle, strings.Join(opts, ", "), v.ID, p.ID)
	}
}

func (c *sessionsClient) wait(args []string) error {
	id, rest, err := sessID(args)
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("wait", flag.ContinueOnError)
	timeout := fs.Int("timeout", 300, "seconds (max 600)")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	var out struct {
		Reason  string   `json:"reason"`
		Session sessView `json:"session"`
	}
	if _, err := c.do("GET", "/api/v1/orchestrator/sessions/"+url.PathEscape(id)+"/wait?timeout="+strconv.Itoa(*timeout), nil, &out); err != nil || c.json {
		return err
	}
	switch out.Reason {
	case "turn_ended":
		fmt.Fprintf(c.out, "Session %s finished its turn (state %s). Read it: communication sessions read %s\n", id, out.Session.State, id)
	case "prompt_pending":
		fmt.Fprintf(c.out, "Session %s is waiting on a prompt.\n", id)
		c.printPrompts(out.Session)
	default:
		fmt.Fprintf(c.out, "Still %s after %ds; wait again or read it.\n", out.Session.State, *timeout)
	}
	return nil
}

func (c *sessionsClient) prompts(args []string) error {
	id, _, err := sessID(args)
	if err != nil {
		return err
	}
	var v sessView
	if _, err := c.do("GET", "/api/v1/orchestrator/sessions/"+url.PathEscape(id), nil, &v); err != nil || c.json {
		return err
	}
	c.printPrompts(v)
	return nil
}

func (c *sessionsClient) answer(args []string) error {
	if len(args) != 3 {
		return errors.New("usage: answer ID PROMPT_ID OPTION_ID")
	}
	if _, err := c.do("POST", "/api/v1/orchestrator/sessions/"+url.PathEscape(args[0])+"/prompts/"+url.PathEscape(args[1]),
		map[string]string{"option_id": args[2]}, nil); err != nil || c.json {
		return err
	}
	fmt.Fprintf(c.out, "Answered %s with %s.\n", args[1], args[2])
	return nil
}

func sessID(args []string) (string, []string, error) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return "", nil, errors.New("a session ID is required (see `communication sessions list`)")
	}
	return args[0], args[1:], nil
}
