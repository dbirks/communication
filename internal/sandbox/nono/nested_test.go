package nono

import (
	"os"
	"testing"
)

// skipInsideNono skips a real-nono test when the test process itself runs
// inside a nono sandbox (an agent running `go test ./...` in a chat): a nested
// launch can only narrow the outer policy, so its grants, refusals and probes
// measure the chat's sandbox, not the policy under test. nono marks every
// sandboxed child with NONO_CAP_FILE.
func skipInsideNono(t *testing.T) {
	t.Helper()
	if os.Getenv("NONO_CAP_FILE") != "" {
		t.Skip("inside a nono sandbox (NONO_CAP_FILE is set): a nested launch measures the outer policy, not this one")
	}
}
