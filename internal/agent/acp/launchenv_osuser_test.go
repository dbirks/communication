package acp

// ADR-0096 § 2.1/§ 2.4 at the one function that decides what an `os_user` agent
// can actually reach: its environment. `LocalHome` is the single entry that makes
// a launched process the operator's own account rather than a unit's, and the four
// rules below are what keeps that from becoming a guess:
//
//   - the override moves HOME (and what hangs off it) and nothing else — TMPDIR
//     stays in the unit's worker-owned scratch, because a per-turn temp file laid
//     into a person's home is an edit they did not authorize;
//   - a path that is not absolute-and-clean is REFUSED, not normalised, because
//     `os.UserHomeDir()` returns `$HOME` verbatim and an unsandboxed child pointed
//     at `foo` reads whatever `./foo` holds while the journal says `os_user`
//     (ADR-0096 § 2.5's forbidden direction);
//   - the override requires a scratch root, so the fallback that would have put
//     TMPDIR inside the account directory cannot be reached by omission;
//   - the environment is still built from scratch: naming a person's home is not
//     an invitation to `os.Environ()`, and this test proves it with canaries this
//     process really carries rather than with names it never had.
//
// The last case is the sandboxed half, and it is here because ADR-0096 § 2.3 makes
// an `os_user` turn on a worker with a VERIFIED sandbox exactly that: the clean
// HOME rule that every sandboxed launch had before this policy existed must stay
// clean (`filepath.Clean(req.Home)`), since the containment check below compares
// this string against granted paths.

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The forbidden names, as the WORKER process can really carry them: each one is
// read by cmd/communication (worker.go / local.go / secrets.go) out of the
// environment this test process shares with the code under test. They are set to a
// canary below, so an accidental `append(os.Environ(), …)` in the launch path fails
// this test instead of passing it vacuously — which is the difference between a
// guard and a comment (ADR-0019 D1's leak is exactly the leak ADR-0096 § 2.4 states
// as the one exception, so the exception has to be pinned from both sides).
var forbiddenLaunchEnvNames = []string{
	"COMMUNICATION_DATABASE_URL",
	"COMMUNICATION_SECRET_KEYRING",
	"COMMUNICATION_PREVIEW_TOKEN_SECRET",
	"COMMUNICATION_ARTIFACT_ROOT",
	"COMMUNICATION_WORKSPACE_ROOT",
	"COMMUNICATION_REPOS_ROOT",
	"COMMUNICATION_ASSISTANT_API_KEY_FILE",
	"COMMUNICATION_SPEECH_API_KEY_FILE",
	"COMMUNICATION_MODEL_CHAT_API_KEY",
	"COMMUNICATION_CLAUDE_OAUTH_TOKEN_FILE",
	"COMMUNICATION_PI_API_KEY_FILE",
	"COMMUNICATION_OIDC_CLIENT_SECRET",
	"COMMUNICATION_BOOTSTRAP_ADMIN_SUBJECTS",
	"COMMUNICATION_NIX_BIN",
	"COMMUNICATION_APM_BINARY",
}

func canaryFor(name string) string { return "CANARY-MUST-NOT-REACH-AN-AGENT-" + name }

// setForbiddenEnvCanaries poisons the process environment with every name a worker
// can be started with, for the duration of one test.
func setForbiddenEnvCanaries(t *testing.T) {
	t.Helper()
	for _, name := range forbiddenLaunchEnvNames {
		t.Setenv(name, canaryFor(name))
	}
}

func envEntry(t *testing.T, env []string, name string) string {
	t.Helper()
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == name {
			return v
		}
	}
	return ""
}

