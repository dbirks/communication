package worker

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/dbirks/communication/internal/domain"
	"github.com/dbirks/communication/internal/events"
)

// The ACP edge cuts a tool update's output to maxToolOutputBytes (16 KiB)
// into a head (first quarter) and a tail (rest of the budget from the end),
// dropping the bytes between; the sink must drop the partial line next to
// each cut BEFORE redaction, because only that line can hold a fragment of a
// secret value the cut split (whole lines are matched by the redactor). These
// tests drive a real turnSink.emit and assert the journaled preview carries
// no 8-byte run of any secret.

const testEdgeBudget = 16 << 10 // mirrors maxToolOutputBytes at the ACP edge

// edgeSplit is a byte-for-byte copy of the cut in
// internal/agent/acp/preview.go toolOutputText (plus that file's isUTF8Start):
// head is max/4 of the joined text, advanced/backed off to a UTF-8 rune
// boundary, tail is the rest of the budget from the end, and the bytes
// between are dropped.
func edgeSplit(text string, max int) (string, string, bool) {
	if len(text) <= max {
		return text, "", false
	}
	isUTF8Start := func(b byte) bool { return b&0xC0 != 0x80 }
	head := max / 4
	for head > 0 && !isUTF8Start(text[head]) {
		head--
	}
	from := len(text) - (max - head)
	for from < len(text) && !isUTF8Start(text[from]) {
		from++
	}
	return text[:head], text[from:], true
}

func randRun(n int, seed int64) string {
	r := rand.New(rand.NewSource(seed))
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[r.Intn(len(alphabet))]
	}
	return string(b)
}

// redactionHook is copied verbatim from
// internal/store/postgres/unit_secrets.go: the live journal redactor. It
// replaces every occurrence of each whole value, each whole line of it (8+
// bytes), and each KEY=value right-hand side inside it, with "[REDACTED]";
// needles under 8 bytes are ignored, so a short fragment of a split value can
// survive redaction — which is exactly what the sink's cut-adjacent line drop
// must prevent.
func redactionHook(values [][]byte) func(string) (string, int) {
	if len(values) == 0 {
		return nil
	}
	needles := make([]string, 0, len(values)*4)
	seen := map[string]bool{}
	add := func(s string) {
		if len(s) >= 8 && !seen[s] {
			seen[s] = true
			needles = append(needles, s)
		}
	}
	for _, v := range values {
		full := strings.TrimRight(string(v), "\r\n")
		add(full)
		for _, line := range strings.Split(full, "\n") {
			line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
			add(line)
			if _, value, ok := strings.Cut(line, "="); ok {
				add(strings.Trim(value, `"'`))
			}
		}
	}
	return func(text string) (string, int) {
		count := 0
		for _, needle := range needles {
			if !strings.Contains(text, needle) {
				continue
			}
			parts := strings.Split(text, needle)
			text = strings.Join(parts, "[REDACTED]")
			count += len(parts) - 1
		}
		return text, count
	}
}

func newCutSink(got *[]events.ToolUpdatePayload, values ...string) *turnSink {
	var raw [][]byte
	for _, v := range values {
		raw = append(raw, []byte(v))
	}
	return &turnSink{
		w: sinkWriter{
			cfg:    TurnConfig{MaxPreviewBytes: 512},
			redact: redactionHook(raw),
			write: func(_ context.Context, ev TurnEvent) error {
				if p, ok := ev.Payload.(events.ToolUpdatePayload); ok {
					*got = append(*got, p)
				}
				return nil
			},
		},
		updateSeq: map[string]int{},
	}
}

func assertNoSecretRun(t *testing.T, preview string, secrets ...string) {
	t.Helper()
	for _, sec := range secrets {
		for i := 0; i+8 <= len(sec); i++ {
			if strings.Contains(preview, sec[i:i+8]) {
				t.Fatalf("preview %q contains 8-byte run %q of a secret", preview, sec[i:i+8])
			}
		}
	}
}

