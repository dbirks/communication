package k8s

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"path"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/dbirks/communication/internal/agent/acp"
	kexec "k8s.io/client-go/util/exec"
)

// These tests need no cluster: the client is client-go's fake clientset and the
// `pods/exec` streamer is an echo, so what is under test is the launcher's own
// behaviour — the order of its API calls, its refusal rules, and the stdio it
// hands the ACP handle. The real exec is the kind script's job (spike S2).

const verifiedLine = `{"verified":true,"landlock_abi":6,"tcp":true,"detail":"nono 0.80.0"}`

// fakeExecutors records every exec and answers the two the launcher makes.
type fakeExecutors struct {
	mu sync.Mutex

	calls []fakeCall
	// verifyOut / verifyErr are what the in-pod probe prints and returns.
	verifyOut string
	verifyErr error
	// sessionErr is what the session stream reports when it ends; sessionEcho
	// copies stdio while it is open.
	sessionErr  error
	sessionEcho bool
	// sessionStarted is closed once the session exec begins.
	sessionStarted chan struct{}
	once           sync.Once
}

type fakeCall struct {
	namespace string
	pod       string
	command   []string
}

func (f *fakeExecutors) NewExecutor(_ context.Context, namespace, pod string, command []string, _ bool) (remotecommand.Executor, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeCall{namespace: namespace, pod: pod, command: append([]string(nil), command...)})
	f.mu.Unlock()
	return fakeStream{f: f, pod: pod, command: command}, nil
}

// waitFor records at least n execs, or fails: Start hands the session exec to a
// goroutine, so the call list grows asynchronously and an assertion right after
// Start would be a race rather than a check.
func (f *fakeExecutors) waitFor(t *testing.T, n int) []fakeCall {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if calls := f.recorded(); len(calls) >= n {
			return calls
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("only %d exec(s) were made, want %d", len(f.recorded()), n)
	return nil
}

func (f *fakeExecutors) recorded() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeCall(nil), f.calls...)
}

func (f *fakeExecutors) isVerify(c fakeCall) bool {
	return len(c.command) == len(VerifyCommand) && c.command[0] == VerifyCommand[0] && c.command[1] == VerifyCommand[1]
}

type fakeStream struct {
	f       *fakeExecutors
	pod     string
	command []string
}

func (s fakeStream) Stream(options remotecommand.StreamOptions) error {
	return s.StreamWithContext(context.Background(), options)
}

func (s fakeStream) StreamWithContext(ctx context.Context, options remotecommand.StreamOptions) error {
	if len(s.command) >= 2 && s.command[0] == VerifyCommand[0] && s.command[1] == VerifyCommand[1] {
		if options.Stdout != nil && s.f.verifyOut != "" {
			_, _ = io.WriteString(options.Stdout, s.f.verifyOut)
		}
		return s.f.verifyErr
	}
	s.f.once.Do(func() {
		if s.f.sessionStarted != nil {
			close(s.f.sessionStarted)
		}
	})
	// The echo is the same contract /bin/cat gives ProcTransport's round-trip
	// test: bytes written to stdin come back on stdout until stdin is closed.
	done := make(chan struct{})
	go func() {
		defer close(done)
		if s.f.sessionEcho && options.Stdin != nil && options.Stdout != nil {
			_, _ = io.Copy(options.Stdout, options.Stdin)
		}
	}()
	select {
	case <-done:
		return s.f.sessionErr
	case <-ctx.Done():
		// A real executor returns when its context is cancelled: deleting the pod
		// ends the stream. The fake must not be the one thing that outruns the
		// teardown ladder.
		return ctx.Err()
	}
}

// newFixture builds the transporter over a fake clientset whose pods come up
// Running (the fake client, unlike a cluster, has no kubelet to do that) and
// records the grace periods its deletes asked for.
type newFixture struct {
	client    *fake.Clientset
	executors *fakeExecutors
	graces    []int64
	mu        sync.Mutex
}

var podsResource = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}

func newTransportFixture(t *testing.T) *newFixture {
	t.Helper()
	fx := &newFixture{
		client: fake.NewClientset(),
		executors: &fakeExecutors{
			verifyOut:      verifiedLine,
			sessionEcho:    true,
			sessionStarted: make(chan struct{}),
		},
	}
	fx.client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		pod, ok := action.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
		if !ok {
			return true, nil, fmt.Errorf("unexpected create object %T", action)
		}
		pod = pod.DeepCopy()
		pod.UID = types.UID("uid-" + pod.Name)
		pod.Status.Phase = corev1.PodRunning
		if err := fx.client.Tracker().Create(podsResource, pod, pod.Namespace); err != nil {
			return true, nil, err
		}
		return true, pod, nil
	})
	fx.client.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		del, ok := action.(k8stesting.DeleteAction)
		if !ok {
			return false, nil, nil
		}
		if opts := del.GetDeleteOptions(); opts.GracePeriodSeconds != nil {
			fx.mu.Lock()
			fx.graces = append(fx.graces, *opts.GracePeriodSeconds)
			fx.mu.Unlock()
		}
		return false, nil, nil // the default reactor performs the delete
	})
	return fx
}

func (fx *newFixture) deleteGraces() []int64 {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	return append([]int64(nil), fx.graces...)
}

func (fx *newFixture) transporter(cfg Config) *PodTransporter {
	cfg = cfg.withDefaults()
	cfg.PollInterval = 5 * time.Millisecond
	return &PodTransporter{
		Client:    fx.client,
		Config:    cfg,
		Executors: fx.executors,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func testConfig() Config {
	return Config{
		Namespace:  "communication-agents",
		Image:      "ghcr.io/dbirks/communication-worker:0.9.0",
		NodeName:   "talos-agent-1",
		Claim:      "communication-workspaces",
		ClaimPaths: []string{"/data/workspaces", "/data/repos", "/sandbox-policy"},
		// nono's HOME and the probe scratch are pod-private.
		LocalPaths:      []string{"/sandbox-home"},
		SandboxHome:     "/sandbox-home",
		SandboxSelfTest: "/sandbox-selftest",
	}
}

func testPlan() acp.LaunchPlan {
	return acp.LaunchPlan{
		Path: "/usr/local/bin/nono",
		Args: []string{"run", "-s", "-p", "/sandbox-policy/attempt.json",
			"--allow", "/data/workspaces/run/abc/home",
			"--read", "/data/repos/abc.git",
			"--read", "/home/worker/.claude",
			"--", "env", "TERM=xterm-256color", "COMMUNICATION_ATTEMPT_ID=9f2c4d6e-1a2b-4c3d-8e9f-0a1b2c3d4e5f", "HOME=/data/workspaces/run/abc/home", "node", "/opt/adapters/pi-acp"},
		Env: []string{
			"PATH=/usr/local/bin:/usr/bin:/bin",
			"HOME=/sandbox-home",
			"CLAUDE_CODE_OAUTH_TOKEN=sk-ant-super-secret-token",
			"OPENAI_API_KEY=sk-collective-super-secret-key",
		},
		Dir: "/data/workspaces/run/abc/repos",
	}
}

func TestPodTransporterCreatesSecretAndPodAndAdoptsTheSecret(t *testing.T) {
	fx := newTransportFixture(t)
	tr, err := fx.transporter(testConfig()).Start(context.Background(), testPlan())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })

	ns := "communication-agents"
	secret, err := fx.client.CoreV1().Secrets(ns).Get(context.Background(), "att-9f2c4d6e-1a2b-4c", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("attempt secret: %v", err)
	}
	if string(secret.Data["CLAUDE_CODE_OAUTH_TOKEN"]) != "sk-ant-super-secret-token" {
		t.Error("the credential did not reach the Secret intact")
	}
	// The WHOLE launch environment is in the Secret, not only the credential-shaped
	// part of it: the exec request that starts the session carries names, so a
	// plain entry has nowhere else to arrive from.
	if len(secret.Data) != len(testPlan().Env) {
		t.Errorf("secret data keys = %v, want all %d entries of the plan's environment", keysOf(secret.Data), len(testPlan().Env))
	}
	for _, kv := range testPlan().Env {
		name, value, _ := strings.Cut(kv, "=")
		if string(secret.Data[name]) != value {
			t.Errorf("secret key %q = %q, want the plan's value", name, string(secret.Data[name]))
		}
	}
	// The owner reference is a patch after the pod create, and it is what makes
	// Kubernetes GC the credential when the pod goes (spike S4).
	if len(secret.OwnerReferences) != 1 {
		t.Fatalf("ownerReferences = %v, want the attempt pod", secret.OwnerReferences)
	}
	ref := secret.OwnerReferences[0]
	if ref.Kind != "Pod" || ref.Name != "att-9f2c4d6e-1a2b-4c" || ref.UID != types.UID("uid-att-9f2c4d6e-1a2b-4c") {
		t.Errorf("owner reference = %+v", ref)
	}

	pod, err := fx.client.CoreV1().Pods(ns).Get(context.Background(), "att-9f2c4d6e-1a2b-4c", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("attempt pod: %v", err)
	}
	if pod.Spec.NodeName != "talos-agent-1" {
		t.Errorf("pod nodeName = %q", pod.Spec.NodeName)
	}
	if pod.Labels[LabelAttempt] != "9f2c4d6e-1a2b-4c3d-8e9f-0a1b2c3d4e5f" {
		t.Errorf("pod attempt label = %q", pod.Labels[LabelAttempt])
	}

	// The grant path the claim does not cover (/home/worker/.claude) got its own
	// volume: nono silently ignores a grant to a path that does not resolve
	// (probe C-FC3), so refusing to mount it would launch a narrower sandbox
	// than the one that was verified.
	mounted := map[string]bool{}
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		mounted[m.MountPath] = true
	}
	for _, want := range []string{"/home/worker/.claude", "/sandbox-selftest", "/data/workspaces", AttemptDir} {
		if !mounted[want] {
			t.Errorf("attempt pod does not mount %s", want)
		}
	}
	if mounted["/data/repos/../workspaces"] {
		t.Error("paths must be cleaned before they become mounts")
	}

	// The execs, in order: the probe first, then the session.
	calls := fx.executors.waitFor(t, 2)
	if !fx.executors.isVerify(calls[0]) {
		t.Errorf("first exec is not the sandbox probe: %v", calls[0].command)
	}
	if fx.executors.isVerify(calls[1]) {
		t.Errorf("second exec is another probe: %v", calls[1].command)
	}
}

