// Package trial runs a compiled pipeline in memory with every worker-executed
// node stubbed, so an author can step through a plan before publishing it.
//
// It is the shipped, non-testing.T twin of the driver in
// internal/pipelines/runtime/harness_test.go: the same three compile steps a
// publish performs (loader → schema → compiler), the same runtime.PreparePlan +
// runtime.MemStore + runtime.Advancer stack, and the same pump loop (advance →
// claim → start → complete/fail, gates decided by a scripted policy, the
// deterministic clock jumping to the next due moment). Nothing here talks to
// Postgres, a worker, or a sandbox — which is the point, and the limit: a
// green trial proves the graph routes, the bindings resolve and the budgets
// hold; it never proves a node's real work (AGENTS.md: a mocked green test is
// not a real integration run). Every Result is therefore badged TRIAL and
// carries fabricated identity, so it can never be mistaken for a revision pin
// or a real run row (ADR-0022, ADR-0023).
//
// pipeline.invoke has no child runner wired (runtime.AdvancerDeps.Children is
// nil), so invoke nodes fail honestly as infra inside the advancer; the trace
// records that failure rather than hiding it. It records every other terminal a
// node reaches too — including the ones only the advancer knows about (a
// predicate error, an escalation, a reconciler interrupt) — because a trace that
// explains a failed run is the whole point of running a trial.
//
// A trial is honest about what it did not do as well as what it did: an unknown
// node id in Options.Stubs or Options.Fail, or a failure class outside
// ADR-0023 § 7, is refused before a single node runs rather than ignored.
package trial

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dbirks/communication/internal/pipelines/compiler"
	"github.com/dbirks/communication/internal/pipelines/diag"
	pevents "github.com/dbirks/communication/internal/pipelines/events"
	"github.com/dbirks/communication/internal/pipelines/loader"
	"github.com/dbirks/communication/internal/pipelines/runtime"
	"github.com/dbirks/communication/internal/pipelines/schema"
)

// Label is the only label a Result carries. It is deliberate: a trial is not a
// run, and every consumer (the future `communication pipeline try`, the
// assistant, the UI) has one flag to check before it says "this worked".
const Label = "TRIAL"

// DefaultMaxRounds bounds a trial's pump loop. A trial is one authored graph,
// so 500 rounds is generous while still refusing a graph that would spin —
// the honest answer to a fan-out too big to try is to raise Options.MaxRounds.
const DefaultMaxRounds = 500

// Step events: the trace's whole vocabulary.
const (
	EventClaimed   = "claimed"   // a stubbed worker attempt was claimed and started
	EventSucceeded = "succeeded" // closed with its stub envelope (Detail lists its keys)
	EventFailed    = "failed"    // closed as failed; Detail names the class
	EventApproval  = "approval"  // a gate asked, and the trial answered: Detail carries the decision
	EventSkipped   = "skipped"   // no successful attempt: gated false, cancelled, or left live
	EventRun       = "run"       // the run's terminal status
)

// Options scripts the trial.
type Options struct {
	// Inputs is the run's validated input set (the values CEL bindings read).
	Inputs map[string]any
	// Stubs maps a node id to the outputs envelope its stubbed attempt
	// completes with. A node with no entry succeeds with {} — which the
	// boundary's schema check may then refuse as invalid_output, honestly. An
	// id that names no node of the plan is refused by Run.
	Stubs map[string]map[string]any
	// Fail maps a node id to the ADR-0023 § 7 class its stubbed attempt fails
	// with. It wins over Stubs for that node. An id that names no node of the
	// plan, or a class outside ADR-0023 § 7's closed set, is refused by Run.
	Fail map[string]string
	// Approve answers a gate request with "approve"/"approved" or
	// "reject"/"rejected" (case- and spelling-insensitive). nil approves
	// everything; any other string means "no decision", which leaves the gate
	// pending and the trial reporting a stuck run.
	Approve func(nodeID string) string
	// MaxRounds bounds the pump loop in pump ROUNDS, not trace steps: one round
	// can emit several steps (a claim, its close, a gate decision). 0 means
	// DefaultMaxRounds.
	MaxRounds int
}

// Step is one line of the ordered trace.
type Step struct {
	Seq      int
	At       time.Duration // offset from the trial's deterministic clock start
	NodeID   string
	Instance string // the node execution's instance key
	Kind     string
	Event    string // one of the Event* constants
	Detail   string // outputs keys, failure class, decision… never secret material
}

