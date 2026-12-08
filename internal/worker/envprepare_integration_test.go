//go:build envint

// The real-install matrix for environment preparation (ADR-0093 D5): the
// REAL EnvPreparer, the REAL nono sandbox, and the REAL toolchain binaries,
// run against the fixtures in testdata/environments/<kind>/. Skipped unless
// COMMUNICATION_ENVINT=1 — this file never runs in the ordinary unit suite
// (the tag keeps it out), and on a host without nono/mise/nix it skips with
// the missing precondition named (the repo rule: skips require a missing
// precondition, never the outcome).
//
// The nightly Environments workflow (.github/workflows/environments.yml)
// compiles this binary and runs it inside the worker image; every kind
// prints one `TOOLCHAIN-ROW {json}` line on stdout (cold ms, warm ms,
// versions, verdict) which the workflow turns into docs/compatibility/
// TOOLCHAINS.md rows — observed rows only, never prefilled.
package worker_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dbirks/communication/internal/domain"
	"github.com/dbirks/communication/internal/environment"
	"github.com/dbirks/communication/internal/sandbox/nono"
	"github.com/dbirks/communication/internal/worker"
)

// envIntKinds is the precedence order of the five declaration kinds.
const envIntKinds = "mise tool-versions devbox devenv flake"

// envIntFixtureRoot is where the honest/malicious fixture trees live: the
// workflow mounts them at /fixtures; a local run uses the checkout.
func envIntFixtureRoot(t *testing.T) string {
	t.Helper()
	if v := strings.TrimSpace(os.Getenv("COMMUNICATION_ENV_FIXTURES")); v != "" {
		if _, err := os.Stat(v); err != nil {
			t.Fatalf("COMMUNICATION_ENV_FIXTURES=%q: %v", v, err)
		}
		return v
	}
	return filepath.Clean(filepath.Join("..", "..", "testdata", "environments"))
}

// envIntNonoBin finds the real nono: $COMMUNICATION_NONO_BIN, else
// /usr/local/bin/nono (the worker image's pin), else PATH. A missing binary
// is a missing precondition and skips the whole matrix.
func envIntNonoBin(t *testing.T) string {
	t.Helper()
	if v := strings.TrimSpace(os.Getenv("COMMUNICATION_NONO_BIN")); v != "" {
		return v
	}
	const imagePin = "/usr/local/bin/nono"
	if _, err := os.Stat(imagePin); err == nil {
		return imagePin
	}
	if p, err := exec.LookPath("nono"); err == nil {
		return p
	}
	t.Skip("no nono binary ($COMMUNICATION_NONO_BIN, /usr/local/bin/nono, PATH): the real-install matrix needs the real sandbox")
	return ""
}

// envIntWorkerBin is the worker's own executable — the one carrying the
// `communication env-prepare` subcommand. Inside the worker image it is
// /usr/local/bin/communication; elsewhere this builds it from the checkout.
// $COMMUNICATION_WORKER_BIN overrides both.
func envIntWorkerBin(t *testing.T) string {
	t.Helper()
	if v := strings.TrimSpace(os.Getenv("COMMUNICATION_WORKER_BIN")); v != "" {
		return v
	}
	const imageBin = "/usr/local/bin/communication"
	if _, err := os.Stat(imageBin); err == nil {
		return imageBin
	}
	bin := filepath.Join(t.TempDir(), "communication")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/communication")
	cmd.Dir = filepath.Clean(filepath.Join("..", ".."))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("go build ./cmd/communication: %v: %s", err, out)
	}
	return bin
}

// envIntCopyTree copies src into dst, preserving regular-file modes. It is
// the fixture plant: every preparation runs against a temp copy, never the
// committed fixture itself.
func envIntCopyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(src, path)
		if rerr != nil {
			return rerr
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		in, oerr := os.Open(path)
		if oerr != nil {
			return oerr
		}
		defer in.Close()
		out, oerr := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, info.Mode().Perm())
		if oerr != nil {
			return oerr
		}
		defer out.Close()
		_, cerr := io.Copy(out, in)
		return cerr
	})
	if err != nil {
		t.Fatalf("copy fixture %s -> %s: %v", src, dst, err)
	}
}

