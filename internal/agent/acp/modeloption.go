package acp

import (
	"context"
	"fmt"
	"strings"

	"github.com/coder/acp-go-sdk"
)

// WithModel binds the profile's pinned model to a launch context: the way the
// turn loop hands the model it read out of agent_profiles to the session
// factory without widening domain.SessionRequest (internal/domain is outside
// this milestone's boundaries, and like the launch plan the model is
// worker-side plumbing, not protocol contract). An empty model is the honest
// "harness default": nothing is bound and the handshake applies nothing.
type modelKey struct{}

func WithModel(ctx context.Context, model string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if model == "" {
		return ctx
	}
	return context.WithValue(ctx, modelKey{}, model)
}

// modelFromContext reports the bound model, if any.
func modelFromContext(ctx context.Context) string {
	m, _ := ctx.Value(modelKey{}).(string)
	return m
}

// findModelOption locates the harness's model selector among the session's
// config options and the offered value matching the profile's model. An
// option qualifies when its category is "model" or its id is literally
// "model"; a value matches when its value id or its name equals the model
// case-insensitively. The first match wins; a miss is honest, never an error
// (the caller reports the harness default instead).
func findModelOption(options []acp.SessionConfigOption, model string) (acp.SessionConfigId, acp.SessionConfigValueId, bool) {
	for _, opt := range options {
		sel := opt.Select
		if sel == nil || !isModelOption(sel) {
			continue
		}
		for _, v := range selectOptionValues(sel.Options) {
			if strings.EqualFold(string(v.Value), model) || strings.EqualFold(v.Name, model) {
				return sel.Id, v.Value, true
			}
		}
	}
	// No exact match: a profile may name a family ("opus", "sonnet") where the
	// harness lists full ids, or the reverse. Accept exactly one option whose
	// value or name contains the other, ignoring case; two or more is
	// ambiguous and runs the default with a notice.
	want := strings.ToLower(model)
	var (
		hitID    acp.SessionConfigId
		hitValue acp.SessionConfigValueId
		hits     int
	)
	for _, opt := range options {
		sel := opt.Select
		if sel == nil || !isModelOption(sel) {
			continue
		}
		for _, v := range selectOptionValues(sel.Options) {
			value, name := strings.ToLower(string(v.Value)), strings.ToLower(v.Name)
			if value == "" {
				continue
			}
			if strings.Contains(value, want) || strings.Contains(name, want) || strings.Contains(want, value) {
				hitID, hitValue = sel.Id, v.Value
				hits++
			}
		}
	}
	if hits == 1 {
		return hitID, hitValue, true
	}
	return "", "", false
}

func isModelOption(sel *acp.SessionConfigOptionSelect) bool {
	if sel.Category != nil && *sel.Category == acp.SessionConfigOptionCategoryModel {
		return true
	}
	return string(sel.Id) == "model"
}

// selectOptionValues flattens the option list (ungrouped or grouped) into one
// slice of selectable values.
func selectOptionValues(opts acp.SessionConfigSelectOptions) []acp.SessionConfigSelectOption {
	var out []acp.SessionConfigSelectOption
	if opts.Ungrouped != nil {
		out = append(out, *opts.Ungrouped...)
	}
	if opts.Grouped != nil {
		for _, g := range *opts.Grouped {
			out = append(out, g.Options...)
		}
	}
	return out
}

// applyModelOption pins the session's model after the session exists: when the
// harness offered the profile's model it is selected via
// session/set_config_option; when it offered none or no match, the turn does
// NOT fail — the handle records why in modelNotice so the worker can journal
// it as a conversation notice ("this agent does not offer model x; it runs
// its default"). A refusal from the harness is journalled the same honest
// way.
func (h *handle) applyModelOption(ctx context.Context, configOptions []acp.SessionConfigOption, model string) {
	id, value, ok := findModelOption(configOptions, model)
	if !ok {
		h.modelNotice = fmt.Sprintf("this agent does not offer model %s; it runs its default", model)
		if h.logger != nil {
			h.logger.Warn("acp: the harness offers no matching model option; running its default",
				"model", model, "session_id", h.sessionID)
		}
		return
	}
	if _, err := h.conn.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{
		ValueId: &acp.SetSessionConfigOptionValueId{
			SessionId: acp.SessionId(h.sessionID),
			ConfigId:  id,
			Value:     value,
		},
	}); err != nil {
		h.modelNotice = fmt.Sprintf("this agent refused to switch to model %s; it runs its default", model)
		if h.logger != nil {
			h.logger.Warn("acp: session/set_config_option failed for the profile's model; running the harness default",
				"model", model, "session_id", h.sessionID, "err", err)
		}
		return
	}
	if h.logger != nil {
		h.logger.Info("acp: session model selected",
			"model", model, "config_id", string(id), "value", string(value), "session_id", h.sessionID)
	}
}

// ModelNotice reports why the profile's model could not be applied to this
// session: "" when the model was selected (or never asked for), otherwise the
// sentence the worker journals as a conversation notice. The worker reaches
// it by type assertion — domain.AgentSession stays unchanged (internal/domain
// is outside this milestone's boundaries).
func (h *handle) ModelNotice() string { return h.modelNotice }
