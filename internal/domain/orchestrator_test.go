package domain

import "testing"

// TestClassifyPrompt pins ADR-0095 § 6's routine rule: in-sandbox reads, edits,
// builds and tests are routine; remote git, GitHub, network, secrets,
// privilege, truncated or unknown commands are not (fail closed).
func TestClassifyPrompt(t *testing.T) {
	for _, tc := range []struct {
		kind, title string
		routine     bool
	}{
		{"read", "Read internal/api/projects.go", true},
		{"edit", "Write ui/src/App.tsx", true},
		{"search", "rg TODO", true},
		{"execute", "go test ./...", true},
		{"execute", "go test ./... 2>&1 | tee $TMPDIR/gotest.txt | tail -n 15", true},
		{"execute", "pnpm --dir ui install --frozen-lockfile 2>&1 | tail -n 5 && pnpm --dir ui test 2>&1 | tail -n 15", true},
		{"execute", "B=dogfood/x-1; git checkout -b $B && mkdir -p docs/d && git add docs && git commit -m 'x'", true},
		{"execute", "git status --short", true},
		// Never routine.
		{"execute", "git push -u origin HEAD", false},
		{"execute", "`go test ./...`", true},
		{"execute", "`git push --dry-run origin HEAD`", false},
		{"execute", "`go test ./...` `rm -rf /`", false},
		{"execute", "``", false},
		{"execute", "`echo $(rm file)`", false},
		{"execute", "echo $(rm file)", false},
		{"execute", "`diff <(rm file) other`", false},
		{"execute", "diff a >(rm file)", false},
		{"execute", "`git status\nrm file`", false},
		{"execute", "`rm file`", false},
		{"execute", "gh pr create --draft --title x", false},
		{"execute", "go test ./... && git push", false},
		{"execute", "curl https://example.com", false},
		{"execute", "cat ~/.config/token", false},
		{"execute", "echo $GH_TOKEN", false},
		{"execute", "printenv", false},
		{"execute", "env | sort", false},
		{"execute", "sudo make install", false},
		{"execute", "rm -rf /workspaces", false},
		{"execute", "npx some-package", false},
		{"execute", "python3 script.py", false},
		{"execute", "", false},
		{"execute", "go test ./... then …", false},
		{"fetch", "https://example.com", false},
		{"delete", "Delete docs/x.md", false},
		{"", "anything", false},
		{"other", "anything", false},
	} {
		got := ClassifyPrompt(tc.kind, tc.title)
		if got.Routine != tc.routine {
			t.Errorf("ClassifyPrompt(%q, %q) routine = %v (%s), want %v", tc.kind, tc.title, got.Routine, got.Reason, tc.routine)
		}
		if !got.Routine && got.Reason == "" {
			t.Errorf("ClassifyPrompt(%q, %q): not routine but no reason", tc.kind, tc.title)
		}
	}
}

func TestMayOrchestratorAnswer(t *testing.T) {
	if ok, why := MayOrchestratorAnswer(OrchestratorAnswersOff, "read", "x"); ok || why == "" {
		t.Errorf("off: got %v %q, want refused with a reason", ok, why)
	}
	if ok, _ := MayOrchestratorAnswer(OrchestratorAnswersRoutine, "execute", "go test ./..."); !ok {
		t.Error("routine: go test refused")
	}
	if ok, why := MayOrchestratorAnswer(OrchestratorAnswersRoutine, "execute", "git push"); ok || why == "" {
		t.Errorf("routine: git push got %v %q, want refused with a reason", ok, why)
	}
	if ok, _ := MayOrchestratorAnswer(OrchestratorAnswersAll, "execute", "git push"); !ok {
		t.Error("all: git push refused")
	}
	if ok, _ := MayOrchestratorAnswer(OrchestratorAnswers("bogus"), "read", "x"); ok {
		t.Error("an unknown level answered; want refusal")
	}
	for _, w := range []string{"off", "routine", "all"} {
		if _, ok := ParseOrchestratorAnswers(w); !ok {
			t.Errorf("ParseOrchestratorAnswers(%q) refused", w)
		}
	}
	if _, ok := ParseOrchestratorAnswers("some"); ok {
		t.Error("ParseOrchestratorAnswers(some) accepted")
	}
}
