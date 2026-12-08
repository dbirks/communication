package k8s

import (
	"path"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// The pod spec is the security boundary ADR-0082 Decision 2 describes, so these
// are golden assertions on the built object rather than smoke tests: every field
// the ADR names is checked by name, and the ones it does not name (a service-
// account token, a capability, a privilege escalation) are checked to be absent.

func sampleInput() PodInput {
	return PodInput{
		AttemptID:  "9f2c4d6e-1a2b-4c3d-8e9f-0a1b2c3d4e5f",
		Namespace:  "communication-agents",
		Image:      "ghcr.io/dbirks/communication-worker:0.9.0",
		NodeName:   "talos-agent-1",
		Claim:      "communication-workspaces",
		ClaimPaths: []string{"/data/workspaces", "/data/repos", "/sandbox-policy"},
		LocalPaths: []string{"/sandbox-home", "/sandbox-selftest"},
		// Every launch-environment entry is delivered as a file; the test names
		// the pair a real agent launch always carries plus a credential.
		EnvNames:        []string{"PATH", "HOME", "OPENAI_API_KEY"},
		SandboxHome:     "/sandbox-home",
		SandboxSelfTest: "/sandbox-selftest",
	}
}

func TestObjectNameIsAttemptPrefixedLowercaseTruncated(t *testing.T) {
	for _, tc := range []struct {
		id   string
		want string
	}{
		{"9F2C4D6E-1A2B-4C3D-8E9F-0A1B2C3D4E5F", "att-9f2c4d6e-1a2b-4c"},
		{"41789603709", "att-41789603709"},
		{"  abc_DEF  ", "att-abc-def"},
	} {
		got, err := ObjectName(tc.id)
		if err != nil {
			t.Fatalf("ObjectName(%q): %v", tc.id, err)
		}
		if got != tc.want {
			t.Errorf("ObjectName(%q) = %q, want %q", tc.id, got, tc.want)
		}
	}
	if _, err := ObjectName("   "); err == nil {
		t.Error("ObjectName of an empty id returned no error")
	}
}

func TestConversationObjectNameKeepsTheFullID(t *testing.T) {
	got, err := ConversationObjectName("01A25456-0000-7000-8000-00000000ABCD")
	if err != nil {
		t.Fatalf("ConversationObjectName: %v", err)
	}
	want := "chat-" + "01a25456000070008000" + "00000000abcd"
	if got != want {
		t.Errorf("ConversationObjectName = %q, want %q", got, want)
	}
	// Every non-[a-z0-9] character drops; nothing truncates.
	got, err = ConversationObjectName("  Chat_ID! 42  ")
	if err != nil {
		t.Fatalf("ConversationObjectName: %v", err)
	}
	if got != "chat-chatid42" {
		t.Errorf("ConversationObjectName = %q, want %q", got, "chat-chatid42")
	}
	if _, err := ConversationObjectName("   "); err == nil {
		t.Error("ConversationObjectName of an empty id returned no error")
	}
	if _, err := ConversationObjectName("---"); err == nil {
		t.Error("ConversationObjectName of an id with no name-safe characters returned no error")
	}
}

func TestEnvironmentObjectNameKeepsTheFullID(t *testing.T) {
	got, err := EnvironmentObjectName("01A25456-0000-7000-8000-00000000ABCD")
	if err != nil {
		t.Fatalf("EnvironmentObjectName: %v", err)
	}
	want := "env-" + "01a25456000070008000" + "00000000abcd"
	if got != want {
		t.Errorf("EnvironmentObjectName = %q, want %q", got, want)
	}
	// Same normalisation as the conversation name: every non-[a-z0-9]
	// character drops; nothing truncates.
	got, err = EnvironmentObjectName("  Prep_ID! 42  ")
	if err != nil {
		t.Fatalf("EnvironmentObjectName: %v", err)
	}
	if got != "env-prepid42" {
		t.Errorf("EnvironmentObjectName = %q, want %q", got, "env-prepid42")
	}
	if _, err := EnvironmentObjectName("   "); err == nil {
		t.Error("EnvironmentObjectName of an empty id returned no error")
	}
	if _, err := EnvironmentObjectName("---"); err == nil {
		t.Error("EnvironmentObjectName of an id with no name-safe characters returned no error")
	}
}

// An environment-preparation pod (ADR-0093, Dogfood D3) is named `env-<32hex>`
// from COMMUNICATION_ENV_PREPARE_ID, carries the environment label and nothing
// else of the identity labels, and its Secret volume points at the Secret
// named like the pod.
func TestEnvironmentPodCarriesTheEnvironmentIdentity(t *testing.T) {
	in := sampleInput()
	in.AttemptID = ""
	in.EnvironmentID = "01A25456-0000-7000-8000-00000000ENV0"
	// Environment pods carry the claim exactly like conversation pods: only
	// the granted subtrees, never the roots (ADR-0092 Decision 3).
	in.ClaimPaths = nil
	in.ClaimMounts = []ClaimMount{
		{Path: "/data/repos/m1.git", SubPath: "repos/m1.git", ReadOnly: true},
		{Path: "/data/workspaces/envprep/home", SubPath: "workspaces/envprep/home"},
	}
	pod, err := in.Pod()
	if err != nil {
		t.Fatalf("Pod: %v", err)
	}
	wantName := "env-" + "01a2545600007000800000000000env0"
	if pod.Name != wantName {
		t.Errorf("pod name = %q, want %q", pod.Name, wantName)
	}
	if pod.Labels[LabelEnvironment] != "01a25456-0000-7000-8000-00000000env0" {
		t.Errorf("environment label = %q", pod.Labels[LabelEnvironment])
	}
	if _, ok := pod.Labels[LabelAttempt]; ok {
		t.Error("an environment pod carries the attempt label")
	}
	if _, ok := pod.Labels[LabelConversation]; ok {
		t.Error("an environment pod carries the conversation label")
	}
	// The pod's own Secret, named like the pod, projected as the env source.
	for _, v := range pod.Spec.Volumes {
		if v.Name == VolumeEnvSrc {
			if v.Secret == nil || v.Secret.SecretName != wantName {
				t.Errorf("env source secret = %+v, want the Secret named %q", v.Secret, wantName)
			}
		}
	}
	// The granted subtrees, and neither claim root mounted whole.
	granted := map[string]corev1.VolumeMount{}
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		if m.Name == VolumeWorkspace {
			granted[m.MountPath] = m
		}
	}
	if len(granted) != 2 {
		t.Errorf("claim mounts in the pod = %v, want exactly the two granted subtrees", granted)
	}
	for _, root := range []string{"/data/workspaces", "/data/repos", "/sandbox-policy"} {
		if _, ok := granted[root]; ok {
			t.Errorf("the environment pod mounts the claim root %s whole", root)
		}
	}
	if m := granted["/data/repos/m1.git"]; m.SubPath != "repos/m1.git" || !m.ReadOnly {
		t.Errorf("mirror mount = %+v, want read-only at subPath repos/m1.git", m)
	}
	if m := granted["/data/workspaces/envprep/home"]; m.SubPath != "workspaces/envprep/home" || m.ReadOnly {
		t.Errorf("env-prep directory mount = %+v, want writable at subPath workspaces/envprep/home", m)
	}
}

