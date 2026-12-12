package worker

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/dbirks/communication/internal/domain"
	"github.com/dbirks/communication/internal/events"
)

// turnSink turns one turn's normalized agent stream into journal rows:
//
//   - agent text and thought chunks are coalesced (flushed after IdleFlush
//     ms of stream silence, when any non-chunk event arrives, and at turn
//     end) into readable conversation.message.agent / conversation.thought
//     rows instead of one row per token;
//   - worker-authored system lines go out as conversation.notice rows
//     (sink.notice), never as agent message chunks;
//   - tool calls/updates are written as previews bounded by MaxPreviewBytes,
//     flushing pending text first so the transcript order matches what a
//     human watched;
//   - every write is fenced: an ErrLeaseLost from the store calls onLost
//     once and the sink then refuses further work.
//
// Sink methods are called from two directions — the session dispatcher
// goroutine (emit) and the turn goroutine (notice/finish) — so all mutable
// state lives under mu.
type turnSink struct {
	w      sinkWriter
	claim  Claim
	log    *slog.Logger
	onLost func()
	// ctx bounds live appends; the finish flush swaps in a detached
	// context so a drained turn can still close its transcript.
	ctx context.Context

	mu      sync.Mutex
	msg     strings.Builder
	thought strings.Builder
	// msgTok and thoughtTok mask orchestrator tokens as each stream's text
	// arrives, remembering a token in progress across chunks and flushes.
	msgTok, thoughtTok tokenFilter
	// full keeps the whole agent message text (bounded by MailScanCap) for
	// the end-of-turn agent-mail command scan (ADR-0072): the coalesced
	// journal chunks are what a human reads, but a mail command can straddle
	// a chunk boundary, so the scan needs the unsplit text.
	full       strings.Builder
	msgSeq     int
	thoughtSeq int
	flushGen   uint64
	updateSeq  map[string]int
	// tailShown marks tool calls whose terminal update already journaled an
	// output tail; later updates for that call journal no output, so no
	// following preview can sit beside that tail and rebuild a split secret.
	tailShown map[string]bool
	// streamPartial remembers, per tool call, the raw output of the previous
	// update when that update dropped a partial last line: an adapter may
	// stream incremental pieces instead of cumulative output, so the next
	// update can start mid-line and its first line needs the same drop.
	// At most one entry per call, deleted on a line-boundary update or a
	// terminal status; lazily initialised like tailShown.
	streamPartial map[string]string
	closed        bool
	lost          bool
}

// sinkWriter is the journal surface a turnSink writes through: the cadence it
// coalesces on, the clock its idle flush arms with, and the one fenced append.
// It exists so the M2 loop and an M4 agent.acp attempt share ONE transcript
// mechanism rather than two that drift: the coalescing, chunk bounds, preview
// bounds and redaction hook here are exactly the M2 behaviour that
// docs/m4-contract.md § 4 step 6 says an attempt keeps "unchanged from M2".
type sinkWriter struct {
	cfg   TurnConfig
	clock Clock
	// write performs the fenced append; ErrLeaseLost must come back verbatim
	// so the sink can stop writing and name the lost lease once.
	write func(ctx context.Context, ev TurnEvent) error
	// redact is the live materialized-secret hook, resolved at flush time
	// because the unit that owns the values may not exist when the sink is
	// built. nil is a pass-through.
	redact func(text string) (string, int)
}

func (l *TurnLoop) newSink(c Claim, ctx context.Context, onLost func()) *turnSink {
	return &turnSink{
		w: sinkWriter{
			cfg:    l.cfg,
			clock:  l.clock,
			write:  func(ctx context.Context, ev TurnEvent) error { return l.store.AppendTurnEvent(ctx, c, ev) },
			redact: l.unitRedact(c.ConversationID),
		},
		claim:         c,
		log:           l.log,
		onLost:        onLost,
		ctx:           ctx,
		updateSeq:     map[string]int{},
		tailShown:     map[string]bool{},
		streamPartial: map[string]string{},
	}
}

