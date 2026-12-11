package orchestrator

import (
	"regexp"
	"strings"
	"testing"
)

// commands mirrors the usage text in cmd/communication/sessions.go. If a
// command is added or renamed there, this list and brief.md both change.
var commands = []string{"project", "list", "read", "send", "start", "wait", "prompts", "answer"}

func TestBriefNamesEverySessionsCommand(t *testing.T) {
	got := Brief("communication", "dana-7f")
	for _, cmd := range commands {
		if want := "communication sessions " + cmd; !strings.Contains(got, want) {
			t.Errorf("brief does not mention %q", want)
		}
	}
}

func TestBriefSubstitutesBothPlaceholders(t *testing.T) {
	got := Brief("northwind-42", "dana-7f")
	for _, want := range []string{"northwind-42", "dana-7f"} {
		if !strings.Contains(got, want) {
			t.Errorf("brief does not contain %q", want)
		}
	}
	for _, leftover := range []string{"{{", "}}"} {
		if strings.Contains(got, leftover) {
			t.Errorf("brief left %q unsubstituted", leftover)
		}
	}
}

func TestBriefIsShort(t *testing.T) {
	lines := strings.Count(briefTmpl, "\n")
	if lines >= 60 {
		t.Errorf("brief is %d lines, must stay under 60", lines)
	}
}

// A project name must not be able to inject a placeholder of its own.
func TestBriefProjectCannotInjectOwner(t *testing.T) {
	got := Brief("{{owner}}", "dana-7f")
	if n := strings.Count(got, "dana-7f"); n != 1 {
		t.Errorf("owner appears %d times, want exactly the one substitution of {{owner}}", n)
	}
	if open := regexp.MustCompile(`\{\{`); open.MatchString(got) {
		t.Error("brief contains an opening brace pair after substitution")
	}
	if !strings.Contains(got, "project orchestrator for owner,") {
		t.Errorf("project name was not stripped to %q", "owner")
	}
}

func TestBriefSanitizesInputsWithoutPlaceholders(t *testing.T) {
	got := Brief("  {{proj}} }}, {{ }}  ", "dana-7f")
	if strings.Contains(got, "{{") || strings.Contains(got, "}}") {
		t.Errorf("brief contains braces left over from the project name:\n%s", got)
	}
}
