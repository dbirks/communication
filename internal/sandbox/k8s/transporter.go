package k8s

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	kexec "k8s.io/client-go/util/exec"

	"github.com/dbirks/communication/internal/agent/acp"
)

// EnvAttemptID is the environment entry the turn loop puts on every agent launch
// (internal/worker/egressaudit.go's egress marker). It is how a Transporter that
// is handed only a launch plan learns which attempt the plan belongs to — the
// same value nono's own audit journal uses to find its session.
const EnvAttemptID = "COMMUNICATION_ATTEMPT_ID"

// EnvConversationID is the environment entry a chat launch carries (ADR-0092
// Decision 1): the k8s launcher names a conversation's long-lived pod from it
// when the plan carries no attempt id.
const EnvConversationID = "COMMUNICATION_CONVERSATION_ID"

// EnvPrepareID is the environment entry an environment-preparation launch
// carries (ADR-0093, Dogfood D3): the worker runs `communication env-prepare`
// for a chat as its own sandboxed launch through the same acp.Transporter as
// the agent, so under the kubernetes launcher it is its own short-lived pod.
// The plan carries this id and NO attempt or conversation id; the launcher
// names the pod from it (see PodKeyFromPlan and EnvironmentObjectName).
const EnvPrepareID = "COMMUNICATION_ENV_PREPARE_ID"

// Defaults for the two waits Start performs.
const (
	defaultReadyTimeout  = 300 * time.Second
	defaultPollInterval  = 2 * time.Second
	defaultVerifyTimeout = 90 * time.Second
	maxStderrBytes       = 64 * 1024
)

// Config is the launcher's fixed deployment shape: the ADR-0082 §8 selection
// variables plus the paths this worker keeps its workspaces on. It is data, so
// cmd/communication can build it from the environment and the tests can build it
// by hand.
type Config struct {
	// Namespace is COMMUNICATION_AGENT_NAMESPACE.
	Namespace string
	// Image is COMMUNICATION_AGENT_POD_IMAGE — the worker image, the only one
	// carrying nono, Node and the pinned adapters.
	Image string
	// NodeName is COMMUNICATION_AGENT_POD_NODE. It is required: the workspace
	// claim is ReadWriteOnce, so an attempt scheduled anywhere else would sit
	// Pending until its timeout instead of failing honestly here.
	NodeName string
	// Claim is COMMUNICATION_AGENT_WORKSPACE_PVC.
	Claim string
	// RootClaims, when set, replaces Claim with the production shape: each of
	// this worker's claim roots on its OWN PVC in the agent namespace, read
	// from COMMUNICATION_AGENT_CLAIMS as `<abs root>=<pvc>` pairs. Claim must be
	// empty (Validate refuses both), and ClaimPaths is the map's keys — the
	// attempt pod mounts each root whole from its own claim, and a conversation
	// pod mounts its grant subtrees from the same per-root volumes.
	RootClaims map[string]string
	// ToolchainClaim is COMMUNICATION_AGENT_TOOLCHAIN_PVC: the claim in the
	// agent namespace bound to this worker's node's toolchain volume
	// (ADR-0093) — the node's Nix store and the mise/devbox tree a prepared
	// environment lives in. When set, the pod serves /nix and /toolchains
	// from it read-only and uncoveredGrantPaths stops handing those paths a
	// pod-private emptyDir; empty leaves the launcher's behaviour unchanged.
	ToolchainClaim string
	// WholeClaims is COMMUNICATION_AGENT_WHOLE_CLAIMS=1: a grant-scoped
	// (conversation or environment) pod mounts each per-root claim it needs
	// WHOLE instead of one subPath per grant, and nono's Landlock grants inside
	// the pod are what confine the agent to its own chat's paths. It exists
	// for platforms whose kubelet resolves subPaths in a mount namespace that
	// is not the host's: on Talos the kubelet runs in its own container, so a
	// subPath of a hostPath PV lands in the kubelet container's filesystem,
	// and production's chat pods saw empty directories (chat 01a255c5, "nono:
	// profile file not found"). Whole-volume mounts are resolved by the
	// container runtime on the host and see the worker's real tree.
	WholeClaims bool
	// ClaimPaths are this worker's roots that live on Claim (workspace root,
	// repos root, policy dir). They are mounted at the same absolute paths.
	ClaimPaths []string
	// LocalPaths are this worker's roots that must NOT be shared with the pod —
	// nono's HOME and the self-test scratch get a private emptyDir at the same
	// path, so probe C-H1's sticky state-root refusal stays inside one attempt.
	LocalPaths []string
	// SandboxHome and SandboxSelfTest are COMMUNICATION_SANDBOX_HOME and
	// COMMUNICATION_SANDBOX_SELFTEST_DIR as this worker sees them. They are both
	// LocalPaths and the two variables the attempt pod is told, because the
	// in-pod probe runs with the container's environment, not the worker's.
	SandboxHome     string
	SandboxSelfTest string

	// ReadyTimeout bounds the wait for the pod to reach Running (ADR-0082: 300s).
	ReadyTimeout time.Duration
	// PollInterval is the pod-status poll. Tests shorten it.
	PollInterval time.Duration
	// VerifyTimeout bounds the in-pod sandbox probe.
	VerifyTimeout time.Duration
}

func (c Config) withDefaults() Config {
	if c.ReadyTimeout <= 0 {
		c.ReadyTimeout = defaultReadyTimeout
	}
	if c.PollInterval <= 0 {
		c.PollInterval = defaultPollInterval
	}
	if c.VerifyTimeout <= 0 {
		c.VerifyTimeout = defaultVerifyTimeout
	}
	return c
}