func TestPodTransporterRefusesAPodThatDidNotVerify(t *testing.T) {
	for _, tc := range []struct {
		name       string
		verifyOut  string
		verifyErr  error
		wantReason string
	}{
		{name: "verified false", verifyOut: `{"verified":false,"landlock_abi":0,"tcp":false,"detail":"no landlock"}`, wantReason: "not_verified"},
		{name: "abi too low", verifyOut: `{"verified":true,"landlock_abi":3,"tcp":true,"detail":"v3"}`, wantReason: "landlock_abi_below_v4"},
		{name: "tcp withheld", verifyOut: `{"verified":true,"landlock_abi":6,"tcp":false,"detail":"EPERM"}`, wantReason: "tcp_unreachable"},
		{name: "no verdict at all", verifyOut: "", wantReason: "no_verdict"},
		{name: "probe exec fails", verifyErr: errors.New("connection reset"), wantReason: "exec_failed"},
	} {
		fx := newTransportFixture(t)
		fx.executors.verifyOut = tc.verifyOut
		fx.executors.verifyErr = tc.verifyErr
		_, err := fx.transporter(testConfig()).Start(context.Background(), testPlan())
		if err == nil {
			t.Fatalf("%s: Start succeeded; ADR-0082 Decision 3 allows no session in an unverified pod", tc.name)
		}
		var d *acp.Denial
		if !errors.As(err, &d) {
			t.Fatalf("%s: error %v is not an *acp.Denial the worker can journal as sandbox.enforcement_failed", tc.name, err)
		}
		if d.Reason != tc.wantReason {
			t.Errorf("%s: reason = %q, want %q", tc.name, d.Reason, tc.wantReason)
		}
		if d.ChildStarted {
			t.Errorf("%s: no agent process was started", tc.name)
		}
		// The refusal must not leave the pod or its credential behind.
		if _, perr := fx.client.CoreV1().Pods("communication-agents").Get(context.Background(), "att-9f2c4d6e-1a2b-4c", metav1.GetOptions{}); !apierrors.IsNotFound(perr) {
			t.Errorf("%s: attempt pod still exists (%v)", tc.name, perr)
		}
		if _, serr := fx.client.CoreV1().Secrets("communication-agents").Get(context.Background(), "att-9f2c4d6e-1a2b-4c", metav1.GetOptions{}); !apierrors.IsNotFound(serr) {
			t.Errorf("%s: attempt secret still exists (%v)", tc.name, serr)
		}
		// And must not have exec'd the plan.
		for _, c := range fx.executors.recorded() {
			if !fx.executors.isVerify(c) {
				t.Errorf("%s: the plan was exec'd in an unverified pod: %v", tc.name, c.command)
			}
		}
	}
}

func TestPodTransporterRoundTripsStdio(t *testing.T) {
	fx := newTransportFixture(t)
	tr, err := fx.transporter(testConfig()).Start(context.Background(), testPlan())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := tr.Stdin().Write([]byte("hello pod transport\n")); err != nil {
		t.Fatalf("stdin write: %v", err)
	}
	line, err := bufio.NewReader(tr.Stdout()).ReadString('\n')
	if err != nil {
		t.Fatalf("stdout read: %v", err)
	}
	if line != "hello pod transport\n" {
		t.Errorf("stdout = %q, want the echoed line", line)
	}
	if err := tr.Stdin().Close(); err != nil {
		t.Fatalf("stdin close: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- tr.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Wait after a clean exit = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after stdin EOF")
	}
	// The pod outlives the exec that rode it, so Wait must retire it — otherwise
	// every finished attempt leaves a running container holding the workspace.
	waitForPodGone(t, fx.client, "att-9f2c4d6e-1a2b-4c")
}

func TestPodTransporterWaitReportsExitCode(t *testing.T) {
	fx := newTransportFixture(t)
	fx.executors.sessionEcho = false
	fx.executors.sessionErr = kexec.CodeExitError{Err: errors.New("command terminated with exit code 137"), Code: 137}
	tr, err := fx.transporter(testConfig()).Start(context.Background(), testPlan())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	err = tr.Wait()
	if err == nil {
		t.Fatal("Wait reported success for an exec that exited 137")
	}
	var exit *ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("Wait error %v is not an *ExitError", err)
	}
	if exit.Code != 137 {
		t.Errorf("exit code = %d, want 137", exit.Code)
	}
	if !strings.Contains(err.Error(), "att-9f2c4d6e-1a2b-4c") {
		t.Errorf("exit error does not name the pod: %v", err)
	}
}

func TestPodTransporterSignalDeletesThePod(t *testing.T) {
	fx := newTransportFixture(t)
	tr, err := fx.transporter(testConfig()).Start(context.Background(), testPlan())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := tr.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	if graces := fx.deleteGraces(); len(graces) != 1 || graces[0] != 5 {
		t.Errorf("SIGTERM deleted with graces %v, want [5]", graces)
	}
	waitForPodGone(t, fx.client, "att-9f2c4d6e-1a2b-4c")

	// The next rung must still be served: the ladder asks for SIGKILL when the
	// first deletion did not land in time.
	if err := tr.Signal(syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL: %v", err)
	}
	if graces := fx.deleteGraces(); len(graces) != 2 || graces[1] != 0 {
		t.Errorf("SIGKILL deleted with graces %v, want [5 0]", graces)
	}
	// An arbitrary signal has no pod-shaped meaning, and saying so beats pretending.
	if err := tr.Signal(syscall.SIGUSR1); err == nil {
		t.Error("SIGUSR1 reported success; a pod transport cannot deliver it")
	}
	// The Secret goes with the pod by GC, so the transport never deletes it
	// directly on the happy path — but the owner reference is in place.
	secret, serr := fx.client.CoreV1().Secrets("communication-agents").Get(context.Background(), "att-9f2c4d6e-1a2b-4c", metav1.GetOptions{})
	if serr == nil && len(secret.OwnerReferences) == 0 {
		t.Error("GC cannot collect a Secret with no owner reference")
	}
}

