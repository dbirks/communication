package acp

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/coder/acp-go-sdk"
)

// maxToolPreviewBytes bounds what one tool update may contribute to the
// normalized stream. The transcript stores only bounded previews
// (ADR-0016 §7: "tool payloads carry previews only, bounded by the worker,
// always with truncated"); clipping happens twice on purpose — here at the
// protocol edge so a 10 MB rawOutput never crosses the channel, and again in
// the worker when it writes the journal row.
const maxToolPreviewBytes = 2048

// maxToolOutputBytes bounds a tool update's output at the edge. A cut output
// travels as head and tail separately (ConversationEvent Output/OutputTail
// with OutputCut); the edge itself drops no lines — the worker drops the
// cut-adjacent (and stream-partial) lines before redaction, so a secret
// value a cut split never leaves a fragment beside the journal. Keep this
// budget far above the worker's preview; it also bounds what the normalized
// stream's buffered channel can hold.
const maxToolOutputBytes = 16 << 10

// previewValue renders any JSON-ish tool input/output as a bounded one-line
// string. truncated is true when bytes were dropped.
func previewValue(v any, max int) (string, bool) {
	if v == nil {
		return "", false
	}
	var s string
	switch t := v.(type) {
	case string:
		s = t
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return "", false
		}
		s = string(raw)
	}
	return truncateUTF8(s, max)
}

// truncateUTF8 cuts s to at most max bytes without splitting a rune,
// reporting whether it cut anything.
func truncateUTF8(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	cut := max
	for cut > 0 && !isUTF8Start(s[cut]) {
		cut--
	}
	return s[:cut], true
}

func isUTF8Start(b byte) bool { return b&0xC0 != 0x80 }

// toolOutputText is a tool update's output for the normalized stream: every
// text block (or, when there is none, rawOutput). When the joined text fits
// in max bytes it is returned whole with cut false. Otherwise the edge cuts
// it: head is the first quarter of the budget less one byte (so it depends
// only on the output's start and stays the same across cumulative updates),
// tail the other three quarters from the end, both cut on UTF-8 rune
// boundaries, and the bytes between are dropped (cut true). When the byte
// before the tail's start is a "\n", the tail starts one byte earlier (at that
// "\n") so a consumer that drops the tail's first line keeps the whole line;
// the byte the head held back pays for it. The edge
// drops no lines: head may end mid-line and tail may start mid-line, and a
// consumer that redacts must drop those partial lines first (see
// domain.ConversationEvent OutputCut).
func toolOutputText(blocks []acp.ToolCallContent, raw any, max int) (string, string, bool) {
	var sb strings.Builder // linear: an update may carry thousands of blocks
	for _, b := range blocks {
		if b.Content != nil && b.Content.Content.Text != nil {
			sb.WriteString(b.Content.Content.Text.Text)
		} else if b.Diff != nil {
			fmt.Fprintf(&sb, "diff %s (+%d bytes)", b.Diff.Path, len(b.Diff.NewText))
		}
	}
	out := sb.String()
	if out == "" && raw != nil {
		switch t := raw.(type) {
		case string:
			out = t
		default:
			if b, err := json.Marshal(raw); err == nil {
				out = string(b)
			}
		}
	}
	if len(out) <= max {
		return out, "", false
	}
	if max <= 8 {
		head, _ := truncateUTF8(out, max)
		return head, "", true
	}
	// The head is a fixed prefix (max/4 bytes less one, backed off to a rune
	// start): it depends only on the output's start, so the cumulative updates
	// of one call keep the same head and the worker never misreads them as an
	// incremental stream. The byte held back pays for the tail's newline step.
	head := max/4 - 1
	for head > 0 && !isUTF8Start(out[head]) {
		head--
	}
	from := len(out) - (max - max/4)
	for from < len(out) && !isUTF8Start(out[from]) {
		from++
	}
	if from > 0 && out[from-1] == '\n' {
		// The byte before the tail's start is a newline, so the tail already
		// begins on a whole line, but a consumer drops everything up to and
		// including the tail's first "\n" before redaction and would lose that
		// line. Start the tail one byte earlier, at the "\n" itself, so the
		// consumer drops only that newline; the held-back head byte pays for it.
		from--
	}
	return out[:head], out[from:], true
}