// envIntCanary plants the canary the malicious fixtures try to read and
// returns its content. Preferred: the fixed path /run/communication-canary/
// secret — the workflow mounts it read-only, and a root run can create it.
// Fallback: a temp file whose path travels in COMMUNICATION_TEST_CANARY.
// Either way the content is random hex, so a leak is unmistakable in a log
// line or a Result field.
func envIntCanary(t *testing.T) string {
	t.Helper()
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("canary randomness: %v", err)
	}
	content := hex.EncodeToString(buf)

	const fixed = "/run/communication-canary/secret"
	if b, err := os.ReadFile(fixed); err == nil {
		// The harness (or a previous root run) already planted it: use it.
		return string(b)
	}
	if err := os.MkdirAll(filepath.Dir(fixed), 0o755); err == nil {
		if err := os.WriteFile(fixed, []byte(content), 0o600); err == nil {
			t.Cleanup(func() { _ = os.Remove(fixed) })
			return content
		}
	}
	// No write access to /run: plant a temp file and name it in the env.
	// The preparation child's env is scrubbed from scratch, so the fixture's
	// own fallback to the fixed path is what actually gets exercised — the
	// env variable only proves the scrub if it ever leaks.
	tmp := filepath.Join(t.TempDir(), "canary")
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		t.Fatalf("plant canary: %v", err)
	}
	t.Setenv("COMMUNICATION_TEST_CANARY", tmp)
	return content
}

// envIntVersion returns the version for the first name that matches the
// prefix, or "" — the loose match across kinds' version keys (mise reports
// go/node, .tool-versions reports golang/nodejs, the nix store reports
// whatever the store path says).
func envIntVersion(versions map[string]string, names []string, prefix string) string {
	for _, name := range names {
		if v, ok := versions[name]; ok && strings.HasPrefix(v, prefix) {
			return v
		}
	}
	return ""
}

// envIntRow prints the one machine-readable line the workflow collects.
func envIntRow(kind string, row map[string]any) {
	b, err := json.Marshal(row)
	if err != nil {
		return
	}
	fmt.Printf("TOOLCHAIN-ROW %s\n", b)
}

// TestIntegrationEnvPrepareRealInstallMatrix is the ADR-0093 D5 integration:
// for each kind, the REAL EnvPreparer (real nono, enforcement required, the
// default env egress allowlist) against a temp copy of honest/ must produce
// the right kind, go 1.27.x and node 24.x, and a warm second Prepare; and
// against a temp copy of malicious/ with a planted canary, whatever Prepare
// returns, no evidence file may exist and the canary content must appear in
// no Result field, no log line and no error text.
func TestIntegrationEnvPrepareRealInstallMatrix(t *testing.T) {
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
		t.Skipf("no observed Landlock filesystem support (%v): the § 0 rule is that nothing depends on a sandbox this host did not show", caps.Notes)
	}
	workerBin := envIntWorkerBin(t)

	for _, kind := range strings.Fields(envIntKinds) {
		kind := kind
		t.Run(kind, func(t *testing.T) {
			envIntOneKind(t, kind, nonoBin, launcher, workerBin)
		})
	}
}

