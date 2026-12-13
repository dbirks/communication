package main

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/dbirks/communication/internal/agent/discovery"
)

// agentsGolden is the fixed catalog every --agents test injects. It covers the
// three shapes the lane must render differently: a fully working agent, one
// whose adapter is missing (install hint) and unsigned in (sign-in hint), and
// one that is not installed at all.
var agentsGolden = []discovery.Agent{
	{
		ID:              "claude",
		Harness:         "/usr/local/bin/claude",
		HarnessVersion:  "1.2.3",
		Adapter:         "/home/dev/.npm-global/bin/claude-agent-acp",
		State:           discovery.ACPOK,
		SignIn:          discovery.SignedIn,
		SignInHint:      "claude auth login",
		InstallHint:     "npm i -g @agentclientprotocol/claude-agent-acp",
		ProtocolVersion: 3,
		AgentInfo:       "claude-agent-acp 0.1.0",
		Detail:          "initialize answered",
	},
	{
		ID:             "codex",
		Harness:        "/usr/bin/codex",
		HarnessVersion: "0.46.0",
		State:          discovery.Found,
		SignIn:         discovery.NotSignedIn,
		SignInHint:     "codex login",
		InstallHint:    "npm i -g @zed-industries/codex-acp",
		Detail:         "harness found but its ACP adapter is not installed; npm i -g @zed-industries/codex-acp",
	},
	{
		ID:         "pi",
		State:      discovery.NotInstalled,
		SignIn:     discovery.SignInUnknown,
		SignInHint: "pi auth login <provider>",
		Detail:     "neither pi nor pi-acp found on PATH or in the known install locations",
	},
}

var agentsGoldenText = strings.Join([]string{
	"claude  acp_ok  sign-in: signed_in  /usr/local/bin/claude 1.2.3  adapter: /home/dev/.npm-global/bin/claude-agent-acp",
	"codex  found  sign-in: not_signed_in  /usr/bin/codex 0.46.0  adapter: not installed",
	"    install: npm i -g @zed-industries/codex-acp",
	"    sign in: codex login",
	"pi  not_installed  sign-in: unknown  -  adapter: not installed",
	"",
}, "\n")

// withFakeAgents swaps the discovery seam for the duration of one test.
func withFakeAgents(t *testing.T, fn func(context.Context) []discovery.Agent) {
	t.Helper()
	prev := agentsDiscover
	agentsDiscover = fn
	t.Cleanup(func() { agentsDiscover = prev })
}

func TestDoctorAgentsTextGolden(t *testing.T) {
	withFakeAgents(t, func(context.Context) []discovery.Agent { return agentsGolden })

	var stdout, stderr bytes.Buffer
	if got := run([]string{"doctor", "--agents"}, &stdout, &stderr); got != 0 {
		t.Fatalf("run(doctor --agents) = %d, want 0 (stderr: %s)", got, stderr.String())
	}
	if stdout.String() != agentsGoldenText {
		t.Errorf("text output\n--- got ---\n%s\n--- want ---\n%s", stdout.String(), agentsGoldenText)
	}
	if stderr.Len() != 0 {
		t.Errorf("unexpected stderr: %s", stderr.String())
	}
}

func TestDoctorAgentsJSONGolden(t *testing.T) {
	withFakeAgents(t, func(context.Context) []discovery.Agent { return agentsGolden })

	var stdout, stderr bytes.Buffer
	if got := run([]string{"doctor", "--agents", "--json"}, &stdout, &stderr); got != 0 {
		t.Fatalf("run(doctor --agents --json) = %d, want 0 (stderr: %s)", got, stderr.String())
	}

	var keys map[string]json.RawMessage
	if err := json.Unmarshal(stdout.Bytes(), &keys); err != nil {
		t.Fatalf("unmarshal: %v\noutput: %s", err, stdout.String())
	}
	if len(keys) != 1 {
		t.Fatalf("document keys = %v, want exactly one: agents", sortedKeys(keys))
	}
	if _, ok := keys["agents"]; !ok {
		t.Fatalf("document keys = %v, want agents", sortedKeys(keys))
	}

	var got agentsReport
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal agents: %v\noutput: %s", err, stdout.String())
	}
	want := agentsReport{Agents: make([]agentRecord, 0, len(agentsGolden))}
	for _, a := range agentsGolden {
		want.Agents = append(want.Agents, agentRecordOf(a))
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("json report\ngot  %+v\nwant %+v", got, want)
	}
	for _, tag := range []string{
		`"id"`, `"harness"`, `"harness_version"`, `"adapter"`, `"state"`,
		`"sign_in"`, `"sign_in_hint"`, `"install_hint"`, `"protocol_version"`,
		`"agent_info"`, `"detail"`,
	} {
		if !strings.Contains(stdout.String(), tag) {
			t.Errorf("snake_case field %s missing from output:\n%s", tag, stdout.String())
		}
	}
}

