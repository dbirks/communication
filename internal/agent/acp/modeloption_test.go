package acp

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/coder/acp-go-sdk"
)

// modelOption builds one session config option in the shape the harnesses
// observed in docs/compatibility/ACP.md answer: a select whose category is
// "model", id "model", with the given selectable values.
func modelOption(values ...string) acp.SessionConfigOption {
	flat := acp.SessionConfigSelectOptionsUngrouped{}
	for _, v := range values {
		flat = append(flat, acp.SessionConfigSelectOption{
			Name:  v,
			Value: acp.SessionConfigValueId(v),
		})
	}
	opt := acp.NewSessionConfigOptionSelect(acp.SessionConfigValueId(values[0]), acp.SessionConfigSelectOptions{Ungrouped: &flat})
	id := acp.SessionConfigId("model")
	cat := acp.SessionConfigOptionCategoryModel
	opt.Select.Id = id
	opt.Select.Category = &cat
	return opt
}

func recordedSetConfigCalls(f *fakeAgent) []acp.SetSessionConfigOptionRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]acp.SetSessionConfigOptionRequest(nil), f.setConfigCalls...)
}

// TestModelOptionPresentIsSet: the harness offers the profile's model — the
// handshake must select it via session/set_config_option and record no notice.
func TestModelOptionPresentIsSet(t *testing.T) {
	fake := newFakeAgent()
	fake.sessionConfigOptions = []acp.SessionConfigOption{
		modelOption("claude-sonnet-4-5", "claude-opus-4-1"),
	}
	h, err := startInProcessOpts(t, fake, PermissionDeny, StartOptions{Model: "claude-opus-4-1"})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	calls := recordedSetConfigCalls(fake)
	if len(calls) != 1 {
		t.Fatalf("session/set_config_option calls = %d, want 1", len(calls))
	}
	v := calls[0].ValueId
	if v == nil {
		t.Fatalf("set_config_option carried no value-id variant: %+v", calls[0])
	}
	if v.Value != "claude-opus-4-1" {
		t.Errorf("set value = %q, want %q", v.Value, "claude-opus-4-1")
	}
	if v.ConfigId != "model" {
		t.Errorf("set config id = %q, want %q", v.ConfigId, "model")
	}
	if string(v.SessionId) != fakeSessionID {
		t.Errorf("set session id = %q, want %q", v.SessionId, fakeSessionID)
	}
	if h.ModelNotice() != "" {
		t.Errorf("ModelNotice = %q, want empty when the model was set", h.ModelNotice())
	}
}

// TestModelOptionMatchIsCaseInsensitive: the profile's model may differ in
// case from the harness's value id; the match is case-insensitive on the
// value id or the option name.
func TestModelOptionMatchIsCaseInsensitive(t *testing.T) {
	fake := newFakeAgent()
	fake.sessionConfigOptions = []acp.SessionConfigOption{modelOption("claude-sonnet-4-5")}
	h, err := startInProcessOpts(t, fake, PermissionDeny, StartOptions{Model: "CLAUDE-SONNET-4-5"})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	calls := recordedSetConfigCalls(fake)
	if len(calls) != 1 {
		t.Fatalf("session/set_config_option calls = %d, want 1", len(calls))
	}
	if calls[0].ValueId == nil || calls[0].ValueId.Value != "claude-sonnet-4-5" {
		t.Errorf("set value = %+v, want the harness's own value id", calls[0].ValueId)
	}
	if h.ModelNotice() != "" {
		t.Errorf("ModelNotice = %q, want empty", h.ModelNotice())
	}
}

