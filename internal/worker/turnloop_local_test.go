package worker_test

// ADR-0096 § 2.4 on the CHAT path, L2-B3: `os_user` runs. The mode is the local
// profile's own — the agent process is the operator's OS account, unsandboxed, with
// their files — so the two things this file proves about the conversation path are
// (1) a worker that is NOT the installation's local worker still refuses, as the
// claim guard's failure rather than as a missing arm, and (2) a local worker launches
// and says so on the transcript, in one line, once per turn.
//
// The launch itself is asserted from the context the loop handed the factory: the
// plan there IS what would be exec'd, so `Unsandboxed: "os_user"` and `HOME=<the
// operator's>` are read from the object, not from a comment about it. A real agent
// process is B5's proof (an end-to-end pi turn); this proves the worker asked for
// exactly that launch.

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/dbirks/communication/internal/agent/acp"
	"github.com/dbirks/communication/internal/domain"
	"github.com/dbirks/communication/internal/events"
	"github.com/dbirks/communication/internal/worker"
)

// osUserClaim is an os_user chat turn on launcher pi (the never-asks launcher whose
// local pair ADR-0096 records), claimed by a worker whose local fact the caller states.
func osUserClaim(t *testing.T, workerLocal bool) worker.Claim {
	t.Helper()
	c := testClaim2(t, "os_user")
	c.LauncherID = "pi"
	c.WorkerLocal = workerLocal
	return c
}

// planCapturingFactory is the external test's reader of the launch plan: the factory
// seam gets the same context the loop attached the plan to (acp.WithLaunchPlan), so
// recording it is the only way an external test can see what the child would run.
type planCapturingFactory struct {
	inner *fakeFactory
	mu    sync.Mutex
	ctxs  []context.Context
}

func (f *planCapturingFactory) NewSession(ctx context.Context, req domain.SessionRequest) (domain.AgentSession, error) {
	f.mu.Lock()
	f.ctxs = append(f.ctxs, context.WithoutCancel(ctx))
	f.mu.Unlock()
	return f.inner.NewSession(ctx, req)
}

func (f *planCapturingFactory) count() int { return f.inner.count() }

func (f *planCapturingFactory) plan(t *testing.T) acp.LaunchPlan {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.ctxs) == 0 {
		t.Fatal("the factory was never called, so there is no launch to read")
	}
	plan, ok := acp.LaunchPlanFromContext(f.ctxs[0])
	if !ok {
		t.Fatal("the os_user launch carried no plan: the loop would have launched the registry's bare argv with no environment claim")
	}
	return plan
}

func envName(env []string, name string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			return v
		}
	}
	return ""
}

// TestTurnLoopOsUserRefusedOnSharedWorker is the defence in depth: the claim guard
// (internal/store/postgres/turns.go's trnClaimSQL) should make this unreachable, and
// if a lease arrives anyway the answer is a refusal naming the guard, no launch, and
// no degraded mode.
func TestTurnLoopOsUserRefusedOnSharedWorker(t *testing.T) {
	st := newFakeStore()
	st.claims = []worker.Claim{osUserClaim(t, false)}
	ff := &fakeFactory{sessions: nil}
	startLoop(t, newLoop(t, fastCfg(), st, ff))
	out := recv(t, st.finishing, "os_user refusal on a shared worker")
	if out.Status != events.TurnStatusFailed {
		t.Fatalf("outcome = %+v, want a failed turn", out)
	}
	for _, want := range []string{"os_user", "NOT this installation's local worker", "claim guard"} {
		if !strings.Contains(out.Message, want) {
			t.Errorf("refusal %q does not name %q", out.Message, want)
		}
	}
	// The refusal is not "unknown": a caller reading the transcript must not
	// conclude a profile carried a mode the binary has never heard of.
	if strings.Contains(out.Message, "unknown permission mode") {
		t.Errorf("refusal mislabelled the mode as unknown: %q", out.Message)
	}
	// And it is not the sandbox gate either — `os_user` claims no boundary, so a
	// refusal that pointed at ADR-0069's `required` rule would misdescribe the mode.
	if strings.Contains(out.Message, "autonomous_within_sandbox") {
		t.Errorf("refusal quoted the sandbox gate: %q", out.Message)
	}
	if ff.count() != 0 {
		t.Errorf("launched %d sessions on a refused os_user turn, want 0", ff.count())
	}
	for _, a := range st.appendsSnapshot() {
		if p, ok := a.event.Payload.(events.NoticePayload); ok && p.Kind == events.NoticeKindExecutionPolicy {
			t.Error("the execution-policy notice journalled on a turn that refused: the line may only describe a launch that happened")
		}
	}
}