// unitRedact resolves the live unit's materialized-secret redactor once per
// flush: a turn's unit is created after its sink is, so the lookup has to be
// lazy (turnSink.redact documents why the hook is a black box).
func (l *TurnLoop) unitRedact(conversationID string) func(string) (string, int) {
	return func(text string) (string, int) {
		text, n := redactOrchestratorTokens(text)
		u := l.unitFor(conversationID)
		if u == nil || u.Materialized == nil || u.Materialized.Redact == nil {
			return text, n
		}
		out, m := u.Materialized.Redact(text)
		return out, n + m
	}
}

// orchestratorTokenPattern is an ADR-0095 orchestrator token: cot_ and 43
// base64url characters. Every journalled text is masked for it, so an agent
// that prints its token file (an injected instruction, a careless cat) never
// hands the owner's authority to other readers of the chat.
var orchestratorTokenPattern = regexp.MustCompile(`cot_[A-Za-z0-9_-]{43}`)

// orchestratorTokenPartPattern is a cut-short token (a preview truncated
// inside one) starting a word: its visible part is masked too.
var orchestratorTokenPartPattern = regexp.MustCompile(`(^|[^A-Za-z0-9_-])cot_[A-Za-z0-9_-]{1,42}`)

// tokenFilter masks ADR-0095 orchestrator tokens in a stream of text chunks
// as they arrive, so no flush boundary (an idle pause, the size cap, a tool
// call, a retry line, finish) can split a token past the redactor: the state
// of a token in progress lives here, not in a buffer. "cot_" becomes
// "cot_[REDACTED]" the moment its underscore arrives, and up to 43 base64url
// characters after it are dropped. The prefix letters themselves are shown as
// they come ("c", "co", "cot" are ordinary text until the underscore).
type tokenFilter struct {
	// matched counts the prefix letters seen ("cot_" → 4); body counts the
	// dropped token characters after it. prev is the last byte seen: a token
	// starts a word, so "apricot_count" is left alone.
	matched, body int
	prev          byte
	// weak is a token that began mid-word ("\x1b[0mcot_…", "xcot_…"): its
	// first characters are held in pending until 16 arrive (then it is a
	// token and masked) or it ends sooner (then it is ordinary text).
	weak    bool
	pending strings.Builder
	// mixed records an uppercase letter or digit among a mid-word match's
	// held characters: a random token has one, a snake_case word
	// (mascot_configuration_value) does not.
	mixed bool
}

// weakMin is how many token characters make a mid-word "cot_" a token.
const weakMin = 16

// drain returns text held for a mid-word token that never reached weakMin
// characters, ending it; called when the text segment ends (a tool call, a
// notice, a stream switch, finish), never on an idle or size-cap flush.
func (f *tokenFilter) drain() string {
	// A token in progress is never ended by a drain: another event can
	// arrive between two halves of one. Text held for a mid-word match is
	// masked rather than released, and the rest of it stays masked.
	if f.weak && f.pending.Len() > 0 {
		f.pending.Reset()
		f.weak, f.mixed = false, false
		return "[REDACTED]"
	}
	return ""
}

const orchTokenPrefix, orchTokenBody = "cot_", 43

