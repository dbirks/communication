package trial_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dbirks/communication/internal/pipelines/compiler"
	"github.com/dbirks/communication/internal/pipelines/trial"
)

const (
	testdata   = "../../../internal/pipelines/runtime/testdata/"
	samples    = "../../../docs/samples/home/"
	sampleGate = samples + "plan-with-approval.yaml"
)

func loadFile(t *testing.T, path string) *compiler.Plan {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := trial.Load(b)
	if err != nil {
		t.Fatalf("load %s: %v", path, err)
	}
	return plan
}

// TestSamplesLoad compiles every home-cluster sample through the same chain a
// publish runs. A sample that refuses to compile is reported with the stage
// and its diagnostics; the samples themselves are read-only here.
func TestSamplesLoad(t *testing.T) {
	paths, err := filepath.Glob(samples + "*.yaml")
	if err != nil || len(paths) == 0 {
		t.Fatalf("no samples in %s (glob err %v)", samples, err)
	}
	for _, p := range paths {
		t.Run(filepath.Base(p), func(t *testing.T) {
			loadFile(t, p)
		})
	}
}

func gateInputs() map[string]any {
	return map[string]any{"goal": "trial the sample", "repository": "app"}
}

// gateStubs satisfies each worker node's declared outputs schema: survey needs
// exit_code + stdout_preview, plan needs text. publish_plan declares none.
func gateStubs() map[string]map[string]any {
	return map[string]map[string]any{
		"survey": {"exit_code": 0, "stdout_preview": "trial survey output"},
		"plan":   {"text": "1. Do the thing.\n2. Check it."},
	}
}

func answerWith(decision string) func(string) string {
	return func(string) string { return decision }
}

func stepWith(res *trial.Result, nodeID, event string) bool {
	return len(stepsFor(res, nodeID, event)) > 0
}

// stepsFor returns every step of nodeID carrying event, so a test can count
// them (a transition must be recorded exactly once).
func stepsFor(res *trial.Result, nodeID, event string) []trial.Step {
	var out []trial.Step
	if res == nil {
		return nil
	}
	for _, s := range res.Steps {
		if s.NodeID == nodeID && s.Event == event {
			out = append(out, s)
		}
	}
	return out
}

// stepDetail joins the details of a node's steps carrying one event, for
// substring assertions that name the step they read.
func stepDetail(res *trial.Result, nodeID, event string) string {
	var parts []string
	for _, s := range stepsFor(res, nodeID, event) {
		parts = append(parts, s.Detail)
	}
	return strings.Join(parts, " | ")
}

// TestApprovalApproveEndsCompleted runs the sample gate pipeline with every
// worker node stubbed and the approval answered "approve": the graph must
// reach completed, the trace must show the approval, and the run's own result
// bindings must come back off the journal.
func TestApprovalApproveEndsCompleted(t *testing.T) {
	res, err := trial.Run(context.Background(), loadFile(t, sampleGate), trial.Options{
		Inputs:  gateInputs(),
		Stubs:   gateStubs(),
		Approve: answerWith("approve"),
	})
	if err != nil {
		t.Fatalf("run: %v%s", err, trace(res))
	}
	if res.Label != trial.Label {
		t.Fatalf("label = %q, want %q", res.Label, trial.Label)
	}
	if res.Status != "completed" {
		t.Fatalf("status = %q, want completed%s", res.Status, trace(res))
	}
	if !stepWith(res, "approve", trial.EventApproval) {
		t.Fatalf("no approval step%s", trace(res))
	}
	for _, id := range []string{"survey", "plan", "publish_plan"} {
		if !stepWith(res, id, trial.EventSucceeded) {
			t.Fatalf("stubbed node %q never succeeded%s", id, trace(res))
		}
	}
	if got, _ := res.Outputs["plan"].(string); !strings.HasPrefix(got, "1. Do the thing") {
		t.Fatalf("run binding plan = %#v", res.Outputs["plan"])
	}
}