// Validate refuses an input naming more than one owner: a pod is named for
// exactly one of attempt, conversation or environment.
func TestPodInputValidateRefusesMoreThanOneOwnerID(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*PodInput)
	}{
		{"attempt plus conversation", func(in *PodInput) { in.ConversationID = "01a25456-0000-7000-8000-00000000abcd" }},
		{"attempt plus environment", func(in *PodInput) { in.EnvironmentID = "01a25456-0000-7000-8000-00000000abcd" }},
		{"conversation plus environment", func(in *PodInput) {
			in.AttemptID = ""
			in.ConversationID = "01a25456-0000-7000-8000-00000000abcd"
			in.EnvironmentID = "01a25456-0000-7000-8000-00000000abcd"
		}},
		{"all three", func(in *PodInput) {
			in.ConversationID = "01a25456-0000-7000-8000-00000000abcd"
			in.EnvironmentID = "01a25456-0000-7000-8000-00000000abcd"
		}},
	} {
		in := sampleInput()
		tc.mutate(&in)
		err := in.Validate()
		if err == nil {
			t.Errorf("%s: Validate returned no error", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), "exactly one") {
			t.Errorf("%s: error %q does not mention %q", tc.name, err, "exactly one")
		}
	}
}

func TestBuildPodForConversationCarriesTheConversationIdentity(t *testing.T) {
	in := sampleInput()
	in.AttemptID = ""
	in.ConversationID = "01A25456-0000-7000-8000-00000000ABCD"
	// ADR-0092 Decision 3: a chat pod outlives a single turn, so it never mounts
	// a claim root whole — that would leave every other chat's clone on its
	// filesystem. It carries only the subtrees its own plan granted.
	in.ClaimPaths = nil
	in.ClaimMounts = []ClaimMount{
		{Path: "/data/repos/abc.git", SubPath: "repos/abc.git", ReadOnly: true},
		{Path: "/data/workspaces/run/abc/home", SubPath: "workspaces/run/abc/home"},
	}
	pod, err := in.Pod()
	if err != nil {
		t.Fatalf("Pod: %v", err)
	}
	wantName := "chat-" + "01a25456000070008000" + "00000000abcd"
	if pod.Name != wantName {
		t.Errorf("pod name = %q, want %q", pod.Name, wantName)
	}
	if pod.Labels[LabelConversation] != "01a25456-0000-7000-8000-00000000abcd" {
		t.Errorf("conversation label = %q", pod.Labels[LabelConversation])
	}
	if _, ok := pod.Labels[LabelAttempt]; ok {
		t.Error("a conversation pod carries the attempt label")
	}
	if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Error("a conversation pod must not automount a service-account token")
	}
	if pod.Spec.Containers[0].SecurityContext == nil ||
		pod.Spec.Containers[0].SecurityContext.Capabilities == nil ||
		len(pod.Spec.Containers[0].SecurityContext.Capabilities.Drop) != 1 ||
		pod.Spec.Containers[0].SecurityContext.Capabilities.Drop[0] != "ALL" {
		t.Error("a conversation pod's container must drop ALL capabilities")
	}
	if pod.Spec.SecurityContext == nil || pod.Spec.SecurityContext.SeccompProfile == nil ||
		pod.Spec.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Error("a conversation pod must run with the RuntimeDefault seccomp profile")
	}
}