func isTokenChar(c byte) bool {
	return c == '_' || c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// filter returns chunk with every orchestrator token (or token in progress)
// masked, carrying its state to the next chunk.
func (f *tokenFilter) filter(chunk string) string {
	if f.matched == 0 && !strings.Contains(chunk, "c") {
		if chunk != "" {
			f.prev = chunk[len(chunk)-1]
		}
		return chunk
	}
	var out strings.Builder
	for i := 0; i < len(chunk); i++ {
		c := chunk[i]
		prev := f.prev
		f.prev = c
		if f.matched == len(orchTokenPrefix) {
			if isTokenChar(c) && f.body < orchTokenBody {
				f.body++
				switch {
				case f.weak && f.body < weakMin:
					f.pending.WriteByte(c)
					f.mixed = f.mixed || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
				case f.weak && f.body == weakMin:
					if !(f.mixed || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
						// An ordinary word: release it and stop matching.
						out.WriteString(f.pending.String())
						out.WriteByte(c)
						f.pending.Reset()
						f.matched, f.body, f.weak = 0, 0, false
						continue
					}
					f.pending.Reset()
					f.weak, f.mixed = false, false
					out.WriteString("[REDACTED]")
				case !f.weak && f.body == 1:
					// The mask is written with the first hidden character,
					// so an echoed "cot_[REDACTED]" is not masked twice.
					out.WriteString("[REDACTED]")
				}
				continue
			}
			out.WriteString(f.pending.String())
			f.pending.Reset()
			f.matched, f.body, f.weak, f.mixed = 0, 0, false, false
		}
		switch {
		case f.matched > 0 && c == orchTokenPrefix[f.matched]:
			f.matched++
			out.WriteByte(c)
		case c == orchTokenPrefix[0]:
			f.matched, f.weak = 1, isTokenChar(prev)
			out.WriteByte(c)
		default:
			f.matched = 0
			out.WriteByte(c)
		}
	}
	return out.String()
}

func redactOrchestratorTokens(text string) (string, int) {
	n := 0
	out := orchestratorTokenPattern.ReplaceAllStringFunc(text, func(string) string {
		n++
		return "cot_[REDACTED]"
	})
	out = orchestratorTokenPartPattern.ReplaceAllStringFunc(out, func(m string) string {
		n++
		return m[:strings.Index(m, "cot_")] + "cot_[REDACTED]"
	})
	return out, n
}

// emit accepts one normalized event from the session dispatcher. It never
// blocks the dispatcher: everything here is a buffer append or a spawn.
func (s *turnSink) emit(ev domain.ConversationEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.lost {
		return
	}
	// A text segment ends when the other stream or anything else arrives:
	// text held for a short mid-word "cot_" is ordinary text, released now.
	if ev.Kind != "message_chunk" {
		s.drainMsgLocked()
	}
	if ev.Kind != "thought_chunk" {
		s.thought.WriteString(s.thoughtTok.drain())
	}
	switch ev.Kind {
	case "message_chunk":
		// The launcher's own transport retry status arrives as agent message
		// chunks (pi-acp streams "Retrying (attempt n/m, waiting xs)…"). It is
		// harness noise, not the agent's answer: route the whole status line
		// to a conversation.notice (kind agent_retry) so it never reaches the
		// answer, the thread-list preview or the mail, which all quote this
		// turn's conversation.message.agent rows (round-6 review defect).
		if line := retryStatusLine(ev.Text); line != "" {
			s.flushAllLocked()
			s.retryNoticeLocked(line)
			// The filter keeps its state: a retry line can land inside a
			// token, and the rest of it must stay masked.
			return
		}
		// Order is transcript order: a buffered thought goes first.
		s.flushThoughtLocked()
		text := s.msgTok.filter(ev.Text)
		s.msg.WriteString(text)
		if s.full.Len() < MailScanCap {
			s.full.WriteString(text)
		}
		if s.msg.Len() >= s.w.cfg.MaxChunkBytes {
			s.flushMsgLocked(false)
			s.armIdleLocked()
			return
		}
		s.armIdleLocked()
	case "thought_chunk":
		// Order is transcript order: thoughts and messages cannot share a
		// buffer, so a stream switch flushes the other one first.
		s.flushMsgLocked(false)
		s.thought.WriteString(s.thoughtTok.filter(ev.Text))
		if s.thought.Len() >= s.w.cfg.MaxChunkBytes {
			s.flushThoughtLocked()
			s.armIdleLocked()
			return
		}
		s.armIdleLocked()
	case "tool_call":
		s.flushAllLocked()
		input := s.redact(ev.Input)
		s.appendLocked(TurnEvent{
			Type:      events.TypeConversationToolCall,
			ActorKind: events.ActorKindWorker,
			ActorID:   s.claim.WorkerID,
			Payload: events.ToolCallPayload{
				ConversationID: s.claim.ConversationID,
				TurnID:         s.claim.TurnID,
				ToolCallID:     ev.ToolCallID,
				Title:          bounded(s.redact(ev.Text), 200),
				Kind:           ev.ToolKind,
				Status:         orDefault(ev.ToolStatus, "pending"),
				InputPreview:   bounded(input, s.w.cfg.MaxPreviewBytes),
				Truncated:      len(input) > s.w.cfg.MaxPreviewBytes,
			},
		})
	case "tool_call_update":
		s.flushAllLocked()
		n := s.updateSeq[ev.ToolCallID] + 1
		s.updateSeq[ev.ToolCallID] = n
		var output string
		terminal := isTerminalToolStatus(ev.ToolStatus)
		text := ev.Output
		dropped := false
		// Incremental-stream guard. ACP says a tool update's output is
		// cumulative (each update carries all output so far), but an adapter
		// may stream incremental pieces instead: then this update's text
		// starts mid-line with the rest of the line the previous update
		// dropped as partial — possibly the rest of a secret line, which the
		// redactor cannot match as a fragment. If the previous update for
		// this call dropped a partial line and this one does not carry that
		// text, its first line is a fragment too: drop it before redaction.
		streamFragment := false
		// A cut update carries only the output's head, which is shorter than an
		// earlier uncut whole output of the same call: for a cumulative stream
		// that head is then a prefix of the previous text, not the other way.
		if prev, ok := s.streamPartial[ev.ToolCallID]; ok && text != "" && !strings.HasPrefix(text, prev) &&
			!(ev.OutputCut && strings.HasPrefix(prev, text)) {
			streamFragment = true
		}
		if streamFragment {
			text = dropFirstLine(text)
			dropped = true
		}
		// streaming marks a call that has already shown a partial line: a
		// streamPartial entry means the previous update dropped one, so this
		// update's text can also stop mid-line at its end. Captured here
		// because the switch below deletes the entry on a terminal update.
		_, streaming := s.streamPartial[ev.ToolCallID]
		// Keep at most one previous text per call: remember this update's
		// raw output whenever a partial line stays pending, and forget it
		// only once output really ends on a line boundary or a terminal
		// update carries output. An update with no output (status-only,
		// terminal or not) changes nothing: forgetting there would let the
		// next incremental piece show the rest of the dropped line. A cut
		// update never ends on a line boundary, whatever its kept head ends
		// with: the edge dropped the bytes after it. Once a call has shown
		// itself incremental, the stored text gets a NUL prefix no real
		// output starts with, so a short pending text (an indentation run, a
		// rule of "=") cannot be matched by chance again. Known limit: the
		// FIRST incremental piece of a call that happens to start with the
		// whole previous text reads as cumulative (the two are
		// indistinguishable); the original head-only pipeline showed such
		// fragments too. Dropping a fragment line can drop a result line glued
		// to it; Truncated says so.
		switch {
		case ev.Output == "":
		case terminal || (!ev.OutputCut && strings.HasSuffix(ev.Output, "\n")):
			delete(s.streamPartial, ev.ToolCallID)
		default:
			if s.streamPartial == nil {
				s.streamPartial = map[string]string{}
			}
			pending := ev.Output
			if streamFragment {
				pending = "\x00" + pending
			}
			s.streamPartial[ev.ToolCallID] = pending
		}
		if text != "" && !strings.HasSuffix(text, "\n") && (!terminal || streaming) {
			// A streamed update can stop mid-line, and a redactor cannot match
			// a value's or a line's partial fragment; redacting the whole
			// secret lines ahead of it then shrinks the text and can pull that
			// fragment into the preview. Drop the partial last line (everything
			// up to and including the last "\n") BEFORE redaction; the text so
			// far returns as whole lines with the next update. A terminal
			// update drops its partial last line too when the call already
			// shown itself in progress (streaming): nothing follows to return
			// the dropped line as whole text. A plain uncut, unstreamed
			// terminal output is shown whole, so a last line without "\n" (an
			// "ok") still shows. Known residual: if such an output stops in the
			// middle of a secret (a killed tool), that unmatched fragment shows,
			// as it did before head/tail cutting; a whole secret line is still
			// redacted.
			if i := strings.LastIndex(text, "\n"); i >= 0 {
				text = text[:i+1]
			} else {
				text = ""
			}
			dropped = true
		}
		if !ev.OutputCut {
			output = s.redact(text)
		} else {
			// The adapter cut Output/OutputTail into head and tail and dropped
			// the bytes between. Drop the partial line next to each cut before
			// redaction: only that line can hold a fragment of a secret value the
			// cut split — every other line is whole, and the redactor matches
			// whole values and whole lines of them.
			head := ev.Output
			if streamFragment {
				head = dropFirstLine(head)
			}
			if i := strings.LastIndex(head, "\n"); i >= 0 {
				head = head[:i]
			} else {
				head = ""
			}
			tail := ev.OutputTail
			if terminal {
				if i := strings.Index(tail, "\n"); i >= 0 {
					tail = tail[i+1:]
				} else {
					tail = ""
				}
				// The kept tail's last line can stop mid-line as well: the
				// update ends there, the redactor cannot match a fragment of a
				// secret line, so drop the partial last line too (same rule as
				// a non-terminal update's trailing drop).
				if tail != "" && !strings.HasSuffix(tail, "\n") {
					if i := strings.LastIndex(tail, "\n"); i >= 0 {
						tail = tail[:i+1]
					} else {
						tail = ""
					}
					dropped = true
				}
			} else {
				tail = "" // a head-only preview must never journal the tail
			}
			head, tail = s.redact(head), s.redact(tail)
			switch {
			case head != "" && tail != "":
				output = head + "\n…\n" + tail
			case head != "":
				output = head + "\n…"
			case tail != "":
				output = "…\n" + tail
			case terminal:
				// Neither kept end of a long output has a whole line left once
				// the partial lines beside the cuts and at the end are dropped,
				// so nothing is showable. Only the final
				// update says so; an in-progress one journals nothing, so the
				// UI (which joins a call's previews) never contradicts itself.
				output = "(long output with no whole line at either end; not shown)"
			}
		}
		if s.tailShown == nil {
			s.tailShown = map[string]bool{}
		}
		preview := ""
		if !s.tailShown[ev.ToolCallID] {
			preview = outputPreview(output, ev.ToolStatus, s.w.cfg.MaxPreviewBytes)
			if isTerminalToolStatus(ev.ToolStatus) && (ev.Output != "" || ev.OutputTail != "") {
				// Latch on the terminal update that carried output, even when
				// all of it was dropped as partial lines: a later update of the
				// call must not read as a fresh unstreamed output and journal
				// its leading fragment. A status-only terminal update (an
				// adapter may close a call before it reports the result) carries
				// nothing, so it must not consume the one tail: otherwise the result never reaches the
				// journal and Truncated claims a gap that was never shown. The
				// latch itself still holds — exactly one terminal update with
				// output shows a tail, so no second tail can sit beside a preview
				// and rebuild a split secret.
				s.tailShown[ev.ToolCallID] = true
			}
		}
		s.appendLocked(TurnEvent{
			Type:      events.TypeConversationToolUpdate,
			ActorKind: events.ActorKindWorker,
			ActorID:   s.claim.WorkerID,
			Payload: events.ToolUpdatePayload{
				ConversationID: s.claim.ConversationID,
				TurnID:         s.claim.TurnID,
				ToolCallID:     ev.ToolCallID,
				Status:         orDefault(ev.ToolStatus, "in_progress"),
				Title:          bounded(s.redact(ev.Text), 200),
				OutputPreview:  preview,
				Truncated:      ev.OutputCut || dropped || len(output) > s.w.cfg.MaxPreviewBytes || (preview == "" && output != ""),
				UpdateSeq:      n,
			},
		})
	case "permission_request":
		// The decider journals the prompt itself; text so far (a held tail
		// included) goes first so the transcript keeps its order.
		s.flushAllLocked()
	default:
		// permission_request is bridged durably by the decider, and plan/
		// unknown kinds have no M2 event type — dropping them is honest;
		// inventing types is not (ADR-0016 §7).
	}
}

// fullText returns the whole coalesced agent message text this sink
// captured (bounded by MailScanCap), for the end-of-turn agent-mail scan
// (ADR-0072). Safe from any goroutine; after finish() it reflects the
// complete answer.
func (s *turnSink) fullText() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.full.String()
}