// TestNilApproveDefaultsToApprove: an absent policy must approve, so the gate
// pipeline still reaches its terminal with a recorded approval.
func TestNilApproveDefaultsToApprove(t *testing.T) {
	res, err := trial.Run(context.Background(), loadFile(t, sampleGate), trial.Options{
		Inputs: gateInputs(), Stubs: gateStubs(),
	})
	if err != nil {
		t.Fatalf("run: %v%s", err, trace(res))
	}
	if res.Status != "completed" {
		t.Fatalf("status = %q, want completed%s", res.Status, trace(res))
	}
	if got := decisionOf(res, "approve"); got != "approved" {
		t.Fatalf("gate decision = %q, want approved%s", got, trace(res))
	}
}

// TestApprovalRejectRecordsRejectionAndTheRunStillCompletes answers the sample
// gate "reject". The honest engine outcome (contract § 5.3, advancer.closeGate)
// is that a rejection is a BUSINESS outcome, not an execution failure: the gate
// row succeeds with decision 'rejected' and the run completes. What the run must
// NOT do is publish the rejected plan — plan-with-approval guards publish_plan
// with `when: nodes.approve.outputs.decision == 'approved'`, so the rejected arm
// skips it. (Before that guard the sample published whatever the reviewer had
// just refused; `communication pipeline try --reject` is what showed it.) The
// graph that DOES read the decision through a sibling branch is
// TestGateRejectionSkipsTheApprovedBranch.
func TestApprovalRejectRecordsRejectionAndTheRunStillCompletes(t *testing.T) {
	res, err := trial.Run(context.Background(), loadFile(t, sampleGate), trial.Options{
		Inputs:  gateInputs(),
		Stubs:   gateStubs(),
		Approve: answerWith("reject"),
	})
	if err != nil {
		t.Fatalf("run: %v%s", err, trace(res))
	}
	if got := decisionOf(res, "approve"); got != "rejected" {
		t.Fatalf("gate decision = %q, want rejected%s", got, trace(res))
	}
	if res.Status != "completed" {
		t.Fatalf("status = %q, want completed (a rejection is a business outcome)%s",
			res.Status, trace(res))
	}
	if approved(res) {
		t.Fatalf("a rejected gate reported an approved run%s", trace(res))
	}
	if stepWith(res, "publish_plan", trial.EventSucceeded) {
		t.Fatalf("publish_plan ran despite the rejection%s", trace(res))
	}
	if got := stepDetail(res, "publish_plan", trial.EventSkipped); got != "condition_default" {
		t.Fatalf("the guarded publish node did not report its skipped-by-false-guard reason (got %q)%s", got, trace(res))
	}
	if _, ok := res.Outputs["plan"]; !ok {
		t.Fatalf("the run's plan binding is the deliverable either way: %#v%s", res.Outputs, trace(res))
	}
}

// TestGateRejectionSkipsTheApprovedBranch uses a graph that DOES read the
// decision (runtime/testdata/gate_sibling.yaml: `after` runs only when
// approved), so a rejection leaves the approved-only branch unrun while the
// sibling keeps running: the gate holds no worker (ADR-0023 § 3). The run
// itself completes — the rejection is its business outcome, and the trace says
// which branch the decision closed.
func TestGateRejectionSkipsTheApprovedBranch(t *testing.T) {
	res, err := trial.Run(context.Background(), loadFile(t, testdata+"gate_sibling.yaml"), trial.Options{
		Inputs:  map[string]any{"goal": "gate me"},
		Approve: answerWith("reject"),
	})
	if err != nil {
		t.Fatalf("run: %v%s", err, trace(res))
	}
	if res.Status != "completed" {
		t.Fatalf("status = %q, want completed (a rejection is a business outcome, contract § 5.3)%s",
			res.Status, trace(res))
	}
	if got, _ := res.Outputs["gate_decision"].(string); got != "rejected" {
		t.Fatalf("gate_decision = %#v, want rejected%s", got, trace(res))
	}
	if !stepWith(res, "sibling", trial.EventSucceeded) {
		t.Fatalf("the sibling branch did not run%s", trace(res))
	}
	if !stepWith(res, "after", trial.EventSkipped) {
		t.Fatalf("the approved-only branch ran anyway%s", trace(res))
	}
}

