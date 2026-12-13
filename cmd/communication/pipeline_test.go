package main

// Tests for `communication pipeline try` (F-D1). They exercise the command
// through runPipeline — the same entry point main's `case "pipeline":` reaches —
// so flag parsing, the exit-code split and the printed trace are all pinned
// together. The workflow under trial is the shipped plan-with-approval sample:
// the command's promise is that an author can try a document they can publish, so
// the fixture is that document and not a copy of it.

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dbirks/communication/internal/pipelines/trial"
)

const (
	pipelineSamplePath = "../../docs/samples/home/plan-with-approval.yaml"
	pipelineInputsJSON = `{"goal":"trial the sample","repository":"app"}`
)

// pipelineSampleArgs scripts the sample's two worker nodes with envelopes their
// declared outputs schemas accept (survey needs exit_code + stdout_preview, plan
// needs a non-empty text).
var pipelineSampleArgs = []string{
	"--stub", `survey={"exit_code":0,"stdout_preview":"trial survey"}`,
	"--stub", `plan={"text":"1. Do the thing."}`,
}

func tryPipeline(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	code = runPipeline(args, &out, &errBuf)
	return code, out.String(), errBuf.String()
}

// TestPipelineDispatchesFromMain pins main.go's two lines: the mode routes, and
// its usage line is in the top-level help.
func TestPipelineDispatchesFromMain(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := run([]string{"pipeline"}, &out, &errBuf); code != 2 {
		t.Fatalf("run(pipeline) = %d, want 2 (usage, no subcommand)", code)
	}
	if !strings.Contains(errBuf.String(), "Usage: communication pipeline") {
		t.Fatalf("stderr = %q, want the pipeline usage", errBuf.String())
	}
	if !strings.Contains(usage, "pipeline") {
		t.Fatal("the top-level usage does not list the pipeline mode")
	}
}

func TestPipelineUsage(t *testing.T) {
	t.Run("no subcommand", func(t *testing.T) {
		code, stdout, stderr := tryPipeline(t)
		if code != 2 {
			t.Fatalf("code = %d, want 2", code)
		}
		if stdout != "" {
			t.Fatalf("stdout = %q, want nothing on stderr-only usage", stdout)
		}
		if !strings.Contains(stderr, "Usage: communication pipeline <command>") ||
			!strings.Contains(stderr, "try <workflow.yaml>") {
			t.Fatalf("stderr = %q, want the usage naming try", stderr)
		}
	})
	t.Run("help", func(t *testing.T) {
		for _, arg := range []string{"help", "-h", "--help"} {
			code, stdout, stderr := tryPipeline(t, arg)
			if code != 0 {
				t.Fatalf("%s: code = %d, want 0 (stderr %q)", arg, code, stderr)
			}
			if !strings.Contains(stdout, "Usage: communication pipeline <command>") {
				t.Fatalf("%s: stdout = %q", arg, stdout)
			}
		}
	})
	t.Run("unknown subcommand", func(t *testing.T) {
		code, _, stderr := tryPipeline(t, "frobnicate", pipelineSamplePath)
		if code != 2 {
			t.Fatalf("code = %d, want 2", code)
		}
		if !strings.Contains(stderr, `unknown command "frobnicate"`) {
			t.Fatalf("stderr = %q, want the unknown command named", stderr)
		}
	})
	t.Run("try --help", func(t *testing.T) {
		code, stdout, _ := tryPipeline(t, "try", "--help")
		if code != 0 {
			t.Fatalf("code = %d, want 0", code)
		}
		for _, want := range []string{"-inputs", "-stub", "-fail", "-approve", "-reject", "-max-rounds", "-json", "Nothing runs for real"} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("--help output misses %q:\n%s", want, stdout)
			}
		}
	})
}

