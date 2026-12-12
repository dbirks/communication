package acp

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/coder/acp-go-sdk"
)

// TestToolOutputTextKeepsEnd: a long tool output reaches the worker with its
// end (go test's ok/FAIL lines) intact, within the edge budget.
func TestToolOutputTextKeepsEnd(t *testing.T) {
	long := strings.Repeat("go: downloading example.com/mod v1.0.0\n", 4000) + "ok  \texample.com/x\t0.1s\n"
	blocks := []acp.ToolCallContent{{Content: &acp.ToolCallContentContent{Content: acp.ContentBlock{Text: &acp.ContentBlockText{Text: long}}}}}
	got := toolOutputText(blocks, nil, maxToolOutputBytes)
	if len(got) > maxToolOutputBytes || !strings.HasSuffix(got, "ok  \texample.com/x\t0.1s\n") || !strings.HasPrefix(got, "go: downloading") {
		t.Fatalf("edge output lost an end or overran: len %d", len(got))
	}
	if raw := toolOutputText(nil, long, maxToolOutputBytes); !strings.HasSuffix(raw, "0.1s\n") {
		t.Fatal("rawOutput must keep its end too")
	}
	if g := truncateHeadTailUTF8(strings.Repeat("é", 50000), 1001); !utf8.ValidString(g) || len(g) > 1001 {
		t.Fatal("cut split a rune or overran")
	}
}

// TestToolOutputCutFragmentsStayFarFromEnds: a secret split by the edge cut
// leaves fragments the worker's whole-value redactor cannot match; they must
// sit about 16 KiB from both ends (checked as at least 8 KiB), far beyond any
// 512-byte worker preview.
func TestToolOutputCutFragmentsStayFarFromEnds(t *testing.T) {
	secret := "S3CRETVALUE0123456789"
	head := (maxToolOutputBytes - len("\n…\n")) / 4
	// Place the secret across the head cut and across the tail cut.
	total := 3 * maxToolOutputBytes
	b := []byte(strings.Repeat("x", total))
	copy(b[head-5:], secret)
	tailFrom := total - (maxToolOutputBytes - len("\n…\n") - head)
	copy(b[tailFrom-5:], secret)
	got := truncateHeadTailUTF8(string(b), maxToolOutputBytes)
	for _, frag := range []string{secret[:5], secret[5:]} {
		for i := strings.Index(got, frag); i >= 0; {
			if i < 8<<10 || len(got)-i < 8<<10 {
				t.Fatalf("fragment %q at %d of %d is within 8 KiB of an end", frag, i, len(got))
			}
			j := strings.Index(got[i+1:], frag)
			if j < 0 {
				break
			}
			i += 1 + j
		}
	}
}