// TestTraceShapeIsOrderedAndComplete checks the trace's own contract: sequence
// numbers run 1..N, every step names an event, a step for a real node names
// its kind, and the run's terminal status is the last line.
func TestTraceShapeIsOrderedAndComplete(t *testing.T) {
	res, err := trial.Run(context.Background(), loadFile(t, sampleGate), trial.Options{
		Inputs: gateInputs(), Stubs: gateStubs(), Approve: answerWith("approve"),
	})
	if err != nil {
		t.Fatalf("run: %v%s", err, trace(res))
	}
	for i, s := range res.Steps {
		if s.Seq != i+1 {
			t.Fatalf("step %d carries seq %d%s", i, s.Seq, trace(res))
		}
		if s.Event == "" {
			t.Fatalf("step %d names no event%s", i, trace(res))
		}
		if s.NodeID != "" && s.Kind == "" {
			t.Fatalf("step %d names node %q without its kind%s", i, s.NodeID, trace(res))
		}
		if s.At < 0 {
			t.Fatalf("step %d has a negative clock offset%s", i, trace(res))
		}
		if len(s.Detail) > 240 {
			t.Fatalf("step %d carries %d bytes of detail, over the trace's one-line budget: %q%s",
				s.Seq, len(s.Detail), s.Detail, trace(res))
		}
	}
	last := res.Steps[len(res.Steps)-1]
	if last.Event != trial.EventRun || last.Detail != res.Status {
		t.Fatalf("last step = %q %q, want run %q%s", last.Event, last.Detail, res.Status, trace(res))
	}
	t.Logf("trial trace:%s", trace(res))
}

// workerNodeClosedByTheEngineIsTraced drives a plan whose second worker node has
// a `when` that dereferences an output field its predecessor never produced.
// The advancer closes that row itself (an expression error is a predicate_error,
// never a false — ADR-0022 § 3), so no stub close, no lease, and — before the
// trace stopped filtering by execution location — no step at all: the run said
// failed and the trace could not say why. The plan is authored here (and through
// trial.Load, so it takes the same loader → schema → compiler chain a publish
// takes) rather than in a Go-assembled struct, which is the promise this package
// keeps about every plan it runs.
const predErrSrc = `
apiVersion: communication.dev/v1alpha1
kind: Pipeline
metadata:
  name: trial-predicate-error
spec:
  inputs:
    type: object
    required: [goal]
    properties:
      goal: {type: string, minLength: 1}
  nodes:
  - id: a
    kind: process.exec
    config:
      executable: echo
  - id: b
    kind: process.exec
    dependsOn: [a]
    when: nodes.a.outputs.missing_field == 'x'
    config:
      executable: echo
  resultBindings:
    g: ${{ inputs.goal }}
`

func TestWorkerNodeClosedByTheEngineIsTraced(t *testing.T) {
	plan, err := trial.Load([]byte(predErrSrc))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	res, err := trial.Run(context.Background(), plan, trial.Options{
		Inputs: map[string]any{"goal": "g"},
		Stubs:  map[string]map[string]any{"a": {"text": "hi"}},
	})
	if err != nil {
		t.Fatalf("run: %v%s", err, trace(res))
	}
	if res.Status != "failed" {
		t.Fatalf("status = %q, want failed%s", res.Status, trace(res))
	}
	if got := stepDetail(res, "b", trial.EventFailed); !strings.Contains(got, "predicate_error") {
		t.Fatalf("the worker row the advancer closed left no failed step naming its cause"+
			" (got %q)%s", got, trace(res))
	}
}