func TestBuildPodSecurityContextMatchesTheADR(t *testing.T) {
	pod, err := sampleInput().Pod()
	if err != nil {
		t.Fatalf("Pod: %v", err)
	}
	sc := pod.Spec.SecurityContext
	if sc == nil {
		t.Fatal("pod has no SecurityContext")
	}
	if sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot {
		t.Error("runAsNonRoot must be true")
	}
	if sc.RunAsUser == nil || *sc.RunAsUser != 10001 {
		t.Errorf("runAsUser = %v, want 10001", sc.RunAsUser)
	}
	if sc.RunAsGroup == nil || *sc.RunAsGroup != 10001 {
		t.Errorf("runAsGroup = %v, want 10001", sc.RunAsGroup)
	}
	if sc.FSGroup == nil || *sc.FSGroup != 10001 {
		t.Errorf("fsGroup = %v, want 10001", sc.FSGroup)
	}
	if sc.SeccompProfile == nil || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Errorf("seccompProfile = %+v, want RuntimeDefault", sc.SeccompProfile)
	}
	if pod.Spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("restartPolicy = %q, want Never", pod.Spec.RestartPolicy)
	}
	if pod.Spec.NodeName != "talos-agent-1" {
		t.Errorf("nodeName = %q, want the worker's node", pod.Spec.NodeName)
	}
	if pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken {
		t.Error("automountServiceAccountToken must be false: an agent pod gets no identity")
	}
	if pod.Spec.EnableServiceLinks == nil || *pod.Spec.EnableServiceLinks {
		t.Error("enableServiceLinks must be false: service env would describe the platform to the agent")
	}
	if len(pod.Spec.Containers) != 1 {
		t.Fatalf("containers = %d, want exactly one", len(pod.Spec.Containers))
	}
	c := pod.Spec.Containers[0]
	cs := c.SecurityContext
	if cs == nil || cs.AllowPrivilegeEscalation == nil || *cs.AllowPrivilegeEscalation {
		t.Error("container allowPrivilegeEscalation must be false")
	}
	if cs.Capabilities == nil || len(cs.Capabilities.Drop) != 1 || cs.Capabilities.Drop[0] != "ALL" {
		t.Errorf("container capabilities = %+v, want drop [ALL]", cs.Capabilities)
	}
	if cs.SELinuxOptions != nil || cs.AppArmorProfile != nil || cs.ProcMount != nil {
		t.Error("the ADR names no SELinux/AppArmor/proc override; the pod must not grow one here")
	}
}