// mountPaths is the pod-private directory set: the configured local roots plus
// the two sandbox directories, deduplicated and sorted so the built pod spec is
// deterministic and its golden test is stable.
func (c Config) mountPaths() []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range append(append([]string(nil), c.LocalPaths...), c.SandboxHome, c.SandboxSelfTest) {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// Validate is the startup check cmd/communication runs before it registers: a
// worker configured for Kubernetes mode that cannot name a namespace, an image or
// a node must refuse to start, not create pods that hang unscheduled.
func (c Config) Validate() error {
	var missing []string
	if c.Namespace == "" {
		missing = append(missing, "COMMUNICATION_AGENT_NAMESPACE")
	}
	if c.Image == "" {
		missing = append(missing, "COMMUNICATION_AGENT_POD_IMAGE")
	}
	if c.NodeName == "" {
		missing = append(missing, "COMMUNICATION_AGENT_POD_NODE")
	}
	if len(missing) > 0 {
		return fmt.Errorf("sandbox/k8s: the kubernetes launcher is missing %s; it cannot place an attempt pod, and the worker refuses to start rather than create pods that hang unscheduled", strings.Join(missing, " and "))
	}
	if c.Claim == "" && len(c.RootClaims) == 0 && len(c.ClaimPaths) > 0 {
		// ADR-0082 Decision 4 is a shared-claim design: the attempt pod must
		// resolve the plan's absolute paths the way the worker does. Without the
		// claim it starts with empty directories where the worktree, the mirrors
		// and the policy file belong, and nono silently drops a grant that
		// resolves to nothing (probe C-FC3) — a narrower sandbox reported as the
		// verified one.
		return fmt.Errorf("sandbox/k8s: COMMUNICATION_AGENT_WORKSPACE_PVC is required: the attempt pod mounts %v from that claim at the same paths the verified plan names", c.ClaimPaths)
	}
	if c.Claim != "" && len(c.RootClaims) > 0 {
		// Per-root claims already give every root its own PVC; a shared workspace
		// claim set alongside them would name two layouts for the same paths, and
		// the pod can only be built one way or the other.
		return fmt.Errorf("sandbox/k8s: COMMUNICATION_AGENT_WORKSPACE_PVC and COMMUNICATION_AGENT_CLAIMS are both set: per-root claims give each root its own PVC, so the shared workspace claim must be empty")
	}
	if len(c.RootClaims) > 0 && len(c.ClaimPaths) == 0 {
		return fmt.Errorf("sandbox/k8s: COMMUNICATION_AGENT_CLAIMS names per-root claims but the worker's claim paths are empty: the launcher has nothing to mount")
	}
	return nil
}

// ExecutorFactory builds the `pods/exec` streamer for one command in one pod.
// This is the seam that makes the transporter testable without a cluster: the
// tests inject an echo executor, the worker injects the REST one.
type ExecutorFactory interface {
	// stdin says whether the exec carries a stdin stream: only when the caller
	// streams one. Requesting stdin without sending it hangs an SPDY exec — the
	// kubelet waits for a stream that never comes (kind's chat pod probe).
	NewExecutor(ctx context.Context, namespace, pod string, command []string, stdin bool) (remotecommand.Executor, error)
}

// RESTExecutors is the production ExecutorFactory: WebSocket exec with the SPDY
// fallback client-go still carries for older API servers.
type RESTExecutors struct {
	Client kubernetes.Interface
	// RESTConfig is the in-cluster config (token, CA, API host).
	RESTConfig *rest.Config
}

var _ ExecutorFactory = (*RESTExecutors)(nil)

// NewExecutor builds `POST /api/v1/namespaces/<ns>/pods/<pod>/exec?...` for the
// agent container. The options are supplied per StreamWithContext call, so no
// two execs ever share a stream. Stdin is requested only when the caller streams
// one: the probe asks for none, because over SPDY a requested stdin that is never
// opened makes the kubelet wait for it and the exec hangs (kind, chat pod probe).
func (f *RESTExecutors) NewExecutor(_ context.Context, namespace, pod string, command []string, stdin bool) (remotecommand.Executor, error) {
	if f.Client == nil || f.RESTConfig == nil {
		return nil, errors.New("sandbox/k8s: no clientset or rest config to exec through")
	}
	u, err := f.ExecRequestURL(namespace, pod, command, stdin)
	if err != nil {
		return nil, err
	}
	ws, err := remotecommand.NewWebSocketExecutor(f.RESTConfig, "POST", u)
	if err != nil {
		return nil, fmt.Errorf("sandbox/k8s: websocket executor for exec on %s: %w", pod, err)
	}
	spdy, err := remotecommand.NewSPDYExecutor(f.RESTConfig, "POST", mustParseURL(u))
	if err != nil {
		return nil, fmt.Errorf("sandbox/k8s: spdy executor for exec on %s: %w", pod, err)
	}
	fb, err := remotecommand.NewFallbackExecutor(ws, spdy, fallbackToSPDY)
	if err != nil {
		return nil, fmt.Errorf("sandbox/k8s: fallback executor for exec on %s: %w", pod, err)
	}
	return fb, nil
}

// ExecRequestURL is the `pods/exec` POST URL an exec for these arguments uses.
//
// It is exported because the URL is the leak: a `pods/exec` request carries its
// argv as repeated `command=` query parameters, which apiserver audit and kubelet
// request logs record verbatim, so "no launch value ever leaves this process" is
// a statement about THIS string as much as about the argv (ADR-0082 Decision 6).
// Building it here, once, is what lets a test assert on the whole request instead
// of on SessionCommand's output alone.
func (f *RESTExecutors) ExecRequestURL(namespace, pod string, command []string, stdin bool) (string, error) {
	if f.Client == nil {
		return "", errors.New("sandbox/k8s: no clientset to exec through")
	}
	return f.Client.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(pod).
		Namespace(namespace).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: ContainerName,
			Command:   command,
			Stdin:     stdin,
			Stdout:    true,
			Stderr:    true,
			TTY:       false,
		}, scheme.ParameterCodec).URL().String(), nil
}

// mustParseURL turns ExecRequestURL's output back into a url.URL for the SPDY
// executor. The string came from a *url.URL a moment ago, so a parse failure is
// a programming error rather than input.
func mustParseURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		panic("sandbox/k8s: exec url could not be parsed: " + err.Error())
	}
	return u
}

// fallbackToSPDY decides when a failed WebSocket exec may be retried over the
// legacy SPDY protocol. An auth refusal is not a protocol mismatch — SPDY would
// refuse for the same reason and the honest error would be lost — and a non-zero
// exit means the exec already reached the pod.
func fallbackToSPDY(err error) bool {
	if err == nil {
		return false
	}
	if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) {
		return false
	}
	var exited kexec.CodeExitError
	if errors.As(err, &exited) {
		return false
	}
	return true
}

// PodTransporter is acp.Transporter over one pod per attempt (ADR-0082
// Decision 2).
//
// Start performs the whole ordered sequence the ADR requires — Secret, Pod,
// ownerReference patch, wait for Running, in-pod verification, then the exec of
// the journalled argv — and refuses at the first step that does not hold. There
// is no path through it that runs a plan in a pod whose verification the worker
// did not read (Decision 3, ADR-0019 D6).
type PodTransporter struct {
	// Client is the worker's in-cluster clientset. Its ServiceAccount holds
	// pods create/get/list/watch/delete, pods/exec create, pods/log get, secrets
	// create/get/delete and events list in Config.Namespace, and nothing else
	// (ADR-0082 Decision 6).
	Client kubernetes.Interface
	Config Config
	// Executors builds the pods/exec streamer.
	Executors ExecutorFactory
	// AttemptID names the attempt a plan belongs to. Nil means
	// AttemptIDFromPlan.
	AttemptID func(acp.LaunchPlan) (string, error)
	// Logger receives launch diagnostics. Values never appear in them: only
	// object names, credential NAMES and exit verdicts.
	Logger *slog.Logger
}