// emit journal one tool update (cut or not) and return the payload; values
// are the secrets the sink's redact hook knows about.
func emit(t *testing.T, got *[]events.ToolUpdatePayload, values []string, ev domain.ConversationEvent) events.ToolUpdatePayload {
	t.Helper()
	ev.Kind = "tool_call_update"
	if ev.ToolCallID == "" {
		ev.ToolCallID = "t1"
	}
	s := newCutSink(got, values...)
	s.emit(ev)
	if len(*got) != 1 {
		t.Fatalf("journaled %d updates, want 1", len(*got))
	}
	return (*got)[0]
}

func emitCut(t *testing.T, got *[]events.ToolUpdatePayload, values []string, head, tail string) events.ToolUpdatePayload {
	t.Helper()
	p := emit(t, got, values, domain.ConversationEvent{ToolStatus: "completed",
		Output: head, OutputTail: tail, OutputCut: true})
	if !p.Truncated {
		t.Fatal("a cut update must journal Truncated=true")
	}
	return p
}

// TestOutputCutStraddlingHeadSecret: a 13 KiB single-line secret starting
// 1 KiB before the head/tail split point straddles the cut; the fragment in
// the head's last (partial) line must be dropped, never journalled.
func TestOutputCutStraddlingHeadSecret(t *testing.T) {
	var got []events.ToolUpdatePayload
	secret := randRun(13<<10, 11)
	text := strings.Repeat(strings.Repeat("x", 31)+"\n", 96) + secret + strings.Repeat(strings.Repeat("y", 31)+"\n", 128)
	head, tail, cut := edgeSplit(text, testEdgeBudget)
	if !cut || !strings.Contains(head, secret[:64]) {
		t.Fatal("geometry: the secret must straddle the head cut")
	}
	p := emitCut(t, &got, []string{secret}, head, tail)
	assertNoSecretRun(t, p.OutputPreview, secret)
}

// TestOutputCutStraddlingTailSecret: a 900-byte secret on its own whole line
// (the redactor matches it) followed by a 4 KiB secret that straddles the
// head end; its head fragment is a partial line and must be dropped.
func TestOutputCutStraddlingTailSecret(t *testing.T) {
	var got []events.ToolUpdatePayload
	secA := randRun(900, 21)
	secB := randRun(4096, 22)
	text := strings.Repeat("f", 1024) + secA + "\n" + strings.Repeat("g", 1171) + secB + strings.Repeat("h", 10000)
	head, tail, cut := edgeSplit(text, testEdgeBudget)
	if !cut {
		t.Fatal("test text must exceed the edge budget")
	}
	if i := strings.LastIndex(head, "\n"); i < 0 || !strings.Contains(head[:i], secA) || strings.Contains(head[:i], secB) {
		t.Fatal("geometry: secA must be a whole line in the kept head, secB not")
	}
	p := emitCut(t, &got, []string{secA, secB}, head, tail)
	assertNoSecretRun(t, p.OutputPreview, secA, secB)
	// The whole-line secA was redacted, not carried through.
	if !strings.Contains(p.OutputPreview, "[REDACTED]") {
		t.Fatalf("the whole-line secret was not redacted: %q", p.OutputPreview)
	}
}

// TestOutputCutStraddlingTailStartSecret: a 12 KiB single-line secret right
// after a 900-byte one straddles the tail start; its tail fragment is a
// partial line and must be dropped.
func TestOutputCutStraddlingTailStartSecret(t *testing.T) {
	var got []events.ToolUpdatePayload
	secA := randRun(900, 31)
	secC := randRun(12<<10, 32)
	text := strings.Repeat("p", 4096) + secA + "\n" + secC + strings.Repeat("s", 5999) + "\n"
	head, tail, cut := edgeSplit(text, testEdgeBudget)
	if !cut {
		t.Fatal("test text must exceed the edge budget")
	}
	if !strings.HasPrefix(tail, secC[6000:]) {
		t.Fatal("geometry: the secret must straddle the tail start")
	}
	p := emitCut(t, &got, []string{secA, secC}, head, tail)
	assertNoSecretRun(t, p.OutputPreview, secA, secC)
}