// TestAttemptClosesAreNotDoubleTraced guards the dedup that dropping the
// location filter relies on: runAttempt already reports the rows it closed, so
// a retried infra failure must show exactly its own claims and failures and
// nothing else. gate_sibling's sibling is authored with three attempts.
func TestAttemptClosesAreNotDoubleTraced(t *testing.T) {
	res, err := trial.Run(context.Background(), loadFile(t, testdata+"gate_sibling.yaml"), trial.Options{
		Inputs:  map[string]any{"goal": "gate me"},
		Approve: answerWith("approve"),
		Fail:    map[string]string{"sibling": "infra"},
	})
	if err != nil {
		t.Fatalf("run: %v%s", err, trace(res))
	}
	if got := len(stepsFor(res, "sibling", trial.EventClaimed)); got != 3 {
		t.Fatalf("sibling claimed steps = %d, want 3 (one per attempt, no duplicates)%s", got, trace(res))
	}
	if got := len(stepsFor(res, "sibling", trial.EventFailed)); got != 3 {
		t.Fatalf("sibling failed steps = %d, want 3%s", got, trace(res))
	}
	if stepWith(res, "sibling", trial.EventSucceeded) {
		t.Fatalf("a node that never succeeded reported one anyway%s", trace(res))
	}
	if got := len(stepsFor(res, "gate", trial.EventSucceeded)); got != 1 {
		t.Fatalf("gate succeeded steps = %d, want 1%s", got, trace(res))
	}
}

// TestConditionRoutesByInput drives the condition pipeline's two arms. The route
// is a control-plane evaluation of inputs.flags.keep, so the value that takes
// each branch is the run input — a stub cannot steer it, because condition is
// not worker work (testdata/condition.yaml routes on inputs, not on any node's
// stub output).
func TestConditionRoutesByInput(t *testing.T) {
	plan := loadFile(t, testdata+"condition.yaml")
	for _, tc := range []struct {
		name    string
		keep    any
		ran     string
		skipped string
	}{
		{"keep_true", true, "on", "off"},
		{"keep_false", false, "off", "on"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := trial.Run(context.Background(), plan, trial.Options{
				Inputs: map[string]any{"goal": "route me", "flags": map[string]any{"keep": tc.keep}},
			})
			if err != nil {
				t.Fatalf("run: %v%s", err, trace(res))
			}
			if res.Status != "completed" {
				t.Fatalf("status = %q%s", res.Status, trace(res))
			}
			if !stepWith(res, tc.ran, trial.EventSucceeded) {
				t.Fatalf("node %q never succeeded%s", tc.ran, trace(res))
			}
			if !stepWith(res, tc.skipped, trial.EventSkipped) {
				t.Fatalf("node %q never skipped%s", tc.skipped, trace(res))
			}
			if got, _ := res.Outputs["route"].(string); got != tc.ran {
				t.Fatalf("route binding = %#v, want %q", res.Outputs["route"], tc.ran)
			}
			// A control-plane route is worth printing: it is what the arm hinged on.
			if got := stepDetail(res, "pick", trial.EventSucceeded); !strings.Contains(got, "route="+tc.ran) {
				t.Fatalf("the routing node did not show its route (got %q)%s", got, trace(res))
			}
		})
	}
}

// TestFailureStubFailsTheRun fails a worker node with an ADR-0023 § 7 class
// and checks the trace says failed and the run says failed.
func TestFailureStubFailsTheRun(t *testing.T) {
	res, err := trial.Run(context.Background(), loadFile(t, testdata+"condition.yaml"), trial.Options{
		Inputs: map[string]any{"goal": "fail me", "flags": map[string]any{"keep": true}},
		Fail:   map[string]string{"on": "agent_error"},
	})
	if err != nil {
		t.Fatalf("run: %v%s", err, trace(res))
	}
	if res.Status != "failed" {
		t.Fatalf("status = %q, want failed%s", res.Status, trace(res))
	}
	if got := stepDetail(res, "on", trial.EventFailed); !strings.Contains(got, "agent_error") {
		t.Fatalf("the failed step does not name the scripted class (got %q)%s", got, trace(res))
	}
}