func TestOsUserLaunchEnvMovesHomeAndOnlyHome(t *testing.T) {
	unit := t.TempDir()
	operator := t.TempDir()
	env, err := LaunchEnv(EnvRequest{
		Home:    filepath.Join(unit, "home"),
		Scratch: filepath.Join(unit, "scratch"),
		// The absolute, clean form is the only one that gets here at all; see the
		// refusal table below.
		LocalHome: operator,
	})
	if err != nil {
		t.Fatalf("LaunchEnv: %v", err)
	}
	if got := envEntry(t, env, "HOME"); got != operator {
		t.Errorf("HOME = %q, want the operator's account directory %q", got, operator)
	}
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"} {
		got := envEntry(t, env, name)
		if !strings.HasPrefix(got, operator) {
			t.Errorf("%s = %q, want it under the operator's HOME %q", name, got, operator)
		}
		if strings.Contains(got, filepath.Join(unit, "home")) {
			t.Errorf("%s = %q names the unit home, which the override was supposed to replace", name, got)
		}
	}
	// TMPDIR is the exception, and the reason the override is safe to make: the
	// unit's scratch tree is worker-owned and disposable, the account directory is
	// neither, and a per-turn temp file under the operator's HOME is a file the
	// product created in their home and will not remove.
	if want := filepath.Join(unit, "scratch", "tmp"); envEntry(t, env, "TMPDIR") != want {
		t.Errorf("TMPDIR = %q, want the unit's scratch %q", envEntry(t, env, "TMPDIR"), want)
	}
	if _, err := os.Stat(filepath.Join(operator, "tmp")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("no `tmp` directory may be created inside the operator's HOME (stat err = %v)", err)
	}
	// The JVM pair follows HOME (it is read from the passwd entry otherwise, which
	// names no operator at all) but keeps the unit's tmpdir.
	if got := envEntry(t, env, "GRADLE_USER_HOME"); !strings.HasPrefix(got, operator) {
		t.Errorf("GRADLE_USER_HOME = %q, want it under the operator's HOME", got)
	}
	if jto := envEntry(t, env, "JAVA_TOOL_OPTIONS"); !strings.Contains(jto, "-Duser.home="+operator) ||
		!strings.Contains(jto, "-Djava.io.tmpdir="+filepath.Join(unit, "scratch", "tmp")) {
		t.Errorf("JAVA_TOOL_OPTIONS = %q, want the operator's home and the unit's tmpdir", jto)
	}
}

// TestOsUserLaunchEnvRefusesAPathItCannotName is finding 1's and finding 6's rule
// stated where it is cheapest to state it: the request itself. Every refusal here
// must be a refusal — a normalised launch would name a directory nobody pointed at,
// and the turn would journal `os_user` over it.
func TestOsUserLaunchEnvRefusesAPathItCannotName(t *testing.T) {
	unit := t.TempDir()
	for _, tc := range []struct {
		name  string
		req   EnvRequest
		wants string
	}{
		{
			name: "relative account directory",
			// The exact shape `HOME=foo communication local …` produces:
			// os.UserHomeDir() answers verbatim.
			req:   EnvRequest{Home: filepath.Join(unit, "home"), Scratch: unit, LocalHome: "foo"},
			wants: "not an absolute, clean path",
		},
		{
			name:  "account directory needing cleaning",
			req:   EnvRequest{Home: filepath.Join(unit, "home"), Scratch: unit, LocalHome: unit + "/."},
			wants: "not an absolute, clean path",
		},
		{
			// Same directory, spelled so that Clean would move it: the string the
			// plan carries must be the string that was named.
			name:  "account directory with a traversal in it",
			req:   EnvRequest{Home: filepath.Join(unit, "home"), Scratch: unit, LocalHome: unit + "/../" + filepath.Base(unit)},
			wants: "not an absolute, clean path",
		},
		{
			// Unreachable from the unit path today (wsgit.Layout always names a
			// scratch root); refused so it stays unreachable.
			name:  "account directory with no scratch root",
			req:   EnvRequest{Home: filepath.Join(unit, "home"), LocalHome: unit},
			wants: "names no Scratch root",
		},
		{
			name:  "no unit home at all",
			req:   EnvRequest{Scratch: unit, LocalHome: unit},
			wants: "",
		},
	} {
		err := tc.req.Validate()
		if err == nil {
			t.Errorf("%s: Validate accepted %#v", tc.name, tc.req)
			continue
		}
		if !errors.Is(err, ErrNoAgentHome) && tc.wants == "" {
			t.Errorf("%s: Validate = %v, want ErrNoAgentHome", tc.name, err)
		}
		if tc.wants != "" && !strings.Contains(err.Error(), tc.wants) {
			t.Errorf("%s: Validate = %v, want it to say %q", tc.name, err, tc.wants)
		}
		// The refusal is the whole answer: LaunchEnv runs Validate first, so no
		// shape below can reach an environment.
		if _, lerr := LaunchEnv(tc.req); lerr == nil {
			t.Errorf("%s: LaunchEnv launched with a request Validate refuses", tc.name)
		}
	}
}

