package main

// The --agents lane is the free half of L-D5 (docs/goals/local-first-and-visuals.md):
// it reports what internal/agent/discovery observed on disk — harness path and
// version, ACP adapter path and handshake state, sign-in state — and never
// makes a model call. `doctor --acp` spends two real paid turns per agent to
// prove a session works; this lane says what is installed before anyone pays
// for that. Because it reports rather than judges, its exit code is 0 for
// every verdict discovery can truthfully return.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/dbirks/communication/internal/agent/discovery"
)

// agentHintIndent is the indent of the follow-up hint lines under an agent row.
const agentHintIndent = "    "

// agentsDiscover is the discovery seam for the --agents lane. It is a package
// var so tests inject a fixed catalog instead of probing the developer's
// machine. It takes only the caller's context: the lane runs discovery with
// default Options, so no flag here can widen the probe's environment.
var agentsDiscover = func(ctx context.Context) []discovery.Agent {
	return discovery.Discover(ctx, discovery.Options{})
}

// agentsReport is the --json document for this lane: {"agents":[...]} and
// nothing else, so the lane's JSON is never confused with the base check
// report. The snake_case tags live here, not in the discovery package, which
// publishes a plain Go struct.
type agentsReport struct {
	Agents []agentRecord `json:"agents"`
}

// agentRecord mirrors discovery.Agent with a JSON shape of its own.
type agentRecord struct {
	ID              string `json:"id"`
	Harness         string `json:"harness"`
	HarnessVersion  string `json:"harness_version"`
	Adapter         string `json:"adapter"`
	State           string `json:"state"`
	SignIn          string `json:"sign_in"`
	SignInHint      string `json:"sign_in_hint"`
	InstallHint     string `json:"install_hint"`
	ProtocolVersion int    `json:"protocol_version"`
	AgentInfo       string `json:"agent_info"`
	Detail          string `json:"detail"`
}

func agentRecordOf(a discovery.Agent) agentRecord {
	return agentRecord{
		ID:              a.ID,
		Harness:         a.Harness,
		HarnessVersion:  a.HarnessVersion,
		Adapter:         a.Adapter,
		State:           string(a.State),
		SignIn:          string(a.SignIn),
		SignInHint:      a.SignInHint,
		InstallHint:     a.InstallHint,
		ProtocolVersion: a.ProtocolVersion,
		AgentInfo:       a.AgentInfo,
		Detail:          a.Detail,
	}
}

// runDoctorAgents is the whole lane: discover with defaults, print, exit 0.
// A panic from discovery is deliberately not recovered — a crashing probe is
// a bug in the probe, and doctor must not report it as "no agents installed".
func runDoctorAgents(ctx context.Context, jsonOutput bool, stdout, stderr io.Writer) int {
	agents := agentsDiscover(ctx)

	if jsonOutput {
		rep := agentsReport{Agents: make([]agentRecord, 0, len(agents))}
		for _, a := range agents {
			rep.Agents = append(rep.Agents, agentRecordOf(a))
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			fmt.Fprintf(stderr, "doctor: %v\n", err)
			return 2
		}
		return 0
	}

	for _, a := range agents {
		fmt.Fprintln(stdout, formatAgentLine(a))
		if a.Adapter == "" && a.InstallHint != "" {
			fmt.Fprintf(stdout, "%sinstall: %s\n", agentHintIndent, a.InstallHint)
		}
		if a.SignIn == discovery.NotSignedIn && a.SignInHint != "" {
			fmt.Fprintf(stdout, "%ssign in: %s\n", agentHintIndent, a.SignInHint)
		}
	}
	return 0
}

// formatAgentLine renders one discovery.Agent as the single text row the lane
// promises:
//
//	<id>  <state>  sign-in: <signin>  <harness path> <version>  adapter: <path|"not installed">
//
// A missing harness prints as "-", which is not a claim that the CLI does not
// exist anywhere — only that discovery did not find it (ACPUnknown/Found rows
// keep that distinction honest).
func formatAgentLine(a discovery.Agent) string {
	harness := strings.TrimSpace(a.Harness + " " + a.HarnessVersion)
	if harness == "" {
		harness = "-"
	}
	adapter := a.Adapter
	if adapter == "" {
		adapter = "not installed"
	}
	return strings.Join([]string{
		a.ID,
		string(a.State),
		"sign-in: " + string(a.SignIn),
		harness,
		"adapter: " + adapter,
	}, "  ")
}

// agentsLaneRefused reports the mutual-exclusion rule: --agents replaces the
// check-report lanes rather than adding rows to them, so combining it with an
// ACP or pipeline lane would mix a paid, judged report with a free, uninjudged
// one. bad is true when the caller must exit 2.
func agentsLaneRefused(agents, pipelines bool, acpIDs stringListFlag, acpCmd string, stderr io.Writer) bool {
	if !agents {
		return false
	}
	var combined []string
	if pipelines {
		combined = append(combined, "--pipelines")
	}
	if len(acpIDs) > 0 {
		combined = append(combined, "--acp")
	}
	if acpCmd != "" {
		combined = append(combined, "--acp-cmd")
	}
	if len(combined) == 0 {
		return false
	}
	fmt.Fprintf(stderr, "doctor: --agents cannot be combined with %s (--agents makes no model call; --acp does)\n",
		strings.Join(combined, " and "))
	return true
}