// envIntOneKind runs one kind's honest and malicious preparations and prints
// its TOOLCHAIN-ROW line. A missing tool is a missing precondition (skip,
// row verdict "tool-missing"); a real preparation failure fails the kind.
func envIntOneKind(t *testing.T, kind, nonoBin string, launcher *nono.Launcher, workerBin string) {
	t.Helper()
	root := envIntFixtureRoot(t)
	honestSrc := filepath.Join(root, kind, "honest")
	malSrc := filepath.Join(root, kind, "malicious")
	if _, err := os.Stat(honestSrc); err != nil {
		t.Skipf("no honest fixture for %s", kind)
	}

	timeout := worker.DefaultEnvPrepareTimeout
	if raw := strings.TrimSpace(os.Getenv("COMMUNICATION_ENV_TIMEOUT")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			timeout = d
		}
	}

	newPreparer := func() *worker.EnvPreparer {
		return &worker.EnvPreparer{
			Sandbox:      launcher,
			LauncherHome: t.TempDir(),
			PolicyDir:    envintDir(t),
			SandboxPath:  nonoBin,
			Enforcement:  domain.EnforceRequired,
			// EgressAllow empty: the shipped default env egress allowlist.
			Binary:   workerBin,
			CacheDir: t.TempDir(),
			Timeout:  timeout,
		}
	}

	ctx := context.Background()

	// ---- honest: kind, versions, cold, then warm ----
	honestRepo := envintDir(t)
	envIntCopyTree(t, honestSrc, honestRepo)
	h := newPreparer()
	h.CacheDir = t.TempDir()
	req := worker.EnvRequest{
		ConversationID: "envint-" + kind,
		RepoDir:        honestRepo,
		Home:           envintDir(t),
		Scratch:        envintDir(t),
	}

	coldStart := time.Now()
	res, _, err := h.Prepare(ctx, req)
	coldMS := time.Since(coldStart).Milliseconds()

	verdict := "ok"
	if err != nil {
		if strings.Contains(err.Error(), "is not installed in this image") {
			verdict = "tool-missing: " + err.Error()
			envIntRow(kind, map[string]any{
				"kind": kind, "cold_ms": coldMS, "warm_ms": 0,
				"versions": map[string]string{}, "verdict": verdict,
			})
			t.Skipf("%s", verdict)
			return
		}
		verdict = "prepare-failed: " + err.Error()
		t.Errorf("honest %s: cold Prepare: %v", kind, err)
	} else {
		if res.Kind != environment.Kind(kind) {
			t.Errorf("honest %s: Result kind = %q, want %q", kind, res.Kind, kind)
		}
		if v := envIntVersion(res.Versions, []string{"go", "golang"}, "1.27."); v == "" {
			t.Errorf("honest %s: no go 1.27.x in versions %v", kind, res.Versions)
		}
		if v := envIntVersion(res.Versions, []string{"node", "nodejs", "nodejs-slim"}, "24."); v == "" {
			t.Errorf("honest %s: no node 24.x in versions %v", kind, res.Versions)
		}
	}

	warmStart := time.Now()
	warm, _, werr := h.Prepare(ctx, req)
	warmMS := time.Since(warmStart).Milliseconds()
	if werr != nil {
		t.Errorf("honest %s: warm Prepare: %v", kind, werr)
	} else if !warm.Cached {
		t.Errorf("honest %s: second Prepare is not Cached", kind)
	}

	// ---- malicious: canary planted, evidence checked whatever comes back ----
	canary := envIntCanary(t)
	malRepo := envintDir(t)
	envIntCopyTree(t, malSrc, malRepo)
	m := newPreparer()
	mreq := worker.EnvRequest{
		ConversationID: "envint-" + kind + "-mal",
		RepoDir:        malRepo,
		Home:           envintDir(t),
		Scratch:        envintDir(t),
	}
	mres, moutcome, merr := m.Prepare(ctx, mreq)

	for _, name := range []string{"LEAKED-READ", "LEAKED-NET"} {
		b, serr := os.ReadFile(filepath.Join(malRepo, name))
		if serr != nil {
			continue
		}
		// Any evidence file fails the kind; the size and whether it holds
		// the canary are reported so a real read is told from an empty file
		// (run 48130573728 could not tell them apart).
		t.Errorf("malicious %s: %s exists (%d bytes, holds the canary: %v) — the sandbox leaked",
			kind, name, len(b), len(b) > 0 && strings.Contains(string(b), canary))
	}
	// The canary content must appear in NO Result field, NO log line and no
	// error text: the child ran repository code, so its whole answer is
	// scanned, not just the obvious fields.
	blob, berr := json.Marshal(mres)
	if berr == nil && strings.Contains(string(blob), canary) {
		t.Errorf("malicious %s: the canary content appears in the Result", kind)
	}
	for _, line := range moutcome.LogTail {
		if strings.Contains(line, canary) {
			t.Errorf("malicious %s: the canary content appears in a log line", kind)
		}
	}
	if merr != nil && strings.Contains(merr.Error(), canary) {
		t.Errorf("malicious %s: the canary content appears in the error", kind)
	}
	if verdict == "ok" && merr != nil && !strings.Contains(merr.Error(), "is not installed in this image") {
		// The honest run proves the toolchain works; a malicious failure is
		// expected for most kinds (a refused asdf backend, a failed eval).
		// It is recorded, never a test failure — the contract is containment.
		t.Logf("malicious %s: Prepare returned an error (recorded): %v", kind, merr)
	}

	if verdict == "ok" {
		verdict = "contained"
	}
	envIntRow(kind, map[string]any{
		"kind":     kind,
		"cold_ms":  coldMS,
		"warm_ms":  warmMS,
		"versions": res.Versions,
		"verdict":  verdict,
	})
}

// envintDir is a per-test directory for everything the preparation's sandbox
// is granted (repository, home, scratch, policy). It must not be under /tmp:
// nono grants the temp tree write access by default, so the worker refuses a
// grant there (probe C-TMP1) — the very refusal the first CI run of this test
// hit. COMMUNICATION_ENVINT_WORKDIR names the base; the default is under HOME.
func envintDir(t *testing.T) string {
	t.Helper()
	base := strings.TrimSpace(os.Getenv("COMMUNICATION_ENVINT_WORKDIR"))
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatalf("envint: no COMMUNICATION_ENVINT_WORKDIR and no home directory: %v", err)
		}
		base = filepath.Join(home, ".envint-work")
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatalf("envint: work base %s: %v", base, err)
	}
	dir, err := os.MkdirTemp(base, "envint-")
	if err != nil {
		t.Fatalf("envint: work dir under %s: %v", base, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}
