package main

// ADR-0096 § 2.4 (L-D2) end of the wiring: the local fact is a Go value with one
// writer. `runLocal` starts its own worker and its own serve stack in-process,
// and those two calls are the ONLY place the fact exists — `communication
// worker`, `communication dev` and `communication serve` never see it, and no
// environment variable can put it there. That is guard 3's premise: a shared
// runner cannot be talked into being the machine's own `os_user` runner by
// someone's shell, so the claim predicate's `wr.local_profile` means what the
// process that wrote it is, not what its environment claimed.

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dbirks/communication/internal/api"
	"github.com/dbirks/communication/internal/store/postgres"
)

// The negative half of this file's claim is TestServeOverridesLocalProfileIsGoOnly
// below: every env name a team operator could plausibly try leaves the local fact
// false, because nothing reads one. What this first test proves is that the
// positive case is not decoration:
// workerRegistryFor is the single construction both writers of
// workers.local_profile go through (Register and UpdateSandboxState), so the
// fact has exactly one route from runLocal into the row.
func TestWorkerRegistryForCarriesTheLocalFact(t *testing.T) {
	var armed workerRunOptions
	workerIsLocalProfile()(&armed)
	if reg := workerRegistryFor(nil, 1, armed); !reg.LocalProfile {
		t.Error("the registry built from an armed run did not carry the local fact")
	}
	var plain workerRunOptions
	if reg := workerRegistryFor(nil, 1, plain); reg.LocalProfile {
		t.Error("the registry built from a plain run carried the local fact")
	}
	// Capacity still rides it unchanged: this is the M4 claim predicate's number
	// (docs/m4-contract.md § 4 step 1), and the local profile runs attempts too.
	if got := workerRegistryFor(nil, 7, armed); got.Capacity != 7 {
		t.Errorf("Capacity = %d, want 7", got.Capacity)
	}
}

// TestRunWorkerAcceptsTheLocalOptionWithoutChangingItsConfigRefusals runs the
// real entry point with the option the way runLocal calls it, and asserts the
// refusal path is untouched: the fact is an identity, not a new configuration
// surface, so a worker with no database still refuses the same way with or
// without it.
func TestRunWorkerAcceptsTheLocalOptionWithoutChangingItsConfigRefusals(t *testing.T) {
	t.Setenv("COMMUNICATION_DATABASE_URL", "")
	for name, opts := range map[string][]workerRunOption{
		"team":  nil,
		"local": {workerIsLocalProfile()},
	} {
		var out, errOut bytes.Buffer
		if code := runWorker(context.Background(), nil, &out, &errOut, opts...); code != 2 {
			t.Errorf("%s: runWorker(no database) = %d, want 2 (stderr %q)", name, code, errOut.String())
		}
		if !strings.Contains(errOut.String(), "COMMUNICATION_DATABASE_URL") {
			t.Errorf("%s: refusal did not name the variable: %q", name, errOut.String())
		}
	}
	// --help still short-circuits with the option present, and the usage text
	// says out loud that the fact has no environment spelling.
	var out, errOut bytes.Buffer
	if code := runWorker(context.Background(), []string{"--help"}, &out, &errOut, workerIsLocalProfile()); code != 0 {
		t.Fatalf("runWorker(--help, local) = %d, want 0", code)
	}
	if !strings.Contains(out.String(), "no environment variable states") {
		t.Error("workerUsage does not say the local fact has no environment spelling")
	}
}

// TestServeOverridesLocalProfileRefusesWithoutTheGuard is ADR-0096 § 4.5's rule
// applied to the new flag: a replica that would record `os_user` profiles must
// also be the loopback-guarded server those profiles were minted for. The
// refusal is runServeWith's own exit 2, before it reads a database — and
// `runServe` passes no overrides at all, which is why only `local` can reach the
// arm.
func TestServeOverridesLocalProfileRefusesWithoutTheGuard(t *testing.T) {
	var out, errOut bytes.Buffer
	code := runServeWith(context.Background(), nil, &out, &errOut,
		serveOverrides{LocalProfile: true})
	if code != 2 {
		t.Fatalf("runServeWith(LocalProfile, no port) = %d, want 2 (stderr %q)", code, errOut.String())
	}
	if !strings.Contains(errOut.String(), "loopback") {
		t.Errorf("refusal must name the missing guard, got %q", errOut.String())
	}
	// It refused before configuration noise: no DATABASE_URL error was reached,
	// because this test deliberately leaves that variable unset in a clean env.
	if strings.Contains(errOut.String(), "COMMUNICATION_DATABASE_URL") {
		t.Errorf("the local-profile refusal must precede the database check: %q", errOut.String())
	}
}