func TestPodTransporterWaitAfterSignalDoesNotHang(t *testing.T) {
	// The handle's ladder is: SIGTERM, wait, SIGKILL, bounded reap. A transport
	// whose Wait only returned when the stream ended naturally would park the
	// worker's turn loop behind a pod that is already deleted (the exact wedge
	// that stopped the lab's worker in run 41789603709).
	fx := newTransportFixture(t)
	tr, err := fx.transporter(testConfig()).Start(context.Background(), testPlan())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- tr.Wait() }()
	if err := tr.Signal(syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL: %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after the pod was deleted")
	}
}

func TestPodTransporterCloseIsIdempotentAndRetiresThePod(t *testing.T) {
	fx := newTransportFixture(t)
	tr, err := fx.transporter(testConfig()).Start(context.Background(), testPlan())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := tr.Close(); err != nil {
			t.Fatalf("Close #%d: %v", i+1, err)
		}
	}
	if graces := fx.deleteGraces(); len(graces) != 1 {
		t.Errorf("Close deleted %d times, want one deletion", len(graces))
	}
	waitForPodGone(t, fx.client, "att-9f2c4d6e-1a2b-4c")
}

func TestPodTransporterWaitsForRunningAndSurfacesEvents(t *testing.T) {
	fx := newTransportFixture(t)
	// A pod that never starts: the fake client keeps it Pending, as a cluster with
	// an unsatisfiable claim would.
	fx.client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		pod := action.(k8stesting.CreateAction).GetObject().(*corev1.Pod).DeepCopy()
		pod.UID = types.UID("uid-" + pod.Name)
		pod.Status.Phase = corev1.PodPending
		if err := fx.client.Tracker().Create(podsResource, pod, pod.Namespace); err != nil {
			return true, nil, err
		}
		return true, pod, nil
	})
	if err := fx.client.Tracker().Add(&corev1.Event{
		ObjectMeta: metav1.ObjectMeta{Name: "att-ev", Namespace: "communication-agents"},
		InvolvedObject: corev1.ObjectReference{
			Kind: "Pod", Name: "att-9f2c4d6e-1a2b-4c", Namespace: "communication-agents",
		},
		Reason:  "FailedMount",
		Type:    "Warning",
		Message: `unable to attach data of volume communication-workspaces`,
	}); err != nil {
		t.Fatalf("seed event: %v", err)
	}
	cfg := testConfig()
	cfg.ReadyTimeout = 60 * time.Millisecond
	cfg.PollInterval = 5 * time.Millisecond
	_, err := fx.transporter(cfg).Start(context.Background(), testPlan())
	if err == nil {
		t.Fatal("Start succeeded on a pod that never ran")
	}
	var d *acp.Denial
	if !errors.As(err, &d) {
		t.Fatalf("error %v is not an *acp.Denial", err)
	}
	if d.Reason != "timeout" {
		t.Errorf("reason = %q, want timeout", d.Reason)
	}
	if !strings.Contains(d.Message, "FailedMount") {
		t.Errorf("the refusal does not surface the pod's events, so an operator has nothing to read: %s", d.Message)
	}
	waitForPodGone(t, fx.client, "att-9f2c4d6e-1a2b-4c")
}

func TestPodTransporterRefusesAMissingPlan(t *testing.T) {
	fx := newTransportFixture(t)
	tr := fx.transporter(testConfig())

	// No environment is the ADR-0019 D1 leak, refused the same way the local
	// transport refuses it.
	if _, err := tr.Start(context.Background(), acp.LaunchPlan{Path: "nono", Dir: "/x"}); err == nil {
		t.Error("a plan with no environment must be refused")
	} else if !strings.Contains(err.Error(), "never inherit os.Environ()") {
		t.Errorf("environment refusal reads %q", err)
	}

	// A plan with no attempt identity cannot be named, and an anonymous pod is an
	// unauditable one.
	orphan := testPlan()
	var kept []string
	for _, a := range orphan.Args {
		if strings.HasPrefix(a, EnvAttemptID+"=") {
			continue
		}
		kept = append(kept, a)
	}
	orphan.Args = kept
	orphan.Dir = "/data/workspaces/run/abc/repos"
	if _, err := tr.Start(context.Background(), orphan); err == nil {
		t.Error("a plan with no attempt id must be refused rather than named at random")
	}

	// A config that cannot place a pod fails before any API call.
	broken := testConfig()
	broken.NodeName = ""
	if _, err := fx.transporter(broken).Start(context.Background(), testPlan()); err == nil {
		t.Error("a launcher with no node name must refuse to start a pod")
	} else if !strings.Contains(err.Error(), "COMMUNICATION_AGENT_POD_NODE") {
		t.Errorf("error %q does not name the missing variable", err)
	}
	if len(fx.executors.recorded()) != 0 {
		t.Error("the refused configs still reached the API")
	}
}

func TestSessionCommandCarriesNamesAndPathsOnly(t *testing.T) {
	cmd, err := SessionCommand(testPlan())
	if err != nil {
		t.Fatalf("SessionCommand: %v", err)
	}
	// The shape ADR-0082 Decision 6 names: the in-pod wrapper, the directory its
	// environment was delivered to, the working directory, and then the plan's own
	// argv after a `--` that ends the wrapper's flag parsing.
	want := []string{
		"communication", "pod-exec",
		"--env-dir", EnvDir,
		"--cwd", "/data/workspaces/run/abc/repos",
		"--", "/usr/local/bin/nono",
	}
	if got := cmd[:len(want)]; strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("argv head = %q, want %q", got, want)
	}
	// Everything after it is the plan's argv, verbatim: the grant paths and the
	// `env` hop the worker journalled are what the pod runs.
	if got := strings.Join(cmd[len(want):], " "); got != strings.Join(testPlan().Args, " ") {
		t.Errorf("argv tail = %q, want the plan's args", got)
	}
	// No value from the environment is anywhere in it — not the credentials, and
	// not the plain entries the `sh -c` script used to put on the command line.
	joined := strings.Join(cmd, "\n")
	for _, kv := range testPlan().Env {
		_, value, _ := strings.Cut(kv, "=")
		if value != "" && strings.Contains(joined, value) {
			t.Errorf("the exec request carries an environment value (%q):\n%s", value, joined)
		}
	}
}

