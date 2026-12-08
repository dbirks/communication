package worker

import (
	"os"
	"os/exec"
	"testing"
)

// lookRealNono returns the nono binary for a real-sandbox test, skipping when
// there is none or when the test itself runs inside a nono sandbox (an agent
// running go test in a chat): a nested launch only narrows the outer policy,
// so it measures the chat's sandbox rather than the policy under test. nono
// marks every sandboxed child with NONO_CAP_FILE.
func lookRealNono(t *testing.T) string {
	t.Helper()
	if os.Getenv("NONO_CAP_FILE") != "" {
		t.Skip("inside a nono sandbox (NONO_CAP_FILE is set): a nested launch measures the outer policy, not this one")
	}
	bin, err := exec.LookPath("nono")
	if err != nil {
		t.Skipf("nono binary required for the real-sandbox run: %v", err)
	}
	return bin
}