// TestModelOptionAbsentNotices: the harness offers no model option (or none
// matching) — the turn must NOT fail; the handle records the notice the
// worker journals, and no set_config_option is sent.
func TestModelOptionAbsentNotices(t *testing.T) {
	t.Run("no options", func(t *testing.T) {
		fake := newFakeAgent()
		h, err := startInProcessOpts(t, fake, PermissionDeny, StartOptions{Model: "gpt-5"})
		if err != nil {
			t.Fatalf("handshake: %v", err)
		}
		if calls := recordedSetConfigCalls(fake); len(calls) != 0 {
			t.Errorf("session/set_config_option calls = %d, want 0", len(calls))
		}
		notice := h.ModelNotice()
		if !strings.Contains(notice, "does not offer model gpt-5") {
			t.Errorf("ModelNotice = %q, want it to name the missing model", notice)
		}
	})
	t.Run("options but no match", func(t *testing.T) {
		fake := newFakeAgent()
		fake.sessionConfigOptions = []acp.SessionConfigOption{modelOption("claude-sonnet-4-5")}
		h, err := startInProcessOpts(t, fake, PermissionDeny, StartOptions{Model: "gpt-5"})
		if err != nil {
			t.Fatalf("handshake: %v", err)
		}
		if calls := recordedSetConfigCalls(fake); len(calls) != 0 {
			t.Errorf("session/set_config_option calls = %d, want 0", len(calls))
		}
		if !strings.Contains(h.ModelNotice(), "does not offer model gpt-5") {
			t.Errorf("ModelNotice = %q, want it to name the missing model", h.ModelNotice())
		}
	})
	t.Run("a non-model option never matches", func(t *testing.T) {
		fake := newFakeAgent()
		// A select whose id is not "model" and whose category is not model:
		// a value that looks like a model name must not be selected.
		flat := acp.SessionConfigSelectOptionsUngrouped{
			acp.SessionConfigSelectOption{Name: "gpt-5", Value: acp.SessionConfigValueId("gpt-5")},
		}
		other := acp.NewSessionConfigOptionSelect(acp.SessionConfigValueId("gpt-5"), acp.SessionConfigSelectOptions{Ungrouped: &flat})
		other.Select.Id = "thinking"
		fake.sessionConfigOptions = []acp.SessionConfigOption{other}
		h, err := startInProcessOpts(t, fake, PermissionDeny, StartOptions{Model: "gpt-5"})
		if err != nil {
			t.Fatalf("handshake: %v", err)
		}
		if calls := recordedSetConfigCalls(fake); len(calls) != 0 {
			t.Errorf("session/set_config_option calls = %d, want 0", len(calls))
		}
		if h.ModelNotice() == "" {
			t.Error("ModelNotice empty; a non-model option must not count as a match")
		}
	})
}

// TestModelOptionSetRefusedNotices: the harness offers the model but refuses
// the switch — again not a turn failure, and the notice says so.
func TestModelOptionSetRefusedNotices(t *testing.T) {
	fake := newFakeAgent()
	fake.sessionConfigOptions = []acp.SessionConfigOption{modelOption("claude-sonnet-4-5")}
	fake.setConfigErr = errors.New("harness says no")
	h, err := startInProcessOpts(t, fake, PermissionDeny, StartOptions{Model: "claude-sonnet-4-5"})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if !strings.Contains(h.ModelNotice(), "claude-sonnet-4-5") {
		t.Errorf("ModelNotice = %q, want it to name the refused model", h.ModelNotice())
	}
}

// TestEmptyModelAppliesNothing: no model pinned — no set_config_option, no
// notice (the honest harness default).
func TestEmptyModelAppliesNothing(t *testing.T) {
	fake := newFakeAgent()
	fake.sessionConfigOptions = []acp.SessionConfigOption{modelOption("claude-sonnet-4-5")}
	h, err := startInProcessOpts(t, fake, PermissionDeny, StartOptions{})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if calls := recordedSetConfigCalls(fake); len(calls) != 0 {
		t.Errorf("session/set_config_option calls = %d, want 0", len(calls))
	}
	if h.ModelNotice() != "" {
		t.Errorf("ModelNotice = %q, want empty", h.ModelNotice())
	}
}

// TestModelOptionOnResumedSession: the model is applied on the session/load
// path too, from the load answer's config options.
func TestModelOptionOnResumedSession(t *testing.T) {
	fake := newFakeAgent()
	fake.sessionConfigOptions = []acp.SessionConfigOption{modelOption("claude-opus-4-1")}
	h, err := startInProcessOpts(t, fake, PermissionDeny, StartOptions{
		LoadSessionID: fakeSessionID,
		Model:         "claude-opus-4-1",
	})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if fake.lastLoad != fakeSessionID {
		t.Fatalf("session/load not attempted: lastLoad = %q", fake.lastLoad)
	}
	calls := recordedSetConfigCalls(fake)
	if len(calls) != 1 {
		t.Fatalf("session/set_config_option calls = %d, want 1", len(calls))
	}
	if h.ModelNotice() != "" {
		t.Errorf("ModelNotice = %q, want empty", h.ModelNotice())
	}
}

