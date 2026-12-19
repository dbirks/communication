package worker

// Offline unit proof for the dropped-envelope rescue (selectOutputDocument's
// rescue arm, noticeKindOutputsWrapped) and the envelope instruction
// (envelopeInstructionSection). The incident: since the lab moved to
// qwen4-35b-a3b (m4-core-a-1, m4.out), EVERY /plan attempt of EVERY run died
// invalid_output "at /: missing property 'plan'" — the model answered the
// plan object's INNER shape (goal/summary/findings/steps at the top level, no
// "plan" envelope key). Reproduced live with pi --model
// collective/qwen4-35b-a3b on the exact decorated seed prompt: 2 of 3 replies
// dropped the envelope, 1 carried it. The rescue re-wraps the inner shape
// under the schema's single required top-level property and hands the WRAPPED
// document through the SAME boundary judge — validation is untouched: a
// wrapped-but-invalid inner object is refused exactly as before, with the
// original rejection as evidence. Every accepted shape below is pinned, plus
// the refusal that must never soften.
//
// usage: go test ./internal/worker/ -run TestEnvelopeRescue -v

import (
	"encoding/json"
	"strings"
	"testing"
)

// seedPlanOutputsJSON is the m4 seed's /plan outputs schema verbatim
// (docs/compatibility/probes/m4/pipeline.yaml, plan node), decoded the way the
// claim carries it (numbers as float64).
const seedPlanOutputsJSON = `{
  "type": "object",
  "required": ["plan"],
  "properties": {
    "plan": {
      "type": "object",
      "required": ["goal", "summary", "findings", "steps"],
      "properties": {
        "goal": {"type": "string", "minLength": 1},
        "summary": {"type": "string", "minLength": 1, "maxLength": 600},
        "findings": {"type": "array", "items": {"type": "string"}},
        "steps": {
          "type": "array",
          "minItems": 1,
          "items": {
            "type": "object",
            "required": ["action"],
            "properties": {
              "id": {"type": "integer"},
              "file": {"type": "string"},
              "action": {"type": "string", "minLength": 1}
            }
          }
        }
      }
    }
  }
}`