func TestBuildPodIdentityEntrypointAndVolumes(t *testing.T) {
	pod, err := sampleInput().Pod()
	if err != nil {
		t.Fatalf("Pod: %v", err)
	}
	if got := pod.Name; got != "att-9f2c4d6e-1a2b-4c" {
		t.Errorf("name = %q", got)
	}
	if got := pod.Labels[LabelAttempt]; got != "9f2c4d6e-1a2b-4c3d-8e9f-0a1b2c3d4e5f" {
		t.Errorf("%s = %q, want the full attempt id", LabelAttempt, got)
	}
	if got := pod.Labels[LabelManagedBy]; got != ManagedByValue {
		t.Errorf("%s = %q, want %q", LabelManagedBy, got, ManagedByValue)
	}
	c := pod.Spec.Containers[0]
	if strings.Join(c.Command, " ") != "communication pod-wait" {
		t.Errorf("command = %v, want [communication pod-wait]", c.Command)
	}
	if c.Image != "ghcr.io/dbirks/communication-worker:0.9.0" {
		t.Errorf("image = %q", c.Image)
	}
	if c.ImagePullPolicy != corev1.PullIfNotPresent {
		t.Errorf("imagePullPolicy = %q, want IfNotPresent (the kind script loads a local image)", c.ImagePullPolicy)
	}
	if len(pod.Spec.InitContainers) != 1 || pod.Spec.InitContainers[0].Name != InitEnv {
		t.Fatalf("initContainers = %+v, want the environment copy", pod.Spec.InitContainers)
	}
	init := pod.Spec.InitContainers[0]
	script := strings.Join(init.Args, " ")
	for _, want := range []string{
		"umask 077",
		"chmod 700 '" + EnvDir + "'",
		"chmod 600 '" + EnvFilePath("OPENAI_API_KEY") + "'",
		// Each copy reads the Secret projection at `env/<NAME>` and writes the
		// wrapper's directory at the same relative name.
		"cp '" + EnvSourcePath("OPENAI_API_KEY") + "' '" + EnvFilePath("OPENAI_API_KEY") + "'",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("environment init script missing %q:\n%s", want, script)
		}
	}
	// Only the file NAMES may appear: a value in an init script would be a value
	// in the pod spec, which is the leak ADR-0082 Decision 5 closes.
	if strings.Contains(script, "sk-ant-") || strings.Contains(script, "secret-value") {
		t.Errorf("environment init script carries a value:\n%s", script)
	}

	mounts := map[string]corev1.VolumeMount{}
	for _, m := range c.VolumeMounts {
		mounts[m.MountPath] = m
	}
	for _, p := range []string{"/data/workspaces", "/data/repos", "/sandbox-policy"} {
		m, ok := mounts[p]
		if !ok {
			t.Fatalf("agent container does not mount the claim at %s (the plan names that path)", p)
		}
		if m.Name != VolumeWorkspace {
			t.Errorf("mount at %s is volume %q, want the claim", p, m.Name)
		}
		if want := path.Base(p); m.SubPath != want {
			t.Errorf("mount at %s has subPath %q, want %q (the claim holds the root by its own name)", p, m.SubPath, want)
		}
		if m.ReadOnly {
			t.Errorf("mount at %s is read-only: the worker and the agent both write there", p)
		}
	}
	if _, ok := mounts["/sandbox-home"]; !ok {
		t.Error("nono's HOME must be a pod-private directory, not the worker's")
	}
	if m, ok := mounts[AttemptDir]; !ok || m.Name != VolumeAttempt || !m.ReadOnly {
		t.Errorf("attempt emptyDir mount = %+v (ok=%t): the delivered environment is an input, not a scratch directory", m, ok)
	}
	// The Secret projection itself must never reach the agent container: it is
	// `..data` symlinks at a mode the pod did not choose, and the whole point of
	// the copy is that the session reads 0600 regular files or nothing.
	for _, m := range c.VolumeMounts {
		if m.Name == VolumeEnvSrc {
			t.Errorf("agent container mounts the Secret projection at %s: only the init container may read it", m.MountPath)
		}
	}
	vols := map[string]corev1.Volume{}
	for _, v := range pod.Spec.Volumes {
		vols[v.Name] = v
	}
	if v, ok := vols[VolumeWorkspace]; !ok || v.PersistentVolumeClaim == nil || v.PersistentVolumeClaim.ClaimName != "communication-workspaces" {
		t.Errorf("claim volume = %+v", vols[VolumeWorkspace])
	}
	src := vols[VolumeEnvSrc]
	if src.Secret == nil || src.Secret.SecretName != pod.Name {
		t.Errorf("environment source volume does not name the attempt secret: %+v", src.Secret)
	}
	if len(src.Secret.Items) != 3 {
		t.Errorf("environment source volume projects %d items, want exactly the 3 entries the launch carries", len(src.Secret.Items))
	}
	// Every key is projected as `env/<NAME>`, which is the file the wrapper reads;
	// a Secret key cannot carry that path itself (Kubernetes keys forbid `/`), so
	// the projection is what realises the layout.
	projected := map[string]string{}
	for _, it := range src.Secret.Items {
		projected[it.Key] = it.Path
	}
	for _, name := range []string{"PATH", "HOME", "OPENAI_API_KEY"} {
		if want := EnvFileDir + "/" + name; projected[name] != want {
			t.Errorf("secret key %q projects to %q, want %q", name, projected[name], want)
		}
	}
	if src.Secret.DefaultMode == nil || *src.Secret.DefaultMode != secretFileMode {
		t.Errorf("secret defaultMode = %v, want %o (group-read: the init container is not root)", src.Secret.DefaultMode, secretFileMode)
	}
	if v, ok := vols[VolumeAttempt]; !ok || v.EmptyDir == nil {
		t.Errorf("attempt emptyDir missing: %+v", vols)
	}
}