// TestOutputCutDotenvMiddleLineStraddles: a 3-line dotenv secret whose middle
// line straddles the cut: the first line is a whole line (redacted), the
// middle line is a partial (dropped), and the last line never survives the
// dropped middle.
func TestOutputCutDotenvMiddleLineStraddles(t *testing.T) {
	var got []events.ToolUpdatePayload
	a := "A=" + randRun(1000, 41)
	b := "B=" + randRun(40, 42)
	c := "C=" + randRun(1000, 43)
	secret := a + "\n" + b + "\n" + c
	text := strings.Repeat("d", 3074) + secret + strings.Repeat("e", 12000)
	head, tail, cut := edgeSplit(text, testEdgeBudget)
	if !cut {
		t.Fatal("test text must exceed the edge budget")
	}
	if i := strings.LastIndex(head, "\n"); i < 0 || !strings.Contains(head[:i], a) || strings.Contains(head[:i], b[:20]) {
		t.Fatal("geometry: line A whole in the kept head, line B must straddle the cut")
	}
	p := emitCut(t, &got, []string{secret}, head, tail)
	assertNoSecretRun(t, p.OutputPreview, secret, a, b, c)
}

// TestOutputCutOrdinaryGoTestOutput: ordinary go-test-like output with no
// secret: the preview keeps the tail, so it ends with the "ok" line.
func TestOutputCutOrdinaryGoTestOutput(t *testing.T) {
	var got []events.ToolUpdatePayload
	var sb strings.Builder
	for i := 0; i < 600; i++ {
		fmt.Fprintf(&sb, "=== RUN   TestExample%d\n--- PASS: TestExample%d (0.00s)\n", i, i)
	}
	sb.WriteString("PASS\nok  \tpkg\t0.1s\n")
	head, tail, cut := edgeSplit(sb.String(), testEdgeBudget)
	if !cut {
		t.Fatal("test text must exceed the edge budget")
	}
	p := emitCut(t, &got, nil, head, tail)
	if !strings.HasSuffix(p.OutputPreview, "ok  \tpkg\t0.1s\n") {
		t.Fatalf("preview lost the ok line: %q", p.OutputPreview)
	}
}

// TestOutputNotCutUnchanged: with OutputCut false the sink behaves exactly as
// before: the whole output is redacted and journalled, Truncated only by
// length.
func TestOutputNotCutUnchanged(t *testing.T) {
	var got []events.ToolUpdatePayload
	s := newCutSink(&got, randRun(16, 51))
	s.emit(domain.ConversationEvent{Kind: "tool_call_update", ToolCallID: "t1", ToolStatus: "completed",
		Output: "all good\nok  \tpkg\t0.1s\n"})
	if len(got) != 1 {
		t.Fatalf("journaled %d updates, want 1", len(got))
	}
	if got[0].OutputPreview != "all good\nok  \tpkg\t0.1s\n" || got[0].Truncated {
		t.Fatalf("uncut output changed behaviour: %q truncated=%v", got[0].OutputPreview, got[0].Truncated)
	}
}

// TestOutputInProgressPartialLineDropped (case a): an in-progress
// (non-terminal) update whose text does not end with "\n" journals only what
// precedes the partial last line — the stream can stop mid-value, redaction
// cannot match a fragment, and the text so far returns as whole lines with
// the next update. Output is some lines plus a 3 KiB single-line secret with
// no trailing newline: the preview holds no 8-byte run of the secret.
func TestOutputInProgressPartialLineDropped(t *testing.T) {
	var got []events.ToolUpdatePayload
	secret := randRun(3<<10, 61)
	text := strings.Repeat(strings.Repeat("x", 31)+"\n", 40) + secret
	p := emit(t, &got, []string{secret}, domain.ConversationEvent{ToolStatus: "in_progress", Output: text})
	assertNoSecretRun(t, p.OutputPreview, secret)
	if !p.Truncated {
		t.Fatal("an update whose partial last line was dropped must journal Truncated=true")
	}
}