// Result is what a trial leaves behind.
type Result struct {
	Label string // always Label
	// Status is the run's status when the trial stopped. On a clean end that is
	// the terminal run status; on an error path (stuck run, refused script,
	// cancelled context) the run never reached its terminal, so Status carries
	// the non-terminal status it stopped at ("running", "waiting_human"). Read
	// Run's error, not Status, to tell a finished trial from an abandoned one.
	Status  string
	Steps   []Step
	Outputs map[string]any // run result bindings, when the run completed
}

// Load runs loader → schema → compiler exactly like the harness's loadPlan and
// returns the diagnostics as an error listing each one. Every trial Run is an
// authored document's plan, never a Go-assembled one — the promise
// harness_test.go makes and compiler/policy_test.go pins.
func Load(src []byte) (*compiler.Plan, error) {
	doc, d := loader.Load(src)
	if err := diagError("loader", d); err != nil {
		return nil, err
	}
	if d := schema.MustCompile().Validate(doc.Value); !d.Valid() {
		return nil, diagError("schema", d)
	}
	plan, d := compiler.Compile(doc, compiler.Options{})
	if err := diagError("compiler", d); err != nil {
		return nil, err
	}
	return plan, nil
}

func diagError(stage string, d diag.List) error {
	if d.Valid() {
		return nil
	}
	msgs := make([]string, 0, len(d))
	for _, x := range d {
		msgs = append(msgs, x.String())
	}
	return fmt.Errorf("trial: %s: %s", stage, strings.Join(msgs, "; "))
}

// Run executes the plan on an in-memory store until the run reaches a terminal
// status or nothing is runnable. A trial that stops with live work returns an
// error naming the nodes still waiting; a trial that exhausts Options.MaxRounds
// returns an error too. Either way the Result carries the trace up to that
// point, because the steps that did run are the useful part of a failed trial.
//
// A nil ctx is accepted (the advancer's own contract allows nil) and treated as
// context.TODO(). An unknown node id in Stubs or Fail, and a failure class that
// is not an ADR-0023 § 7 class, are refused here, before a single node runs:
// both would otherwise be silently ignored, and a silently ignored `Fail`
// entry is a scripted failure that never fired reporting a green trial.
func Run(ctx context.Context, plan *compiler.Plan, opt Options) (*Result, error) {
	if plan == nil {
		return nil, errors.New("trial: no plan")
	}
	if ctx == nil {
		ctx = context.TODO()
	}
	if err := validateScript(opt, plan); err != nil {
		return nil, err
	}
	for nodeID, class := range opt.Fail {
		if !runtime.ValidErrorClass(class) {
			return nil, fmt.Errorf("trial: node %q: failure class %q is not an ADR-0023 § 7 class",
				nodeID, class)
		}
	}
	maxRounds := opt.MaxRounds
	if maxRounds <= 0 {
		maxRounds = DefaultMaxRounds
	}
	dv, err := newDriver(ctx, plan, opt)
	if err != nil {
		return nil, err
	}
	loopErr := dv.pump(maxRounds)
	res := dv.result()
	if loopErr != nil {
		return res, loopErr
	}
	return res, nil
}

// validateScript refuses a Stubs or Fail key that names no node of the plan.
// Plan node ids are the authored ids, including a body node's plain id, which
// is exactly the key runAttempt would match an attempt against.
func validateScript(opt Options, plan *compiler.Plan) error {
	known := make(map[string]bool, len(plan.Nodes))
	for _, n := range plan.Nodes {
		known[n.ID] = true
	}
	for _, m := range []struct {
		what string
		keys []string
	}{{"stubs", mapKeys(opt.Stubs)}, {"fail", mapKeys(opt.Fail)}} {
		var unknown []string
		for _, k := range m.keys {
			if !known[k] {
				unknown = append(unknown, k)
			}
		}
		if len(unknown) > 0 {
			sort.Strings(unknown)
			return fmt.Errorf("trial: unknown node id(s) in %s: %s", m.what, strings.Join(unknown, ", "))
		}
	}
	return nil
}

func mapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// ---------------------------------------------------------------- the driver

type driver struct {
	ctx   context.Context
	opt   Options
	ms    *runtime.MemStore
	now   time.Time
	start time.Time
	runID string
	seq   int
	steps []Step
	// heldGate is the gate the caller declined to answer, so the second round
	// on the same row stops instead of spinning to MaxRounds.
	heldGate string
	// seen is each node execution's last traced status, so a transition is
	// recorded once (a retried node moves ready → leased → running → failed
	// → ready → … and only its terminals and claims are interesting).
	seen map[string]string
}