var _ acp.Transporter = (*PodTransporter)(nil)

func (t *PodTransporter) log() *slog.Logger {
	if t == nil || t.Logger == nil {
		return slog.Default()
	}
	return t.Logger
}

// Start creates the attempt pod, verifies the sandbox inside it, and execs the
// plan. The returned Transport owns the pod until Close/Signal retires it.
func (t *PodTransporter) Start(ctx context.Context, plan acp.LaunchPlan) (acp.Transport, error) {
	if t == nil {
		return nil, errors.New("sandbox/k8s: nil transporter")
	}
	if plan.Env == nil {
		// The same refusal ProcTransporter makes: an inherited environment would
		// hand the agent the worker's `COMMUNICATION_DATABASE_URL` (ADR-0019 D1).
		return nil, fmt.Errorf("sandbox/k8s: launch spec for %s carries no environment: the worker must build it from scratch (acp.LaunchEnv), never inherit os.Environ()", plan.Path)
	}
	cfg := t.Config.withDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if t.Client == nil {
		return nil, errors.New("sandbox/k8s: the transporter needs a clientset")
	}
	if t.Executors == nil {
		return nil, errors.New("sandbox/k8s: the transporter needs an executor factory")
	}
	// The pod's owner: the AttemptID seam stays for callers that name attempts
	// themselves (Kind "attempt"); otherwise the plan's own identity decides.
	podKey := PodKey{}
	if t.AttemptID != nil {
		id, err := t.AttemptID(plan)
		if err != nil {
			return nil, err
		}
		podKey = PodKey{Kind: PodKindAttempt, ID: id}
	} else {
		var err error
		podKey, err = PodKeyFromPlan(plan)
		if err != nil {
			return nil, err
		}
	}

	files, err := EnvFiles(plan.Env)
	if err != nil {
		return nil, err
	}
	input := PodInput{
		Namespace:       cfg.Namespace,
		Image:           cfg.Image,
		NodeName:        cfg.NodeName,
		Claim:           cfg.Claim,
		RootClaims:      cfg.RootClaims,
		ToolchainClaim:  cfg.ToolchainClaim,
		LocalPaths:      append(cfg.mountPaths(), uncoveredGrantPaths(plan, cfg)...),
		SandboxHome:     cfg.SandboxHome,
		SandboxSelfTest: cfg.SandboxSelfTest,
		EnvNames:        EnvFileNames(files),
	}
	if podKey.Kind == PodKindAttempt {
		input.AttemptID = podKey.ID
		input.ClaimPaths = cfg.ClaimPaths
	} else {
		// Conversation and environment-preparation pods mount only what their
		// own plan granted, never the claim roots whole (ADR-0092 Decision 3):
		// a pod that outlives a turn must not hold another chat's clone, and an
		// environment pod goes through the same builder for the same reason.
		mounts, err := claimGrantMountsFor(plan, cfg)
		if err != nil {
			return nil, err
		}
		input.ClaimMounts = mounts
		if podKey.Kind == PodKindEnvironment {
			input.EnvironmentID = podKey.ID
		} else {
			input.ConversationID = podKey.ID
		}
	}

	names := CredentialNames(files)
	log := t.log()
	switch podKey.Kind {
	case PodKindEnvironment:
		log.Info("environment pod launch",
			slog.String("environment_id", podKey.ID),
			slog.String("namespace", cfg.Namespace),
			slog.String("node", cfg.NodeName),
			slog.Int("claim_mounts", len(input.ClaimMounts)),
			slog.Int("grant_paths", len(input.ClaimPaths)+len(input.LocalPaths)),
			slog.Any("credential_names", names),
		)
	case PodKindConversation:
		log.Info("conversation pod launch",
			slog.String("conversation_id", podKey.ID),
			slog.String("namespace", cfg.Namespace),
			slog.String("node", cfg.NodeName),
			slog.Int("claim_mounts", len(input.ClaimMounts)),
			slog.Int("grant_paths", len(input.ClaimPaths)+len(input.LocalPaths)),
			slog.Any("credential_names", names),
		)
	default:
		log.Info("attempt pod launch",
			slog.String("attempt_id", podKey.ID),
			slog.String("namespace", cfg.Namespace),
			slog.String("node", cfg.NodeName),
			slog.Int("grant_paths", len(input.ClaimPaths)+len(input.LocalPaths)),
			slog.Any("credential_names", names),
		)
	}

	var secret *corev1.Secret
	switch podKey.Kind {
	case PodKindEnvironment:
		secret, err = BuildEnvironmentSecret(podKey.ID, cfg.Namespace, files)
	case PodKindConversation:
		secret, err = BuildConversationSecret(podKey.ID, cfg.Namespace, files)
	default:
		secret, err = BuildSecret(podKey.ID, cfg.Namespace, files)
	}
	if err != nil {
		return nil, err
	}
	pod, err := input.Pod()
	if err != nil {
		return nil, err
	}

	// The Secret first: a pod that came up without its credential volume would
	// start an agent that fails mid-turn, and an orphan Secret with no pod is
	// deleted by the cleanup below.
	if _, err := t.Client.CoreV1().Secrets(cfg.Namespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
		return nil, fmt.Errorf("sandbox/k8s: create attempt secret %s: %w", secret.Name, withoutValues(err, files))
	}
	createdPod, err := t.Client.CoreV1().Pods(cfg.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		t.deleteSecret(ctx, cfg.Namespace, secret.Name)
		return nil, fmt.Errorf("sandbox/k8s: create attempt pod %s: %w", pod.Name, withoutValues(err, files))
	}
	// ownerReferences need the pod's uid, so they are a patch after both creates
	// (ADR-0082 Decision 5). A failure here is fatal: a Secret that outlives its
	// pod is an orphaned credential blob, which is exactly what the reference
	// exists to prevent.
	patch, err := OwnerPatch(createdPod)
	if err != nil {
		t.retire(ctx, cfg.Namespace, createdPod.Name, secret.Name, 0)
		return nil, err
	}
	if _, err := t.Client.CoreV1().Secrets(cfg.Namespace).Patch(ctx, secret.Name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		t.retire(ctx, cfg.Namespace, createdPod.Name, secret.Name, 0)
		return nil, fmt.Errorf("sandbox/k8s: adopt attempt secret %s into pod %s: %w", secret.Name, createdPod.Name, withoutValues(err, files))
	}

	// Everything below the pod's existence must retire the pod on the way out.
	fail := func(err error) error {
		t.retire(ctx, cfg.Namespace, createdPod.Name, secret.Name, 0)
		return err
	}

	running, err := t.waitRunning(ctx, cfg, createdPod.Name)
	if err != nil {
		return nil, fail(err)
	}

	if err := t.verifyPod(ctx, cfg, running.Name); err != nil {
		return nil, fail(err)
	}

	command, err := SessionCommand(plan)
	if err != nil {
		return nil, fail(err)
	}

	stdinRead, stdinWrite := io.Pipe()
	stdoutRead, stdoutWrite := io.Pipe()
	capture := newCapture(maxStderrBytes)

	execCtx, cancel := context.WithCancel(ctx)
	tr := &podTransport{
		t:         t,
		namespace: cfg.Namespace,
		pod:       running.Name,
		attemptID: podKey.ID,
		stdin:     stdinWrite,
		stdout:    stdoutRead,
		stdoutW:   stdoutWrite,
		stderr:    capture,
		done:      make(chan struct{}),
		ctx:       execCtx,
		cancel:    cancel,
	}

	go func() {
		defer close(tr.done)
		err := t.streamToPod(execCtx, cfg.Namespace, running.Name, command, remotecommand.StreamOptions{
			Stdin:  stdinRead,
			Stdout: stdoutWrite,
			Stderr: capture,
			Tty:    false,
		})
		// Hang both ends up whatever the executor said: the client must see EOF
		// on stdout and a write error (not a block) on stdin.
		_ = stdoutWrite.Close()
		_ = stdinRead.Close()
		tr.setExit(mapExit(running.Name, err))
	}()

	switch podKey.Kind {
	case PodKindEnvironment:
		log.Info("environment pod session started",
			slog.String("environment_id", podKey.ID),
			slog.String("pod", running.Name),
		)
	case PodKindConversation:
		log.Info("conversation pod session started",
			slog.String("conversation_id", podKey.ID),
			slog.String("pod", running.Name),
		)
	default:
		log.Info("attempt pod session started",
			slog.String("attempt_id", podKey.ID),
			slog.String("pod", running.Name),
		)
	}
	return tr, nil
}