// TestModelOptionByCategoryAlone: an option with category "model" but an
// unusual id still counts as the model selector.
func TestModelOptionByCategoryAlone(t *testing.T) {
	fake := newFakeAgent()
	flat := acp.SessionConfigSelectOptionsUngrouped{
		acp.SessionConfigSelectOption{Name: "Sonnet", Value: acp.SessionConfigValueId("claude-sonnet-4-5")},
	}
	opt := acp.NewSessionConfigOptionSelect(acp.SessionConfigValueId("claude-sonnet-4-5"), acp.SessionConfigSelectOptions{Ungrouped: &flat})
	opt.Select.Id = "llm" // not literally "model"
	cat := acp.SessionConfigOptionCategoryModel
	opt.Select.Category = &cat
	fake.sessionConfigOptions = []acp.SessionConfigOption{opt}
	// Match by NAME this time: the profile pinned the label, not the value id.
	h, err := startInProcessOpts(t, fake, PermissionDeny, StartOptions{Model: "sonnet"})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	calls := recordedSetConfigCalls(fake)
	if len(calls) != 1 || calls[0].ValueId == nil || calls[0].ValueId.Value != "claude-sonnet-4-5" {
		t.Fatalf("set calls = %+v, want one selection of claude-sonnet-4-5", calls)
	}
	if h.ModelNotice() != "" {
		t.Errorf("ModelNotice = %q, want empty", h.ModelNotice())
	}
}

// TestWithModelContextCarrier: the factory's input — the worker binds the
// profile's model to the launch context, the factory reads it back.
func TestWithModelContextCarrier(t *testing.T) {
	ctx := context.Background()
	if got := modelFromContext(ctx); got != "" {
		t.Errorf("empty context carries model %q, want none", got)
	}
	if same := WithModel(ctx, ""); same != ctx {
		t.Error("WithModel(\"\") must not wrap the context")
	}
	if got := modelFromContext(WithModel(ctx, "claude-opus-4-1")); got != "claude-opus-4-1" {
		t.Errorf("modelFromContext = %q, want claude-opus-4-1", got)
	}
}

// TestModelOptionFamilyNameMatchesOneOption: a profile that names a family
// ("opus") selects the one harness value containing it; a family that two
// values contain is ambiguous and runs the default with a notice.
func TestModelOptionFamilyNameMatchesOneOption(t *testing.T) {
	fake := newFakeAgent()
	fake.sessionConfigOptions = []acp.SessionConfigOption{modelOption("default", "claude-sonnet-5-5", "claude-opus-5-5")}
	h, err := startInProcessOpts(t, fake, PermissionDeny, StartOptions{Model: "Opus"})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	calls := recordedSetConfigCalls(fake)
	if len(calls) != 1 || calls[0].ValueId == nil || calls[0].ValueId.Value != "claude-opus-5-5" {
		t.Fatalf("set calls = %+v, want one selecting claude-opus-5-5", calls)
	}
	if h.ModelNotice() != "" {
		t.Errorf("ModelNotice = %q, want empty", h.ModelNotice())
	}

	ambiguous := newFakeAgent()
	ambiguous.sessionConfigOptions = []acp.SessionConfigOption{modelOption("claude-opus-4-1", "claude-opus-5-5")}
	h2, err := startInProcessOpts(t, ambiguous, PermissionDeny, StartOptions{Model: "opus"})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if n := len(recordedSetConfigCalls(ambiguous)); n != 0 {
		t.Errorf("ambiguous family sent %d set calls, want 0", n)
	}
	if !strings.Contains(h2.ModelNotice(), "opus") {
		t.Errorf("ModelNotice = %q, want a notice naming the model", h2.ModelNotice())
	}
}