// trialEpoch is the fixed clock a trial starts on, so two runs of one plan
// print the same At offsets.
var trialEpoch = time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)

func newDriver(ctx context.Context, plan *compiler.Plan, opt Options) (*driver, error) {
	prog, d := runtime.PreparePlan(plan)
	if err := diagError("prepare plan", d); err != nil {
		return nil, err
	}
	adv := &runtime.Advancer{Prog: prog, Deps: runtime.AdvancerDeps{Context: ctx}}
	ms := runtime.NewMemStore(adv)
	dv := &driver{
		ctx: ctx, opt: opt, ms: ms, now: trialEpoch, start: trialEpoch,
		runID: "trial", seen: map[string]string{},
	}
	ms.Now = func() time.Time { return dv.now }
	run := &runtime.Run{
		ID: dv.runID, OrganizationID: "trial-org", ProjectID: "trial-project",
		PipelineID: "trial-pipeline", RevisionID: "trial-revision",
		RevisionDigest: fabricatedRevisionDigest,
		PlanDigest:     fabricatedPlanDigest,
		Status:         runtime.RunQueued,
		Inputs:         opt.Inputs,
		CreatedAt:      dv.now,
	}
	ms.AddRun(runtime.NewState(run))
	return dv, nil
}

// The digests a trial carries are fabricated: it pins no revision and holds no
// plan snapshot, so neither value identifies anything and a row found wearing
// them is not a published pin. They come from the brief's "fabricated identity",
// not from the runtime harness — harness_test.go's newDriverWith uses 64 `a` and
// 64 `b` — and they are deliberately two different digit runs: ADR-0021 § 6
// keeps authoring identity (revision_digest) and execution identity (plan_digest)
// apart on purpose, and one shared value would collapse that split in the shape
// of the very row that advertises it is not real.
const (
	fabricatedRevisionDigest   = "sha256:" + "0000000000000000000000000000000000000000000000000000000000000000"
	fabricatedPlanDigest       = "sha256:" + "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	fabricatedCheckpointDigest = fabricatedRevisionDigest
)

// pump is harness_test.go's pump with three differences: it records a trace,
// it decides gates through Options.Approve, and every failure returns an error
// instead of failing a *testing.T.
func (dv *driver) pump(max int) error {
	for i := 0; i < max; i++ {
		if err := dv.ctx.Err(); err != nil {
			return err
		}
		if err := dv.ms.Advance(dv.runID); err != nil {
			return fmt.Errorf("trial: advance: %w", err)
		}
		st := dv.state()
		dv.traceRows(st)
		if runtime.RunTerminal(st.Run.Status) {
			return nil
		}
		a, err := dv.ms.Claim(dv.runID, "trial-worker")
		if err != nil {
			return fmt.Errorf("trial: claim: %w", err)
		}
		if a != nil {
			if err := dv.runAttempt(a); err != nil {
				return err
			}
			continue
		}
		// Nothing claimable: decide a live gate, jump the deterministic clock
		// to the next due moment, or call the run stuck.
		if pending := st.PendingApprovals(); len(pending) > 0 {
			ap := pending[0]
			if dv.heldGate == ap.ID {
				// The caller declined this exact row one round ago. Once, on a
				// fresh row, is a trial pausing; twice is the run stopped — and
				// asking again would emit the same "no decision" line twice.
				return dv.stuck(dv.state())
			}
			acted, err := dv.decide(ap)
			if err != nil {
				return err
			}
			dv.traceRows(dv.state())
			if !acted {
				dv.heldGate = ap.ID
			}
			continue
		}
		if due, ok := dv.ms.NextDue(dv.runID); ok {
			if due.After(dv.now) {
				dv.now = due
			} else {
				dv.now = dv.now.Add(time.Millisecond)
			}
			if err := dv.ms.ReconcileLeases(dv.runID); err != nil {
				return fmt.Errorf("trial: reconcile leases: %w", err)
			}
			if err := dv.ms.ReconcileDeadlines(dv.runID); err != nil {
				return fmt.Errorf("trial: reconcile deadlines: %w", err)
			}
			continue
		}
		return dv.stuck(st)
	}
	// The budget refuses a run that cannot move, not a run that happened to
	// finish on the last allowed round: re-read the state before calling the
	// trial stuck, or a completed run is reported as a hung one.
	if st := dv.state(); st != nil && runtime.RunTerminal(st.Run.Status) {
		return nil
	}
	return fmt.Errorf("trial: pump exceeded %d rounds without a terminal run (raise Options.MaxRounds)", max)
}