// dropFirstLine removes everything up to and including the first "\n" (the
// whole text when there is none): the mid-line fragment an incremental
// stream starts with cannot be redacted, so it never reaches the journal.
func dropFirstLine(text string) string {
	if i := strings.Index(text, "\n"); i >= 0 {
		return text[i+1:]
	}
	return ""
}

// redact applies the live unit's secret-redaction hook to text about to enter
// the journal, and is a pass-through when the unit materialized nothing. The
// hook is a black box owned by the materializer (which alone knows the values):
// this package replaces occurrences it is not told about with a marker without
// ever learning what it replaced (12-test-strategy case 12: an agent that cats
// its own materialized .env must still not put the value in the journal).
//
// Redaction runs at flush time, on the coalesced buffer, so a sentinel split
// across stream chunks is matched on the whole text. A sentinel split across
// two *flushes* (idle boundary in the middle of the value) is the known limit
// of a streaming transcript; the exclusion set and the download path are what
// case 12 asserts against, and neither can carry a file's content.
func (s *turnSink) redact(text string) string {
	if text == "" || s.w.redact == nil {
		return text
	}
	out, n := s.w.redact(text)
	if n > 0 && s.log != nil {
		// The count, never the value: the log is operator-visible, the journal
		// is browser-visible, and neither gets plaintext.
		s.log.Info("journal text redacted for materialized secrets",
			slog.String("turn_id", s.claim.TurnID), slog.Int("occurrences", n))
	}
	return out
}

