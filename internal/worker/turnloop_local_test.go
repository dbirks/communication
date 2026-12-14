package worker_test

// ADR-0096 § 2.4 on the CHAT path, named rather than implied: `os_user` is a
// mode the worker knows, and its execution (the operator's own unsandboxed
// launch, with the folder opt-in and the transcript notice beside it) is
// L2-B3's file. Until that arm exists the turn loop must refuse the mode as
// ITSELF — an honest "not implemented here" — and not fall through to
// `unknown permission mode`, which mislabels a known mode as a data error and
// would send the same claim down a different branch the day the vocabulary
// grows. Refusal means no launch: nothing is spawned, no session is bound, and
// the mode is never degraded to a sibling that claims less (ADR-0096 § 2.5
// keeps the sandbox vocabulary untouched, and a degraded `ask`/`autonomous`
// run would journal a review or a boundary that did not happen).
//
// Both worker kinds appear here on purpose. A SHARED worker that somehow holds
// an os_user lease is the claim guard failing (turns.go's trnClaimSQL) and the
// refusal says so; a LOCAL one is the honest state of L2-B2 — the lease is
// legitimate, the execution is not written — and the refusal says that too.

import (
	"strings"
	"testing"

	"github.com/dbirks/communication/internal/events"
	"github.com/dbirks/communication/internal/worker"
)

// osUserClaim is an os_user chat turn on launcher pi (the never-asks launcher
// whose local pair ADR-0096 records), claimed by a worker whose local fact the
// caller states.
func osUserClaim(t *testing.T, workerLocal bool) worker.Claim {
	t.Helper()
	c := testClaim2(t, "os_user")
	c.LauncherID = "pi"
	c.WorkerLocal = workerLocal
	return c
}

func TestTurnLoopRefusesOsUserAsNotYetImplemented(t *testing.T) {
	for _, tc := range []struct {
		name        string
		workerLocal bool
		want        string
	}{
		{"local worker", true, "although the claiming worker IS this installation's local worker"},
		{"shared worker", false, "the claiming worker is NOT this installation's local worker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newFakeStore()
			st.claims = []worker.Claim{osUserClaim(t, tc.workerLocal)}
			ff := &fakeFactory{sessions: nil}
			startLoop(t, newLoop(t, fastCfg(), st, ff))
			out := recv(t, st.finishing, "os_user refusal")
			if out.Status != events.TurnStatusFailed {
				t.Fatalf("outcome = %+v, want a failed turn", out)
			}
			for _, want := range []string{"os_user", tc.want, "L2-B3"} {
				if !strings.Contains(out.Message, want) {
					t.Errorf("refusal %q does not name %q", out.Message, want)
				}
			}
			// The refusal is not "unknown": a caller reading the transcript must
			// not conclude a profile carried a mode the binary has never heard of.
			if strings.Contains(out.Message, "unknown permission mode") {
				t.Errorf("refusal mislabelled the mode as unknown: %q", out.Message)
			}
			if ff.count() != 0 {
				t.Errorf("launched %d sessions on an os_user turn, want 0", ff.count())
			}
		})
	}
}