// TestPipelineTryApproveGolden pins the whole text report for the approved arm:
// the TRIAL banner first, one line per step in trace order, then the run's status
// and its result bindings.
func TestPipelineTryApproveGolden(t *testing.T) {
	code, stdout, stderr := tryPipeline(t, "try", pipelineSamplePath,
		"--inputs", pipelineInputsJSON, pipelineSampleArgs[0], pipelineSampleArgs[1],
		pipelineSampleArgs[2], pipelineSampleArgs[3], "--approve")
	if code != 0 {
		t.Fatalf("code = %d, want 0 (stderr %q)", code, stderr)
	}
	const want = `TRIAL — nothing ran for real: worker steps are stubbed, no repository, model or agent was used.
1  +0s  claimed    survey[/survey]  process.exec  attempt 1, worker trial-worker
2  +0s  succeeded  survey[/survey]  process.exec  outputs {exit_code, stdout_preview}
3  +0s  claimed    plan[/plan]  model.chat  attempt 1, worker trial-worker
4  +0s  succeeded  plan[/plan]  model.chat  outputs {text}
5  +0s  approval   approve[/approve]  human.approval  requested (pipeline_gate): approved
6  +0s  succeeded  approve[/approve]  human.approval  comments_present=false decision=approved
7  +0s  claimed    publish_plan[/publish_plan]  artifact.publish  attempt 1, worker trial-worker
8  +0s  succeeded  publish_plan[/publish_plan]  artifact.publish  outputs {}
9  +0s  run        -  -  completed
status: completed
outputs:
  {
    "plan": "1. Do the thing."
  }
`
	if stdout != want {
		t.Fatalf("stdout =\n%s\nwant\n%s", stdout, want)
	}
}

// TestPipelineTryRejectGolden is the sample fix read off the CLI: the rejected arm
// skips publish_plan and says why, and the run still completes — the trial's whole
// point is showing an author the arm their gate actually takes.
func TestPipelineTryRejectGolden(t *testing.T) {
	code, stdout, stderr := tryPipeline(t, "try", pipelineSamplePath,
		"--inputs", pipelineInputsJSON, pipelineSampleArgs[0], pipelineSampleArgs[1],
		pipelineSampleArgs[2], pipelineSampleArgs[3], "--reject")
	if code != 0 {
		t.Fatalf("code = %d, want 0 (stderr %q)", code, stderr)
	}
	if !strings.HasPrefix(stdout, pipelineTrialBanner+"\n") {
		t.Fatalf("first line is not the TRIAL banner:\n%s", stdout)
	}
	const want = `TRIAL — nothing ran for real: worker steps are stubbed, no repository, model or agent was used.
1  +0s  claimed    survey[/survey]  process.exec  attempt 1, worker trial-worker
2  +0s  succeeded  survey[/survey]  process.exec  outputs {exit_code, stdout_preview}
3  +0s  claimed    plan[/plan]  model.chat  attempt 1, worker trial-worker
4  +0s  succeeded  plan[/plan]  model.chat  outputs {text}
5  +0s  approval   approve[/approve]  human.approval  requested (pipeline_gate): rejected
6  +0s  succeeded  approve[/approve]  human.approval  comments_present=false decision=rejected
7  +0s  skipped    publish_plan[/publish_plan]  artifact.publish  condition_default
8  +0s  run        -  -  completed
status: completed
outputs:
  {
    "plan": "1. Do the thing."
  }
`
	if stdout != want {
		t.Fatalf("stdout =\n%s\nwant\n%s", stdout, want)
	}
}

func TestPipelineTryJSON(t *testing.T) {
	code, stdout, stderr := tryPipeline(t, "try", pipelineSamplePath,
		"--inputs", pipelineInputsJSON, pipelineSampleArgs[0], pipelineSampleArgs[1],
		pipelineSampleArgs[2], pipelineSampleArgs[3], "--approve", "--json")
	if code != 0 {
		t.Fatalf("code = %d, want 0 (stderr %q)", code, stderr)
	}
	if strings.Contains(stdout, pipelineTrialBanner) {
		t.Fatalf("--json must not print the text banner: %q", stdout)
	}
	var res trial.Result
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("--json is not the Result as JSON: %v\n%s", err, stdout)
	}
	if res.Label != trial.Label {
		t.Fatalf("label = %q, want %q (the JSON carries the label too)", res.Label, trial.Label)
	}
	if res.Status != "completed" {
		t.Fatalf("status = %q, want completed", res.Status)
	}
	if got, _ := res.Outputs["plan"].(string); got != "1. Do the thing." {
		t.Fatalf("outputs = %#v", res.Outputs)
	}
	if len(res.Steps) == 0 || res.Steps[0].Seq != 1 || res.Steps[0].NodeID != "survey" {
		t.Fatalf("steps = %#v", res.Steps)
	}
}