// TestExecRequestURLCarriesNoLaunchValue is the same rule asserted on the request
// the launcher actually sends: `pods/exec` puts its argv in the URL's query, and
// apiserver audit records the URL, so the URL is the leak surface (ADR-0082
// Decision 6). The plan below carries a secret named SECRET, value s3cr3t.
func TestExecRequestURLCarriesNoLaunchValue(t *testing.T) {
	fx := newTransportFixture(t)
	plan := testPlan()
	plan.Env = append(plan.Env, "SECRET=s3cr3t")

	files, err := EnvFiles(plan.Env)
	if err != nil {
		t.Fatalf("EnvFiles: %v", err)
	}
	cmd, err := SessionCommand(plan)
	if err != nil {
		t.Fatalf("SessionCommand: %v", err)
	}

	rc, err := rest.RESTClientFor(&rest.Config{
		Host:                 "http://127.0.0.1:8080",
		GroupVersion:         &corev1.SchemeGroupVersion,
		NegotiatedSerializer: scheme.Codecs.WithoutConversion(),
	})
	if err != nil {
		t.Fatalf("rest client for the exec url: %v", err)
	}
	factory := &RESTExecutors{Client: clientsetWithRESTClient{Interface: fx.client, rc: rc}, RESTConfig: &rest.Config{Host: "http://127.0.0.1:8080"}}
	rawURL, err := factory.ExecRequestURL("communication-agents", "att-9f2c4d6e-1a2b-4c", cmd, true)
	if err != nil {
		t.Fatalf("ExecRequestURL: %v", err)
	}
	// The probe streams no stdin, so its exec must not ask for one: over SPDY
	// a requested stdin that never opens hangs the exec (kind's chat pod).
	probeURL, err := factory.ExecRequestURL("communication-agents", "att-9f2c4d6e-1a2b-4c", VerifyCommand, false)
	if err != nil {
		t.Fatalf("ExecRequestURL (probe): %v", err)
	}
	if strings.Contains(probeURL, "stdin=true") {
		t.Errorf("the probe exec requests stdin: %s", probeURL)
	}
	if !strings.Contains(rawURL, "stdin=true") {
		t.Errorf("the session exec does not request stdin: %s", rawURL)
	}
	decoded := rawURL
	if unescaped, err := url.QueryUnescape(rawURL); err == nil {
		decoded = unescaped
	}
	for _, needle := range []string{"s3cr3t", "sk-ant-super-secret-token", "sk-collective-super-secret-key"} {
		if strings.Contains(decoded, needle) {
			t.Errorf("the exec request carries the value %q:\n%s", needle, decoded)
		}
	}
	// What it does carry: the wrapper, the delivery directory, and the plan's own
	// program. Anything else in the query is kubelet plumbing.
	for _, needle := range []string{"pod-exec", "--env-dir", "--cwd", EnvDir, "command="} {
		if !strings.Contains(decoded, needle) {
			t.Errorf("the exec request lost %q:\n%s", needle, decoded)
		}
	}
	// And the Secret holds what the request does not, under the name, at the
	// `env/<NAME>` path the pod projects.
	secret, err := BuildSecret("9f2c4d6e-1a2b-4c3d-8e9f-0a1b2c3d4e5f", "communication-agents", files)
	if err != nil {
		t.Fatalf("BuildSecret: %v", err)
	}
	if string(secret.Data["SECRET"]) != "s3cr3t" {
		t.Errorf("secret data = %v, want the plan's SECRET value", keysOf(secret.Data))
	}
	pod, err := PodInput{
		AttemptID: "9f2c4d6e-1a2b-4c3d-8e9f-0a1b2c3d4e5f", Namespace: "communication-agents",
		Image: "img", NodeName: "n", Claim: "c", ClaimPaths: []string{"/data/workspaces"},
		SandboxHome: "/sandbox-home", SandboxSelfTest: "/sandbox-selftest",
		LocalPaths: []string{"/sandbox-home", "/sandbox-selftest"},
		EnvNames:   EnvFileNames(files),
	}.Pod()
	if err != nil {
		t.Fatalf("Pod: %v", err)
	}
	projected := map[string]string{}
	for _, v := range pod.Spec.Volumes {
		if v.Secret == nil {
			continue
		}
		for _, it := range v.Secret.Items {
			projected[it.Key] = it.Path
		}
	}
	if projected["SECRET"] != EnvFileDir+"/SECRET" {
		t.Errorf("secret key SECRET projects to %q, want the file env/SECRET", projected["SECRET"])
	}
	if got := EnvFilePath("SECRET"); got != "/run/attempt/env/SECRET" {
		t.Errorf("the wrapper reads %q, want /run/attempt/env/SECRET", got)
	}
	// The pod spec itself stays clean too: it references the Secret by name.
	if strings.Contains(fmt.Sprint(pod.Spec), "s3cr3t") {
		t.Error("the pod spec carries a launch value")
	}
}

// clientsetWithRESTClient gives the fake clientset a REST client real enough to
// build a request URL with — the fake's own CoreV1().RESTClient() is nil, and the
// URL is exactly the thing under test.
type clientsetWithRESTClient struct {
	kubernetes.Interface
	rc rest.Interface
}

func (c clientsetWithRESTClient) CoreV1() corev1client.CoreV1Interface {
	return coreV1WithRESTClient{CoreV1Interface: c.Interface.CoreV1(), rc: c.rc}
}

type coreV1WithRESTClient struct {
	corev1client.CoreV1Interface
	rc rest.Interface
}

func (c coreV1WithRESTClient) RESTClient() rest.Interface { return c.rc }

func TestSessionCommandRefusesAnUnusablePlan(t *testing.T) {
	for _, tc := range []struct {
		name string
		plan acp.LaunchPlan
		want string
	}{
		{"no path", acp.LaunchPlan{Dir: "/x"}, "names no executable"},
		{"flag-shaped path", acp.LaunchPlan{Path: "-lc", Dir: "/x"}, "looks like a flag"},
		{"no cwd", acp.LaunchPlan{Path: "nono"}, "no working directory"},
		{"cwd the exec request cannot carry", acp.LaunchPlan{Path: "nono", Dir: "/work; rm -rf /"}, "cannot be carried"},
		{"cwd with a space", acp.LaunchPlan{Path: "nono", Dir: "/work dirs/abc"}, "cannot be carried"},
	} {
		if _, err := SessionCommand(tc.plan); err == nil {
			t.Errorf("%s: SessionCommand accepted the plan", tc.name)
		} else if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %q does not mention %q", tc.name, err, tc.want)
		}
	}
}

func waitForPodGone(t *testing.T, client *fake.Clientset, name string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_, err := client.CoreV1().Pods("communication-agents").Get(context.Background(), name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("attempt pod %s still exists after the transport retired it", name)
}

func commandsOf(calls []fakeCall) []string {
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		out = append(out, strings.Join(c.command, " "))
	}
	return out
}

func TestPodKeyFromPlanPrefersAttemptsThenFallsBackToConversation(t *testing.T) {
	// The attempt identity wins even when the plan also carries a conversation
	// id: a pipeline attempt keeps ADR-0082's per-attempt pod.
	both := testPlan()
	both.Env = append(both.Env, EnvConversationID+"=01a25456-0000-7000-8000-00000000abcd")
	key, err := PodKeyFromPlan(both)
	if err != nil {
		t.Fatalf("PodKeyFromPlan: %v", err)
	}
	if key.Kind != PodKindAttempt || key.ID != "9f2c4d6e-1a2b-4c3d-8e9f-0a1b2c3d4e5f" {
		t.Errorf("PodKeyFromPlan = %+v, want attempt 9f2c4d6e-…", key)
	}

	// An attempts/<id> working directory also names an attempt pod, attempt
	// rules over conversation env.
	attemptsDir := acp.LaunchPlan{
		Dir: "/data/workspaces/run/abc/repos/attempts/xyz",
		Env: []string{EnvConversationID + "=01a25456-0000-7000-8000-00000000abcd"},
	}
	key, err = PodKeyFromPlan(attemptsDir)
	if err != nil {
		t.Fatalf("PodKeyFromPlan: %v", err)
	}
	if key.Kind != PodKindAttempt || key.ID != "xyz" {
		t.Errorf("PodKeyFromPlan = %+v, want attempt xyz", key)
	}

	// A chat launch carries the conversation id only (Env, not Args): the pod
	// is the conversation's.
	chat := testPlan()
	var kept []string
	for _, a := range chat.Args {
		if !strings.HasPrefix(a, EnvAttemptID+"=") {
			kept = append(kept, a)
		}
	}
	chat.Args = kept
	chat.Dir = "/data/workspaces/run/abc/repos"
	chat.Env = append(chat.Env, EnvConversationID+"=01A25456-0000-7000-8000-00000000ABCD")
	key, err = PodKeyFromPlan(chat)
	if err != nil {
		t.Fatalf("PodKeyFromPlan: %v", err)
	}
	if key.Kind != PodKindConversation || key.ID != "01A25456-0000-7000-8000-00000000ABCD" {
		t.Errorf("PodKeyFromPlan = %+v, want conversation 01A25456-…", key)
	}

	// Neither identity: refusal naming both variables.
	neither := testPlan()
	kept = nil
	for _, a := range neither.Args {
		if !strings.HasPrefix(a, EnvAttemptID+"=") {
			kept = append(kept, a)
		}
	}
	neither.Args = kept
	neither.Dir = "/data/workspaces/run/abc/repos"
	_, err = PodKeyFromPlan(neither)
	if err == nil {
		t.Fatal("a plan with no identity must be refused")
	}
	for _, want := range []string{EnvAttemptID, EnvConversationID} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not mention %s", err, want)
		}
	}
}

// envPreparePlan is a `communication env-prepare` launch (ADR-0093, Dogfood
// D3): the plan carries only COMMUNICATION_ENV_PREPARE_ID (Env), no attempt or
// conversation id, and grants the repository it prepares read-only.
func envPreparePlan() acp.LaunchPlan {
	return acp.LaunchPlan{
		Path: "/usr/local/bin/nono",
		Args: []string{"run", "-s",
			"--read", "/data/repos/m1.git",
			"--allow", "/data/workspaces/envprep/home",
			"--", "communication", "env-prepare", "--repo", "/data/repos/m1.git"},
		Env: []string{
			"PATH=/usr/local/bin:/usr/bin:/bin",
			"HOME=/sandbox-home",
			EnvPrepareID + "=01A25456-0000-7000-8000-00000000ENV0",
		},
		Dir: "/data/workspaces/envprep",
	}
}