// verifyPod execs the in-pod sandbox probe and refuses the launch unless it
// returns the verified verdict (ADR-0082 Decision 3).
func (t *PodTransporter) verifyPod(ctx context.Context, cfg Config, pod string) error {
	ctx, cancel := context.WithTimeout(ctx, cfg.VerifyTimeout)
	defer cancel()
	var out bytes.Buffer
	probeErr := newCapture(maxStderrBytes)
	err := t.streamToPod(ctx, cfg.Namespace, pod, VerifyCommand, remotecommand.StreamOptions{
		Stdout: &out,
		Stderr: probeErr,
		Tty:    false,
	})
	if err != nil {
		// The probe's own stderr says which step stalled (Landlock probe, the
		// filesystem self-test or the TCP self-test); without it a timeout here
		// reads the same whatever hung.
		return denial(acp.StagePodVerify, "exec_failed", fmt.Sprintf("the attempt pod's sandbox probe could not run: %s; probe stderr: %s; stdout: %s",
			bounded(err.Error(), 512), bounded(strings.TrimSpace(string(probeErr.snapshot())), 1024), bounded(strings.TrimSpace(out.String()), 512)))
	}
	verdict, perr := ParseVerdict(out.Bytes())
	if perr != nil {
		return denial(acp.StagePodVerify, "no_verdict", bounded(perr.Error(), 512))
	}
	if cerr := verdict.Check(); cerr != nil {
		t.log().Error("attempt pod refused the launch",
			slog.String("pod", pod),
			slog.Bool("verified", verdict.Verified),
			slog.Int("landlock_abi", verdict.LandlockABI),
			slog.Bool("tcp", verdict.TCP),
			slog.String("detail", bounded(verdict.Detail, 512)),
		)
		return cerr
	}
	t.log().Info("attempt pod enforcement observed",
		slog.String("pod", pod),
		slog.Int("landlock_abi", verdict.LandlockABI),
		slog.Bool("tcp", verdict.TCP),
	)
	return nil
}

// streamToPod runs one exec to completion.
func (t *PodTransporter) streamToPod(ctx context.Context, namespace, pod string, command []string, opts remotecommand.StreamOptions) error {
	executor, err := t.Executors.NewExecutor(ctx, namespace, pod, command, opts.Stdin != nil)
	if err != nil {
		return err
	}
	return executor.StreamWithContext(ctx, opts)
}

// waitRunning blocks until the pod reports Running, its node refuses to run it,
// or the deadline passes. On failure it attaches the pod's own events, because a
// pending pod's real reason (no such node, claim not bindable, image missing) is
// only ever in the event record.
func (t *PodTransporter) waitRunning(ctx context.Context, cfg Config, pod string) (*corev1.Pod, error) {
	deadline := time.Now().Add(cfg.ReadyTimeout)
	ticker := time.NewTicker(cfg.PollInterval)
	defer ticker.Stop()
	var last *corev1.Pod
	var lastErr error
	for {
		p, err := t.Client.CoreV1().Pods(cfg.Namespace).Get(ctx, pod, metav1.GetOptions{})
		if err == nil {
			last = p
			switch p.Status.Phase {
			case corev1.PodRunning:
				return p, nil
			case corev1.PodSucceeded, corev1.PodFailed:
				return nil, denial(acp.StagePodWait, "pod_terminated",
					fmt.Sprintf("attempt pod %s ended in phase %s before the session started: %s", pod, p.Status.Phase, t.describe(ctx, cfg.Namespace, pod, p)))
			}
		} else if apierrors.IsNotFound(err) {
			return nil, denial(acp.StagePodWait, "pod_missing", fmt.Sprintf("attempt pod %s disappeared while the worker waited for it to start", pod))
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return nil, denial(acp.StagePodWait, "interrupted", fmt.Sprintf("waiting for attempt pod %s to start: %v", pod, ctx.Err()))
		case <-ticker.C:
		}
		if !time.Now().Before(deadline) {
			detail := t.describe(ctx, cfg.Namespace, pod, last)
			if lastErr != nil {
				detail = lastErr.Error() + "; " + detail
			}
			return nil, denial(acp.StagePodWait, "timeout",
				fmt.Sprintf("attempt pod %s was not Running within %s: %s", pod, cfg.ReadyTimeout, detail))
		}
	}
}

