package acp

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/coder/acp-go-sdk"
)

// TestToolOutputTextKeepsEnd: a long tool output is cut at the edge into a
// head and a tail, and the tail keeps the output's end (go test's ok/FAIL
// lines) intact within the edge budget.
func TestToolOutputTextKeepsEnd(t *testing.T) {
	long := strings.Repeat("go: downloading example.com/mod v1.0.0\n", 4000) + "ok  \texample.com/x\t0.1s\n"
	blocks := []acp.ToolCallContent{{Content: &acp.ToolCallContentContent{Content: acp.ContentBlock{Text: &acp.ContentBlockText{Text: long}}}}}
	head, tail, cut := toolOutputText(blocks, nil, maxToolOutputBytes)
	if !cut || len(head)+len(tail) > maxToolOutputBytes ||
		!strings.HasPrefix(head, "go: downloading") || !strings.HasSuffix(tail, "ok  \texample.com/x\t0.1s\n") {
		t.Fatalf("edge output lost an end or overran: cut %v head %d tail %d", cut, len(head), len(tail))
	}
	// Text that fits travels whole, uncut.
	h, tl, c := toolOutputText(blocks, nil, len(long)+1)
	if c || tl != "" || h != long {
		t.Fatalf("text within budget must travel whole: cut %v tail %q", c, tl)
	}
	if _, tl, _ := toolOutputText(nil, long, maxToolOutputBytes); !strings.HasSuffix(tl, "0.1s\n") {
		t.Fatal("rawOutput must keep its end too")
	}
	if h2, t2, _ := toolOutputText(nil, strings.Repeat("é", 50000), 1001); !utf8.ValidString(h2) || !utf8.ValidString(t2) || len(h2)+len(t2) > 1001 {
		t.Fatal("cut split a rune or overran")
	}
}

// TestToolOutputCutNeverKeepsWholeSecret: a secret straddling either cut
// point can at most leave a partial fragment at one end (the worker drops
// the partial line next to the cut before redaction); the whole value never
// survives the cut, because the bytes between head and tail are dropped.
func TestToolOutputCutNeverKeepsWholeSecret(t *testing.T) {
	secret := "S3CRETVALUE0123456789"
	headCut := maxToolOutputBytes / 4
	total := 3 * maxToolOutputBytes
	b := []byte(strings.Repeat("x", total))
	// Straddle the head cut and the tail cut.
	copy(b[headCut-5:], secret)
	tailFrom := total - (maxToolOutputBytes - headCut)
	copy(b[tailFrom-5:], secret)
	head, tail, cut := toolOutputText(nil, string(b), maxToolOutputBytes)
	if !cut {
		t.Fatal("3x budget must be cut")
	}
	if strings.Contains(head, secret) || strings.Contains(tail, secret) {
		t.Fatal("a whole secret value survived the edge cut")
	}
}