// TestTurnLoopOsUserLaunchesLabelledAndNoticesOnce is the behaviour L2-B3 adds, on the
// unit path a local worker runs: the plan is labelled `os_user` and names the
// operator's HOME, no Communication secret rides it, and the transcript carries
// exactly one execution-policy line for the turn.
func TestTurnLoopOsUserLaunchesLabelledAndNoticesOnce(t *testing.T) {
	fx := newUnitFixture(t)
	// No LauncherAuth: pi declares no credential DIRECTORY (its only auth var is the
	// key value, which rides ADR-0040's file channel), and the fixture's default
	// resolver would answer for claude and set env vars from a non-test goroutine.
	fx.svc.LauncherAuth = nil
	fx.svc.LocalOsUserHome = t.TempDir() // stands in for the operator's account directory
	fx.svc.Enforcement = domain.EnforcePermissiveDev
	fx.launcherID = "pi"
	fx.axes = worker.ProfileAxes{WorkspaceMode: "worktree", LauncherID: "pi"}
	// `required` would be a contradictory worker: ADR-0096 § 2.4 puts `os_user`
	// beside permissive-dev/disabled only, and the unit must not need the sandbox
	// chain to launch.
	if fx.svc.Enforcement == domain.EnforceRequired {
		t.Fatal("fixture did not move off required enforcement")
	}

	st := newFakeStore()
	c := osUserClaim(t, true)
	// The unit path derives its layout from the conversation id, so the claim names
	// the conversation the fixture's manager prepares.
	c.ConversationID = fx.request().ConversationID
	c.ProjectID = fx.request().ProjectID
	c.OrganizationID = fx.request().OrganizationID
	c.LauncherID = "pi"
	st.claims = []worker.Claim{c}
	st.repos = []worker.Repo{{ID: uuidFor("repo"), Name: "backend", GitURL: fx.seedRepo(), DefaultBranch: "main"}}

	// The harness ends its own turn. `fakeSession.Prompt` with no `promptFn` blocks
	// until its context is cancelled, so a queued session that never answers holds
	// the turn open forever — which is what CI's 5 s timeout saw here, because this
	// file only runs where the fixture's nono binary exists (it skips without it, so
	// the hang never showed locally). The chunk rides first, as the unit-path tests
	// in turnloop_unitlife_test.go do, so the journal sees a real turn rather than
	// an empty one.
	sess := newFakeSession(domain.SessionInfo{LauncherID: "pi"})
	sess.promptFn = func(_ context.Context, s *fakeSession) (domain.StopReason, error) {
		s.send(domain.ConversationEvent{Kind: "message_chunk", Text: "ok"})
		return domain.StopEndTurn, nil
	}
	ff := &planCapturingFactory{inner: &fakeFactory{sessions: []*fakeSession{sess}}}
	l, err := worker.NewTurnLoop(fastCfg(), st, ff, &fakeWork{dir: t.TempDir()},
		func() string { return "worker-1" }, worker.WithUnits(fx.svc))
	if err != nil {
		t.Fatalf("NewTurnLoop: %v", err)
	}
	startLoop(t, l)
	if out := recv(t, st.finishing, "the os_user turn's terminal outcome"); out.Status != events.TurnStatusCompleted {
		t.Fatalf("outcome = %+v, want completed", out)
	}

	plan := ff.plan(t)
	if plan.Unsandboxed != "os_user" {
		t.Errorf("plan labelled %q, want the mode's own word %q (ADR-0096 § 2.5: never a borrowed enforcement name)", plan.Unsandboxed, "os_user")
	}
	if plan.Verified != nil {
		t.Error("the journal would claim a verified sandbox for a launch whose mode says there is none")
	}
	if home := envName(plan.Env, "HOME"); home != fx.svc.LocalOsUserHome {
		t.Errorf("HOME = %q, want the operator's home %q", home, fx.svc.LocalOsUserHome)
	}
	if tmp := envName(plan.Env, "TMPDIR"); tmp == "" || strings.HasPrefix(tmp, fx.svc.LocalOsUserHome) {
		t.Errorf("TMPDIR = %q: the per-turn temp root must stay the unit's, not the user's home", tmp)
	}
	// Built from scratch, so the worker's own operational secrets are not merely
	// filtered out — they are not in the list at all.
	for _, forbidden := range []string{
		"COMMUNICATION_DATABASE_URL", "COMMUNICATION_TEST_DATABASE_URL",
		"COMMUNICATION_SECRET_KEYRING", "COMMUNICATION_LAUNCH_SECRET",
		"COMMUNICATION_OIDC_CLIENT_SECRET", "COMMUNICATION_SESSION_KEYS",
	} {
		if v := envName(plan.Env, forbidden); v != "" {
			t.Errorf("the launch environment carries %s=%q", forbidden, v)
		}
	}

	notices := 0
	for _, a := range st.appendsSnapshot() {
		p, ok := a.event.Payload.(events.NoticePayload)
		if !ok || a.event.Type != events.TypeConversationNotice {
			continue
		}
		if p.Kind != events.NoticeKindExecutionPolicy {
			continue
		}
		notices++
		if !strings.Contains(p.Text, "Runs as your OS user") {
			t.Errorf("notice text omits the policy's label: %q", p.Text)
		}
		if !strings.Contains(p.Text, "no sandbox") {
			t.Errorf("notice text hides that there is no boundary: %q", p.Text)
		}
	}
	if notices != 1 {
		t.Fatalf("execution_policy notices = %d, want exactly one per turn", notices)
	}
}

// TestTurnLoopOsUserRefusedWithoutUnitService: the local worker's `os_user` arm needs
// a unit service with a configured local home. Without one there is no honest
// environment to launch in, and the mode fails rather than guessing a HOME — the same
// shape as the autonomous arm's ADR-0069 gate, in the opposite direction: nothing here
// relaxes on a missing component, and nothing here invents an environment.
func TestTurnLoopOsUserRefusedWithoutUnitService(t *testing.T) {
	st := newFakeStore()
	st.claims = []worker.Claim{osUserClaim(t, true)}
	ff := &fakeFactory{}
	startLoop(t, newLoop(t, fastCfg(), st, ff))
	out := recv(t, st.finishing, "the no-unit-service os_user refusal")
	if out.Status != events.TurnStatusFailed {
		t.Fatalf("outcome = %+v, want a failed turn", out)
	}
	for _, want := range []string{"os_user", "local"} {
		if !strings.Contains(out.Message, want) {
			t.Errorf("refusal %q does not name %q", out.Message, want)
		}
	}
	if !strings.Contains(out.Message, "no execution-unit service") && !strings.Contains(out.Message, "local OS-user home") {
		t.Errorf("refusal does not say which half is missing: %q", out.Message)
	}
	if ff.count() != 0 {
		t.Errorf("launched %d sessions with no unit service, want 0", ff.count())
	}
}