// describe summarises why a pod is not running: container waiting states plus the
// pod's events. No secret ever reaches these strings — the API server's own
// messages do not carry launch values.
func (t *PodTransporter) describe(ctx context.Context, namespace, podName string, pod *corev1.Pod) string {
	var parts []string
	if pod != nil {
		if pod.Status.Message != "" {
			parts = append(parts, "message: "+pod.Status.Message)
		}
		if pod.Status.Reason != "" {
			parts = append(parts, "reason: "+pod.Status.Reason)
		}
		for _, cs := range pod.Status.InitContainerStatuses {
			if cs.State.Waiting != nil && cs.State.Waiting.Reason != "" {
				parts = append(parts, fmt.Sprintf("initContainer %s: %s %s", cs.Name, cs.State.Waiting.Reason, cs.State.Waiting.Message))
			}
		}
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.State.Waiting != nil && cs.State.Waiting.Reason != "" {
				parts = append(parts, fmt.Sprintf("container %s: %s %s", cs.Name, cs.State.Waiting.Reason, cs.State.Waiting.Message))
			}
		}
	}
	events, err := t.Client.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{
		FieldSelector: "involvedObject.kind=Pod,involvedObject.name=" + podName,
	})
	if err == nil && events != nil {
		for _, e := range events.Items {
			parts = append(parts, fmt.Sprintf("%s: %s %s", e.Reason, e.Type, e.Message))
		}
	}
	if len(parts) == 0 {
		return "no pod status or events reported"
	}
	return bounded(strings.Join(parts, "; "), 1024)
}

// retire deletes the attempt pod and, when the ownerReference may never have
// landed, the Secret too. Both are best-effort and never mask the caller's error.
// retire runs on a context detached from the launch's own: the reason a launch
// fails is often that its context is already gone, and a cancelled context must
// not be allowed to leave an attempt pod running with a credential volume behind.
func (t *PodTransporter) retire(caller context.Context, namespace, pod, secret string, grace int64) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(caller), 30*time.Second)
	defer cancel()
	t.deletePod(ctx, namespace, pod, grace)
	t.deleteSecret(ctx, namespace, secret)
}

func (t *PodTransporter) deletePod(ctx context.Context, namespace, pod string, grace int64) error {
	opts := metav1.DeleteOptions{}
	if grace >= 0 {
		opts.GracePeriodSeconds = int64Ptr(grace)
	}
	err := t.Client.CoreV1().Pods(namespace).Delete(ctx, pod, opts)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.log().Warn("attempt pod deletion failed",
			slog.String("pod", pod), slog.String("error", bounded(err.Error(), 512)))
	}
	return err
}

func (t *PodTransporter) deleteSecret(ctx context.Context, namespace, secret string) {
	err := t.Client.CoreV1().Secrets(namespace).Delete(ctx, secret, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.log().Warn("attempt secret deletion failed",
			slog.String("secret", secret), slog.String("error", bounded(err.Error(), 512)))
	}
}

// ---------------------------------------------------------------------------
// the exec command
// ---------------------------------------------------------------------------

// SessionCommand renders the argv `pods/exec` runs for the session:
//
//	communication pod-exec --env-dir /run/attempt/env --cwd <dir> -- <path> <args…>
//
// Every element of it is a name or a path, because the exec request is a URL and
// its `command=` query parameters are recorded in full by apiserver audit and by
// kubelet logs. The `sh -c` script this replaces built the environment into that
// command line with `env -i NAME=value`, so every plain launch entry — and with
// it anything the worker had put in the plan that the credential classifier did
// not catch — was written into the cluster's audit log; the credentials only
// escaped because the script `cat`ed their files inside the pod. Here the values
// live in the per-attempt Secret, the initContainer has already put them at
// `env/<NAME>`, and the wrapper (ADR-0082 Decision 6) reads them, sets the working
// directory and execs the plan in the pod's own address space. The wrapper is
// also the last element of the argv, so the plan's own arguments — the adapter's
// flags and the nono grant flags — need no shell quoting at all.
func SessionCommand(plan acp.LaunchPlan) ([]string, error) {
	if plan.Path == "" {
		return nil, errors.New("sandbox/k8s: the launch plan names no executable")
	}
	if strings.HasPrefix(plan.Path, "-") {
		// pod-exec stops flag parsing at `--`, so a leading dash would reach the
		// kernel as a program name. The plan's path is nono's, resolved by the
		// worker; a flag-shaped one is a bug, not a launch.
		return nil, fmt.Errorf("sandbox/k8s: launch path %q looks like a flag", plan.Path)
	}
	if plan.Dir == "" {
		return nil, fmt.Errorf("sandbox/k8s: the launch plan carries no working directory")
	}
	if !safePath.MatchString(plan.Dir) {
		return nil, fmt.Errorf("sandbox/k8s: working directory %q cannot be carried in the exec request", plan.Dir)
	}
	argv := []string{
		"communication", "pod-exec",
		"--env-dir", EnvDir,
		"--cwd", plan.Dir,
		"--", plan.Path,
	}
	return append(argv, plan.Args...), nil
}

// grantFlag names the argv flags that carry a sandbox grant path.
var grantFlags = map[string]bool{"--allow": true, "--read": true}

// profileFlags names the argv flags that carry the nono profile FILE (nono's
// own argv builder, internal/sandbox/nono/launchplan.go, passes `-p <path>`).
// The file lives under the worker's policy dir, which a conversation pod never
// mounts whole — so claimGrantMountsFor serves its DIRECTORY as a read-only
// claim mount: a plan that names a profile the pod cannot read would start a
// sandbox nono cannot even parse.
var profileFlags = map[string]bool{"-p": true, "--profile": true}

// uncoveredGrantPaths returns the plan's grant paths that no configured mount
// covers, so each gets a pod-private emptyDir.
//
// This is a correctness rule, not a convenience: nono silently ignores a grant
// whose path does not resolve (probe C-FC3), so a plan that grants the launcher's
// credential directory would launch a narrower sandbox in the pod than the one
// the worker verified. A pod-private directory at that path makes the grant
// real, and ADR-0040/ADR-0059's environment channel is what authenticates the
// launcher there — the worker's own credential tree never travels to the pod.
//
// A grant under a claim root is never "uncovered": an attempt pod mounts the
// root whole, and a conversation pod gets a ClaimMount for the granted subtree
// (claimGrantMounts). Either way the path resolves, so it gets no emptyDir.
// imageSystemPaths are the image's own read-only trees: never a volume, so a
// read grant under one resolves to the image's files inside the pod.
var imageSystemPaths = []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/etc"}