func TestBuildPodCarriesSandboxDirsButNeverSecrets(t *testing.T) {
	pod, err := sampleInput().Pod()
	if err != nil {
		t.Fatalf("Pod: %v", err)
	}
	env := map[string]string{}
	for _, e := range pod.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	if env["COMMUNICATION_SANDBOX_HOME"] != "/sandbox-home" {
		t.Errorf("COMMUNICATION_SANDBOX_HOME = %q: the in-pod probe runs with the container's environment, not the worker's", env["COMMUNICATION_SANDBOX_HOME"])
	}
	if env["COMMUNICATION_SANDBOX_SELFTEST_DIR"] != "/sandbox-selftest" {
		t.Errorf("COMMUNICATION_SANDBOX_SELFTEST_DIR = %q", env["COMMUNICATION_SANDBOX_SELFTEST_DIR"])
	}
	if len(env) != 2 {
		t.Errorf("the attempt container carries %d environment variables %v; the session's are built from scratch at exec time", len(env), env)
	}
}

func TestPodInputValidateRefusesTheUnshapable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*PodInput)
		want   string
	}{
		{"no namespace", func(in *PodInput) { in.Namespace = "" }, "COMMUNICATION_AGENT_NAMESPACE"},
		{"no image", func(in *PodInput) { in.Image = "" }, "COMMUNICATION_AGENT_POD_IMAGE"},
		{"no owner id", func(in *PodInput) { in.AttemptID = "" }, "exactly one of attempt id, conversation id and environment id must be set"},
		{"both owner ids", func(in *PodInput) { in.ConversationID = "01a25456-0000-7000-8000-00000000abcd" }, "exactly one"},
		{"environment plus attempt id", func(in *PodInput) { in.EnvironmentID = "01a25456-0000-7000-8000-00000000abcd" }, "exactly one"},
		{"claim without paths", func(in *PodInput) { in.ClaimPaths = nil }, "names no path"},
		{"paths without a claim", func(in *PodInput) { in.Claim = "" }, "COMMUNICATION_AGENT_WORKSPACE_PVC"},
		{"path with a quote", func(in *PodInput) { in.LocalPaths = []string{"/sandbox'; reboot"} }, "not a clean absolute path"},
		{"nested mounts", func(in *PodInput) {
			in.ClaimPaths = []string{"/data", "/data/workspaces", "/sandbox-policy"}
		}, "sits inside mount"},
		{"delivered-environment mount shadowed", func(in *PodInput) {
			in.LocalPaths = []string{"/sandbox-home", "/sandbox-selftest", EnvDir}
		}, "sits inside mount"},
		{"bad credential name", func(in *PodInput) { in.EnvNames = []string{"BAD NAME"} }, "usable file name"},
		{"no environment names", func(in *PodInput) { in.EnvNames = nil }, "carries no launch environment"},
		{"sandbox home off volume", func(in *PodInput) { in.SandboxHome = "/nowhere" }, "no volume covers"},
		// A conversation or environment pod with the claim and no grant would
		// mount nothing at all, so every plan path would resolve to an empty
		// directory.
		{"conversation with no grant", func(in *PodInput) {
			in.AttemptID = ""
			in.ConversationID = "01a25456-0000-7000-8000-00000000abcd"
		}, "has no grant on the workspace claim"},
		{"environment with no grant", func(in *PodInput) {
			in.AttemptID = ""
			in.EnvironmentID = "01a25456-0000-7000-8000-00000000abcd"
		}, "has no grant on the workspace claim"},
		// An escaping subPath would mount a sibling directory over the grant.
		{"claim mount escaping the claim", func(in *PodInput) {
			in.AttemptID = ""
			in.ConversationID = "01a25456-0000-7000-8000-00000000abcd"
			in.ClaimMounts = []ClaimMount{{Path: "/data/workspaces/abc", SubPath: "../other"}}
		}, "escapes the claim"},
		{"claim mount subPath is absolute", func(in *PodInput) {
			in.AttemptID = ""
			in.ConversationID = "01a25456-0000-7000-8000-00000000abcd"
			in.ClaimMounts = []ClaimMount{{Path: "/data/workspaces/abc", SubPath: "/data/workspaces/abc"}}
		}, "not a clean relative path"},
		{"claim mount with no path", func(in *PodInput) {
			in.AttemptID = ""
			in.ConversationID = "01a25456-0000-7000-8000-00000000abcd"
			in.ClaimMounts = []ClaimMount{{SubPath: "workspaces/abc"}}
		}, "claim mount paths"},
		// ADR-0093: with the toolchain claim set, the read-only /nix and
		// /toolchains take part in the nesting check — a local emptyDir or a
		// claim root under either would hide part of the prepared environment.
		{"local path under the toolchain mounts", func(in *PodInput) {
			in.ToolchainClaim = "node-toolchains-agent-1"
			in.LocalPaths = []string{"/sandbox-home", "/sandbox-selftest", "/nix/store"}
		}, "sits inside mount"},
		{"claim root under the toolchain mounts", func(in *PodInput) {
			in.ToolchainClaim = "node-toolchains-agent-1"
			in.ClaimPaths = []string{"/data/workspaces", "/data/repos", "/sandbox-policy", "/toolchains/mise"}
		}, "sits inside mount"},
	} {
		in := sampleInput()
		tc.mutate(&in)
		err := in.Validate()
		if err == nil {
			t.Errorf("%s: Validate returned no error", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %q does not mention %q", tc.name, err, tc.want)
		}
	}
}