func seedPlanOutputs(t *testing.T) any {
	t.Helper()
	var s any
	if err := json.Unmarshal([]byte(seedPlanOutputsJSON), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// qwen4PlanReply is the /plan reply observed live on qwen4-35b-a3b (pi
// reproduction of the exact decorated seed prompt, run 1 of 3): the plan
// object's inner shape at the top level, NO "plan" envelope key — the shape
// that made every lab attempt die "missing property 'plan'".
const qwen4PlanReply = `{"goal": "Add a docstring to add() in hello.py and fix the wrong add(1,2) expectation in tests/test_hello.py so the tests pass.", "summary": "- Add a docstring to add() in hello.py.\n- In tests/test_hello.py, change the wrong expected value so add(1, 2) is expected to be 3 instead of 99.\n- Run the test suite to confirm the tests pass.", "findings": ["The target files live in the task's repository.", "The stated defect is a test expecting add(1, 2) == 99 when the correct result is 3.", "add() in hello.py currently lacks a docstring."], "steps": [{"id": 1, "file": "hello.py", "action": "Add a docstring to the add() function describing that it returns the sum of two numbers."}, {"id": 2, "file": "tests/test_hello.py", "action": "Correct the assertion for add(1, 2) from the wrong expectation 99 to 3."}, {"id": 3, "action": "Run the test suite (e.g. pytest tests/) and confirm all tests pass."}]}`

func TestEnvelopeRescueKey(t *testing.T) {
	if k := envelopeRescueKey(seedPlanOutputs(t)); k != "plan" {
		t.Fatalf("envelopeRescueKey(seed /plan schema) = %q, want \"plan\"", k)
	}
	cases := []struct {
		name   string
		schema any
	}{
		{"nil schema", nil},
		{"non-object schema", `["a"]`},
		{"no required", `{"type":"object","properties":{"plan":{"type":"object"}}}`},
		{"two required", `{"type":"object","required":["a","b"],"properties":{"a":{"type":"object"},"b":{"type":"object"}}}`},
		{"required but not a declared property", `{"type":"object","required":["plan"],"properties":{"other":{"type":"object"}}}`},
		{"required scalar property", `{"type":"object","required":["answer"],"properties":{"answer":{"type":"string"}}}`},
		{"required without a type", `{"type":"object","required":["plan"],"properties":{"plan":{"minLength":1}}}`},
	}
	for _, c := range cases {
		var schema any
		if c.name != "nil schema" {
			if err := json.Unmarshal([]byte(c.schema.(string)), &schema); err != nil {
				t.Fatal(err)
			}
		}
		if k := envelopeRescueKey(schema); k != "" {
			t.Errorf("%s: envelopeRescueKey = %q, want \"\" (the rescue arm stays narrow)", c.name, k)
		}
	}
}

// TestEnvelopeRescueWrapsTheObservedReply is the incident itself: the live
// qwen4 /plan reply against the seed schema. Nothing validates alone (the
// top-level object IS missing property 'plan'), the rescue wraps it under the
// schema's single required top-level property, the wrapped document passes the
// SAME boundary judge, and the selection owes the honest outputs_wrapped note.
func TestEnvelopeRescueWrapsTheObservedReply(t *testing.T) {
	schema := seedPlanOutputs(t)
	judge, _ := judgeFor(t, schema)
	ex := selectOutputDocument(qwen4PlanReply, judge, schema)
	obj := decodeSelected(t, ex)
	plan, ok := obj["plan"].(map[string]any)
	if !ok {
		t.Fatalf("selection = %v, want the reply re-wrapped under \"plan\"", obj)
	}
	for _, key := range []string{"goal", "summary", "findings", "steps"} {
		if _, has := plan[key]; !has {
			t.Fatalf("wrapped plan %v lacks %q — the inner object must ride through whole", plan, key)
		}
	}
	if ex.rejection != nil {
		t.Fatalf("a wrapped answer that validates must not carry a rejection: %v", ex.rejection)
	}
	if ex.noteKind != noticeKindOutputsWrapped || !strings.Contains(ex.note, "re-wrapped") {
		t.Fatalf("noteKind=%q note=%q, want the outputs_wrapped evidence row", ex.noteKind, ex.note)
	}
}

// TestEnvelopeRescueAcceptsFencedAndProseShapes pins the OTHER reply shapes a
// correct model produces around the same inner object: a prose narration with
// a final fenced json block, and prose after the object. The fenced/spans
// extraction feeds the same rescue; the schema verdict still decides.
func TestEnvelopeRescueAcceptsFencedAndProseShapes(t *testing.T) {
	schema := seedPlanOutputs(t)
	judge, _ := judgeFor(t, schema)
	shapes := []string{
		"Here is the plan:\n```json\n" + qwen4PlanReply + "\n```\n",
		qwen4PlanReply + "\nI will follow this plan exactly.",
		"```json\n" + qwen4PlanReply + "\n```",
	}
	for i, reply := range shapes {
		ex := selectOutputDocument(reply, judge, schema)
		obj := decodeSelected(t, ex)
		if _, ok := obj["plan"].(map[string]any); !ok {
			t.Fatalf("shape %d: selection = %v, want the fenced/prose inner object re-wrapped under \"plan\"", i, obj)
		}
		if ex.rejection != nil || ex.noteKind != noticeKindOutputsWrapped {
			t.Fatalf("shape %d: rejection=%v noteKind=%q, want a wrapped acceptance with the honest note", i, ex.rejection, ex.noteKind)
		}
	}
}

// TestEnvelopeRescueRefusesInvalidInnerObject: the rescue never loosens the
// schema. The inner object missing its required "steps" still fails the
// wrapped document's validation — the selection carries today's refused pick
// WITH the original schema errors, no note, and attachOutputs hands that pick
// to the boundary unchanged.
func TestEnvelopeRescueRefusesInvalidInnerObject(t *testing.T) {
	schema := seedPlanOutputs(t)
	judge, _ := judgeFor(t, schema)
	innerNoSteps := `{"goal": "Fix the test.", "summary": "Change 99 to 3.", "findings": ["The assertion is wrong."], "other": "not a declared plan field"}`
	ex := selectOutputDocument(innerNoSteps, judge, schema)
	obj := decodeSelected(t, ex)
	if _, has := obj["plan"]; has {
		t.Fatalf("selection = %v, want the UNWRAPPED inner object — the wrap did not validate", obj)
	}
	if _, has := obj["steps"]; has {
		t.Fatalf("inner object %v grew a steps key out of nowhere", obj)
	}
	if ex.rejection == nil {
		t.Fatal("rejection = nil, want the schema errors of the refused pick")
	}
	if !strings.Contains(ex.rejection.Error(), "missing property 'plan'") {
		t.Fatalf("rejection = %q, want the original boundary evidence", ex.rejection.Error())
	}
	if ex.note != "" || ex.noteKind != "" {
		t.Fatalf("note=%q noteKind=%q, want none — a refused rescue is silent evidence, never a success", ex.note, ex.noteKind)
	}

	// Same at the envelope level: the refused pick still travels as the
	// attempt's outputs; the boundary's verdict lands at Complete (the
	// unchanged semantics a wrapped failure must not perturb).
	c := AttemptClaim{
		AttemptID: "a1", RunID: "r1", NodeID: "/plan", NodeInstanceKey: "/plan",
		OutputsSchema: schema,
	}
	built, notes, fail := (&AgentTurn{}).attachOutputs(c, agentTurnSpec{}, AgentProfile{}, innerNoSteps)
	if fail != nil {
		t.Fatalf("attachOutputs refused locally (status=%s class=%s); the schema verdict belongs to the boundary at Complete", fail.Status, fail.ErrorClass)
	}
	if len(notes) != 0 {
		t.Fatalf("notes=%v, want none — nothing was rescued", notes)
	}
	if _, has := built.Outputs.(map[string]any)["plan"]; has {
		t.Fatalf("outputs %v were wrapped despite failing validation", built.Outputs)
	}
}

// TestEnvelopeRescueNoWrapWhenEnvelopePresent: a reply that already carries
// the valid envelope is taken whole — the rescue never double-wraps and never
// adds a note to an answer that spoke whole.
func TestEnvelopeRescueNoWrapWhenEnvelopePresent(t *testing.T) {
	schema := seedPlanOutputs(t)
	judge, _ := judgeFor(t, schema)
	reply := `{"plan": {"goal": "Fix the test.", "summary": "Change 99 to 3.", "findings": ["The assertion is wrong."], "steps": [{"action": "Change the assertion."}]}}`
	ex := selectOutputDocument(reply, judge, schema)
	obj := decodeSelected(t, ex)
	plan, ok := obj["plan"].(map[string]any)
	if !ok || len(obj) != 1 {
		t.Fatalf("selection = %v, want the valid envelope taken whole", obj)
	}
	if plan["goal"] != "Fix the test." {
		t.Fatalf("plan = %v, want the reply's own plan", plan)
	}
	if ex.note != "" || ex.rejection != nil {
		t.Fatalf("note=%q rejection=%v, want neither", ex.note, ex.rejection)
	}
}

// TestEnvelopeRescueNoWrapWhenDocCarriesDeclaredKey: the model answered WITH
// the envelope key but the wrong value ("plan" as a string — the very shape
// the seed prompt forbids): the document carries a declared top-level key, so
// it is a (broken) envelope, not a dropped one. No rescue; today's refusal.
func TestEnvelopeRescueNoWrapWhenDocCarriesDeclaredKey(t *testing.T) {
	schema := seedPlanOutputs(t)
	judge, _ := judgeFor(t, schema)
	reply := `{"plan": "Add a docstring and fix the test."}`
	ex := selectOutputDocument(reply, judge, schema)
	obj := decodeSelected(t, ex)
	if _, has := obj["plan"]; !has {
		t.Fatalf("selection = %v, want today's pick (the reply's own object)", obj)
	}
	if s, _ := obj["plan"].(string); s != "Add a docstring and fix the test." {
		t.Fatalf("plan = %v, want the model's string — the rescue must not re-wrap or rewrite it", obj["plan"])
	}
	if ex.rejection == nil || !strings.Contains(ex.rejection.Error(), "plan") {
		t.Fatalf("rejection = %v, want the boundary's type refusal on plan", ex.rejection)
	}
	if ex.note != "" {
		t.Fatalf("note=%q, want empty", ex.note)
	}
}

// TestEnvelopeRescueAbsentForMultiRequiredSchemas: a schema with more than one
// required top-level property (the /implement shape) gets no rescue arm — the
// split-answer merge stays the only "nothing validated alone" acceptance, and
// today's refused pick stands with its evidence.
func TestEnvelopeRescueAbsentForMultiRequiredSchemas(t *testing.T) {
	schema := implementSchema()
	if k := envelopeRescueKey(schema); k != "" {
		t.Fatalf("envelopeRescueKey(two required) = %q, want \"\"", k)
	}
	judge, _ := judgeFor(t, schema)
	ex := selectOutputDocument(`{"summary": "Done.", "note": "half an answer"}`, judge, schema)
	if ex.rejection == nil {
		t.Fatal("rejection = nil, want the schema errors carried through")
	}
	if ex.note != "" {
		t.Fatalf("note=%q, want empty — no rescue for multi-required schemas", ex.note)
	}
}

// TestAttachOutputsWrapsDroppedEnvelopeWithNote walks attachOutputs itself on
// the observed reply: the wrapped envelope succeeds, digests like any other,
// and journals EXACTLY the one outputs_wrapped row (never silent).
func TestAttachOutputsWrapsDroppedEnvelopeWithNote(t *testing.T) {
	c := AttemptClaim{
		AttemptID: "a1", RunID: "r1", NodeID: "/plan", NodeInstanceKey: "/plan",
		OutputsSchema: seedPlanOutputs(t),
	}
	built, notes, fail := (&AgentTurn{}).attachOutputs(c, agentTurnSpec{}, AgentProfile{}, qwen4PlanReply)
	if fail != nil {
		t.Fatalf("the observed reply must now succeed wrapped: %+v", *fail)
	}
	obj, ok := built.Outputs.(map[string]any)
	if !ok || obj["plan"] == nil {
		t.Fatalf("outputs = %v, want the wrapped envelope", built.Outputs)
	}
	if built.OutputsDigest == "" || built.OutputsDigest == "sha256:" {
		t.Fatal("wrapped envelope owes a digest like any other")
	}
	if len(notes) != 1 || notes[0].kind != noticeKindOutputsWrapped ||
		!strings.Contains(notes[0].text, "re-wrapped") {
		t.Fatalf("notes = %v, want the one outputs_wrapped evidence row", notes)
	}
}

// TestExtractStructuredOutputStaysSchemaBlind: the schema-blind extractor
// (modelchat and every no-schema caller) keeps today's first-object pick on
// the same reply — the rescue is a SCHEMA-aware arm only.
func TestExtractStructuredOutputStaysSchemaBlind(t *testing.T) {
	val, bad := extractStructuredOutput(qwen4PlanReply)
	if bad != nil {
		t.Fatalf("schema-blind extraction regressed: %s", *bad)
	}
	obj, _ := val.(map[string]any)
	if _, has := obj["plan"]; has {
		t.Fatalf("schema-blind pick = %v, want the reply's own object unwrapped", obj)
	}
	if obj["goal"] == nil {
		t.Fatalf("schema-blind pick = %v, want the inner object whole", obj)
	}
}

// TestAgentTurnPlanPromptStatesTheEnvelope pins the instruction half of the
// fix: the decorated prompt names the reply's ENVELOPE — the required
// top-level key(s) — before the constraint list, because the constraint list's
// "plan: object, required" line alone did not stop qwen4-35b-a3b from
// answering the inner shape. A schema that requires no top-level key gets no
// envelope sentence (it promises no envelope).
func TestAgentTurnPlanPromptStatesTheEnvelope(t *testing.T) {
	c := AttemptClaim{OutputsSchema: seedPlanOutputs(t)}
	p := decorateAgentPrompt("Plan the work.", c)
	for _, want := range []string{
		`Reply format: your ENTIRE reply must be ONE JSON object carrying the required top-level key(s) "plan"`,
		"Every property listed below lives INSIDE that object",
		"Never answer with the value of one of those keys in place of the object",
		"fails invalid_output",
		"plan: object, required", // the constraint list still rides along
	} {
		if !strings.Contains(p, want) {
			t.Errorf("decorated prompt is missing %q. prompt was:\n%s", want, p)
		}
	}
	// The envelope sentence must LEAD the constraints so it survives any
	// decoration-budget cut (decorateAgentPrompt cuts the TAIL).
	if i := strings.Index(p, "Reply format:"); i < 0 || i > strings.Index(p, "Output schema constraints") {
		t.Errorf("envelope sentence must precede the constraint list, prompt was:\n%s", p)
	}

	plain := AttemptClaim{OutputsSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"answer": map[string]any{"type": "string"},
		},
	}}
	p2 := decorateAgentPrompt("Answer.", plain)
	if strings.Contains(p2, "Reply format:") {
		t.Errorf("a schema with no required top-level key must not promise an envelope. prompt was:\n%s", p2)
	}
}