// TestOsUserLaunchEnvCarriesNoneOfTheWorkersSecrets is ADR-0096 § 2.4's exception
// read from the other side: the override names a bigger directory, it does not open
// the worker's own environment. The canaries are set in this process first, so a
// leak would be caught rather than assumed absent.
func TestOsUserLaunchEnvCarriesNoneOfTheWorkersSecrets(t *testing.T) {
	setForbiddenEnvCanaries(t)
	unit := t.TempDir()
	env, err := LaunchEnv(EnvRequest{
		Home:      filepath.Join(unit, "home"),
		Scratch:   unit,
		LocalHome: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("LaunchEnv: %v", err)
	}
	joined := strings.Join(env, "\n")
	for _, name := range forbiddenLaunchEnvNames {
		if canary := canaryFor(name); strings.Contains(joined, canary) {
			t.Errorf("the launch environment carries %s, whose canary this process set: the from-scratch rule (ADR-0019 D1) leaked the worker's environment into an agent that can read the whole account", name)
		}
		if slices.ContainsFunc(env, func(kv string) bool {
			k, _, _ := strings.Cut(kv, "=")
			return k == name
		}) {
			t.Errorf("the launch environment names %s at all", name)
		}
	}
	if !strings.HasPrefix(envEntry(t, env, "PATH"), "/") && envEntry(t, env, "PATH") != "" {
		t.Logf("PATH = %q (inherited from this test process, as documented)", envEntry(t, env, "PATH"))
	}
}

// TestLaunchEnvCleansTheUnitHomeForASandboxedLaunch is the § 2.3 arm's half of the
// same honesty: a verified sandbox makes an `os_user` turn an ordinary sandboxed
// launch, and a sandboxed launch's HOME must be clean BEFORE the containment
// comparison — or `/w/unit/../unit/home` names the unit's own home in the plan and
// slips past the check that refuses a child inheriting the worker's HOME.
func TestLaunchEnvCleansTheUnitHomeForASandboxedLaunch(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "unit", "home")
	// Spelled by hand: filepath.Join would clean it.
	unclean := root + string(filepath.Separator) + "unit" + string(filepath.Separator) + ".." +
		string(filepath.Separator) + "unit" + string(filepath.Separator) + "home"
	env, err := LaunchEnv(EnvRequest{Home: unclean, Scratch: filepath.Join(root, "scratch")})
	if err != nil {
		t.Fatalf("LaunchEnv: %v", err)
	}
	if got := envEntry(t, env, "HOME"); got != home {
		t.Errorf("HOME = %q, want the cleaned unit home %q (a sandbox's grants are compared against this string verbatim)", got, home)
	}
	for _, name := range []string{"XDG_CONFIG_HOME", "GRADLE_USER_HOME"} {
		if got := envEntry(t, env, name); strings.Contains(got, "/..") {
			t.Errorf("%s = %q carries an uncleaned traversal", name, got)
		}
	}
}