func TestServeOverridesZeroValueIsTeam(t *testing.T) {
	var out, errOut bytes.Buffer
	// The exact value runServe passes: no refusal from validate(), and the next
	// thing it says is the ordinary team complaint about the environment.
	if err := (serveOverrides{}).validate(); err != nil {
		t.Fatalf("serveOverrides{}.validate() = %v, want nil (this is runServe's own value)", err)
	}
	t.Setenv("COMMUNICATION_DATABASE_URL", "")
	if code := runServeWith(context.Background(), nil, &out, &errOut, serveOverrides{}); code != 2 {
		t.Fatalf("runServeWith(team, no database) = %d, want 2", code)
	}
	if !strings.Contains(errOut.String(), "COMMUNICATION_DATABASE_URL") {
		t.Errorf("team path must reach the ordinary environment refusal, got %q", errOut.String())
	}
}

// TestServeOverridesLocalProfileIsGoOnly states the same rule from the other
// end: the flag has no parser. Nothing in this package reads an environment
// variable into it, so the only writer is the literal in runLocal — which is
// what runServe (which passes no overrides) can never amount to.
func TestServeOverridesLocalProfileIsGoOnly(t *testing.T) {
	for _, k := range []string{
		"COMMUNICATION_LOCAL", "COMMUNICATION_LOCAL_PROFILE", "COMMUNICATION_LOCAL_WORKER",
	} {
		t.Setenv(k, "true")
	}
	var out, errOut bytes.Buffer
	t.Setenv("COMMUNICATION_DATABASE_URL", "")
	if code := runServeWith(context.Background(), nil, &out, &errOut, serveOverrides{}); code != 2 {
		t.Fatalf("runServeWith(team) = %d, want 2", code)
	}
	// The team path reached the ordinary database refusal, which sits AFTER the
	// local-profile guard: so the guard did not fire, so the env did not arm it.
	if !strings.Contains(errOut.String(), "COMMUNICATION_DATABASE_URL") {
		t.Errorf("team serve must reach the database check, got %q", errOut.String())
	}
}

// TestProfileStoreForMountsTheSeamOnlyForLocal is the mount line itself: the
// route's whole knowledge of its deployment comes from this one branch, so the
// branch is tested rather than trusted. A team replica mounts the bare store and
// keeps answering ADR-0069's pair; the local replica's store is wrapped, and
// wrapping is what makes the seam answer at all (what it answers is proven at the
// real route in internal/api/localprofile_local_test.go).
func TestProfileStoreForMountsTheSeamOnlyForLocal(t *testing.T) {
	base := api.ProfileStore(postgres.APIConversationStore{})
	if got := profileStoreFor(serveStackDeps{}, base); got != base {
		t.Error("a team replica's profile store was wrapped: guard 1 would be armed by the team server")
	}
	if got := profileStoreFor(serveStackDeps{API: api.Config{LocalProfile: true}}, base); got == base {
		t.Fatal("a local replica's profile store was NOT wrapped: no server could ever record os_user")
	}
	if got := profileStoreFor(serveStackDeps{API: api.Config{LocalProfile: true}}, nil); got != nil {
		t.Error("wrapping a nil store must stay nil, so a mount with no profile store mounts no routes")
	}
}

// TestLocalProfilePairIsOneConstant is ADR-0096 § 2.3's honesty rule stated as a
// test: the sandbox axis the local worker registers with and the axis the local
// profile's server resolves an `os_user` create beside are ONE value, read from
// one exported constant. Two spellings is how the pair goes stale — a `required`
// local install would either refuse every profile the local server creates
// (migration 00044's pair CHECK forbids os_user+required) or record a row that
// claims a boundary it does not have. local_test.go's table pins the literal
// "permissive-dev" here; this pins that both readers name the same thing.
func TestLocalProfilePairIsOneConstant(t *testing.T) {
	layout := mustLocalResolve(t, filepath.Join(t.TempDir(), "data"))
	set, _ := localEnv(layout,
		"postgres://communication@127.0.0.1:5433/communication?sslmode=disable",
		"http://127.0.0.1:8080", 8080, localGitID{name: "Ada", email: "ada@example"})
	if got := set["COMMUNICATION_SANDBOX_ENFORCEMENT"]; got != api.LocalProfileSandboxEnforcement {
		t.Errorf("localEnv's sandbox axis = %q, want the constant the profile seam resolves beside os_user (%q)",
			got, api.LocalProfileSandboxEnforcement)
	}
}