// TestStubRefusedByItsOwnSchemaFailsHonestly runs the gate sample with a survey
// stub that violates the outputs schema the plan declares (no stdout_preview).
// The boundary refuses the envelope as invalid_output; the trial must report the
// close the store wrote rather than the success it asked for — the guard that
// reads the attempt back after Complete.
func TestStubRefusedByItsOwnSchemaFailsHonestly(t *testing.T) {
	res, err := trial.Run(context.Background(), loadFile(t, sampleGate), trial.Options{
		Inputs: gateInputs(),
		Stubs: map[string]map[string]any{
			"survey": {"exit_code": 0},
			"plan":   {"text": "1. Do the thing."},
		},
		Approve: answerWith("approve"),
	})
	if err != nil {
		t.Fatalf("run: %v%s", err, trace(res))
	}
	if res.Status != "failed" {
		t.Fatalf("status = %q, want failed%s", res.Status, trace(res))
	}
	if got := stepDetail(res, "survey", trial.EventFailed); !strings.Contains(got, "invalid_output") {
		t.Fatalf("the refused stub did not report invalid_output (got %q)%s", got, trace(res))
	}
	if stepWith(res, "survey", trial.EventSucceeded) {
		t.Fatalf("an envelope the boundary refused was traced as a success%s", trace(res))
	}
}

// TestInvokeFailsHonestlyAsInfra: pipeline.invoke is control-plane work whose
// child runner the trial does not wire, so the advancer refuses it as infra
// (ADR-0023 § 10) and the trace must say so. fanout_single's for_each collects
// child failures and continues, so the run itself settles; what this pins is
// that the trial shows the honest infra refusal instead of hiding it.
func TestInvokeFailsHonestlyAsInfra(t *testing.T) {
	res, err := trial.Run(context.Background(), loadFile(t, testdata+"fanout_single.yaml"), trial.Options{
		Inputs: map[string]any{"goal": "fan out"},
		Stubs:  map[string]map[string]any{"seed": {"worklist": []any{map[string]any{"number": 1}}}},
	})
	if err != nil {
		t.Fatalf("run: %v%s", err, trace(res))
	}
	if !stepWith(res, "invoke", trial.EventFailed) {
		t.Fatalf("the un-wired invoke left no failed step%s", trace(res))
	}
	for _, s := range res.Steps {
		if s.NodeID == "invoke" && s.Event == trial.EventFailed {
			if !strings.Contains(s.Detail, "infra") || !strings.Contains(s.Detail, "no child runner is wired") {
				t.Fatalf("invoke failure step does not name the honest infra refusal: %q", s.Detail)
			}
		}
	}
	switch res.Status {
	case "completed", "failed", "cancelled", "interrupted":
	default:
		t.Fatalf("status = %q, want a terminal run%s", res.Status, trace(res))
	}
}

// TestNestedOutputsAreNotPrintedOnTheTrace keeps one step line a diagnosis. A
// for_each's `children` output carries every child's outputs map — 40 items is
// ~5 kB of produced text — and a trial's promise is that no step prints a whole
// envelope, both so the trace stays readable and because produced text is not
// routing data (the control plane holds no secrets, ADR-0022 § Security/privacy,
// but a node's output is another node's words).
func TestNestedOutputsAreNotPrintedOnTheTrace(t *testing.T) {
	work := make([]any, 40)
	for i := range work {
		work[i] = map[string]any{"number": i}
	}
	res, err := trial.Run(context.Background(), loadFile(t, testdata+"fanout_collect.yaml"), trial.Options{
		Inputs: map[string]any{"goal": "fan out"},
		Stubs:  map[string]map[string]any{"seed": {"worklist": work}},
	})
	if err != nil {
		t.Fatalf("run: %v%s", err, trace(res))
	}
	details := stepsFor(res, "fan_out", trial.EventSucceeded)
	if len(details) != 1 {
		t.Fatalf("fan_out succeeded steps = %d, want 1%s", len(details), trace(res))
	}
	got := details[0].Detail
	if len(got) > 240 {
		t.Fatalf("one step carried %d bytes of envelope: %q", len(got), got)
	}
	for _, banned := range []string{"map[", "outcome:", "artifact_refs", "issue-implementation"} {
		if strings.Contains(got, banned) {
			t.Fatalf("the nested-output preview leaked child content %q into %q", banned, got)
		}
	}
	if !strings.Contains(got, "children=<40 items>") {
		t.Fatalf("the fan-out summary did not say how many children it holds: %q", got)
	}
}