func TestPodKeyFromPlanEnvironmentKind(t *testing.T) {
	// The attempt id wins over the env-prepare id: a plan carrying an attempt
	// identity is never an environment pod.
	both := envPreparePlan()
	both.Env = append(both.Env, EnvAttemptID+"=9f2c4d6e-1a2b-4c3d-8e9f-0a1b2c3d4e5f")
	key, err := PodKeyFromPlan(both)
	if err != nil {
		t.Fatalf("PodKeyFromPlan: %v", err)
	}
	if key.Kind != PodKindAttempt || key.ID != "9f2c4d6e-1a2b-4c3d-8e9f-0a1b2c3d4e5f" {
		t.Errorf("PodKeyFromPlan = %+v, want attempt 9f2c4d6e-…", key)
	}

	// The conversation id wins over the env-prepare id.
	chat := envPreparePlan()
	chat.Env = append(chat.Env, EnvConversationID+"=01a25456-0000-7000-8000-00000000abcd")
	key, err = PodKeyFromPlan(chat)
	if err != nil {
		t.Fatalf("PodKeyFromPlan: %v", err)
	}
	if key.Kind != PodKindConversation || key.ID != "01a25456-0000-7000-8000-00000000abcd" {
		t.Errorf("PodKeyFromPlan = %+v, want conversation 01a25456-…", key)
	}

	// The env-prepare id alone: the environment kind, and the id survives
	// verbatim (the name normalisation happens at object-name time).
	key, err = PodKeyFromPlan(envPreparePlan())
	if err != nil {
		t.Fatalf("PodKeyFromPlan: %v", err)
	}
	if key.Kind != PodKindEnvironment || key.ID != "01A25456-0000-7000-8000-00000000ENV0" {
		t.Errorf("PodKeyFromPlan = %+v, want environment 01A25456-…ENV0", key)
	}

	// The env-prepare id is found in Env only: a plan carrying it in argv
	// alone is not an environment pod, and the refusal names all three
	// variables.
	argvOnly := envPreparePlan()
	var env []string
	for _, kv := range argvOnly.Env {
		if !strings.HasPrefix(kv, EnvPrepareID+"=") {
			env = append(env, kv)
		}
	}
	argvOnly.Env = env
	argvOnly.Args = append(argvOnly.Args, EnvPrepareID+"=01A25456-0000-7000-8000-00000000ENV0")
	_, err = PodKeyFromPlan(argvOnly)
	if err == nil {
		t.Fatal("a plan carrying the env-prepare id in argv only was accepted")
	}
	for _, want := range []string{EnvAttemptID, EnvConversationID, EnvPrepareID} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not mention %s", err, want)
		}
	}
}

// Start builds the environment pod: named `env-<32hex>` from the plan's
// COMMUNICATION_ENV_PREPARE_ID, labelled communication.dev/environment, with a
// Secret named like the pod, and carrying the claim subtrees rather than the
// claim roots — exactly as a conversation pod does.
func TestPodTransporterLaunchesAnEnvironmentPod(t *testing.T) {
	fx := newTransportFixture(t)
	tr, err := fx.transporter(testConfig()).Start(context.Background(), envPreparePlan())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })

	name := "env-01a2545600007000800000000000env0"
	pod, err := fx.client.CoreV1().Pods("communication-agents").Get(context.Background(),
		name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("environment pod: %v", err)
	}
	if pod.Labels[LabelEnvironment] != "01a25456-0000-7000-8000-00000000env0" {
		t.Errorf("environment label = %q", pod.Labels[LabelEnvironment])
	}
	if _, ok := pod.Labels[LabelAttempt]; ok {
		t.Error("the environment pod carries the attempt label")
	}
	if _, ok := pod.Labels[LabelConversation]; ok {
		t.Error("the environment pod carries the conversation label")
	}

	// The claim view is the grants, not the roots (ADR-0092 Decision 3, the
	// same rule the conversation pods ride).
	granted := map[string]corev1.VolumeMount{}
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		if m.Name == VolumeWorkspace {
			granted[m.MountPath] = m
		}
	}
	if len(granted) != 2 {
		t.Errorf("claim mounts = %v, want the prepared repo and the env-prep directory only", granted)
	}
	for _, root := range testConfig().ClaimPaths {
		if _, ok := granted[root]; ok {
			t.Errorf("the environment pod mounts the claim root %s whole", root)
		}
	}
	if m := granted["/data/repos/m1.git"]; m.SubPath != "repos/m1.git" || !m.ReadOnly {
		t.Errorf("repo mount = %+v, want read-only at subPath repos/m1.git", m)
	}
	if m := granted["/data/workspaces/envprep/home"]; m.SubPath != "workspaces/envprep/home" || m.ReadOnly {
		t.Errorf("env-prep directory mount = %+v, want writable at subPath workspaces/envprep/home", m)
	}

	// The Secret is named like the pod, labelled with the environment identity
	// and adopted into the pod by ownerReference.
	secret, err := fx.client.CoreV1().Secrets("communication-agents").Get(context.Background(),
		name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("environment secret: %v", err)
	}
	if secret.Labels[LabelEnvironment] != "01a25456-0000-7000-8000-00000000env0" {
		t.Errorf("secret environment label = %q", secret.Labels[LabelEnvironment])
	}
	if _, ok := secret.Labels[LabelAttempt]; ok {
		t.Error("the environment secret carries the attempt label")
	}
	if len(secret.OwnerReferences) != 1 || secret.OwnerReferences[0].Name != name ||
		string(secret.OwnerReferences[0].UID) != "uid-"+name {
		t.Errorf("secret ownerReferences = %+v, want the pod %s", secret.OwnerReferences, name)
	}
}

// chatPlan is a conversation launch: the plan's own chat directory and the
// project's mirror granted, no attempt identity (ADR-0092 Decision 1).
func chatPlan() acp.LaunchPlan {
	plan := acp.LaunchPlan{
		Path: "/usr/local/bin/nono",
		Args: []string{"run", "-s",
			"--allow", "/ws/C1",
			"--allow", "/ws/C1/home",
			"--read", "/repos/m1.git",
			"--read", "/opt/toolchain",
			"--", "env", "HOME=/ws/C1/home", "node", "/opt/adapters/pi-acp"},
		Env: []string{
			"PATH=/usr/local/bin:/usr/bin:/bin",
			"HOME=/sandbox-home",
			EnvConversationID + "=01A25456-0000-7000-8000-00000000abcd",
		},
		Dir: "/ws/C1",
	}
	return plan
}

// A chat pod's claim view is the grants, not the roots: /ws and /repos are claim
// roots but are never mounted, and a grant outside every root (/opt/toolchain) is
// not a claim mount at all (ADR-0092 Decision 3).
func TestClaimGrantMountsAreTheGrantedSubtreesOnly(t *testing.T) {
	mounts, err := claimGrantMounts(chatPlan(), []string{"/ws", "/repos"})
	if err != nil {
		t.Fatalf("claimGrantMounts: %v", err)
	}
	got := map[string]ClaimMount{}
	for _, m := range mounts {
		if _, dup := got[m.Path]; dup {
			t.Errorf("claim mount %q appears twice", m.Path)
		}
		got[m.Path] = m
	}
	if len(mounts) != 2 {
		t.Errorf("claim mounts = %+v, want exactly the chat directory and the mirror", mounts)
	}
	for _, want := range []ClaimMount{
		{Path: "/ws/C1", SubPath: "ws/C1"},
		{Path: "/repos/m1.git", SubPath: "repos/m1.git", ReadOnly: true},
	} {
		g, ok := got[want.Path]
		if !ok {
			t.Errorf("no claim mount at %s in %+v", want.Path, mounts)
			continue
		}
		if g.SubPath != want.SubPath {
			t.Errorf("mount %s has subPath %q, want %q", want.Path, g.SubPath, want.SubPath)
		}
		if g.ReadOnly != want.ReadOnly {
			t.Errorf("mount %s ReadOnly = %t, want %t", want.Path, g.ReadOnly, want.ReadOnly)
		}
	}
	if _, ok := got["/opt/toolchain"]; ok {
		t.Error("a grant outside every claim root must not become a claim mount")
	}
	for _, root := range []string{"/ws", "/repos"} {
		if _, ok := got[root]; ok {
			t.Errorf("the claim root %s is mounted whole: the chat pod would see every other chat's clone", root)
		}
	}
}