// TestDoctorAgentsExitsZeroForEveryState is the reporting contract: the lane
// judges nothing, so even an empty catalog exits 0.
func TestDoctorAgentsExitsZeroForEveryState(t *testing.T) {
	cases := []struct {
		name   string
		agents []discovery.Agent
	}{
		{"empty catalog", nil},
		{"nothing installed", []discovery.Agent{{ID: "claude", State: discovery.NotInstalled, SignIn: discovery.NotSignedIn}}},
		{"adapter failed", []discovery.Agent{{ID: "codex", State: discovery.ACPFailed, SignIn: discovery.SignInUnknown}}},
		{"handshake timed out", []discovery.Agent{{ID: "pi", State: discovery.ACPUnknown, SignIn: discovery.SignInUnknown}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withFakeAgents(t, func(context.Context) []discovery.Agent { return tc.agents })
			for _, args := range [][]string{{"doctor", "--agents"}, {"doctor", "--agents", "--json"}} {
				var stdout, stderr bytes.Buffer
				if got := run(args, &stdout, &stderr); got != 0 {
					t.Errorf("run(%s) = %d, want 0 (stdout %q stderr %q)", strings.Join(args, " "), got, stdout.String(), stderr.String())
				}
			}
		})
	}
}

// TestDoctorAgentsMissingAdapterHintOnlyWhenMissing: a found adapter must not
// print an install hint, and a signed-in agent must not print a sign-in hint.
func TestDoctorAgentsMissingAdapterHintOnlyWhenMissing(t *testing.T) {
	withFakeAgents(t, func(context.Context) []discovery.Agent { return agentsGolden })
	var stdout, stderr bytes.Buffer
	if got := run([]string{"doctor", "--agents"}, &stdout, &stderr); got != 0 {
		t.Fatalf("run(doctor --agents) = %d, want 0 (stderr: %s)", got, stderr.String())
	}
	for _, want := range []string{
		"claude  acp_ok",
		"    install: npm i -g @zed-industries/codex-acp",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("missing line %q in:\n%s", want, stdout.String())
		}
	}
	for _, notWant := range []string{
		"install: npm i -g @agentclientprotocol/claude-agent-acp",
		"sign in: claude auth login",
		"sign in: pi auth login <provider>",
	} {
		if strings.Contains(stdout.String(), notWant) {
			t.Errorf("unexpected hint %q in:\n%s", notWant, stdout.String())
		}
	}
}

func TestDoctorAgentsRefusesOtherLanes(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"with pipelines", []string{"doctor", "--agents", "--pipelines"}, "--pipelines"},
		{"with acp", []string{"doctor", "--agents", "--acp", "claude"}, "--acp"},
		{"with acp-cmd", []string{"doctor", "--agents", "--acp", "claude", "--acp-cmd", "npx"}, "--acp-cmd"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			withFakeAgents(t, func(context.Context) []discovery.Agent {
				called = true
				return nil
			})
			var stdout, stderr bytes.Buffer
			if got := run(tc.args, &stdout, &stderr); got != 2 {
				t.Fatalf("run(%s) = %d, want 2", strings.Join(tc.args, " "), got)
			}
			if called {
				t.Error("discovery ran despite the refused combination")
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want empty", stdout.String())
			}
			msg := stderr.String()
			if !strings.Contains(msg, "--agents cannot be combined with") || !strings.Contains(msg, tc.want) {
				t.Errorf("refusal message = %q, want it to name --agents, the refusal and %s", msg, tc.want)
			}
		})
	}
}

// TestDoctorAgentsInUsageText keeps the lane discoverable from --help and
// records that it is the lane that makes no model call.
func TestDoctorAgentsInUsageText(t *testing.T) {
	var stdout, stderr bytes.Buffer
	run([]string{"doctor", "--help"}, &stdout, &stderr)
	text := stdout.String() + stderr.String()
	if !strings.Contains(text, "-agents") {
		t.Fatalf("doctor usage does not mention --agents:\n%s", text)
	}
	if !strings.Contains(text, "no model call") {
		t.Errorf("doctor usage does not say --agents makes no model call:\n%s", text)
	}
}

func sortedKeys(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