// notice records one worker-authored system line (a workspace note, the
// ADR-0072 § 12 read-only explanation) as a conversation.notice row: the
// transcript stays the single place a member learns what happened, and a
// failed clone must not be fatal — but the line is not the agent's answer.
// Mail quotes the turn's conversation.message.agent chunks back to the asking
// chat (ADR-0072 § 7), so a note journalled as one of those chunks would be
// served to another chat as the agent's own words.
func (s *turnSink) notice(kind, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.lost {
		return
	}
	s.flushAllLocked()
	text = s.redact(text)
	s.appendLocked(TurnEvent{
		Type:      events.TypeConversationNotice,
		ActorKind: events.ActorKindWorker,
		ActorID:   s.claim.WorkerID,
		Payload: events.NoticePayload{
			ConversationID: s.claim.ConversationID,
			TurnID:         s.claim.TurnID,
			Kind:           kind,
			Text:           bounded(text, s.w.cfg.MaxChunkBytes),
			Truncated:      len(text) > s.w.cfg.MaxChunkBytes,
		},
	})
}

// retryNoticeLocked journals one launcher retry status line as a
// conversation.notice row (kind agent_retry) instead of agent message text.
// Caller holds mu; the plain notice() helper would deadlock on it.
func (s *turnSink) retryNoticeLocked(line string) {
	s.appendLocked(TurnEvent{
		Type:      events.TypeConversationNotice,
		ActorKind: events.ActorKindWorker,
		ActorID:   s.claim.WorkerID,
		Payload: events.NoticePayload{
			ConversationID: s.claim.ConversationID,
			TurnID:         s.claim.TurnID,
			Kind:           events.NoticeKindAgentRetry,
			Text:           s.redact(line),
		},
	})
}