func TestLocalVolumeNamesAreUniqueAndDNSLabels(t *testing.T) {
	seen := map[string]bool{}
	for _, p := range []string{"/sandbox-home", "/sandbox_selftest", "/home/worker/.claude", "/data/x/y"} {
		n := localVolumeName(p)
		if seen[n] {
			t.Fatalf("volume name %q collides (path %s)", n, p)
		}
		seen[n] = true
		if len(n) > 63 {
			t.Errorf("volume name %q exceeds 63 characters", n)
		}
		for _, r := range n {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				t.Errorf("volume name %q carries %q", n, r)
			}
		}
	}
}

// ADR-0093: with a toolchain claim the pod serves the prepared environment's
// two roots from it, read-only, at the same absolute paths the plan grants —
// and without one the pod spec carries neither volume nor mount (unchanged).
func TestBuildPodMountsTheToolchainClaimReadOnly(t *testing.T) {
	in := sampleInput()
	in.ToolchainClaim = "node-toolchains-agent-1"
	pod, err := in.Pod()
	if err != nil {
		t.Fatalf("Pod: %v", err)
	}
	vols := map[string]corev1.Volume{}
	for _, v := range pod.Spec.Volumes {
		vols[v.Name] = v
	}
	if v, ok := vols[VolumeToolchains]; !ok || v.PersistentVolumeClaim == nil || v.PersistentVolumeClaim.ClaimName != "node-toolchains-agent-1" {
		t.Fatalf("toolchain volume = %+v, want the PVC %q", vols[VolumeToolchains], "node-toolchains-agent-1")
	}
	mounts := map[string]corev1.VolumeMount{}
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		mounts[m.MountPath] = m
	}
	for wantPath, wantSub := range map[string]string{ToolchainNixPath: "nix", ToolchainDir: "toolchains"} {
		m, ok := mounts[wantPath]
		if !ok {
			t.Fatalf("agent container does not mount the toolchain claim at %s", wantPath)
		}
		if m.Name != VolumeToolchains {
			t.Errorf("mount at %s is volume %q, want %s", wantPath, m.Name, VolumeToolchains)
		}
		if m.SubPath != wantSub {
			t.Errorf("mount at %s has subPath %q, want %q (the claim holds each tree by its own name)", wantPath, m.SubPath, wantSub)
		}
		if !m.ReadOnly {
			t.Errorf("mount at %s is writable: the prepared environment is read-only input", wantPath)
		}
	}

	// Without the claim the pod spec is unchanged: no volume, no mounts.
	pod, err = sampleInput().Pod()
	if err != nil {
		t.Fatalf("Pod: %v", err)
	}
	for _, v := range pod.Spec.Volumes {
		if v.Name == VolumeToolchains {
			t.Errorf("pod without a toolchain claim carries volume %s", VolumeToolchains)
		}
	}
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		if m.Name == VolumeToolchains || m.MountPath == ToolchainNixPath || m.MountPath == ToolchainDir {
			t.Errorf("pod without a toolchain claim mounts %s at %s", m.Name, m.MountPath)
		}
	}
}