// A writable grant nested inside a read-only one is kept writable: the mount is
// the outermost path, but the plan said the subtree is writable and a sandbox
// narrower than the verified one is a refusal, not a surprise.
func TestClaimGrantMountsKeepAWritableGrantWritable(t *testing.T) {
	plan := acp.LaunchPlan{
		Args: []string{"--read", "/ws/C1", "--allow", "/ws/C1/x"},
	}
	mounts, err := claimGrantMounts(plan, []string{"/ws"})
	if err != nil {
		t.Fatalf("claimGrantMounts: %v", err)
	}
	if len(mounts) != 1 || mounts[0].Path != "/ws/C1" || mounts[0].ReadOnly {
		t.Errorf("claim mounts = %+v, want one writable mount at /ws/C1", mounts)
	}

	// The same path granted twice: writable wins, whatever the order.
	again, err := claimGrantMounts(acp.LaunchPlan{Args: []string{"--allow", "/ws/C1", "--read", "/ws/C1"}}, []string{"/ws"})
	if err != nil {
		t.Fatalf("claimGrantMounts: %v", err)
	}
	if len(again) != 1 || again[0].ReadOnly {
		t.Errorf("claim mounts = %+v, want one writable mount: a repeated writable grant stays writable", again)
	}

	// A grant exactly AT a claim root mounts that root's own directory, which is
	// the whole root — but only for the chat that was granted it.
	whole, err := claimGrantMounts(acp.LaunchPlan{Args: []string{"--allow", "/ws"}}, []string{"/ws", "/repos"})
	if err != nil {
		t.Fatalf("claimGrantMounts: %v", err)
	}
	if len(whole) != 1 || whole[0].Path != "/ws" || whole[0].SubPath != "ws" || whole[0].ReadOnly {
		t.Errorf("claim mounts = %+v, want one writable mount at /ws with subPath ws", whole)
	}

	// A grant flag with no path after it is the worker's own malformed argv.
	if _, err := claimGrantMounts(acp.LaunchPlan{Args: []string{"--allow"}}, []string{"/ws"}); err == nil {
		t.Error("a grant flag carrying no path was accepted")
	}
}

// The rendered conversation pod carries those subtrees and nothing else of the
// claim: no mount at the claim roots, and the mirror read-only.
func TestConversationPodCarriesClaimSubtreesNotClaimRoots(t *testing.T) {
	mounts, err := claimGrantMounts(chatPlan(), []string{"/ws", "/repos"})
	if err != nil {
		t.Fatalf("claimGrantMounts: %v", err)
	}
	in := sampleInput()
	in.AttemptID = ""
	in.ConversationID = "01A25456-0000-7000-8000-00000000ABCD"
	in.ClaimPaths = nil
	in.ClaimMounts = mounts
	// Start pairs the claim mounts with a pod-private emptyDir for every grant
	// outside a claim root (uncoveredGrantPaths); the plan's toolchain grant is
	// one such path.
	in.LocalPaths = []string{"/sandbox-home", "/sandbox-selftest", "/opt/toolchain"}
	pod, err := in.Pod()
	if err != nil {
		t.Fatalf("Pod: %v", err)
	}
	seen := map[string]corev1.VolumeMount{}
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		if m.Name == VolumeWorkspace {
			seen[m.MountPath] = m
		}
	}
	if len(seen) != 2 {
		t.Errorf("claim mounts in the pod = %v, want exactly the two granted subtrees", seen)
	}
	for _, root := range []string{"/ws", "/repos"} {
		if _, ok := seen[root]; ok {
			t.Errorf("the conversation pod mounts the claim root %s whole", root)
		}
	}
	if m, ok := seen["/ws/C1"]; !ok || m.SubPath != "ws/C1" || m.ReadOnly {
		t.Errorf("chat directory mount = %+v: writable, subPath ws/C1", m)
	}
	if m, ok := seen["/repos/m1.git"]; !ok || !m.ReadOnly || m.SubPath != "repos/m1.git" {
		t.Errorf("mirror mount = %+v: read-only at subPath repos/m1.git", m)
	}
	// The grant outside every claim root is still served, by a pod-private
	// directory: nono ignores a grant that resolves to nothing (probe C-FC3).
	private := map[string]bool{}
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		private[m.MountPath] = true
	}
	if !private["/opt/toolchain"] {
		t.Error("the toolchain grant is not mounted anywhere: the probe would verify a narrower sandbox")
	}
}

// Start builds that conversation pod, and leaves the attempt pod's whole-root
// mounts alone (ADR-0082 Decision 4 vs ADR-0092 Decision 3).
func TestPodTransporterGrantsClaimSubtreesToAConversationPod(t *testing.T) {
	fx := newTransportFixture(t)
	cfg := testConfig()
	cfg.ClaimPaths = []string{"/ws", "/repos"}
	tr, err := fx.transporter(cfg).Start(context.Background(), chatPlan())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })

	pod, err := fx.client.CoreV1().Pods("communication-agents").Get(context.Background(),
		"chat-01a2545600007000800000000000abcd", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("conversation pod: %v", err)
	}
	granted := map[string]corev1.VolumeMount{}
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		if m.Name == VolumeWorkspace {
			granted[m.MountPath] = m
		}
	}
	if len(granted) != 2 {
		t.Errorf("claim mounts = %v, want the chat directory and the mirror only", granted)
	}
	for _, root := range cfg.ClaimPaths {
		if _, ok := granted[root]; ok {
			t.Errorf("the conversation pod mounts %s whole", root)
		}
	}
	if m := granted["/ws/C1"]; m.SubPath != "ws/C1" || m.ReadOnly {
		t.Errorf("chat directory mount = %+v, want subPath ws/C1 and writable", m)
	}
	if m := granted["/repos/m1.git"]; m.SubPath != "repos/m1.git" || !m.ReadOnly {
		t.Errorf("mirror mount = %+v, want subPath repos/m1.git and read-only", m)
	}

	// The attempt pod is unchanged: it still mounts each configured root whole.
	attempt, err := fx.transporter(testConfig()).Start(context.Background(), testPlan())
	if err != nil {
		t.Fatalf("Start attempt: %v", err)
	}
	t.Cleanup(func() { _ = attempt.Close() })
	whole, err := fx.client.CoreV1().Pods("communication-agents").Get(context.Background(),
		"att-9f2c4d6e-1a2b-4c", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("attempt pod: %v", err)
	}
	for _, root := range testConfig().ClaimPaths {
		found := false
		for _, m := range whole.Spec.Containers[0].VolumeMounts {
			if m.Name == VolumeWorkspace && m.MountPath == root && m.SubPath == path.Base(root) && !m.ReadOnly {
				found = true
			}
		}
		if !found {
			t.Errorf("the attempt pod no longer mounts the claim root %s whole (subPath %s, writable)", root, path.Base(root))
		}
	}
}

// ADR-0093: the prepared environment's two roots are covered by the toolchain
// claim when one is configured, so a grant under either gets no pod-private
// emptyDir (an empty directory where the worker verified a populated store is
// the narrower-sandbox leak uncoveredGrantPaths exists to close). Without the
// claim the behaviour is unchanged: both roots are uncovered.
func TestUncoveredGrantPathsTreatsTheToolchainClaimAsCovered(t *testing.T) {
	plan := testPlan()
	plan.Args = append(plan.Args,
		"--read", "/nix/store",
		"--read", "/toolchains/mise/installs/go",
	)
	toolchainGrants := []string{"/nix/store", "/toolchains/mise/installs/go"}

	unset := uncoveredGrantPaths(plan, testConfig())
	for _, want := range toolchainGrants {
		if !containsString(unset, want) {
			t.Errorf("without a toolchain claim, %s is not uncovered: %v (an uncovered grant gets a pod-private emptyDir as before)", want, unset)
		}
	}

	cfg := testConfig()
	cfg.ToolchainClaim = "node-toolchains-agent-1"
	covered := uncoveredGrantPaths(plan, cfg)
	for _, got := range covered {
		for _, root := range []string{ToolchainNixPath, ToolchainDir} {
			if got == root || strings.HasPrefix(got, root+"/") {
				t.Errorf("with a toolchain claim, %s is still uncovered: %v (the claim serves it read-only, so no emptyDir)", got, covered)
			}
		}
	}
}