// finish flushes everything and closes the sink on the caller's (detached)
// context. When completed, the last agent-text chunk carries final=true
// (ADR-0016 §7: "final ends it"). A completed turn that never said a word —
// its whole stream was the launcher's retry status, routed to notices — ends
// with an honest line instead of a blank: the transcript says so, and the
// mail resolution (which reads this journal for the answer) settles failed
// rather than "answered" with nothing.
func (s *turnSink) finish(ctx context.Context, completed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if ctx != nil {
		s.ctx = ctx
	}
	s.drainMsgLocked()
	s.thought.WriteString(s.thoughtTok.drain())
	s.flushThoughtLocked()
	s.flushMsgLocked(completed)
	if completed && s.full.Len() == 0 {
		s.appendLocked(TurnEvent{
			Type:      events.TypeConversationNotice,
			ActorKind: events.ActorKindWorker,
			ActorID:   s.claim.WorkerID,
			Payload: events.NoticePayload{
				ConversationID: s.claim.ConversationID,
				TurnID:         s.claim.TurnID,
				Kind:           events.NoticeKindNoReply,
				Text:           "The agent didn't reply.",
			},
		})
	}
	s.closed = true
}

// nextMsgSeq returns the chunk sequence for the next agent message. Caller
// holds mu.
func (s *turnSink) nextMsgSeq() int { s.msgSeq++; return s.msgSeq }