// TestDeclinedGateNamesWhatWaits: a caller that refuses to answer a gate stops
// the trial, and the error names the node the run is waiting on rather than
// reporting a clean end. Status carries the non-terminal status the run stopped
// at, which is why the error is the thing a caller reads.
func TestDeclinedGateNamesWhatWaits(t *testing.T) {
	res, err := trial.Run(context.Background(), loadFile(t, sampleGate), trial.Options{
		Inputs:  gateInputs(),
		Stubs:   gateStubs(),
		Approve: answerWith(""),
	})
	if err == nil {
		t.Fatalf("want a stuck-run error, got status %q%s", res.Status, trace(res))
	}
	if !strings.Contains(err.Error(), "/approve") {
		t.Fatalf("error does not name the waiting node: %v", err)
	}
	if res.Status != "waiting_human" {
		t.Fatalf("status = %q, want the non-terminal status the trial stopped at%s", res.Status, trace(res))
	}
	// The node that truly never ran must still say so: the attempts-aware
	// wording is for rows that have attempts, not a replacement for this one.
	if got := stepDetail(res, "publish_plan", trial.EventSkipped); !strings.HasPrefix(got, "never ran: ") {
		t.Fatalf("an unattempted node was not reported as never-ran (got %q)%s", got, trace(res))
	}
}

// TestDeclinedGateIsReportedOnce: declining the same pending row twice is the
// stop, so the trace says "no decision" once, not once per round.
func TestDeclinedGateIsReportedOnce(t *testing.T) {
	res, err := trial.Run(context.Background(), loadFile(t, sampleGate), trial.Options{
		Inputs:  gateInputs(),
		Stubs:   gateStubs(),
		Approve: answerWith("maybe"),
	})
	if err == nil {
		t.Fatalf("want a stuck-run error, got status %q%s", res.Status, trace(res))
	}
	held := []trial.Step{}
	for _, s := range stepsFor(res, "approve", trial.EventApproval) {
		if strings.Contains(s.Detail, "no decision") {
			held = append(held, s)
		}
	}
	if len(held) != 1 {
		t.Fatalf("declined gate emitted %d 'no decision' steps, want 1%s", len(held), trace(res))
	}
}

// TestSkipNamesTheAttemptOfANodeThatRan: a retriably-failed node left `ready`
// when the trial stopped is not a node that never ran — the trace already shows
// its claim and its failure, and contradicting them reads like a bug in the
// trial. gate_sibling's sibling carries an authored retry block, so with an
// infra stub and a 3-round budget the run is still moving when the trial stops.
func TestSkipNamesTheAttemptOfANodeThatRan(t *testing.T) {
	res, err := trial.Run(context.Background(), loadFile(t, testdata+"gate_sibling.yaml"), trial.Options{
		Inputs:    map[string]any{"goal": "gate me"},
		Approve:   answerWith("reject"),
		Fail:      map[string]string{"sibling": "infra"},
		MaxRounds: 3,
	})
	if err == nil {
		t.Fatalf("want a budget or stuck-run error, got status %q%s", res.Status, trace(res))
	}
	skip := stepDetail(res, "sibling", trial.EventSkipped)
	if !strings.Contains(skip, "left ") || !strings.Contains(skip, " after attempt ") {
		t.Fatalf("a node with attempts was swept as never-ran (got %q)%s", skip, trace(res))
	}
	if strings.Contains(skip, "never ran") {
		t.Fatalf("skip detail contradicts the attempted row (got %q)%s", skip, trace(res))
	}
}