// Start serves the plan's toolchain grants from the claim: the created pod
// carries the toolchain volume, the two read-only mounts, and no pod-private
// emptyDir at the granted subtrees.
func TestPodTransporterServesToolchainGrantsFromTheClaim(t *testing.T) {
	fx := newTransportFixture(t)
	cfg := testConfig()
	cfg.ToolchainClaim = "node-toolchains-agent-1"
	plan := testPlan()
	plan.Args = append(plan.Args,
		"--read", "/nix/store",
		"--read", "/toolchains/mise/installs/go",
	)
	tr, err := fx.transporter(cfg).Start(context.Background(), plan)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })

	pod, err := fx.client.CoreV1().Pods("communication-agents").Get(context.Background(),
		"att-9f2c4d6e-1a2b-4c", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("attempt pod: %v", err)
	}
	vols := map[string]corev1.Volume{}
	for _, v := range pod.Spec.Volumes {
		vols[v.Name] = v
	}
	if v, ok := vols[VolumeToolchains]; !ok || v.PersistentVolumeClaim == nil || v.PersistentVolumeClaim.ClaimName != "node-toolchains-agent-1" {
		t.Errorf("toolchain volume = %+v, want the PVC %q", vols[VolumeToolchains], "node-toolchains-agent-1")
	}
	mounts := map[string]corev1.VolumeMount{}
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		mounts[m.MountPath] = m
	}
	for wantPath, wantSub := range map[string]string{ToolchainNixPath: "nix", ToolchainDir: "toolchains"} {
		m, ok := mounts[wantPath]
		if !ok || m.Name != VolumeToolchains || m.SubPath != wantSub || !m.ReadOnly {
			t.Errorf("toolchain mount at %s = %+v (ok=%t), want %s subPath %s read-only", wantPath, m, ok, VolumeToolchains, wantSub)
		}
	}
	for _, p := range []string{"/nix/store", "/toolchains/mise/installs/go"} {
		if m, ok := mounts[p]; ok {
			t.Errorf("grant %s is served by a pod-private mount %+v: the claim already covers it, so it must get no emptyDir", p, m)
		}
	}
}

func containsString(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// TestPodKeyFromPlanFindsTheConversationInArgv: a nono-wrapped chat launch
// binds the adapter env into argv, so the conversation id is found there.
func TestPodKeyFromPlanFindsTheConversationInArgv(t *testing.T) {
	plan := acp.LaunchPlan{
		Path: "/usr/local/bin/nono",
		Env:  []string{"PATH=/usr/bin"},
		Args: []string{"run", "-s", "--", "env", "COMMUNICATION_CONVERSATION_ID=01a25533-3c09-7da4-8ecd-40bea883a1da", "pi-acp"},
	}
	key, err := PodKeyFromPlan(plan)
	if err != nil || key.Kind != PodKindConversation || key.ID != "01a25533-3c09-7da4-8ecd-40bea883a1da" {
		t.Fatalf("PodKeyFromPlan = %+v, %v; want the conversation from argv", key, err)
	}
}

// The plan's nono profile file (argv `-p <path>`, nono's own flag) lives under
// the worker's policy dir, which a conversation pod never mounts whole: the
// profile's DIRECTORY is collected as a read-only claim mount, so nono can read
// the profile the plan names. The long form `--profile` is the same grant.
func TestClaimGrantMountsServeTheProfileFileDirectory(t *testing.T) {
	plan := acp.LaunchPlan{
		Path: "/usr/local/bin/nono",
		Args: []string{"run", "-s",
			"-p", "/pol/u1/profile.json",
			"--allow", "/ws/C1",
			"--", "node", "/opt/adapters/pi-acp"},
		Env: []string{EnvConversationID + "=01A25456-0000-7000-8000-00000000abcd"},
		Dir: "/ws/C1",
	}
	mounts, err := claimGrantMounts(plan, []string{"/ws", "/pol"})
	if err != nil {
		t.Fatalf("claimGrantMounts: %v", err)
	}
	got := map[string]ClaimMount{}
	for _, m := range mounts {
		got[m.Path] = m
	}
	if len(mounts) != 2 {
		t.Errorf("claim mounts = %+v, want the grant and the profile directory", mounts)
	}
	if m := got["/pol/u1"]; !m.ReadOnly || m.SubPath != "pol/u1" {
		t.Errorf("profile directory mount = %+v, want read-only at subPath pol/u1", m)
	}
	if m := got["/ws/C1"]; m.ReadOnly || m.SubPath != "ws/C1" {
		t.Errorf("grant mount = %+v, want writable at subPath ws/C1", m)
	}

	// The long flag form collects the same directory.
	long, err := claimGrantMounts(acp.LaunchPlan{
		Args: []string{"run", "-s", "--profile", "/pol/u1/profile.json", "--", "node"},
	}, []string{"/pol"})
	if err != nil {
		t.Fatalf("--profile: %v", err)
	}
	if len(long) != 1 || long[0].Path != "/pol/u1" || !long[0].ReadOnly {
		t.Errorf("--profile mounts = %+v, want one read-only mount at /pol/u1", long)
	}

	// A profile file at the very top of a claim root would need the root mounted
	// whole — the leak this shape exists to prevent. The directory is not
	// mounted; the honest failure is nono refusing a profile it cannot see.
	atTop, err := claimGrantMounts(acp.LaunchPlan{
		Args: []string{"run", "-s", "-p", "/pol/profile.json", "--allow", "/pol/u1", "--", "node"},
	}, []string{"/pol"})
	if err != nil {
		t.Fatalf("profile at root: %v", err)
	}
	if len(atTop) != 1 || atTop[0].Path != "/pol/u1" {
		t.Errorf("profile at root: mounts = %+v, want the grant only — never the root whole", atTop)
	}

	// A profile flag at the end of the argv is the worker's own malformed argv
	// (the same refusal a grant flag gets: a non-absolute path after it is
	// skipped, but a flag with nothing after it cannot be).
	if _, err := claimGrantMounts(acp.LaunchPlan{Args: []string{"run", "-s", "-p"}}, []string{"/pol"}); err == nil {
		t.Error("a profile flag carrying no path was accepted")
	}
}

// A rendered conversation pod carries the profile directory: read-only, at the
// granted layout's subPath, alongside the grant subtrees.
func TestConversationPodMountsTheProfileDirectory(t *testing.T) {
	plan := chatPlan()
	plan.Args = append([]string{"run", "-s", "-p", "/pol/u1/profile.json"}, plan.Args[2:]...)
	mounts, err := claimGrantMountsFor(plan, Config{ClaimPaths: []string{"/ws", "/repos", "/pol"}})
	if err != nil {
		t.Fatalf("claimGrantMountsFor: %v", err)
	}
	in := sampleInput()
	in.AttemptID = ""
	in.ConversationID = "01A25456-0000-7000-8000-00000000ABCD"
	in.ClaimPaths = nil
	in.ClaimMounts = mounts
	in.LocalPaths = []string{"/sandbox-home", "/sandbox-selftest", "/opt/toolchain"}
	pod, err := in.Pod()
	if err != nil {
		t.Fatalf("Pod: %v", err)
	}
	seen := map[string]corev1.VolumeMount{}
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		if m.Name == VolumeWorkspace {
			seen[m.MountPath] = m
		}
	}
	if m, ok := seen["/pol/u1"]; !ok || !m.ReadOnly || m.SubPath != "pol/u1" {
		t.Errorf("profile directory mount = %+v (present=%t), want read-only at subPath pol/u1", m, ok)
	}
}

// The Config's two claim layouts are mutually exclusive at startup.
func TestConfigValidateRefusesClaimAndRootClaims(t *testing.T) {
	cfg := testConfig()
	cfg.RootClaims = map[string]string{"/workspaces": "ws-pvc"}
	err := cfg.Validate()
	if err == nil {
		t.Fatal("a config with both a shared claim and per-root claims validated")
	}
	for _, want := range []string{"COMMUNICATION_AGENT_WORKSPACE_PVC", "COMMUNICATION_AGENT_CLAIMS"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}

	// Per-root claims with no claim paths: nothing to mount.
	cfg = testConfig()
	cfg.Claim = ""
	cfg.RootClaims = map[string]string{"/workspaces": "ws-pvc"}
	cfg.ClaimPaths = nil
	if err := cfg.Validate(); err == nil {
		t.Error("per-root claims with no claim paths validated")
	}
}

