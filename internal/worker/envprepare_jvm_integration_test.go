//go:build envint

// The JVM row of the real-install matrix (ADR-0093 D5): for each kind, the
// REAL EnvPreparer under the REAL nono sandbox prepares
// testdata/environments/<kind>/jvm/ (Java 25 + Gradle 9.9.3 and a one-class
// Gradle project), and the prepared environment must then run `java
// -version`, `gradle --version` and an offline `gradle hello` that prints
// JVM-FIXTURE-OK. Same gate and helpers as envprepare_integration_test.go;
// each kind prints one `TOOLCHAIN-ROW {json}` line with kind "<kind>+jvm".
package worker_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/dbirks/communication/internal/domain"
	"github.com/dbirks/communication/internal/environment"
	"github.com/dbirks/communication/internal/sandbox/nono"
	"github.com/dbirks/communication/internal/worker"
)

func TestIntegrationEnvPrepareJVM(t *testing.T) {
	if strings.TrimSpace(os.Getenv("COMMUNICATION_ENVINT")) != "1" {
		t.Skip("COMMUNICATION_ENVINT=1 not set: the real-install matrix runs only where the real tools exist (the nightly Environments workflow)")
	}
	nonoBin := envIntNonoBin(t)
	launcher := &nono.Launcher{Binary: nonoBin, Home: t.TempDir()}
	caps, err := launcher.Probe(context.Background())
	if err != nil {
		t.Skipf("nono probe: %v", err)
	}
	if !caps.Filesystem {
		t.Skipf("no observed Landlock filesystem support (%v)", caps.Notes)
	}
	workerBin := envIntWorkerBin(t)
	for _, kind := range strings.Fields(envIntKinds) {
		kind := kind
		t.Run(kind, func(t *testing.T) {
			envIntJVMKind(t, kind, nonoBin, launcher, workerBin)
		})
	}
}

// javaVersionLine matches the first line of `java -version`:
// openjdk version "25.0.1" 2025-10-21 (LTS).
var javaVersionLine = regexp.MustCompile(`version "([^"]+)"`)

// gradleVersionLine matches `gradle --version`'s "Gradle 9.9.3" line.
var gradleVersionLine = regexp.MustCompile(`(?m)^Gradle ([0-9][^\s]*)`)

func envIntJVMKind(t *testing.T, kind, nonoBin string, launcher *nono.Launcher, workerBin string) {
	t.Helper()
	src := filepath.Join(envIntFixtureRoot(t), kind, "jvm")
	if _, err := os.Stat(src); err != nil {
		t.Skipf("no jvm fixture for %s", kind)
	}
	timeout := worker.DefaultEnvPrepareTimeout
	if raw := strings.TrimSpace(os.Getenv("COMMUNICATION_ENV_TIMEOUT")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			timeout = d
		}
	}
	p := &worker.EnvPreparer{
		Sandbox:      launcher,
		LauncherHome: t.TempDir(),
		PolicyDir:    envintDir(t),
		SandboxPath:  nonoBin,
		Enforcement:  domain.EnforceRequired,
		Binary:       workerBin,
		CacheDir:     t.TempDir(),
		Timeout:      timeout,
	}
	repo := envintDir(t)
	envIntCopyTree(t, src, repo)
	row := map[string]any{"kind": kind + "+jvm", "versions": map[string]string{}}
	defer func() { envIntRow(kind+"+jvm", row) }()

	start := time.Now()
	res, outcome, err := p.Prepare(context.Background(), worker.EnvRequest{
		ConversationID: "envint-jvm-" + kind,
		RepoDir:        repo,
		Home:           envintDir(t),
		Scratch:        envintDir(t),
	})
	row["cold_ms"] = time.Since(start).Milliseconds()
	if err != nil {
		if strings.Contains(err.Error(), "is not installed in this image") {
			row["verdict"] = "tool-missing: " + err.Error()
			t.Skipf("%s", row["verdict"])
		}
		row["verdict"] = "prepare-failed: " + err.Error()
		for _, line := range outcome.LogTail {
			t.Logf("prepare log: %s", line)
		}
		t.Fatalf("jvm %s: Prepare: %v", kind, err)
	}
	if res.Kind != environment.Kind(kind) {
		t.Errorf("jvm %s: Result kind = %q", kind, res.Kind)
	}
	row["versions"] = res.Versions

	// The prepared environment, the way the agent gets it: PATH prepended,
	// Env applied, a fresh HOME (Gradle writes ~/.gradle).
	home := envintDir(t)
	env := []string{
		"PATH=" + strings.Join(append(append([]string{}, res.PathEntries...), "/usr/local/bin", "/usr/bin", "/bin"), ":"),
		"HOME=" + home,
		"GRADLE_USER_HOME=" + filepath.Join(home, ".gradle"),
		"GRADLE_OPTS=-Djava.io.tmpdir=" + home,
	}
	for k, v := range res.Env {
		env = append(env, k+"="+v)
	}
	run := func(name string, args ...string) string {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		path, lerr := lookPathIn(name, res.PathEntries)
		if lerr != nil {
			t.Errorf("jvm %s: %s not on the prepared PATH %v", kind, name, res.PathEntries)
			return ""
		}
		cmd := exec.CommandContext(ctx, path, args...)
		cmd.Dir, cmd.Env = repo, env
		out, rerr := cmd.CombinedOutput()
		if rerr != nil {
			t.Errorf("jvm %s: %s %v: %v\n%s", kind, name, args, rerr, out)
		}
		return string(out)
	}

	jv := run("java", "-version")
	if m := javaVersionLine.FindStringSubmatch(jv); m != nil {
		row["java"] = m[1]
		if !strings.HasPrefix(m[1], "25") {
			t.Errorf("jvm %s: java -version = %q, want 25.x", kind, m[1])
		}
	} else {
		t.Errorf("jvm %s: no version in java -version output: %s", kind, jv)
	}
	gv := run("gradle", "--version", "--offline")
	if m := gradleVersionLine.FindStringSubmatch(gv); m != nil {
		row["gradle"] = m[1]
		if m[1] != "9.9.3" {
			t.Errorf("jvm %s: gradle --version = %q, want 9.9.3", kind, m[1])
		}
	} else {
		t.Errorf("jvm %s: no version in gradle --version output: %s", kind, gv)
	}
	hello := run("gradle", "--offline", "--no-daemon", "-q", "hello")
	if i := strings.Index(hello, "JVM-FIXTURE-OK"); i >= 0 {
		row["build"] = strings.TrimSpace(strings.SplitN(hello[i:], "\n", 2)[0])
	} else {
		t.Errorf("jvm %s: gradle hello did not print JVM-FIXTURE-OK:\n%s", kind, hello)
	}
	if t.Failed() {
		row["verdict"] = "run-failed"
	} else {
		row["verdict"] = "ok"
	}
}

// lookPathIn finds name in the prepared PATH entries only: the point is that
// the preparation, not the image, supplied the tool.
func lookPathIn(name string, dirs []string) (string, error) {
	for _, d := range dirs {
		p := filepath.Join(d, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", exec.ErrNotFound
}
