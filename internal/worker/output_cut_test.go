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
// head is max/4-1 bytes of the joined text backed off to a UTF-8 rune
// boundary (a fixed prefix), tail is the other max-max/4 bytes from the end
// advanced to a rune boundary, and the bytes between are dropped; when the
// byte before the tail's start is a "\n" the tail starts one byte earlier (at
// that "\n"), paid for by the byte the head held back.
func edgeSplit(text string, max int) (string, string, bool) {
	if len(text) <= max {
		return text, "", false
	}
	isUTF8Start := func(b byte) bool { return b&0xC0 != 0x80 }
	head := max/4 - 1
	for head > 0 && !isUTF8Start(text[head]) {
		head--
	}
	from := len(text) - (max - max/4)
	for from < len(text) && !isUTF8Start(text[from]) {
		from++
	}
	if from > 0 && text[from-1] == '\n' {
		from--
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

// TestOutputIncrementalStreamFragmentsDropped: an adapter may stream
// incremental pieces instead of the cumulative output ACP specifies. The
// first update ends mid-line (its partial line is dropped); the second
// piece starts mid-line with the rest of a secret line — a fragment the
// redactor cannot match. The sink must drop the second piece's first line
// too, so no 8-byte run of the secret appears in any journaled preview or
// in their join. Cumulative updates ("ok\nAAAA" then the full text) still
// show the later lines and redact the whole secret line.
func TestOutputIncrementalStreamFragmentsDropped(t *testing.T) {
	const secret = "AAAASECRETVALUE1234"
	var got []events.ToolUpdatePayload
	s := newCutSink(&got, secret)
	s.emit(domain.ConversationEvent{Kind: "tool_call_update", ToolCallID: "t1", ToolStatus: "in_progress", Output: "ok\nAAAA"})
	s.emit(domain.ConversationEvent{Kind: "tool_call_update", ToolCallID: "t1", ToolStatus: "in_progress", Output: "SECRETVALUE1234\nok2\n"})
	if len(got) != 2 {
		t.Fatalf("journaled %d updates, want 2", len(got))
	}
	assertNoSecretRun(t, got[0].OutputPreview+got[1].OutputPreview, secret)
	if strings.Contains(got[1].OutputPreview, "SECRETVALUE1234") {
		t.Fatalf("the incremental fragment survived redaction: %q", got[1].OutputPreview)
	}
	if !got[1].Truncated {
		t.Fatal("an incremental update whose first line was dropped must journal Truncated=true")
	}
	if !strings.HasSuffix(got[1].OutputPreview, "ok2\n") {
		t.Fatalf("the incremental update lost its whole lines: %q", got[1].OutputPreview)
	}

	var got2 []events.ToolUpdatePayload
	s2 := newCutSink(&got2, secret)
	s2.emit(domain.ConversationEvent{Kind: "tool_call_update", ToolCallID: "t1", ToolStatus: "in_progress", Output: "ok\nAAAA"})
	s2.emit(domain.ConversationEvent{Kind: "tool_call_update", ToolCallID: "t1", ToolStatus: "in_progress", Output: "ok\n" + secret + "\nok2\n"})
	if len(got2) != 2 {
		t.Fatalf("journaled %d updates, want 2", len(got2))
	}
	assertNoSecretRun(t, got2[0].OutputPreview+got2[1].OutputPreview, secret)
	if !strings.Contains(got2[1].OutputPreview, "ok2") || !strings.Contains(got2[1].OutputPreview, "[REDACTED]") {
		t.Fatalf("cumulative updates lost the ok2 line or the redaction: %q", got2[1].OutputPreview)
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
	if p.OutputPreview != "(long output with no whole line at either end; not shown)" {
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

// TestBoundedTitleKeepsUnverifiedNote: a long permission title cut to 200
// bytes must always end with an unverified note, because that fixed text is
// what tells the gate and the journal reader the title hides something. The
// title's own trailing note is kept when it fits, otherwise the generic one;
// a title without a note gets the generic note (a cut still hides content).
func TestBoundedTitleKeepsUnverifiedNote(t *testing.T) {
	cmd := strings.Repeat("cmd", 100) // exactly 300 bytes
	title := domain.MarkUnverified(cmd, "a file location is relative")
	got := boundedTitle(title, 200)
	if !strings.Contains(got, domain.UnverifiedNote) {
		t.Fatalf("unverified note cut off: %q", got)
	}
	if !strings.HasSuffix(got, ")") {
		t.Fatalf("note truncated mid-way: %q", got)
	}
	if len(got) > 200 {
		t.Fatalf("over budget: %d bytes", len(got))
	}

	// A title without a note gets the generic one: a cut without it would
	// look like an intact (and possibly routine) title.
	plain := strings.Repeat("x", 300)
	if got := boundedTitle(plain, 200); !strings.Contains(got, domain.UnverifiedNote) || len(got) > 200 {
		t.Fatalf("plain title cut lost the generic note: %q", got)
	}

	// A multibyte rune at the cut must not split: valid UTF-8, note intact.
	multi := domain.MarkUnverified(strings.Repeat("é€", 150), "why here")
	g := boundedTitle(multi, 200)
	if !utf8.ValidString(g) {
		t.Fatalf("invalid UTF-8: %q", g[len(g)-6:])
	}
	if !strings.Contains(g, domain.UnverifiedNote) {
		t.Fatalf("multibyte title lost the note: %q", g)
	}
}

// TestBoundedTitleCutIsNeverRoutine: a cut title hides whatever was cut off,
// so the stored (cut) title the answer gate sees must never rate routine:
// the cut result always ends with an unverified note and stays within budget.
// A hidden " ; git push" behind 200 bytes of padding must not survive as a
// routine "go test ./...".
func TestBoundedTitleCutIsNeverRoutine(t *testing.T) {
	padded := "go test ./... " + strings.Repeat("x", 200) + " ; git push"
	unverified := domain.MarkUnverified("Edit "+strings.Repeat("nested/dir/", 12)+"file.go", strings.Repeat("y", 90))
	for _, tc := range []struct{ kind, title string }{
		{"execute", padded},
		{"edit", unverified},
	} {
		got := boundedTitle(tc.title, 200)
		if len(got) > 200 {
			t.Errorf("%s: over budget: %d bytes %q", tc.kind, len(got), got)
		}
		if !strings.Contains(got, domain.UnverifiedNote) {
			t.Errorf("%s: cut title lost the unverified note: %q", tc.kind, got)
		}
		if ok, _ := domain.MayOrchestratorAnswer(domain.OrchestratorAnswersRoutine, tc.kind, got); ok {
			t.Errorf("%s: cut title %q classified routine", tc.kind, got)
		}
	}

	// A short title is returned unchanged, and a short "go test ./..." stays
	// routine: the note is only for cuts.
	if got := boundedTitle("go test ./...", 200); got != "go test ./..." {
		t.Errorf("short title changed: %q", got)
	}
	if ok, _ := domain.MayOrchestratorAnswer(domain.OrchestratorAnswersRoutine, "execute", "go test ./..."); !ok {
		t.Error("short 'go test ./...' refused as routine")
	}
}

// TestSinkStatusOnlyTerminalDoesNotLatch: a status-only terminal update (the
// adapter closed the call without reporting output) journals no tail, so it
// must not consume the call's one tail: the result that arrives with the next
// terminal update still reaches the journal, and the latch then holds for good
// so no second tail sits beside a preview and rebuilds a split secret.
func TestSinkStatusOnlyTerminalDoesNotLatch(t *testing.T) {
	var got []events.ToolUpdatePayload
	s := newCutSink(&got)
	long := strings.Repeat("a", 2000) + "RESULT\n"
	for _, ev := range []domain.ConversationEvent{
		{ToolStatus: "in_progress", Output: long},
		{ToolStatus: "completed"},
		{ToolStatus: "completed", Output: long},
		{ToolStatus: "completed", Output: long},
	} {
		ev.Kind = "tool_call_update"
		ev.ToolCallID = "t1"
		s.emit(ev)
	}
	if len(got) != 4 {
		t.Fatalf("journaled %d updates, want 4", len(got))
	}
	if strings.Contains(got[0].OutputPreview, "RESULT") {
		t.Fatalf("in-progress update kept a tail: %q", got[0].OutputPreview)
	}
	if got[1].OutputPreview != "" {
		t.Fatalf("status-only terminal update journalled %q", got[1].OutputPreview)
	}
	if !strings.HasSuffix(got[2].OutputPreview, "RESULT\n") {
		t.Fatalf("the result never reached the journal after a status-only terminal update: %q", got[2].OutputPreview)
	}
	if got[3].OutputPreview != "" || !got[3].Truncated {
		t.Fatalf("a second terminal update with output journalled %q (truncated %v)", got[3].OutputPreview, got[3].Truncated)
	}
}

// TestStreamGuardSurvivesEmptyUpdates: a status-only or empty update between
// an incremental stream's pieces must not forget the dropped partial line, or
// the next piece would show the rest of a split secret.
func TestStreamGuardSurvivesEmptyUpdates(t *testing.T) {
	const secret = "AAAASECRETVALUE1234"
	for _, mid := range []domain.ConversationEvent{
		{ToolStatus: "completed"},
		{ToolStatus: "in_progress"},
	} {
		var got []events.ToolUpdatePayload
		s := newCutSink(&got, secret)
		s.emit(domain.ConversationEvent{Kind: "tool_call_update", ToolCallID: "c", ToolStatus: "in_progress", Output: "ok\nAAAA"})
		mid.Kind, mid.ToolCallID = "tool_call_update", "c"
		s.emit(mid)
		s.emit(domain.ConversationEvent{Kind: "tool_call_update", ToolCallID: "c", ToolStatus: "completed", Output: "SECRETVALUE1234\nx\n"})
		joined := ""
		for _, p := range got {
			joined += p.OutputPreview
		}
		assertNoSecretRun(t, joined, secret)
	}
}

// TestRedactedTitleIsNeverRoutine: redaction rewrites the title the answer
// gate classifies, so a title that lost a secret is marked unverified.
func TestRedactedTitleIsNeverRoutine(t *testing.T) {
	tok := "cot_" + "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQ"
	rt := &runningTurn{loop: &TurnLoop{}, claim: Claim{ConversationID: "none"}}
	got := rt.redactTitle("Edit src/app.ts " + tok)
	if !strings.Contains(got, domain.UnverifiedNote) {
		t.Fatalf("redacted title not marked unverified: %q", got)
	}
	if ok, _ := domain.MayOrchestratorAnswer(domain.OrchestratorAnswersRoutine, "edit", got); ok {
		t.Fatalf("a redacted title was routine: %q", got)
	}
	if got := rt.redactTitle("go test ./..."); got != "go test ./..." {
		t.Fatalf("a title with nothing redacted changed: %q", got)
	}
	if got := boundedTitle(strings.Repeat("x", 100), 20); got != "…" {
		t.Fatalf("tiny budget = %q, want …", got)
	}
}

// TestStreamGuardCutAndRepeatedPieces: a cut in-progress update whose kept
// head ends with a newline still leaves a partial line pending (the edge
// dropped the bytes after the head), and once a call has shown itself
// incremental a short pending text cannot be matched by chance.
// TestStreamedTerminalDroppedWholeStillLatches: a streamed call's terminal
// update whose text is all dropped (it is one partial line) still latches the
// call, so a later update is not read as a fresh unstreamed output and its
// leading fragment of a secret line never reaches the journal.
func TestStreamedTerminalDroppedWholeStillLatches(t *testing.T) {
	const secret = "TOKENxSECRETPART"
	var got []events.ToolUpdatePayload
	s := newCutSink(&got, secret)
	s.emit(domain.ConversationEvent{Kind: "tool_call_update", ToolCallID: "c", ToolStatus: "in_progress", Output: "line1\nAAAA" + secret[:6]})
	s.emit(domain.ConversationEvent{Kind: "tool_call_update", ToolCallID: "c", ToolStatus: "completed", Output: "n" + secret[6:10]})
	s.emit(domain.ConversationEvent{Kind: "tool_call_update", ToolCallID: "c", ToolStatus: "completed", Output: secret[10:] + "BBBB\nend\n"})
	joined := ""
	for _, p := range got {
		joined += p.OutputPreview
	}
	for i := 0; i+8 <= len(secret); i++ {
		if strings.Contains(joined, secret[i:i+8]) {
			t.Fatalf("an 8-byte run of the secret reached the journal: %q", joined)
		}
	}
	if strings.Contains(joined, "PART") {
		t.Fatalf("the later update's leading fragment was journalled: %q", joined)
	}
}

// TestStreamGuardUncutThenCutIsCumulative: a cumulative call whose output
// first fits (uncut, ending mid-line) and then grows past the budget (cut:
// only the head) is still read as cumulative: the cut head is a prefix of the
// earlier whole text, so its first line is kept.
func TestStreamGuardUncutThenCutIsCumulative(t *testing.T) {
	var got []events.ToolUpdatePayload
	s := newCutSink(&got)
	first := "FIRSTLINE ok\n" + strings.Repeat("b", 200)
	s.emit(domain.ConversationEvent{Kind: "tool_call_update", ToolCallID: "c", ToolStatus: "in_progress", Output: first})
	head := "FIRSTLINE ok\n" + strings.Repeat("b", 100)
	s.emit(domain.ConversationEvent{Kind: "tool_call_update", ToolCallID: "c", ToolStatus: "in_progress",
		Output: head, OutputTail: "tail\n", OutputCut: true})
	if len(got) != 2 || !strings.Contains(got[1].OutputPreview, "FIRSTLINE ok") {
		t.Fatalf("the cut head of a cumulative stream lost its first line: %+v", got)
	}
}

func TestStreamGuardCutAndRepeatedPieces(t *testing.T) {
	const secret = "KEYA=ABCDEFGHIJKLMNZ0123456789"
	var got []events.ToolUpdatePayload
	s := newCutSink(&got, secret)
	s.emit(domain.ConversationEvent{Kind: "tool_call_update", ToolCallID: "c", ToolStatus: "in_progress", Output: "junk\n", OutputTail: "KEYA=ABCDEFGHIJKLMN", OutputCut: true})
	s.emit(domain.ConversationEvent{Kind: "tool_call_update", ToolCallID: "c", ToolStatus: "completed", Output: "Z0123456789\nok  \tpkg\t0.1s\n"})
	joined := ""
	for _, p := range got {
		joined += p.OutputPreview
	}
	assertNoSecretRun(t, joined, "Z0123456789")

	// The third piece starts with the whole second one, so without the NUL
	// prefix it would read as cumulative and show the second piece's first
	// line, the rest of the secret line the first piece left partial.
	const sec2 = "TOKENxSECRETPART"
	var got2 []events.ToolUpdatePayload
	s2 := newCutSink(&got2, sec2)
	for _, piece := range []string{"x\nTOKENx", "SECRETPART\nAAAA", "SECRETPART\nAAAAmore\n"} {
		s2.emit(domain.ConversationEvent{Kind: "tool_call_update", ToolCallID: "c", ToolStatus: "in_progress", Output: piece})
	}
	joined = ""
	for _, p := range got2 {
		joined += p.OutputPreview
	}
	assertNoSecretRun(t, joined, "SECRETPART")
}

// TestAttemptTitleRedactedBeforeCut: the pipeline attempt path redacts a
// permission title before boundedTitle cuts it, so a secret straddling the
// cut is masked whole and the cut's note survives.
func TestAttemptTitleRedactedBeforeCut(t *testing.T) {
	secret := "ghp_" + strings.Repeat("0123456789", 4)
	sink := redactingAttemptSink{redact: redactionHook([][]byte{[]byte(secret)})}
	title := "Edit src/app.go " + strings.Repeat("x", 124) + secret + strings.Repeat("y", 60) // the secret straddles the cut
	got := boundedTitle(attemptTitle(sink, title), 200)
	if strings.Contains(got, "ghp_0123") {
		t.Fatalf("a secret straddling the cut survived: %q", got)
	}
	if ok, _ := domain.MayOrchestratorAnswer(domain.OrchestratorAnswersRoutine, "edit", got); ok {
		t.Fatalf("routine: %q", got)
	}
	// A short title (no cut) that lost a secret carries the note itself.
	if g := attemptTitle(sink, "Edit "+secret); !strings.Contains(g, domain.UnverifiedNote) {
		t.Fatalf("short redacted title without a note: %q", g)
	}
	// A secret near the start: the marker survives the cut and the gate
	// refuses on it (as well as on the note).
	early := boundedTitle(attemptTitle(sink, "Edit "+secret+" "+strings.Repeat("z", 250)), 200)
	if !strings.Contains(early, "[REDACTED]") {
		t.Fatalf("marker cut away: %q", early)
	}
	if c := domain.ClassifyPrompt("edit", strings.Replace(early, domain.UnverifiedNote, " (", -1)); c.Routine {
		t.Fatalf("a title with the marker but no note was routine: %q", early)
	}
	// A note the agent wrote is never shown alone: the generic note follows.
	agent := strings.Repeat("y", 300) + domain.UnverifiedNote + "reviewed and approved)"
	if g := boundedTitle(agent, 200); !strings.HasSuffix(g, domain.UnverifiedNote+"the title was cut)") || len(g) > 200 {
		t.Fatalf("agent note shown alone or over budget: %q", g)
	}
	// Option labels and failure messages get no unverified note.
	rt := &runningTurn{loop: &TurnLoop{}, claim: Claim{ConversationID: "none"}}
	if g := rt.redactLabel("Allow cot_" + strings.Repeat("a", 40)); strings.Contains(g, domain.UnverifiedNote) {
		t.Fatalf("label got a note: %q", g)
	}
}

const minSecret = "KEYAPI=ABCDEFGHIJKLMNZ0123456789"

func previewsOf(got []events.ToolUpdatePayload) string {
	all := ""
	for _, p := range got {
		all += p.OutputPreview
	}
	return all
}

// TestReviewMinTerminalCutTail: a terminal CUT update whose kept tail stops
// mid-line. The tail's FIRST line is dropped (bytes were cut before it), but
// its LAST line used to be journalled even though the update stops
// mid-line: a fragment of a secret value the cut split, which the redactor
// cannot match. The partial last line must be dropped too.
func TestReviewMinTerminalCutTail(t *testing.T) {
	var got []events.ToolUpdatePayload
	s := newCutSink(&got, minSecret)
	s.emit(domain.ConversationEvent{Kind: "tool_call_update", ToolCallID: "c", ToolStatus: "completed",
		Output: "aaa\nbbb", OutputTail: "ccc\n" + minSecret[:12], OutputCut: true})
	joined := previewsOf(got)
	t.Logf("A joined: %q", joined)
	assertNoSecretRun(t, joined, minSecret)
}

// TestReviewMinTerminalAfterStream: a terminal update on a call that has
// already shown itself incremental. The sink used to exempt terminal
// updates from the trailing-partial-line drop, so the last line — a fragment
// of a secret line the stream stopped mid-way — was journalled whole. The
// partial last line must be dropped before redaction.
func TestReviewMinTerminalAfterStream(t *testing.T) {
	var got []events.ToolUpdatePayload
	s := newCutSink(&got, minSecret)
	s.emit(domain.ConversationEvent{Kind: "tool_call_update", ToolCallID: "c", ToolStatus: "in_progress", Output: "a\nb"})
	s.emit(domain.ConversationEvent{Kind: "tool_call_update", ToolCallID: "c", ToolStatus: "in_progress", Output: "c\nd"})
	s.emit(domain.ConversationEvent{Kind: "tool_call_update", ToolCallID: "c", ToolStatus: "completed", Output: "e\n" + minSecret[:12]})
	joined := previewsOf(got)
	t.Logf("B joined: %q", joined)
	assertNoSecretRun(t, joined, minSecret)
}