// End to end over the fake API server: with per-root claims the conversation
// pod serves each grant subtree from the claim of the root it sits in (subPath
// relative to that root, no base-element prefix), and the attempt pod mounts
// each root whole from its own claim with no subPath at all.
func TestPodTransporterServesPerRootClaims(t *testing.T) {
	fx := newTransportFixture(t)
	cfg := testConfig()
	cfg.Claim = ""
	cfg.RootClaims = map[string]string{
		"/workspaces": "ws-pvc",
		"/repos":      "repos-pvc",
	}
	cfg.ClaimPaths = []string{"/workspaces", "/repos"}

	plan := acp.LaunchPlan{
		Path: "/usr/local/bin/nono",
		Args: []string{"run", "-s",
			"--allow", "/workspaces/C1",
			"--read", "/repos/m.git",
			"--", "node", "/opt/adapters/pi-acp"},
		Env: []string{
			"HOME=/sandbox-home",
			EnvConversationID + "=01A25456-0000-7000-8000-00000000cdef",
		},
		Dir: "/workspaces/C1",
	}
	tr, err := fx.transporter(cfg).Start(context.Background(), plan)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close() })

	pod, err := fx.client.CoreV1().Pods("communication-agents").Get(context.Background(),
		"chat-01a2545600007000800000000000cdef", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("conversation pod: %v", err)
	}
	vols := map[string]string{}
	for _, v := range pod.Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			vols[v.Name] = v.PersistentVolumeClaim.ClaimName
		}
	}
	wantVols := map[string]string{
		"communication-claim-1": "repos-pvc",
		"communication-claim-2": "ws-pvc",
	}
	if len(vols) != len(wantVols) {
		t.Errorf("PVC volumes = %v, want exactly %v", vols, wantVols)
	}
	for name, claim := range wantVols {
		if vols[name] != claim {
			t.Errorf("volume %s serves %q, want %q", name, vols[name], claim)
		}
	}
	mounts := map[string]corev1.VolumeMount{}
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		mounts[m.MountPath] = m
	}
	if m := mounts["/workspaces/C1"]; m.Name != "communication-claim-2" || m.SubPath != "C1" || m.ReadOnly {
		t.Errorf("workspaces/C1 mount = %+v, want writable from ws-pvc (claim-2) at subPath C1", m)
	}
	if m := mounts["/repos/m.git"]; m.Name != "communication-claim-1" || m.SubPath != "m.git" || !m.ReadOnly {
		t.Errorf("repos/m.git mount = %+v, want read-only from repos-pvc (claim-1) at subPath m.git", m)
	}
	for _, root := range cfg.ClaimPaths {
		if _, ok := mounts[root]; ok {
			t.Errorf("the conversation pod mounts the claim root %s whole", root)
		}
	}

	// The attempt pod mounts each root whole from its own claim, no subPath.
	attempt := acp.LaunchPlan{
		Path: "/usr/local/bin/nono",
		Args: []string{"run", "-s",
			"-p", "/sandbox-policy/attempt.json",
			"--allow", "/workspaces/run/abc/home",
			"--read", "/repos/abc.git",
			"--", "node", "/opt/adapters/pi-acp"},
		Env: []string{
			"HOME=/sandbox-home",
			EnvAttemptID + "=11223344-5566-7788-99aa-bbccddeeff00",
		},
		Dir: "/workspaces/run/abc/repos",
	}
	tr2, err := fx.transporter(cfg).Start(context.Background(), attempt)
	if err != nil {
		t.Fatalf("Start attempt: %v", err)
	}
	t.Cleanup(func() { _ = tr2.Close() })
	whole, err := fx.client.CoreV1().Pods("communication-agents").Get(context.Background(),
		"att-11223344-5566-77", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("attempt pod: %v", err)
	}
	wantWhole := map[string]string{
		"/workspaces": "communication-claim-2",
		"/repos":      "communication-claim-1",
	}
	for root, vol := range wantWhole {
		found := false
		for _, m := range whole.Spec.Containers[0].VolumeMounts {
			if m.Name == vol && m.MountPath == root && m.SubPath == "" && !m.ReadOnly {
				found = true
			}
		}
		if !found {
			t.Errorf("the attempt pod does not mount %s whole and writable from %s with no subPath", root, vol)
		}
	}
}

// A read grant under the image's system trees gets no emptyDir: production's
// environment pod granted /usr/local/bin (the worker binary's directory) and
// the emptyDir hid `communication` (chat 01a255c5). A writable grant there, or
// a read grant elsewhere, is still uncovered.
func TestUncoveredGrantPathsLeavesImageSystemReadsToTheImage(t *testing.T) {
	plan := testPlan()
	plan.Args = append(plan.Args, "--read", "/usr/local/bin", "--read", "/etc/ssl/certs", "--read", "/opt/tool")
	got := uncoveredGrantPaths(plan, testConfig())
	for _, p := range []string{"/usr/local/bin", "/etc/ssl/certs"} {
		if containsString(got, p) {
			t.Errorf("%s got a pod-private emptyDir: %v", p, got)
		}
	}
	if !containsString(got, "/opt/tool") {
		t.Errorf("/opt/tool is not uncovered: %v", got)
	}
}

// SweepOrphans deletes the worker-created pods (by the managed-by label) and
// leaves every other pod in the namespace alone.
func TestSweepOrphansDeletesOnlyWorkerPods(t *testing.T) {
	cfg := testConfig()
	client := fake.NewSimpleClientset(
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "chat-a", Namespace: cfg.Namespace, Labels: map[string]string{LabelManagedBy: ManagedByValue}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "env-b", Namespace: cfg.Namespace, Labels: map[string]string{LabelManagedBy: ManagedByValue}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "someone-else", Namespace: cfg.Namespace}},
	)
	tr := &PodTransporter{Client: client, Config: cfg}
	n, err := tr.SweepOrphans(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("SweepOrphans = %d, %v; want 2, nil", n, err)
	}
	left, _ := client.CoreV1().Pods(cfg.Namespace).List(context.Background(), metav1.ListOptions{})
	if len(left.Items) != 1 || left.Items[0].Name != "someone-else" {
		t.Errorf("pods left = %v", left.Items)
	}
}

// WholeClaims: a conversation pod mounts each per-root claim it needs whole
// (no subPath), writable when any grant under it is; nono confines inside.
func TestWholeClaimsMountsEachRootWhole(t *testing.T) {
	plan := acp.LaunchPlan{Path: "/usr/local/bin/nono", Dir: "/workspaces/c1/work/repos/r", Args: []string{
		"run", "-p", "/workspaces/.sandbox-policy/unit-x/communication-agent.json",
		"--allow", "/workspaces/c1/work", "--read", "/repos/p/r.git", "--", "agent"}}
	cfg := Config{ClaimPaths: []string{"/repos", "/workspaces"}, RootClaims: map[string]string{"/workspaces": "ws", "/repos": "rp"}, WholeClaims: true}
	got, err := claimGrantMountsFor(plan, cfg)
	if err != nil {
		t.Fatal(err)
	}
	want := []ClaimMount{{Path: "/repos", ReadOnly: true}, {Path: "/workspaces", ReadOnly: false}}
	if len(got) != len(want) {
		t.Fatalf("mounts = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("mount %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	in := sampleInput()
	in.AttemptID, in.Claim, in.ClaimPaths = "", "", nil
	in.ConversationID = "01a255c5-052b-7fa4-99a5-ea20969a8cf6"
	in.RootClaims = cfg.RootClaims
	in.ClaimMounts = got
	pod, err := in.Pod()
	if err != nil {
		t.Fatalf("Pod: %v", err)
	}
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		if (m.MountPath == "/workspaces" || m.MountPath == "/repos") && m.SubPath != "" {
			t.Errorf("%s mounted with subPath %q", m.MountPath, m.SubPath)
		}
	}
}