// TestRunCompletedOnTheLastAllowedRoundIsNotStuck: the round budget guards a run
// that cannot move. A graph that reached its terminal inside the last allowed
// round finished; reporting the budget error beside Status:"completed" says the
// opposite of what the trace shows.
func TestRunCompletedOnTheLastAllowedRoundIsNotStuck(t *testing.T) {
	res, err := trial.Run(context.Background(), loadFile(t, sampleGate), trial.Options{
		Inputs:    gateInputs(),
		Stubs:     gateStubs(),
		Approve:   answerWith("approve"),
		MaxRounds: 4,
	})
	if err != nil {
		t.Fatalf("a run that finished inside its round budget was called stuck: %v%s", err, trace(res))
	}
	if res.Status != "completed" {
		t.Fatalf("status = %q, want completed%s", res.Status, trace(res))
	}
}

// TestMaxRoundsExceeded still guards the budget: two rounds cannot carry the
// gate sample to its terminal, so the trial must say so rather than return a
// half-run as if it ended.
func TestMaxRoundsExceeded(t *testing.T) {
	res, err := trial.Run(context.Background(), loadFile(t, sampleGate), trial.Options{
		Inputs:    gateInputs(),
		Stubs:     gateStubs(),
		Approve:   answerWith("approve"),
		MaxRounds: 2,
	})
	if err == nil {
		t.Fatalf("want a round-budget error, got status %q%s", res.Status, trace(res))
	}
	if !strings.Contains(err.Error(), "MaxRounds") {
		t.Fatalf("error does not name the budget it hit: %v", err)
	}
}

// TestInvalidFailClassRefused: ADR-0023 § 7's classes are a closed set, so a
// trial must refuse a made-up one rather than invent a failure. The refusal is
// the trial's own and lands before anything executes — a run row is a store
// error with a different voice, and steps would already have been traced.
func TestInvalidFailClassRefused(t *testing.T) {
	res, err := trial.Run(context.Background(), loadFile(t, testdata+"condition.yaml"), trial.Options{
		Inputs: map[string]any{"goal": "x", "flags": map[string]any{"keep": true}},
		Fail:   map[string]string{"on": "network"},
	})
	if err == nil || !strings.Contains(err.Error(), "ADR-0023") {
		t.Fatalf("want an ADR-0023 § 7 refusal, got %v", err)
	}
	if !strings.Contains(err.Error(), `"on"`) || !strings.Contains(err.Error(), `"network"`) {
		t.Fatalf("refusal does not name the node and its class: %v", err)
	}
	if res != nil {
		t.Fatalf("a refused script left a result with %d steps behind", len(res.Steps))
	}
}