// TestAgentTurnRetryFeedbackNamesTopLevelMissingKey: a retry after
// "at /: missing property 'plan'" must read as an ENVELOPE correction —
// "/ is missing a required value" is the sentence qwen4-35b-a3b saw on
// attempts 2-3 in m4-core-a-1 and answered with the same dropped envelope.
func TestAgentTurnRetryFeedbackNamesTopLevelMissingKey(t *testing.T) {
	c := AttemptClaim{
		OutputsSchema: seedPlanOutputs(t),
		RetryContext: map[string]any{
			"attempt":     int64(1),
			"error_class": "invalid_output",
			"validation_errors": []any{map[string]any{
				"path": "/", "rule": "required", "message": "missing property 'plan'",
			}},
		},
	}
	p := decorateAgentPrompt("Plan the work.", c)
	for _, want := range []string{
		"Your previous reply was rejected",
		"the reply's top-level object is missing a required key (missing property 'plan')",
		"not the value of one of them",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("retry prompt is missing %q. prompt was:\n%s", want, p)
		}
	}
	// A nested missing key keeps the plain sentence.
	c2 := AttemptClaim{
		OutputsSchema: seedPlanOutputs(t),
		RetryContext: map[string]any{
			"attempt":     int64(1),
			"error_class": "invalid_output",
			"validation_errors": []any{map[string]any{
				"path": "/plan/steps", "rule": "required", "message": "missing property 'action'",
			}},
		},
	}
	p2 := decorateAgentPrompt("Plan the work.", c2)
	if !strings.Contains(p2, "/plan/steps is missing a required value (missing property 'action')") {
		t.Errorf("nested required feedback regressed. prompt was:\n%s", p2)
	}
}
