package api

// ADR-0097 § 2 (V-enable), HTTP surface. The store's real-Postgres semantics —
// the column, the snapshot, the revoke, the audit row — live in
// internal/store/postgres/agent_profiles_visuals_test.go. What lives HERE is
// what only the handler can answer: that the field survives decode/encode with
// its exact JSON name, that a PATCH's absent member is forwarded as nil (the
// absent-means-nothing rule the store relies on), that an explicit one is
// forwarded as a pointer, that a non-boolean is refused without reaching the
// store, and that the refusal for a non-admin does not depend on which field
// the body named.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func visBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body)
	}
	return m
}

// TestAgentProfileVisualsCreateRoundTrip: a create that names the opt-in lands
// enabled in the body AND the view; a create that omits it answers
// `false` explicitly — the field is never absent, so a client can never read
// "we didn't look" as "off" or "on" (the ADR's fail-closed posture, made
// legible on the wire).
func TestAgentProfileVisualsCreateRoundTrip(t *testing.T) {
	store := cnvNewFakeStore()
	s := cnvMount(t, store, nil, profAdminCaller("admin"))

	rec := profSend(t, s, http.MethodPost, profURL, map[string]any{
		"name": "VisOn", "launcher_id": "claude", "visuals_enabled": true,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST = %d, want 201 (%s)", rec.Code, rec.Body)
	}
	m := visBody(t, rec)
	var flag bool
	if err := json.Unmarshal(m["visuals_enabled"], &flag); err != nil {
		t.Fatalf("visuals_enabled member: %s (%s)", m["visuals_enabled"], rec.Body)
	}
	if !flag {
		t.Error("a create that opted in answered visuals_enabled false")
	}
	if len(store.profileCreated) != 1 || !store.profileCreated[0].VisualsEnabled {
		t.Errorf("store create input = %+v, want the opt-in forwarded", store.profileCreated)
	}

	rec = profSend(t, s, http.MethodPost, profURL, map[string]any{
		"name": "VisOff", "launcher_id": "claude",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST = %d, want 201 (%s)", rec.Code, rec.Body)
	}
	m = visBody(t, rec)
	if err := json.Unmarshal(m["visuals_enabled"], &flag); err != nil || flag {
		t.Errorf("default create answered visuals_enabled = %s, want explicit false", m["visuals_enabled"])
	}
}

// TestAgentProfileVisualsPatchForwardsPointerSemantics: the three arms of the
// PATCH body. Absent -> nil (the store must not move the flag); explicit
// false -> pointer to false; explicit null -> nil (the ADR-0068 MODEL rule
// V-enable adopted: null means "no answer", it does NOT mean opt out).
func TestAgentProfileVisualsPatchForwardsPointerSemantics(t *testing.T) {
	store := cnvNewFakeStore()
	// The fake's pre-seeded profile is opted out; flip it opted-in, because the
	// interesting transitions here all start from ON. The route answers PATCH for
	// the UUID id the real store uses (a malformed id is a 404 before the store
	// sees anything — covered by ADR-0030's own tests).
	for i := range store.profiles {
		if store.profiles[i].ID == cnvTProfile {
			store.profiles[i].VisualsEnabled = true
		}
	}
	s := cnvMount(t, store, nil, profAdminCaller("admin"))
	url := profURL + "/" + cnvTProfile

	// Absent: forwarded nil, flag unchanged.
	rec := profSend(t, s, http.MethodPatch, url, map[string]any{"version": 1})
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH {} + version = %d (%s)", rec.Code, rec.Body)
	}
	last := store.profilePatched[len(store.profilePatched)-1]
	if last.visuals != nil {
		t.Errorf("absent member forwarded %v, want nil", last.visuals)
	}
	if flag := visBody(t, rec)["visuals_enabled"]; string(flag) != "true" {
		t.Errorf("an unrelated PATCH moved the flag: %s", flag)
	}

	// Explicit false: forwarded as a live pointer to false, and the view answers
	// the new state.
	rec = profSend(t, s, http.MethodPatch, url, map[string]any{"visuals_enabled": false})
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH false = %d (%s)", rec.Code, rec.Body)
	}
	last = store.profilePatched[len(store.profilePatched)-1]
	if last.visuals == nil || *last.visuals {
		t.Errorf("explicit false forwarded %v, want pointer to false", last.visuals)
	}
	if flag := visBody(t, rec)["visuals_enabled"]; string(flag) != "false" {
		t.Errorf("the opt-out view said %s", flag)
	}

	// Explicit null: nil, like absent — NOT a silent second opt-out.
	rec = profSend(t, s, http.MethodPatch, url, map[string]any{"visuals_enabled": nil})
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH null = %d (%s)", rec.Code, rec.Body)
	}
	last = store.profilePatched[len(store.profilePatched)-1]
	if last.visuals != nil {
		t.Errorf("explicit null forwarded %v, want nil (null means no answer)", *last.visuals)
	}

	// A non-boolean is a 400 decode refusal; the store is not reached, so a
	// typo cannot even produce a version row.
	before := len(store.profilePatched)
	rec = profSend(t, s, http.MethodPatch, url, map[string]any{"visuals_enabled": "yes"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("PATCH \"yes\" = %d, want 400 (%s)", rec.Code, rec.Body)
	}
	if len(store.profilePatched) != before {
		t.Error("a body the decoder refused still reached the store")
	}
}

func TestAgentProfileVisualsRefusalsDoNotDependOnTheField(t *testing.T) {
	store := cnvNewFakeStore()
	s := cnvMount(t, store, nil, cnvCaller(cnvTUserA))
	rec := profSend(t, s, http.MethodPost, profURL, map[string]any{
		"name": "Sneak", "launcher_id": "claude", "visuals_enabled": true,
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("create as a plain member = %d, want 403 (%s)", rec.Code, rec.Body)
	}
	if len(store.profileCreated) != 0 {
		t.Error("the refusal reached the store")
	}

	// And a non-admin cannot even read what they may not write? No — READ is
	// every member's: the flag appears in the list like the pin does.
	s2 := cnvMount(t, store, nil, profAdminCaller("admin"))
	rec = profSend(t, s2, http.MethodPost, profURL, map[string]any{
		"name": "Sneak", "launcher_id": "claude", "visuals_enabled": true,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin create retry = %d (%s)", rec.Code, rec.Body)
	}
	rec = profSend(t, s, http.MethodGet, profURL, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d", rec.Code)
	}
	var page struct {
		Items []AgentProfileView `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	for _, p := range page.Items {
		if p.Name == "Sneak" && !p.VisualsEnabled {
			t.Error("the member's list lost the flag the admin set")
		}
	}
}