func uncoveredGrantPaths(plan acp.LaunchPlan, cfg Config) []string {
	covered := append(append([]string(nil), cfg.ClaimPaths...), cfg.mountPaths()...)
	covered = append(covered, AttemptDir)
	// With a toolchain claim set, /nix and /toolchains resolve in the pod: the
	// claim serves them read-only (ADR-0093). Without it they would fall
	// through to a pod-private emptyDir and the agent would see an EMPTY
	// directory where the worker verified a populated store — the same
	// narrower-sandbox leak the function exists to close.
	if cfg.ToolchainClaim != "" {
		covered = append(covered, ToolchainNixPath, ToolchainDir)
	}
	var out []string
	seen := map[string]bool{}
	var found []string
	for i := 0; i+1 < len(plan.Args); i++ {
		if !grantFlags[plan.Args[i]] {
			continue
		}
		p := plan.Args[i+1]
		// A read grant under the image's own system trees names files the
		// image already holds (the preparation reads the worker binary's
		// directory, /usr/local/bin): an emptyDir there would hide them —
		// production's environment pod could not exec `communication`
		// (chat 01a255c5).
		if plan.Args[i] == "--read" && coveredPath(path.Clean(p), imageSystemPaths) {
			continue
		}
		if !path.IsAbs(p) || !safePath.MatchString(p) || coveredPath(p, covered) || seen[p] {
			continue
		}
		seen[p] = true
		found = append(found, p)
	}
	sort.Strings(found)
	// Collapse nesting: one mount at an ancestor covers every grant under it, and
	// two mounts on the same tree would hide each other (the builder refuses the
	// pair, so the launcher would fail the attempt over a shape that is legal in
	// argv — a launcher's own credential directory inside another launcher's).
	for _, p := range found {
		if coveredPath(p, out) {
			continue
		}
		out = append(out, p)
	}
	return out
}

// claimGrantMounts is the single-claim shape of claimGrantMountsFor: one
// shared claim, every root served at its own final element (claimSubPath).
func claimGrantMounts(plan acp.LaunchPlan, claimPaths []string) ([]ClaimMount, error) {
	return claimGrantMountsFor(plan, Config{ClaimPaths: claimPaths})
}

// claimGrantMountsFor turns a plan's grant flags into the claim mounts a
// CONVERSATION pod gets (ADR-0092 Decision 3), for whichever claim layout the
// config carries.
//
// An attempt pod mounts each claim root whole, which is fine for a pod that
// dies with the attempt. A chat pod lives across turns, so mounting the roots
// whole would leave every other chat's clone on its filesystem — nono narrows
// what the agent may write, but the pod should not have the directory at all.
//
// So each grant under a claim root R becomes one mount at the granted path:
// with one shared claim the subPath is <R's last element>/<relative to R>, with
// per-root claims it is the path relative to R (each root's PVC holds exactly
// that root's tree, so no prefix). Nested grants collapse to the outermost
// path (one mount per subtree, since two mounts on the same tree would hide
// each other), and a writable grant nested under a read-only one makes the
// kept ancestor writable: a grant the plan says is writable has to stay
// writable or the agent loses the directory it works in. Grants outside every
// claim root are ignored here — uncoveredGrantPaths serves those with a
// pod-private emptyDir.
//
// The plan's profile file is collected too: the DIRECTORY of every `-p` / `--profile`
// argument becomes a read-only mount when it sits under a claim root, because
// a conversation pod mounts only grant subtrees and nono must be able to read
// the profile it was told to read. A profile whose directory IS a claim root is
// not mounted: serving it would mean mounting the root whole, which is the
// leak this shape exists to prevent — the honest failure is nono refusing a
// profile it cannot see.
func claimGrantMountsFor(plan acp.LaunchPlan, cfg Config) ([]ClaimMount, error) {
	claimPaths := cfg.ClaimPaths
	perRoot := len(cfg.RootClaims) > 0

	grants := map[string]bool{}
	profileDirs := map[string]bool{}
	var order []string
	for i := 0; i < len(plan.Args); i++ {
		if grantFlags[plan.Args[i]] {
			if i+1 >= len(plan.Args) {
				return nil, fmt.Errorf("sandbox/k8s: the grant flag %q in the launch plan carries no path", plan.Args[i])
			}
			p := plan.Args[i+1]
			if !path.IsAbs(p) || !safePath.MatchString(p) {
				// The same refusal uncoveredGrantPaths makes: such a path cannot go
				// into a volumeMount, and it is the worker's own argv, not the agent's.
				continue
			}
			readOnly := plan.Args[i] == "--read"
			if _, seen := grants[p]; seen {
				// Already granted: writable wins.
				grants[p] = grants[p] && readOnly
			} else {
				grants[p] = readOnly
				order = append(order, p)
			}
		} else if profileFlags[plan.Args[i]] {
			if i+1 >= len(plan.Args) {
				return nil, fmt.Errorf("sandbox/k8s: the profile flag %q in the launch plan carries no path", plan.Args[i])
			}
			p := plan.Args[i+1]
			if !path.IsAbs(p) || !safePath.MatchString(p) {
				continue
			}
			dir := path.Dir(p)
			if dir == "/" {
				continue
			}
			if _, seen := grants[dir]; !seen {
				// Read-only: the profile is an input to the sandbox, and a chat that
				// could rewrite the worker's policy tree could rewrite what the next
				// launch verifies against.
				grants[dir] = true
				profileDirs[dir] = true
				order = append(order, dir)
			}
		}
	}

	// Sort by path first: an ancestor that appears after its child in argv would
	// otherwise be mounted as a second volume inside the first one's subtree, and
	// the builder refuses a nested pair. Sorted, the ancestor is always kept
	// first and its descendants fold into it.
	sort.Strings(order)

	var mounts []ClaimMount
	kept := make([]string, 0, len(order))
	for _, p := range order {
		root, ok := coveringRoot(p, claimPaths)
		if !ok {
			continue
		}
		if p == root && profileDirs[p] {
			// The profile file sits at the very top of a claim root: serving its
			// directory would mount the root whole, handing the chat pod every
			// other user's policy file. The mount is refused rather than
			// widened — nono then refuses a profile it cannot read, which is the
			// honest failure for a layout the launcher cannot serve.
			continue
		}
		if coveredPath(p, kept) {
			// Under a mount already kept: drop it, but let a writable child
			// upgrade the ancestor it sits in.
			if !grants[p] {
				for i := range mounts {
					if coveredPath(p, []string{mounts[i].Path}) {
						mounts[i].ReadOnly = false
					}
				}
			}
			continue
		}
		sub := claimSubPath(root, p)
		if perRoot {
			// A per-root PVC holds exactly that root's tree, so the claim's view
			// of p is the path relative to R itself — no base-element prefix.
			sub = relativeClaimPath(root, p)
		}
		mounts = append(mounts, ClaimMount{
			Path:     p,
			SubPath:  sub,
			ReadOnly: grants[p],
		})
		kept = append(kept, p)
	}
	if cfg.WholeClaims && perRoot {
		return wholeRootMounts(mounts, claimPaths), nil
	}
	return mounts, nil
}