// ADR-0093 Dogfood D3: the toolchain mounts are read-write for the ONE pod
// that installs into them — the environment-preparation pod — and read-only
// for conversation and attempt pods, which must never be able to poison the
// next environment prepared on the node.
func TestBuildPodMountsToolchainWritableOnlyForEnvironmentPods(t *testing.T) {
	const ownerID = "01a25456-0000-7000-8000-00000000abcd"
	grantScopedInput := func(mutate func(*PodInput)) PodInput {
		in := sampleInput()
		in.AttemptID = ""
		in.ToolchainClaim = "node-toolchains-agent-1"
		// A grant-scoped pod mounts only its own granted subtrees, never a
		// claim root whole.
		in.ClaimMounts = []ClaimMount{{
			Path:     "/data/repos/" + ownerID,
			SubPath:  "repos/" + ownerID,
			ReadOnly: true,
		}}
		mutate(&in)
		return in
	}
	toolchainMounts := func(t *testing.T, in PodInput) map[string]corev1.VolumeMount {
		t.Helper()
		pod, err := in.Pod()
		if err != nil {
			t.Fatalf("Pod: %v", err)
		}
		out := map[string]corev1.VolumeMount{}
		for _, m := range pod.Spec.Containers[0].VolumeMounts {
			if m.Name == VolumeToolchains {
				out[m.MountPath] = m
			}
		}
		if len(out) != 2 {
			t.Fatalf("toolchain mounts = %v, want exactly the two claim paths", out)
		}
		return out
	}

	// The environment-preparation pod installs: its /nix and /toolchains are
	// read-write.
	env := grantScopedInput(func(in *PodInput) { in.EnvironmentID = ownerID })
	for p, m := range toolchainMounts(t, env) {
		if m.ReadOnly {
			t.Errorf("environment pod mount at %s is read-only: the preparation pod is the node's single installer", p)
		}
		if m.SubPath != map[string]string{ToolchainNixPath: "nix", ToolchainDir: "toolchains"}[p] {
			t.Errorf("mount at %s has subPath %q, want the claim's own name for the tree", p, m.SubPath)
		}
	}

	// The conversation pod reads: read-only, as before.
	conv := grantScopedInput(func(in *PodInput) { in.ConversationID = ownerID })
	for p, m := range toolchainMounts(t, conv) {
		if !m.ReadOnly {
			t.Errorf("conversation pod mount at %s is writable: only the preparation pod installs", p)
		}
	}

	// The attempt pod reads too: read-only, as before.
	attempt := sampleInput()
	attempt.ToolchainClaim = "node-toolchains-agent-1"
	for p, m := range toolchainMounts(t, attempt) {
		if !m.ReadOnly {
			t.Errorf("attempt pod mount at %s is writable: only the preparation pod installs", p)
		}
	}
}

// Per-root claims (the production shape: /workspaces and /repos on separate
// PVCs). An attempt pod mounts each root WHOLE from its own claim, with no
// subPath — each PVC holds exactly that root's tree, so there is no
// base-element prefix to add.
func TestBuildPodServesPerRootClaimsWholeForAnAttempt(t *testing.T) {
	in := sampleInput()
	in.Claim = ""
	in.RootClaims = map[string]string{
		"/workspaces": "ws-pvc",
		"/repos":      "repos-pvc",
	}
	in.ClaimPaths = []string{"/workspaces", "/repos"}
	pod, err := in.Pod()
	if err != nil {
		t.Fatalf("Pod: %v", err)
	}

	// Volume numbers are by SORTED root: /repos before /workspaces.
	wantVols := map[string]string{
		"communication-claim-1": "repos-pvc",
		"communication-claim-2": "ws-pvc",
	}
	seenVols := map[string]string{}
	for _, v := range pod.Spec.Volumes {
		if v.PersistentVolumeClaim == nil {
			continue
		}
		seenVols[v.Name] = v.PersistentVolumeClaim.ClaimName
	}
	if !reflect.DeepEqual(seenVols, wantVols) {
		t.Errorf("PVC volumes = %v, want %v", seenVols, wantVols)
	}

	mounts := map[string]corev1.VolumeMount{}
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		mounts[m.Name] = m
	}
	if _, ok := mounts[VolumeWorkspace]; ok {
		t.Error("a per-root-claim pod carries the shared-claim volume")
	}
	ws := mounts["communication-claim-2"]
	if ws.MountPath != "/workspaces" || ws.SubPath != "" || ws.ReadOnly {
		t.Errorf("workspaces mount = %+v, want /workspaces whole from its own PVC, writable", ws)
	}
	re := mounts["communication-claim-1"]
	if re.MountPath != "/repos" || re.SubPath != "" || re.ReadOnly {
		t.Errorf("repos mount = %+v, want /repos whole from its own PVC, writable", re)
	}
}

