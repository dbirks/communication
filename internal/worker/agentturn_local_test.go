package worker

// ADR-0096 § 2.4 (L-D2), the pipeline half, on the execution side: an
// `agent.acp` ATTEMPT that names an `os_user` profile is refused as itself.
//
// Why the attempt path refuses at all, when the claim predicate already
// (internal/store/postgres/attempts.go's runClaimPredicate): the claim can only
// read what the pinned plan snapshot states, and `config.profile` may be an
// expression the advancer resolves — so a plan can name a profile at execution
// that no static read saw. That is exactly the case a comment would miss and a
// mode switch does not. And the mode switch is where the degradation temptations
// live: falling back to autonomous_within_sandbox would claim a boundary the
// mode says is absent, and falling back to ask would journal prompts this path
// has no controller to answer (contract § 5.3). Both are refused here by name.

import (
	"context"
	"strings"
	"testing"

	"github.com/dbirks/communication/internal/domain"
)

// osUserAttemptFixture is the standard agent-turn fixture with an `os_user`
// profile on it — claude as the launcher, so the ONLY thing that makes this
// attempt refuse is the permission axis and nothing else about the launcher.
func osUserAttemptFixture(t *testing.T, mode string) *agentTurnFixture {
	t.Helper()
	f := newAgentTurnFixture(t, domain.EnforcePermissiveDev)
	f.turn.Profiles = &profilesStub{ok: true, prof: AgentProfile{
		AgentProfileID: "prof-osuser", LauncherID: "claude", PermissionMode: mode,
	}}
	return f
}

func TestAgentTurnAttemptRefusesOsUser(t *testing.T) {
	f := osUserAttemptFixture(t, "os_user")
	res, err := f.turn.Execute(context.Background(), f.claim(agentCfg("do the thing")), f.sink)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Status == AttemptStatusSucceeded {
		t.Fatal("an os_user agent.acp attempt succeeded: the mode was run, not refused")
	}
	if res.ErrorClass != ErrorClassInfra {
		t.Errorf("error class = %q, want infra (a refused policy is a configuration fact, not an agent failure)", res.ErrorClass)
	}
	if !strings.Contains(res.Detail, ErrOsUserAttemptRefused.Error()) {
		t.Errorf("detail = %q, want it to carry the typed refusal %q", res.Detail, ErrOsUserAttemptRefused)
	}
	if !strings.Contains(res.Detail, "os_user") {
		t.Errorf("detail = %q, want it to name the refused mode", res.Detail)
	}
	// Refused means NOTHING ran: no session, no prompt, no binding row.
	if f.spawn.calls() != 0 {
		t.Errorf("spawn calls = %d, want 0: the attempt closes before the launcher is asked", f.spawn.calls())
	}
	if rec, _ := f.sessions.snapshot(); len(rec) != 0 {
		t.Errorf("bindings recorded = %d, want 0", len(rec))
	}
}

// TestAgentTurnAttemptRefusesOsUserUnderRequiredToo pins that the refusal is not
// an enforcement accident: a `required` worker — the one a shared deployment
// actually runs — refuses the same profile with the same sentence, rather than
// reasoning "I have a sandbox, so the mode's claim is harmless".
func TestAgentTurnAttemptRefusesOsUserUnderRequiredToo(t *testing.T) {
	f := osUserAttemptFixture(t, "os_user")
	f.turn.Enforcement = domain.EnforceRequired
	res, err := f.turn.Execute(context.Background(), f.claim(agentCfg("do the thing")), f.sink)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Status == AttemptStatusSucceeded || !strings.Contains(res.Detail, ErrOsUserAttemptRefused.Error()) {
		t.Fatalf("required-mode result = %+v, want the os_user refusal", res)
	}
	if f.spawn.calls() != 0 {
		t.Errorf("spawn calls = %d, want 0", f.spawn.calls())
	}
}

// TestAgentTurnAttemptOtherModesStillRefuseAndRun is the cost side, so the new
// arm cannot be a catch-all: the unknown mode still gets the generic refusal, and
// the mode that a prompting launcher can honour still launches.
func TestAgentTurnAttemptOtherModesStillRefuseAndRun(t *testing.T) {
	t.Run("unknown mode is refused as unknown, not as os_user", func(t *testing.T) {
		f := osUserAttemptFixture(t, "as_user_please")
		res, err := f.turn.Execute(context.Background(), f.claim(agentCfg("x")), f.sink)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if res.Status == AttemptStatusSucceeded {
			t.Fatal("an unknown permission mode ran")
		}
		if strings.Contains(res.Detail, ErrOsUserAttemptRefused.Error()) {
			t.Errorf("detail = %q, want the generic unknown-mode refusal, not os_user's", res.Detail)
		}
	})

	t.Run("deny launches (the arm did not swallow the modes around it)", func(t *testing.T) {
		f := osUserAttemptFixture(t, "deny")
		f.spawn.queue(newAgentSessionStub(domain.SessionInfo{}))
		res, err := f.turn.Execute(context.Background(), f.claim(agentCfg("x")), f.sink)
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if res.Status != AttemptStatusSucceeded {
			t.Fatalf("deny attempt result = %+v, want succeeded", res)
		}
	})
}

// TestErrOsUserAttemptRefusedWorded pins the sentence itself: ADR-0096 § 2.4
// promises the refusal names the condition, and the same words appear in the
// attempt's journal line, so they are part of the surface, not prose.
func TestErrOsUserAttemptRefusedWorded(t *testing.T) {
	got := ErrOsUserAttemptRefused.Error()
	want := "os_user turns run only in chats on a local worker"
	if got != want {
		t.Errorf("ErrOsUserAttemptRefused = %q, want %q", got, want)
	}
}