// wholeRootMounts collapses grant-scoped mounts onto the per-root claims that
// serve them, each mounted whole at its root (Config.WholeClaims). A root is
// writable when any grant under it is.
func wholeRootMounts(mounts []ClaimMount, claimPaths []string) []ClaimMount {
	readOnly := map[string]bool{}
	var order []string
	for _, m := range mounts {
		root, ok := coveringRoot(m.Path, claimPaths)
		if !ok {
			continue
		}
		if ro, seen := readOnly[root]; seen {
			readOnly[root] = ro && m.ReadOnly
			continue
		}
		readOnly[root] = m.ReadOnly
		order = append(order, root)
	}
	sort.Strings(order)
	out := make([]ClaimMount, 0, len(order))
	for _, root := range order {
		out = append(out, ClaimMount{Path: root, SubPath: "", ReadOnly: readOnly[root]})
	}
	return out
}

// coveringRoot is the claim root that serves p: p itself or a descendant of it.
// Nested configured roots (a root inside another root) resolve to the deepest
// one, because that is the one whose own subPath layout the worker's tree has.
func coveringRoot(p string, claimPaths []string) (string, bool) {
	var best string
	for _, r := range claimPaths {
		if r == "" || !coveredPath(p, []string{r}) {
			continue
		}
		if best == "" || len(r) > len(best) {
			best = r
		}
	}
	return best, best != ""
}

// claimSubPath is what the claim holds at p, relative to the root R that serves
// it: R itself is R's own directory, a descendant is that directory plus the
// remainder.
func claimSubPath(root, p string) string {
	rel := strings.Trim(strings.TrimPrefix(p, root), "/")
	return path.Join(path.Base(root), rel)
}

// AttemptIDFromPlan finds the attempt a plan belongs to.
//
// The Transporter seam is handed only a launch plan (ADR-0082 §8), so the id
// comes from the plan itself: the worker stamps COMMUNICATION_ATTEMPT_ID on every
// agent launch, and every attempt's HOME is <workspace>/home/attempts/<id>.
// Without either there is nothing to name the pod by, and an anonymous pod is an
// unauditable one — that is a refusal, not a generated name.
func AttemptIDFromPlan(plan acp.LaunchPlan) (string, error) {
	candidates := append(append([]string(nil), plan.Env...), plan.Args...)
	for _, kv := range candidates {
		name, value, ok := strings.Cut(kv, "=")
		if ok && name == EnvAttemptID && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value), nil
		}
	}
	if parts := strings.Split(path.Clean(plan.Dir), "/"); len(parts) >= 2 {
		for i := 0; i+1 < len(parts); i++ {
			if parts[i] == "attempts" && parts[i+1] != "" {
				return parts[i+1], nil
			}
		}
	}
	return "", fmt.Errorf("sandbox/k8s: the launch plan carries no %s and no attempts/<id> working directory, so the attempt pod cannot be named or audited", EnvAttemptID)
}

// Pod kinds a launch plan can resolve to (ADR-0092 Decision 1, ADR-0093
// Dogfood D3).
const (
	PodKindAttempt      = "attempt"
	PodKindConversation = "conversation"
	PodKindEnvironment  = "environment"
)

// PodKey says which owner a launch plan's pod belongs to: exactly one attempt,
// one conversation or one environment-preparation launch. The id is whatever
// names the objects (see ConversationObjectName, EnvironmentObjectName and
// ObjectName); the Kind picks the naming and labelling.
type PodKey struct {
	Kind string // "attempt", "conversation" or "environment"
	ID   string
}

// PodKeyFromPlan finds the pod a plan belongs to. The attempt rules win: a plan
// carrying COMMUNICATION_ATTEMPT_ID (or an attempts/<id> working directory) is
// an attempt pod, exactly as AttemptIDFromPlan describes. Otherwise the
// conversation env entry — Env only, never Args — names the chat's pod. Next,
// the env-prepare entry COMMUNICATION_ENV_PREPARE_ID (Env only) names the
// environment-preparation pod of a `communication env-prepare` launch, which
// carries no attempt or conversation id of its own. Without any of the three
// there is nothing to name the pod by, and an anonymous pod is an unauditable
// one — that is a refusal, not a generated name.
func PodKeyFromPlan(plan acp.LaunchPlan) (PodKey, error) {
	if id, err := AttemptIDFromPlan(plan); err == nil {
		return PodKey{Kind: PodKindAttempt, ID: id}, nil
	}
	// Env, then argv: under nono the worker binds the adapter's environment
	// into the launch argv (`env K=V …` after `--`), so a sandboxed chat
	// launch carries the id there, exactly as COMMUNICATION_ATTEMPT_ID does.
	for _, kv := range append(append([]string(nil), plan.Env...), plan.Args...) {
		name, value, ok := strings.Cut(kv, "=")
		if ok && name == EnvConversationID && strings.TrimSpace(value) != "" {
			return PodKey{Kind: PodKindConversation, ID: strings.TrimSpace(value)}, nil
		}
	}
	// The env-prepare id is found in Env only: the preparation launch is the
	// worker's own, never an agent's, so nothing re-binds its identity into
	// argv the way nono does for a chat launch.
	for _, kv := range plan.Env {
		name, value, ok := strings.Cut(kv, "=")
		if ok && name == EnvPrepareID && strings.TrimSpace(value) != "" {
			return PodKey{Kind: PodKindEnvironment, ID: strings.TrimSpace(value)}, nil
		}
	}
	return PodKey{}, fmt.Errorf("sandbox/k8s: the launch plan carries no %s (with an attempts/<id> working directory), no %s and no %s, so the pod cannot be named or audited", EnvAttemptID, EnvConversationID, EnvPrepareID)
}

// ---------------------------------------------------------------------------
// Transport
// ---------------------------------------------------------------------------

// podTransport is acp.Transport over one exec session in one attempt pod.
type podTransport struct {
	t         *PodTransporter
	namespace string
	pod       string
	attemptID string

	stdin   *io.PipeWriter // the client's write end
	stdout  *io.PipeReader // the client's read end
	stdoutW *io.PipeWriter
	stderr  *capture

	done      chan struct{}
	exitErrMu sync.Mutex
	exitErr   error

	ctx    context.Context
	cancel context.CancelFunc

	closeOnce sync.Once
}

var _ acp.Transport = (*podTransport)(nil)

func (p *podTransport) Stdin() io.WriteCloser { return p.stdin }
func (p *podTransport) Stdout() io.Reader     { return p.stdout }

// Stderr returns the captured stderr so far. It is a snapshot, exactly as the
// process transport's is: the capture is what a failure quotes, so a reader that
// consumed the live stream would take those bytes away.
func (p *podTransport) Stderr() io.Reader { return bytes.NewReader(p.stderr.snapshot()) }

func (p *podTransport) setExit(err error) {
	p.exitErrMu.Lock()
	defer p.exitErrMu.Unlock()
	p.exitErr = err
}