// state reads the run's current state back off the store.
func (dv *driver) state() *runtime.State {
	st, _ := dv.ms.Peek(dv.runID)
	return st
}

// traceRows records every node execution that reached a terminal status the
// trial is not already reporting: a condition that routed, a gate that expired,
// a pipeline.invoke refused as infra because no child runner is wired — and, on
// the worker side, a row the advancer closed for its own reasons (a predicate
// error, an escalation, a reconciler interrupt) with no attempt close to blame.
// Attempt rows the trial closed itself are deduped through dv.seen, which
// runAttempt stamps as it emits. Filtering to control-plane rows only left those
// worker terminations untraced: the run said failed and no step said why, which
// is the difference between a trace that explains the run and a list of stubbed
// attempts. Skips are left to result(), which reads them off the final state.
func (dv *driver) traceRows(st *runtime.State) {
	for _, n := range st.Nodes {
		if !runtime.NodeTerminal(n.Status) || n.Status == runtime.NodeSkipped {
			continue
		}
		if dv.seen[n.ID] == n.Status {
			continue
		}
		dv.seen[n.ID] = n.Status
		switch n.Status {
		case runtime.NodeSucceeded:
			dv.emit(n, EventSucceeded, detailNodeOutputs(n.Outputs))
		case runtime.NodeFailed, runtime.NodeInterrupted:
			dv.emit(n, EventFailed, detailFailure(n))
		case runtime.NodeCancelled:
			dv.seen[n.ID] = "" // result() records it as a never-ran skip instead
		}
	}
}

// stuck names the live rows so a caller can tell a graph that stops cleanly
// (every node terminal, run waiting on a human) from one that never started.
func (dv *driver) stuck(st *runtime.State) error {
	var live []string
	for _, n := range st.Nodes {
		if !runtime.NodeTerminal(n.Status) {
			live = append(live, fmt.Sprintf("%s[%s]=%s", n.InstanceKey, n.Kind, n.Status))
		}
	}
	if len(live) == 0 {
		return fmt.Errorf("trial: run stopped at %s with no live node", st.Run.Status)
	}
	sort.Strings(live)
	return fmt.Errorf("trial: run stopped at %s with waiting nodes: %s",
		st.Run.Status, strings.Join(live, ", "))
}

// runAttempt is the stubbed worker: claim, start, then close with the scripted
// outcome. A stubbed success still passes through MemStore.Complete, so the
// plan's own outputs schema judges the envelope exactly as a real boundary
// would — a stub that would not validate in production fails here too.
func (dv *driver) runAttempt(a *runtime.Attempt) error {
	n := dv.nodeForAttempt(a)
	if n == nil {
		return fmt.Errorf("trial: attempt %s on unknown node execution %s", a.ID, a.NodeExecutionID)
	}
	dv.seen[n.ID] = runtime.NodeRunning
	dv.emit(n, EventClaimed, fmt.Sprintf("attempt %d, worker %s", a.AttemptNumber, a.WorkerID))
	if err := dv.ms.Start(dv.runID, a.ID, a.WorkerID, a.FencingToken); err != nil {
		return fmt.Errorf("trial: start %s: %w", n.InstanceKey, err)
	}
	if class, fail := dv.opt.Fail[n.NodeID]; fail {
		if err := dv.ms.Fail(dv.runID, a.ID, a.WorkerID, a.FencingToken, class, "trial stub", nil); err != nil {
			return fmt.Errorf("trial: fail %s: %w", n.InstanceKey, err)
		}
		dv.seen[n.ID] = runtime.NodeFailed
		dv.emit(n, EventFailed, class+": trial stub")
		return nil
	}
	outs := dv.opt.Stubs[n.NodeID]
	if outs == nil {
		outs = map[string]any{}
	}
	// The fabricated checkpoint a stubbed attempt leaves behind. Its repo entry
	// is deliberately the BARE shape harness_test.go's bareBoundary models: the
	// base commit is the only recorded identity and CaptureRecorded is false,
	// because a stub runs no git capture and never measured a working tree.
	// Claiming Committed/CaptureRecorded here would assert a clean committed
	// tree every worker node in the trial never produced (restore_checkpoint
	// reads that flag as a measurement, contract § 7.1 C5e).
	ck := runtime.CheckpointRecord{
		InputsDigest:  fabricatedCheckpointDigest,
		OutputsDigest: fabricatedCheckpointDigest,
		ArtifactRefs:  []any{},
		RepoStates: []runtime.RepoState{{
			RepositoryID: "app", BaseCommit: "trial-base",
		}},
		WorkspaceID: "ws-trial", VolumeID: "vol-trial", WorkerID: "trial-worker",
	}
	if err := dv.ms.Complete(dv.runID, a.ID, a.WorkerID, a.FencingToken,
		outs, fabricatedCheckpointDigest, []any{}, "", ck); err != nil {
		return fmt.Errorf("trial: complete %s: %w", n.InstanceKey, err)
	}
	if closed := dv.attemptClosed(a.ID); closed != runtime.AttemptSucceeded {
		// The boundary refused the envelope (invalid_output) or moved the row
		// through another honest close: report what the store wrote.
		dv.seen[n.ID] = runtime.NodeFailed
		dv.emit(n, EventFailed, dv.attemptClass(a.ID))
		return nil
	}
	dv.seen[n.ID] = runtime.NodeSucceeded
	dv.emit(n, EventSucceeded, detailOutputs(outs))
	return nil
}