// A conversation pod under per-root claims serves each grant subtree from the
// claim of the root it sits in, with the subPath relative to that root (no
// base-element prefix) — and only the volumes its mounts actually use.
func TestConversationPodServesPerRootClaimSubtrees(t *testing.T) {
	in := sampleInput()
	in.AttemptID = ""
	in.ConversationID = "01A25456-0000-7000-8000-00000000ABCD"
	in.Claim = ""
	in.RootClaims = map[string]string{
		"/workspaces": "ws-pvc",
		"/repos":      "repos-pvc",
	}
	in.ClaimPaths = nil
	in.ClaimMounts = []ClaimMount{
		{Path: "/workspaces/C1", SubPath: "C1"},
		{Path: "/repos/m.git", SubPath: "m.git", ReadOnly: true},
	}
	pod, err := in.Pod()
	if err != nil {
		t.Fatalf("Pod: %v", err)
	}

	seenVols := map[string]string{}
	for _, v := range pod.Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			seenVols[v.Name] = v.PersistentVolumeClaim.ClaimName
		}
	}
	wantVols := map[string]string{
		"communication-claim-1": "repos-pvc",
		"communication-claim-2": "ws-pvc",
	}
	if !reflect.DeepEqual(seenVols, wantVols) {
		t.Errorf("PVC volumes = %v, want %v", seenVols, wantVols)
	}

	mounts := map[string]corev1.VolumeMount{}
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		mounts[m.Name+"/"+m.MountPath] = m
	}
	ws, ok := mounts["communication-claim-2//workspaces/C1"]
	if !ok || ws.SubPath != "C1" || ws.ReadOnly {
		t.Errorf("workspaces/C1 mount = %+v (present=%t), want writable from ws-pvc at subPath C1", ws, ok)
	}
	re, ok := mounts["communication-claim-1//repos/m.git"]
	if !ok || re.SubPath != "m.git" || !re.ReadOnly {
		t.Errorf("repos/m.git mount = %+v (present=%t), want read-only from repos-pvc at subPath m.git", re, ok)
	}
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		if m.MountPath == "/workspaces" || m.MountPath == "/repos" {
			t.Errorf("the conversation pod mounts the claim root %s whole", m.MountPath)
		}
	}
}

// The Validate refusals that keep a per-root layout honest: the two claim
// shapes are mutually exclusive, a mount must sit under a configured root, its
// subPath must be the one its own claim serves it at, and both roots and PVC
// names have the shapes a pod spec can carry.
func TestPodInputValidateRefusesPerRootClaimShapes(t *testing.T) {
	// Claim + RootClaims together: two layouts for the same paths.
	in := sampleInput()
	in.RootClaims = map[string]string{"/workspaces": "ws-pvc"}
	_, err := in.Pod()
	if err == nil || !strings.Contains(err.Error(), "both set") {
		t.Errorf("Claim + RootClaims together: err = %v, want a refusal naming both", err)
	}

	// ClaimPaths outside every per-root root: the pod would have no volume for it.
	in = sampleInput()
	in.Claim = ""
	in.RootClaims = map[string]string{"/workspaces": "ws-pvc"}
	in.ClaimPaths = []string{"/workspaces", "/elsewhere"}
	_, err = in.Pod()
	if err == nil || !strings.Contains(err.Error(), "/elsewhere") {
		t.Errorf("claim path outside every root: err = %v", err)
	}

	// Conversation mount under no root.
	in = sampleInput()
	in.AttemptID = ""
	in.ConversationID = "01A25456-0000-7000-8000-00000000ABCD"
	in.Claim = ""
	in.RootClaims = map[string]string{"/workspaces": "ws-pvc"}
	in.ClaimPaths = nil
	in.ClaimMounts = []ClaimMount{{Path: "/elsewhere/x", SubPath: "x"}}
	_, err = in.Pod()
	if err == nil || !strings.Contains(err.Error(), "/elsewhere/x") {
		t.Errorf("mount under no root: err = %v", err)
	}

	// A subPath that is not the one the mount's own PVC serves it at: one chat
	// reading another chat's directory.
	in = sampleInput()
	in.AttemptID = ""
	in.ConversationID = "01A25456-0000-7000-8000-00000000ABCD"
	in.Claim = ""
	in.RootClaims = map[string]string{"/workspaces": "ws-pvc"}
	in.ClaimPaths = nil
	in.ClaimMounts = []ClaimMount{{Path: "/workspaces/C1", SubPath: "C2"}}
	_, err = in.Pod()
	if err == nil || !strings.Contains(err.Error(), `serves it at "C1"`) {
		t.Errorf("wrong subPath: err = %v", err)
	}

	// An unnameable PVC.
	in = sampleInput()
	in.Claim = ""
	in.RootClaims = map[string]string{"/workspaces": "Bad PVC"}
	in.ClaimPaths = []string{"/workspaces"}
	_, err = in.Pod()
	if err == nil || !strings.Contains(err.Error(), "Bad PVC") {
		t.Errorf("bad PVC name: err = %v", err)
	}

	// A relative root.
	in = sampleInput()
	in.Claim = ""
	in.RootClaims = map[string]string{"workspaces": "ws-pvc"}
	in.ClaimPaths = []string{"/workspaces"}
	_, err = in.Pod()
	if err == nil || !strings.Contains(err.Error(), `root "workspaces"`) {
		t.Errorf("relative root: err = %v", err)
	}
}