// Wait blocks until the exec stream ends and returns its verdict, shaped like
// ProcTransport's so the handle's failure text reads the same in either mode.
// The pod outlives the exec that rode it, so retiring the stream retires the
// attempt's pod — the Secret goes with it by ownerReference GC (S4).
func (p *podTransport) Wait() error {
	<-p.done
	err := p.exitError()
	// Info, not Debug: a chat pod's session ending between turns is the event
	// that decides whether the next turn rides the same pod (ADR-0092), and the
	// exit plus the stderr tail are what say why it ended.
	errText := "<nil>"
	if err != nil {
		errText = bounded(err.Error(), 512)
	}
	attrs := []any{slog.String("pod", p.pod), slog.String("error", errText)}
	// The agent's stderr is unredacted here, so it is logged only on an
	// operator's explicit opt-in (kind sets it; production does not).
	if os.Getenv("COMMUNICATION_DEBUG_AGENT_STDERR") == "1" {
		stderr := p.stderr.snapshot()
		if len(stderr) > 512 {
			stderr = stderr[len(stderr)-512:]
		}
		attrs = append(attrs, slog.String("stderr_tail", string(stderr)))
	}
	p.t.log().Info("agent pod session ended", attrs...)
	p.deletePodNow(0)
	return err
}

func (p *podTransport) exitError() error {
	p.exitErrMu.Lock()
	defer p.exitErrMu.Unlock()
	return p.exitErr
}

// Signal is the handle's teardown ladder. A pod cannot be signalled through the
// API the way a process can — `pods/exec` hands back no pid to signal and the
// session's process lives under nono inside the pod — so the ladder's two rungs
// are the two deletion graces ADR-0082 allows: SIGTERM means "hang up stdin and
// let the pod drain for 5s", SIGKILL means "take 0s".
func (p *podTransport) Signal(sig os.Signal) error {
	_ = p.stdin.Close()
	var err error
	if ss, ok := sig.(syscall.Signal); ok {
		switch ss {
		case syscall.SIGTERM:
			err = p.deletePodNow(DefaultGracePeriodSeconds)
		case syscall.SIGKILL:
			err = p.deletePodNow(0)
		default:
			return fmt.Errorf("sandbox/k8s: the pod transport can retire a session only by deleting its pod; signal %v has no equivalent (ADR-0082 Decision 2)", sig)
		}
	} else {
		return fmt.Errorf("sandbox/k8s: the pod transport can retire a session only by deleting its pod; signal %v has no equivalent (ADR-0082 Decision 2)", sig)
	}
	// A deleted pod ends its exec streams on the API server's side; hanging up
	// ours here is what makes Wait return without waiting for that round trip,
	// so the handle's bounded reap is bounded in this mode too (the wedge that
	// stood the lab's worker still in run 41789603709).
	if p.cancel != nil {
		p.cancel()
	}
	return err
}

// Close hangs up the pipes and deletes the pod. The Secret goes by GC.
func (p *podTransport) Close() error {
	var err error
	p.closeOnce.Do(func() {
		_ = p.stdin.Close()
		_ = p.stdoutW.Close()
		err = p.deletePodNow(DefaultGracePeriodSeconds)
		if p.cancel != nil {
			p.cancel()
		}
	})
	return err
}

// deletePodNow deletes the attempt pod. The teardown ladder may ask twice
// (SIGTERM then SIGKILL) and the second, harder request must still be served,
// so there is no once-guard here — Close's once-guard is the idempotent one.
// It runs on a context detached from the session's, because the reason for the
// teardown is usually that the session's context is already gone.
func (p *podTransport) deletePodNow(grace int64) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(p.ctx), 30*time.Second)
	defer cancel()
	return p.t.deletePod(ctx, p.namespace, p.pod, grace)
}

// ---------------------------------------------------------------------------
// bounded capture + exit mapping
// ---------------------------------------------------------------------------

// exitCodeCause is how client-go's exec protocol reports a non-zero exit: an
// exec.CodeExitError whose message names the code. Nothing else carries one.

// ExitError is the pod-shaped sibling of *exec.ExitError: it names the attempt
// pod as well as the code, because in this mode the thing that exited was reached
// through an API server and an operator needs both identities.
type ExitError struct {
	Pod  string
	Code int
	Err  error
}

func (e *ExitError) Error() string {
	if e == nil {
		return "sandbox/k8s: <nil> exit"
	}
	msg := fmt.Sprintf("sandbox/k8s: %s exited with code %d", e.Pod, e.Code)
	if e.Err != nil && e.Err.Error() != "" {
		msg += ": " + e.Err.Error()
	}
	return msg
}

func (e *ExitError) Unwrap() error { return e.Err }

// ExitCode lets errors.As reach the code the same way *exec.ExitError's does.
func (e *ExitError) ExitCode() int { return e.Code }

// mapExit turns the executor's error into an ExitError when the exec reported a
// non-zero exit, and passes anything else (an upgrade refusal, a 500, a cancelled
// stream) through unchanged — an error that is not an exit must not be relabelled
// as one.
func mapExit(pod string, err error) error {
	if err == nil {
		return nil
	}
	var ce kexec.CodeExitError
	if errors.As(err, &ce) {
		return &ExitError{Pod: pod, Code: ce.ExitStatus(), Err: ce.Err}
	}
	return err
}

// capture is a bounded, mutex-guarded tail of what a stream wrote. It mirrors the
// acp package's own ring so a pod transport can quote stderr without importing
// an unexported type.
type capture struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newCapture(maxBytes int) *capture { return &capture{max: maxBytes} }

func (c *capture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.buf = append(c.buf, p...)
	if over := len(c.buf) - c.max; over > 0 {
		c.buf = append(c.buf[:0], c.buf[over:]...)
	}
	return len(p), nil
}

func (c *capture) snapshot() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.buf...)
}

func bounded(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// SweepOrphans deletes every worker-created pod in the agent namespace
// (ADR-0092 Decision 2): it runs once at worker startup, before any turn is
// claimed, when this worker holds no live session, so any such pod belongs to
// a worker that is gone (a rollout, a crash) and would otherwise hold its
// claims and credentials until someone noticed. Secrets follow their pods by
// ownerReference GC. v1 runs one worker per agent namespace; a second worker
// sharing the namespace would need the pods labelled by owner first.
func (t *PodTransporter) SweepOrphans(ctx context.Context) (int, error) {
	cfg := t.Config.withDefaults()
	pods, err := t.Client.CoreV1().Pods(cfg.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: LabelManagedBy + "=" + ManagedByValue,
	})
	if err != nil {
		return 0, fmt.Errorf("sandbox/k8s: list orphan pods: %w", err)
	}
	n := 0
	for _, p := range pods.Items {
		if p.DeletionTimestamp != nil {
			continue
		}
		if err := t.deletePod(ctx, cfg.Namespace, p.Name, 0); err != nil {
			return n, err
		}
		n++
		t.log().Info("orphan agent pod deleted at startup", slog.String("pod", p.Name))
	}
	return n, nil
}