func (dv *driver) attemptClosed(attemptID string) string {
	for _, a := range dv.state().Attempts {
		if a.ID == attemptID {
			return a.Status
		}
	}
	return ""
}

func (dv *driver) attemptClass(attemptID string) string {
	for _, a := range dv.state().Attempts {
		if a.ID == attemptID {
			if a.ErrorClass != "" {
				return a.ErrorClass
			}
			return a.Status
		}
	}
	return ""
}

func (dv *driver) nodeForAttempt(a *runtime.Attempt) *runtime.NodeExecution {
	st := dv.state()
	for _, n := range st.Nodes {
		if n.ID == a.NodeExecutionID {
			return n
		}
	}
	return nil
}

// decide answers one pending gate through Options.Approve. It reports whether
// the gate moved: a caller that declines to decide leaves the run waiting on a
// human, which is a stop, not a spin.
func (dv *driver) decide(ap *runtime.Approval) (bool, error) {
	n := dv.nodeByID(ap.NodeExecutionID)
	nodeID := ""
	if n != nil {
		nodeID = n.NodeID
	}
	answer := "approve"
	if dv.opt.Approve != nil {
		answer = dv.opt.Approve(nodeID)
	}
	want, ok := normalizeDecision(answer)
	if !ok {
		// The honest shape of "this pipeline needs a human the caller did not
		// provide": the gate stays pending and the trial says so.
		dv.emit(n, EventApproval, "requested ("+ap.Kind+"): no decision")
		return false, nil
	}
	if err := dv.ms.Decide(dv.runID, ap.ID, want, "", "trial-approver", ap.Version,
		func(*runtime.Approval, string) (bool, string) { return true, "" }); err != nil {
		var conflict runtime.ErrApprovalConflict
		if errors.As(err, &conflict) {
			return false, fmt.Errorf("trial: gate %s refused: %w", ap.ID, err)
		}
		return false, fmt.Errorf("trial: decide gate %s: %w", ap.ID, err)
	}
	dv.emit(n, EventApproval, "requested ("+ap.Kind+"): "+want)
	return true, nil
}

func (dv *driver) nodeByID(execID string) *runtime.NodeExecution {
	for _, n := range dv.state().Nodes {
		if n.ID == execID {
			return n
		}
	}
	return nil
}

// normalizeDecision maps the caller's word onto the two decisions the state
// machine admits, so a trial author writes "approve" rather than the row
// spelling. Anything unrecognized means "no decision".
func normalizeDecision(s string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "approve", "approved":
		return "approved", true
	case "reject", "rejected":
		return "rejected", true
	default:
		return "", false
	}
}

// ---------------------------------------------------------------- the trace

func (dv *driver) emit(n *runtime.NodeExecution, event, detail string) {
	dv.seq++
	s := Step{Seq: dv.seq, At: dv.now.Sub(dv.start), Event: event, Detail: detail}
	if n != nil {
		s.NodeID, s.Instance, s.Kind = n.NodeID, n.InstanceKey, n.Kind
	}
	dv.steps = append(dv.steps, s)
}

func detailOutputs(outs map[string]any) string {
	keys := make([]string, 0, len(outs))
	for k := range outs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		return "outputs {}"
	}
	return "outputs {" + strings.Join(keys, ", ") + "}"
}