// TestOutputInProgressPartialSecretLineDropped (case b): Output is 6 KiB of
// ordinary lines plus the first 3 lines of a 5-line secret (40-byte lines,
// the 3rd cut in half, no trailing newline): the dropped partial line and the
// redactor's whole-line match on the first two leave no 8-byte run of the
// secret in the preview.
func TestOutputInProgressPartialSecretLineDropped(t *testing.T) {
	var got []events.ToolUpdatePayload
	// A 5-line secret of 40-byte lines ("KEYn=" + 35 random bytes).
	var lines []string
	for i := 0; i < 5; i++ {
		lines = append(lines, fmt.Sprintf("KEY%d=%s", i, randRun(35, int64(60+i))))
	}
	secret := strings.Join(lines, "\n")
	var sb strings.Builder
	for i := 0; sb.Len() < 6<<10; i++ {
		fmt.Fprintf(&sb, "=== RUN   TestNoise%04d\n", i)
	}
	text := sb.String() + lines[0] + "\n" + lines[1] + "\n" + lines[2][:20]
	p := emit(t, &got, []string{secret}, domain.ConversationEvent{ToolStatus: "in_progress", Output: text})
	assertNoSecretRun(t, p.OutputPreview, secret, lines[0], lines[1], lines[2])
}

// TestOutputInProgressWholeLinesUnchanged (case c): an in-progress update
// whose text ends with "\n" behaves exactly as before — an ordinary
// head-only preview with nothing dropped. A cut in-progress update must also
// journal none of the tail.
func TestOutputInProgressWholeLinesUnchanged(t *testing.T) {
	var got []events.ToolUpdatePayload
	text := strings.Repeat(strings.Repeat("o", 31)+"\n", 100)
	p := emit(t, &got, nil, domain.ConversationEvent{ToolStatus: "in_progress", Output: text})
	if want := text[:400]; !strings.HasPrefix(p.OutputPreview, want) {
		t.Fatalf("head-only preview changed: %q", p.OutputPreview)
	}
	if !p.Truncated {
		t.Fatal("a 512-byte preview of a 3200-byte output must be Truncated")
	}
	var got2 []events.ToolUpdatePayload
	big := strings.Repeat("filler-line\n", 4000) + "ok  \tpkg\t0.1s\n"
	head, tail, cut := edgeSplit(big, testEdgeBudget)
	if !cut {
		t.Fatal("test text must exceed the edge budget")
	}
	p2 := emit(t, &got2, nil, domain.ConversationEvent{ToolStatus: "in_progress",
		Output: head, OutputTail: tail, OutputCut: true})
	if strings.Contains(p2.OutputPreview, "ok  \tpkg") {
		t.Fatalf("in-progress cut journalled the tail: %q", p2.OutputPreview)
	}
}

// TestOutputCutNoLineBreaksMarker: a cut output with no line break anywhere
// (both kept ends wholly partial) journals the honest marker, never a bare
// gap.
func TestOutputCutNoLineBreaksMarker(t *testing.T) {
	var got []events.ToolUpdatePayload
	text := strings.Repeat("z", testEdgeBudget*2)
	head, tail, cut := edgeSplit(text, testEdgeBudget)
	if !cut {
		t.Fatal("test text must exceed the edge budget")
	}
	p := emitCut(t, &got, nil, head, tail)
	if p.OutputPreview != "(long output with no line breaks; not shown)" {
		t.Fatalf("marker not journalled: %q", p.OutputPreview)
	}
	// An in-progress update journals nothing (no marker the final update
	// could contradict), and a cut part that is empty adds no bare gap.
	var got2 []events.ToolUpdatePayload
	p2 := emit(t, &got2, nil, domain.ConversationEvent{ToolStatus: "in_progress", Output: head, OutputTail: tail, OutputCut: true})
	if p2.OutputPreview != "" {
		t.Fatalf("in-progress cut without line breaks journalled %q", p2.OutputPreview)
	}
	var got3 []events.ToolUpdatePayload
	p3 := emitCut(t, &got3, nil, head, "zz\nEND\n")
	if strings.HasPrefix(p3.OutputPreview, "\n…") || !strings.HasPrefix(p3.OutputPreview, "…\nEND") {
		t.Fatalf("empty head left a bare gap: %q", p3.OutputPreview)
	}
}

// TestBoundedKeepsRunes: the head-only preview cut never splits a rune, so an
// in-progress cut update whose head lands next to the "…" gap stays valid UTF-8.
func TestBoundedKeepsRunes(t *testing.T) {
	for n := 505; n <= 512; n++ {
		s := strings.Repeat("x", n) + "\n…\n" + strings.Repeat("y", 600)
		if g := bounded(s, 512); !utf8.ValidString(g) {
			t.Fatalf("head %d: invalid UTF-8 %q", n, g[len(g)-6:])
		}
	}
}
