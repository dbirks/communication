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

// TestToolOutputTailStartsOnLineBoundary: when the byte before the tail's
// start is a "\n", the tail already begins on a whole line, but the worker
// drops everything up to the tail's first "\n" before redaction and would
// lose that whole line. The edge starts the tail one byte earlier (at the
// "\n") so the worker drops only that newline; the extra byte comes out of
// the head so head+tail stays within the budget.
func TestToolOutputTailStartsOnLineBoundary(t *testing.T) {
	// 4-byte lines; the tail cut lands exactly on a line start.
	out := strings.Repeat("abc\n", 5000) // 20000 bytes, over the budget
	head, tail, cut := toolOutputText(nil, out, maxToolOutputBytes)
	if !cut {
		t.Fatal("20000 bytes must be cut")
	}
	if len(head)+len(tail) > maxToolOutputBytes {
		t.Fatalf("head+tail %d overruns the budget %d", len(head)+len(tail), maxToolOutputBytes)
	}
	if !strings.HasPrefix(tail, "\nabc\n") {
		t.Fatalf("tail does not start at the newline + the whole line: %q", tail[:12])
	}
	// After the worker drops the tail's first line (up to its first "\n"),
	// only the leading newline is gone and the whole line survives.
	i := strings.Index(tail, "\n")
	if i < 0 || i != 0 || tail[1:4] != "abc" {
		t.Fatalf("the whole line after the leading newline is gone: %q", tail[:12])
	}
}

// TestToolOutputHeadStableAcrossCumulativeUpdates: the cumulative updates of
// one tool call keep the same head whatever their ends hold (a newline at the
// tail's cut, a multi-byte rune), so the worker never misreads a cumulative
// stream as incremental and drops its first line.
func TestToolOutputHeadStableAcrossCumulativeUpdates(t *testing.T) {
	out := strings.Repeat("line é 0123456789\n", 1200)
	first := ""
	for n := maxToolOutputBytes + 1; n <= len(out); n += 7 {
		head, _, cut := toolOutputText(nil, out[:n], maxToolOutputBytes)
		if !cut {
			t.Fatalf("%d bytes not cut", n)
		}
		if first == "" {
			first = head
		}
		if head != first {
			t.Fatalf("head changed at %d bytes: %d vs %d bytes", n, len(head), len(first))
		}
		if _, tail, _ := toolOutputText(nil, out[:n], maxToolOutputBytes); len(head)+len(tail) > maxToolOutputBytes {
			t.Fatalf("head+tail %d overruns the budget at %d bytes", len(head)+len(tail), n)
		}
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