// armIdleLocked schedules one coalescing flush; a newer chunk bumps the
// generation so the older timer becomes a no-op.
func (s *turnSink) armIdleLocked() {
	if s.msg.Len() == 0 && s.thought.Len() == 0 {
		return
	}
	s.flushGen++
	gen := s.flushGen
	clock, idle := s.w.clock, s.w.cfg.IdleFlush
	go func() {
		<-clock.After(idle)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.closed || s.lost || s.flushGen != gen {
			return
		}
		s.flushAllLocked()
	}()
}

// drainMsgLocked releases message text held for a short mid-word "cot_"
// into both the journal buffer and the mail-scan copy.
func (s *turnSink) drainMsgLocked() {
	text := s.msgTok.drain()
	s.msg.WriteString(text)
	if s.full.Len() < MailScanCap {
		s.full.WriteString(text)
	}
}

func (s *turnSink) flushAllLocked() {
	s.flushThoughtLocked()
	s.flushMsgLocked(false)
}

// flushMsgLocked writes the buffered agent text as ordered, bounded chunks.
func (s *turnSink) flushMsgLocked(final bool) {
	text := s.redact(s.msg.String())
	s.msg.Reset()
	if text == "" {
		return
	}
	max := s.w.cfg.MaxChunkBytes
	for {
		if len(text) <= max {
			s.appendLocked(TurnEvent{
				Type:      events.TypeConversationMessageAgent,
				ActorKind: events.ActorKindWorker,
				ActorID:   s.claim.WorkerID,
				Payload: events.MessageAgentPayload{
					ConversationID: s.claim.ConversationID,
					TurnID:         s.claim.TurnID,
					ChunkSeq:       s.nextMsgSeq(),
					Text:           text,
					Truncated:      false,
					Final:          final,
				},
			})
			return
		}
		// Split on a rune boundary; a split chunk is by definition a cut.
		cut := max
		for cut > 0 && text[cut]&0xC0 == 0x80 {
			cut--
		}
		chunk, rest := text[:cut], text[cut:]
		s.appendLocked(TurnEvent{
			Type:      events.TypeConversationMessageAgent,
			ActorKind: events.ActorKindWorker,
			ActorID:   s.claim.WorkerID,
			Payload: events.MessageAgentPayload{
				ConversationID: s.claim.ConversationID,
				TurnID:         s.claim.TurnID,
				ChunkSeq:       s.nextMsgSeq(),
				Text:           chunk,
				Truncated:      true,
			},
		})
		text = rest
	}
}

func (s *turnSink) flushThoughtLocked() {
	text := s.redact(s.thought.String())
	s.thought.Reset()
	if text == "" {
		return
	}
	s.thoughtSeq++
	max := s.w.cfg.MaxChunkBytes
	truncated := false
	if len(text) > max {
		cut := max
		for cut > 0 && text[cut]&0xC0 == 0x80 {
			cut--
		}
		text, truncated = text[:cut], true
	}
	s.appendLocked(TurnEvent{
		Type:      events.TypeConversationThought,
		ActorKind: events.ActorKindWorker,
		ActorID:   s.claim.WorkerID,
		Payload: events.ThoughtPayload{
			ConversationID: s.claim.ConversationID,
			TurnID:         s.claim.TurnID,
			ChunkSeq:       s.thoughtSeq,
			Text:           text,
			Truncated:      truncated,
		},
	})
}

// appendLocked performs the fenced journal write; a lost lease stops the
// sink permanently and notifies the turn once.
func (s *turnSink) appendLocked(ev TurnEvent) {
	if s.lost {
		return
	}
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err := s.w.write(ctx, ev)
	if errors.Is(err, ErrLeaseLost) {
		s.lost = true
		if s.onLost != nil {
			go s.onLost()
		}
		return
	}
	if err != nil {
		// A journal write that is not a fencing rejection (database down,
		// bad payload) must not silently drop transcript rows the reader
		// will never see: log loudly, keep the turn honest.
		s.log.Error("transcript append failed",
			slog.String("turn_id", s.claim.TurnID),
			slog.String("type", ev.Type),
			slog.String("error", err.Error()))
	}
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