// TestPipelineTryBadYAMLExits2: a document the publish path refuses is refused
// before anything runs, on stderr, with the stage and its diagnostics.
func TestPipelineTryBadYAMLExits2(t *testing.T) {
	path := filepath.Join(t.TempDir(), "broken.yaml")
	if err := os.WriteFile(path, []byte("apiVersion: communication.dev/v1alpha1\nkind: Pipeline\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := tryPipeline(t, "try", path)
	if code != 2 {
		t.Fatalf("code = %d, want 2 (stdout %q stderr %q)", code, stdout, stderr)
	}
	if !strings.HasPrefix(stderr, "pipeline try: trial: ") {
		t.Fatalf("stderr = %q, want the trial's load refusal", stderr)
	}
	if stdout != "" {
		t.Fatalf("stdout = %q, want no trace from a run that never started", stdout)
	}
}

func TestPipelineTryMissingFileExits2(t *testing.T) {
	code, _, stderr := tryPipeline(t, "try", "testdata/nope.yaml")
	if code != 2 {
		t.Fatalf("code = %d, want 2", code)
	}
	if !strings.Contains(stderr, "nope.yaml") {
		t.Fatalf("stderr = %q, want the unreadable path named", stderr)
	}
}

// TestPipelineTryUnknownStubExits1 is the scripted typo the trial refuses: the
// trace so far is printed (there is none), then the error, and the exit says the
// trial stopped rather than that the author's flags were unparseable.
func TestPipelineTryUnknownStubExits1(t *testing.T) {
	code, _, stderr := tryPipeline(t, "try", pipelineSamplePath,
		"--inputs", pipelineInputsJSON, "--stub", `srvrey={"exit_code":0}`)
	if code != 1 {
		t.Fatalf("code = %d, want 1", code)
	}
	if !strings.Contains(stderr, `unknown node id(s) in stubs: srvrey`) {
		t.Fatalf("stderr = %q, want the unknown stub id", stderr)
	}
}

func TestPipelineTryUnknownFailNodeExits1(t *testing.T) {
	code, _, stderr := tryPipeline(t, "try", pipelineSamplePath,
		"--fail", `nope=infra`)
	if code != 1 {
		t.Fatalf("code = %d, want 1", code)
	}
	if !strings.Contains(stderr, `unknown node id(s) in fail: nope`) {
		t.Fatalf("stderr = %q", stderr)
	}
}

// TestPipelineTryScriptedFailureExits0ButSaysFailed: the run failed and the trial
// worked. Exit 0, and the trace carries the node's failure with its class.
func TestPipelineTryScriptedFailureExits0ButSaysFailed(t *testing.T) {
	code, stdout, stderr := tryPipeline(t, "try", pipelineSamplePath,
		"--inputs", pipelineInputsJSON, "--stub", `survey={"exit_code":0,"stdout_preview":"x"}`,
		"--fail", `plan=agent_error`, "--approve")
	if code != 0 {
		t.Fatalf("code = %d, want 0 (stderr %q)", code, stderr)
	}
	if !strings.Contains(stdout, "failed     plan[/plan]") || !strings.Contains(stdout, "agent_error") {
		t.Fatalf("the scripted failure is not on the trace:\n%s", stdout)
	}
	if !strings.Contains(stdout, "status: failed") {
		t.Fatalf("the run's own status is missing:\n%s", stdout)
	}
}

func TestPipelineTryInputsFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "inputs.json")
	if err := os.WriteFile(path, []byte(pipelineInputsJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	code, fromFile, stderr := tryPipeline(t, "try", pipelineSamplePath,
		"--inputs", "@"+path, pipelineSampleArgs[0], pipelineSampleArgs[1],
		pipelineSampleArgs[2], pipelineSampleArgs[3], "--approve")
	if code != 0 {
		t.Fatalf("code = %d, want 0 (stderr %q)", code, stderr)
	}
	_, inline, _ := tryPipeline(t, "try", pipelineSamplePath,
		"--inputs", pipelineInputsJSON, pipelineSampleArgs[0], pipelineSampleArgs[1],
		pipelineSampleArgs[2], pipelineSampleArgs[3], "--approve")
	if fromFile != inline {
		t.Fatalf("--inputs @file differs from the inline JSON:\n%s\nwant\n%s", fromFile, inline)
	}
}

func TestPipelineTryStubFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "survey.json")
	if err := os.WriteFile(path, []byte(`{"exit_code":0,"stdout_preview":"trial survey"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := tryPipeline(t, "try", pipelineSamplePath,
		"--inputs", pipelineInputsJSON, "--stub", "survey="+"@"+path,
		pipelineSampleArgs[2], pipelineSampleArgs[3], "--approve")
	if code != 0 {
		t.Fatalf("code = %d, want 0 (stderr %q)", code, stderr)
	}
	// The trace prints an envelope's keys, never its values, so the file's own
	// shape is what shows: both keys arrived, and the run went on to complete.
	if !strings.Contains(stdout, "succeeded  survey[/survey]  process.exec  outputs {exit_code, stdout_preview}") {
		t.Fatalf("the @file stub never reached the trace:\n%s", stdout)
	}
	// The same flag with a file whose envelope the plan's outputs schema refuses
	// must fail the node — proof the bytes came from the file and not a default.
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte(`{"exit_code":0}`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = tryPipeline(t, "try", pipelineSamplePath,
		"--inputs", pipelineInputsJSON, "--stub", "survey=@"+bad,
		"--stub", `plan={"text":"1. Go."}`, "--approve")
	if code != 0 {
		t.Fatalf("code = %d, want 0 — a failed run is a trial that worked (stderr %q)", code, stderr)
	}
	if !strings.Contains(stdout, "invalid_output") || !strings.Contains(stdout, "status: failed") {
		t.Fatalf("the file's incomplete envelope was not refused as invalid_output:\n%s", stdout)
	}
}

// TestPipelineTryBadArgsExit2 covers the flag-layer refusals: they are the
// author's typo, not a trial that stopped, so they cost no run and exit 2.
func TestPipelineTryBadArgsExit2(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"no workflow", []string{"try"}, "exactly one workflow file is required"},
		{"two workflows", []string{"try", pipelineSamplePath, pipelineSamplePath}, "got 2"},
		{"approve and reject", []string{"try", pipelineSamplePath, "--approve", "--reject"}, "mutually exclusive"},
		{"inputs not an object", []string{"try", pipelineSamplePath, "--inputs", `[1,2]`}, "--inputs: not a JSON object"},
		{"inputs bad json", []string{"try", pipelineSamplePath, "--inputs", `{"goal":`}, "not a JSON object"},
		{"inputs missing file", []string{"try", pipelineSamplePath, "--inputs", "@nope/in.json"}, "nope/in.json"},
		{"stub without value", []string{"try", pipelineSamplePath, "--stub", `survey`}, "--stub: want node=value"},
		{"stub not an object", []string{"try", pipelineSamplePath, "--stub", `survey=[]`}, "--stub survey: not a JSON object"},
		{"fail without class", []string{"try", pipelineSamplePath, "--fail", `plan=`}, `node "plan" has no value`},
		{"unknown flag", []string{"try", pipelineSamplePath, "--bogus"}, "not defined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := tryPipeline(t, tc.args...)
			if code != 2 {
				t.Fatalf("code = %d, want 2 (stderr %q)", code, stderr)
			}
			if !strings.Contains(stderr, tc.want) {
				t.Fatalf("stderr = %q, want %q", stderr, tc.want)
			}
			if stdout != "" {
				t.Fatalf("stdout = %q, want nothing", stdout)
			}
		})
	}
}

// TestPipelineTryDeclinedGateExits1AndHints: no --approve/--reject means no
// decision — the trial does not answer a human gate on the author's behalf — so
// the run stops waiting and the remedy is printed with the error.
func TestPipelineTryDeclinedGateExits1AndHints(t *testing.T) {
	code, stdout, stderr := tryPipeline(t, "try", pipelineSamplePath,
		"--inputs", pipelineInputsJSON, pipelineSampleArgs[0], pipelineSampleArgs[1],
		pipelineSampleArgs[2], pipelineSampleArgs[3])
	if code != 1 {
		t.Fatalf("code = %d, want 1 (stderr %q)", code, stderr)
	}
	if !strings.Contains(stderr, "/approve") {
		t.Fatalf("stderr = %q, want the waiting node named", stderr)
	}
	if !strings.Contains(stderr, "hint: pass --approve or --reject") {
		t.Fatalf("stderr = %q, want the remedy", stderr)
	}
	// The trace so far is still printed: the steps that did run are the useful
	// part of a stopped trial.
	if !strings.Contains(stdout, "succeeded  plan[/plan]") {
		t.Fatalf("trace before the error is missing:\n%s", stdout)
	}
	if strings.Contains(stdout, "succeeded  publish_plan") {
		t.Fatalf("a node that never ran was traced as published:\n%s", stdout)
	}
	if !strings.Contains(stdout, "status: waiting_human") {
		t.Fatalf("a trial stopped at a gate did not print the status it stopped at:\n%s", stdout)
	}
}

// TestPipelineTryMaxRounds exits 1 with the budget named, and prints the partial
// trace: a trial that ran out of rounds is a stop, not a completion.
func TestPipelineTryMaxRounds(t *testing.T) {
	code, stdout, stderr := tryPipeline(t, "try", pipelineSamplePath,
		"--inputs", pipelineInputsJSON, pipelineSampleArgs[0], pipelineSampleArgs[1],
		pipelineSampleArgs[2], pipelineSampleArgs[3], "--approve", "--max-rounds", "2")
	if code != 1 {
		t.Fatalf("code = %d, want 1 (stderr %q)", code, stderr)
	}
	if !strings.Contains(stderr, "MaxRounds") {
		t.Fatalf("stderr = %q, want the budget named", stderr)
	}
	if !strings.Contains(stdout, pipelineTrialBanner) {
		t.Fatalf("no trace printed before the error:\n%s", stdout)
	}
}

// TestPipelineTryFlagsAfterAndBeforeFile pins the scanner: the flag package stops
// at the first positional, and `try <file> --inputs …` is the spelling the help
// and the docs use.
func TestPipelineTryFlagsAfterAndBeforeFile(t *testing.T) {
	stubs := []string{"--inputs", pipelineInputsJSON,
		"--stub", `survey={"exit_code":0,"stdout_preview":"x"}`,
		"--stub", `plan={"text":"1. Go."}`, "--reject"}
	after := append([]string{"try", pipelineSamplePath}, stubs...)
	before := append([]string{"try"}, append(stubs, pipelineSamplePath)...)
	codeA, outA, errA := tryPipeline(t, after...)
	codeB, outB, errB := tryPipeline(t, before...)
	if codeA != 0 || codeB != 0 {
		t.Fatalf("codes = %d/%d, want 0/0 (stderr %q / %q)", codeA, codeB, errA, errB)
	}
	if outA != outB {
		t.Fatalf("operand order changed the report:\n%s\n---\n%s", outA, outB)
	}
	// A JSON stub value must never be read as the workflow operand, and a value
	// after `--` must never be read as a flag.
	if !strings.Contains(outA, "succeeded  plan[/plan]") {
		t.Fatalf("stub value lost:\n%s", outA)
	}
	// A `--` ends flag parsing, so what follows are operands: the workflow plus the
	// two tokens that look like a flag and its value. Three operands is exit 2, and
	// the point is that none of them was silently read as a flag.
	code, _, stderr := tryPipeline(t, "try", "--", pipelineSamplePath, "--inputs", pipelineInputsJSON)
	if code != 2 || !strings.Contains(stderr, "got 3") {
		t.Fatalf("code = %d, want 2 with three operands (stderr %q)", code, stderr)
	}
}

// TestPipelineTryNoInputsStillTrials: a workflow whose nodes read no input needs
// no --inputs at all (the trial runs with an empty input set), and a run with no
// result bindings prints no `outputs:` section rather than an empty one. The plan
// is authored here because no shipped sample is that small.
func TestPipelineTryNoInputsStillTrials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "no-inputs.yaml")
	src := `apiVersion: communication.dev/v1alpha1
kind: Pipeline
metadata:
  name: trial-no-inputs
spec:
  inputs:
    type: object
    properties:
      goal:
        type: string
  nodes:
    - id: a
      kind: process.exec
      config:
        executable: echo
`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := tryPipeline(t, "try", path)
	if code != 0 {
		t.Fatalf("code = %d, want 0 (stderr %q)", code, stderr)
	}
	if !strings.Contains(stdout, "status: completed") {
		t.Fatalf("report =\n%s", stdout)
	}
	if strings.Contains(stdout, "outputs:") {
		t.Fatalf("a run with no result bindings printed an outputs section:\n%s", stdout)
	}
}
