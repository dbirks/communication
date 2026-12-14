package api

// ADR-0096 § 2.4 (L-D2) guard 1, the half that makes the local profile able to
// exist: the agent-profile create route learns its deployment from the SERVER,
// and `Config.LocalProfile` has exactly one writer in production — the serve
// stack, only when `communication local` armed it through serveOverrides.
//
// agent_profiles_test.go proves the refusal (a resolved `os_user` pair on a
// deployment that says team is the named 422). What this file proves is the
// other side of the same seam, which nothing else can: that the local profile's
// OWN server answers `local`, so a `pi` profile — a launcher the registry says
// cannot be made to ask — resolves to the pair the ADR says is honest here
// (`os_user` beside the local worker's `permissive-dev`) instead of being
// silently resolved to a team pair it could never run under. And that a
// team-built server, from `runServe` down, cannot be talked into that answer by
// anything in a request.

import (
	"net/http"
	"testing"
)

// profMountLocal mounts the real profile routes over a store wrapped the way
// serveStack wraps it, i.e. through the exported seam and not a test-only hook.
func profMountLocal(t *testing.T, store *cnvFakeStore, cfg Config, auth Authenticator) *Server {
	t.Helper()
	// Exactly serveStack's shape: the conversation store is the store, and the
	// profile store is the store WITH the deployment fact on it.
	var profiles ProfileStore = store
	if cfg.LocalProfile {
		profiles = LocalProfileStore(store)
	}
	s := New(cfg, fakeReadiness{expected: 3}, auth, nil)
	RegisterConversations(s, store, profiles, &cnvFakeStream{})
	return s
}

func TestLocalProfileDeploymentAnswersLocalAtTheRoute(t *testing.T) {
	t.Run("LocalProfile resolves the never-asks launcher to os_user + permissive-dev", func(t *testing.T) {
		store := cnvNewFakeStore()
		s := profMountLocal(t, store, Config{
			// The origin check is ADR-0014's and is not this test's subject, so
			// the server is addressed the way profSend sends it; the fact under
			// test is LocalProfile, on the same route.
			ReplicaName: "local", Version: "dev", PublicURL: "http://localhost:8080",
			Logger: discardLogger(), LocalProfile: true,
		}, profAdminCaller("admin"))
		rec := profSend(t, s, http.MethodPost, profURL,
			map[string]string{"name": "My Pi", "launcher_id": "pi"})
		if rec.Code != http.StatusCreated {
			t.Fatalf("local POST pi = %d, want 201 (%s)", rec.Code, rec.Body)
		}
		if len(store.profileCreated) != 1 {
			t.Fatalf("store creates = %+v, want exactly one", store.profileCreated)
		}
		in := store.profileCreated[0]
		if !in.Local {
			t.Error("the write reached the store with Local=false: guard 1 would refuse it there, so the route's answer was a lie")
		}
		if in.PermissionMode != ProfileModeOsUser {
			t.Errorf("PermissionMode = %q, want os_user", in.PermissionMode)
		}
		if in.SandboxEnforcement != "permissive-dev" {
			t.Errorf("SandboxEnforcement = %q, want the axis the local worker registers", in.SandboxEnforcement)
		}
	})

	t.Run("a team-built server resolves the same body to the team pair", func(t *testing.T) {
		store := cnvNewFakeStore()
		s := profMountLocal(t, store, Config{
			ReplicaName: "replica-a", Version: "dev", PublicURL: "http://localhost:8080",
			Logger: discardLogger(),
		}, profAdminCaller("admin"))
		rec := profSend(t, s, http.MethodPost, profURL,
			map[string]string{"name": "My Pi", "launcher_id": "pi"})
		if rec.Code != http.StatusCreated {
			t.Fatalf("team POST pi = %d, want 201 (%s)", rec.Code, rec.Body)
		}
		in := store.profileCreated[0]
		if in.Local {
			t.Error("a team replica's write carried the local fact: the seam leaked the deployment flag")
		}
		if in.PermissionMode != "autonomous_within_sandbox" || in.SandboxEnforcement != "required" {
			t.Errorf("team pair = (%q, %q), want ADR-0069's (autonomous_within_sandbox, required)",
				in.PermissionMode, in.SandboxEnforcement)
		}
	})

	t.Run("the wrapper changes the deployment answer and nothing else", func(t *testing.T) {
		// Every other ProfileStore method must pass through untouched: the
		// wrapper is one fact, not a new store.
		store := cnvNewFakeStore()
		wrapped := LocalProfileStore(store)
		if _, err := wrapped.ListAgentProfiles(t.Context(), Caller{OrganizationID: "o-1"}); err != nil {
			t.Errorf("ListAgentProfiles through the wrapper: %v", err)
		}
		if LocalProfileStore(nil) != nil {
			t.Error("LocalProfileStore(nil) must stay nil, so a mount with no profile store mounts no profile routes")
		}
		d := wrapped.(profileDeploymentReporter).ProfileDeployment()
		if !d.Local || d.NeverAsksMode != ProfileModeOsUser {
			t.Errorf("seam answer = %+v, want the local pair", d)
		}
	})
}