// detailNodeOutputs renders one node's outputs envelope for the trace: keys,
// and a bounded preview of a scalar value, never the envelope itself. A
// composite (a for_each's `children`, an invoke's per-child output map) is
// reported as its shape alone, because its contents are other nodes' produced
// text and the trial has no business pasting them onto one line. A scalar is
// shown at all because the control plane handles no secret material: it has no
// `secrets` root by design and no expression can name one
// (ADR-0022 § Security/privacy).
func detailNodeOutputs(outs any) string {
	m, ok := outs.(map[string]any)
	if !ok || len(m) == 0 {
		return ""
	}
	keys := mapKeys(m)
	sort.Strings(keys)
	if len(keys) > detailMaxKeys {
		keys = keys[:detailMaxKeys]
	}
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+previewValue(m[k]))
	}
	return clip(strings.Join(parts, " "), detailMaxBytes)
}

// A trace line is a diagnosis, not a payload: one bounded rendering per step,
// whatever the envelope holds.
const (
	detailMaxKeys   = 12
	detailMaxBytes  = 240
	detailMaxString = 48
)

// previewValue renders one output value within the trace's budget: a scalar as
// itself, a composite as its shape, and never its contents.
func previewValue(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return clip(x, detailMaxString)
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case int, int64:
		return fmt.Sprint(x)
	case []any:
		return fmt.Sprintf("<%d items>", len(x))
	case map[string]any:
		return fmt.Sprintf("<%d keys>", len(x))
	default:
		return "<" + reflect.TypeOf(v).String() + ">"
	}
}

// clip cuts a string to n bytes and marks the cut, so a trace line stays
// bounded however large the value behind it is.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= len(ellipsis) {
		return ellipsis[:n]
	}
	cut := s[:n-len(ellipsis)]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + ellipsis
}

const ellipsis = "…"

func detailFailure(n *runtime.NodeExecution) string {
	// A row whose cause is only a restatement of its class says it once: the
	// advancer sets both for an engine-side refusal, and repeating the word
	// reads like two facts.
	if n.FailedCause == "" || n.FailedCause == n.ErrorClass {
		return n.ErrorClass
	}
	return n.ErrorClass + ": " + n.FailedCause
}

// result reads the final state back into a Result: the rows that ended with no
// success of their own (skipped, cancelled, or still live when the trial
// stopped), the run's final status — which is only the TERMINAL status when the
// run reached one, see Result.Status — and the result bindings the advancer
// published, read off the journal and never re-derived here.
func (dv *driver) result() *Result {
	st := dv.state()
	if st == nil {
		return nil
	}
	for _, n := range st.Nodes {
		if n.Status == runtime.NodeSkipped || n.Status == runtime.NodeCancelled ||
			!runtime.NodeTerminal(n.Status) {
			if dv.seen[n.ID] == n.Status {
				continue
			}
			dv.seen[n.ID] = n.Status
			dv.emit(n, EventSkipped, detailSkip(n, st.AttemptsFor(n.ID)))
		}
	}
	dv.emit(nil, EventRun, st.Run.Status)
	return &Result{Label: Label, Status: st.Run.Status, Steps: dv.steps, Outputs: runOutputs(st)}
}

// detailSkip words a skip by what the state actually shows. A row with attempts
// did run — saying "never ran" over it contradicts the claimed/failed lines
// earlier in the same trace.
func detailSkip(n *runtime.NodeExecution, atts []*runtime.Attempt) string {
	switch {
	case n.SkipReason != "":
		return n.SkipReason
	case n.CancelReason != "":
		return "cancelled: " + n.CancelReason
	case len(atts) > 0:
		return fmt.Sprintf("left %s after attempt %d", n.Status, atts[len(atts)-1].AttemptNumber)
	default:
		return "never ran: " + n.Status
	}
}

// runOutputs pulls the run's result bindings off the journal: a trial reports
// what the runtime decided, not what the trial thinks the bindings produced.
func runOutputs(st *runtime.State) map[string]any {
	for _, e := range st.Events {
		if e.Type != pevents.TypeRunCompleted {
			continue
		}
		p, ok := e.Payload.(pevents.RunCompleted)
		if !ok || len(p.ResultBindings) == 0 {
			continue
		}
		out := make(map[string]any, len(p.ResultBindings))
		for k, v := range p.ResultBindings {
			out[k] = v
		}
		return out
	}
	return nil
}