// TestUnknownStubNodeRefused: a Stubs key naming no node of the plan is a typo
// that would otherwise be ignored — the node would succeed with {} and the
// author's envelope would never be tried.
func TestUnknownStubNodeRefused(t *testing.T) {
	res, err := trial.Run(context.Background(), loadFile(t, sampleGate), trial.Options{
		Inputs: gateInputs(),
		Stubs: map[string]map[string]any{
			"srvrey": {"exit_code": 0, "stdout_preview": "typo"},
			"plan":   {"text": "1. Do the thing."},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "unknown node id(s) in stubs: srvrey") {
		t.Fatalf("want a stub-key refusal, got %v", err)
	}
	if res != nil {
		t.Fatalf("a refused script left a result with %d steps behind", len(res.Steps))
	}
}

// TestUnknownFailNodeRefused is the same guard on Fail, and the one that matters
// most: a typo there silently cancels the failure the author scripted, which is
// a false green on the exact run they meant to try.
func TestUnknownFailNodeRefused(t *testing.T) {
	res, err := trial.Run(context.Background(), loadFile(t, sampleGate), trial.Options{
		Inputs:  gateInputs(),
		Stubs:   gateStubs(),
		Fail:    map[string]string{"srvrey": "infra"},
		Approve: answerWith("approve"),
	})
	if err == nil || !strings.Contains(err.Error(), "unknown node id(s) in fail: srvrey") {
		t.Fatalf("want a fail-key refusal, got %v", err)
	}
	if res != nil {
		t.Fatalf("a refused script left a result with %d steps behind", len(res.Steps))
	}
}

// TestBodyNodesAreScriptableByID keeps the key validation honest about its set:
// a for_each body node is authored under its plain id (`invoke`), so the
// refusal must not fire for one. Whether the script then applies is the
// runtime's doing — pipeline.invoke is control-plane work the advancer refuses
// itself, so no attempt is ever claimed for it — and the trace says so.
func TestBodyNodesAreScriptableByID(t *testing.T) {
	res, err := trial.Run(context.Background(), loadFile(t, testdata+"fanout_single.yaml"), trial.Options{
		Inputs: map[string]any{"goal": "fan out"},
		Stubs:  map[string]map[string]any{"seed": {"worklist": []any{map[string]any{"number": 1}}}},
		Fail:   map[string]string{"invoke": "infra"},
	})
	if err != nil {
		t.Fatalf("a body node's authored id was refused as unknown: %v%s", err, trace(res))
	}
	if got := stepDetail(res, "invoke", trial.EventFailed); !strings.Contains(got, "no child runner is wired") {
		t.Fatalf("the body node did not report the runtime's own refusal (got %q)%s", got, trace(res))
	}
}

// TestNilContextIsAccepted: runtime.AdvancerDeps.Context explicitly allows nil,
// so Run must not dereference one in its own cancellation check.
func TestNilContextIsAccepted(t *testing.T) {
	var ctx context.Context
	res, err := trial.Run(ctx, loadFile(t, sampleGate), trial.Options{
		Inputs: gateInputs(), Stubs: gateStubs(), Approve: answerWith("approve"),
	})
	if err != nil {
		t.Fatalf("run: %v%s", err, trace(res))
	}
	if res.Status != "completed" {
		t.Fatalf("status = %q, want completed%s", res.Status, trace(res))
	}
}

// TestCancelledContextStopsTheTrial guards that same check: the pump asks its
// context before the first advance, so a cancelled trial stops at the head of
// the loop rather than running a graph nobody asked for.
func TestCancelledContextStopsTheTrial(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := trial.Run(ctx, loadFile(t, sampleGate), trial.Options{
		Inputs: gateInputs(), Stubs: gateStubs(), Approve: answerWith("approve"),
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if len(res.Steps) > 1 {
		t.Fatalf("a cancelled trial traced %d steps%s", len(res.Steps), trace(res))
	}
}

func decisionOf(res *trial.Result, nodeID string) string {
	for _, s := range res.Steps {
		if s.NodeID == nodeID && s.Event == trial.EventApproval {
			if i := strings.LastIndex(s.Detail, ": "); i >= 0 {
				return s.Detail[i+2:]
			}
		}
	}
	return ""
}

func approved(res *trial.Result) bool {
	for _, s := range res.Steps {
		if s.NodeID == "approve" && s.Event == trial.EventSucceeded &&
			strings.Contains(s.Detail, "decision=approved") {
			return true
		}
	}
	return false
}

func trace(res *trial.Result) string {
	if res == nil {
		return "\n  <no result>"
	}
	var b strings.Builder
	for _, s := range res.Steps {
		fmt.Fprintf(&b, "\n  %d +%-8s %-10s %-14s %-16s %s",
			s.Seq, s.At, s.Event, s.NodeID, s.Instance, s.Detail)
	}
	return b.String()
}
