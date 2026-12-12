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

// maxToolOutputBytes bounds a tool update's output at the edge. Output keeps
// both ends (a command's result is last, ADR-0095), and the worker redacts
// secret values (whole-value matches) on this string before it cuts its own
// 512-byte head/tail preview. A secret split by this cut sits about a quarter
// of this budget (4 KiB) from either end, far beyond what the worker's preview
// keeps, so a fragment the redactor cannot match never reaches the journal.
// Keep this budget far above the worker's preview; it also bounds what the
// normalized stream's buffered channel can hold.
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

// truncateHeadTailUTF8 cuts s to at most max bytes keeping a quarter of the
// budget from the start and the rest from the end, without splitting a rune.
func truncateHeadTailUTF8(s string, max int) string {
	const gap = "\n…\n"
	if len(s) <= max {
		return s
	}
	if max <= len(gap)+8 {
		out, _ := truncateUTF8(s, max)
		return out
	}
	head := (max - len(gap)) / 4
	for head > 0 && !isUTF8Start(s[head]) {
		head--
	}
	from := len(s) - (max - len(gap) - head)
	for from < len(s) && !isUTF8Start(s[from]) {
		from++
	}
	return s[:head] + gap + s[from:]
}

// toolOutputText is a tool update's output for the normalized stream: every
// text block (or, when there is none, rawOutput), bounded to max bytes with
// both ends kept.
func toolOutputText(blocks []acp.ToolCallContent, raw any, max int) string {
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
	return truncateHeadTailUTF8(out, max)
}
