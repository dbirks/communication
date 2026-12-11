// Package orchestrator renders the system brief for a project orchestrator
// (ADR-0095): an ordinary agent session that coordinates the project's other
// sessions through the `communication sessions` CLI instead of writing code
// itself.
package orchestrator

import (
	_ "embed"
	"strings"
)

// briefTmpl is the brief with its two placeholders: {{project}} and {{owner}}.
//
//go:embed brief.md
var briefTmpl string

// Brief returns the orchestrator's system brief for one project and the
// person the orchestrator acts for. Only those two placeholders are
// substituted. Braces are stripped from both inputs, so a project or owner
// name cannot inject a placeholder of its own.
func Brief(project, owner string) string {
	return strings.NewReplacer(
		"{{project}}", sanitizePlaceholderValue(project),
		"{{owner}}", sanitizePlaceholderValue(owner),
	).Replace(briefTmpl)
}

// sanitizePlaceholderValue trims a name and removes every {{ and }} from it,
// repeatedly, so the result can never open or close a placeholder.
func sanitizePlaceholderValue(s string) string {
	trim := strings.NewReplacer("{{", "", "}}", "")
	for {
		next := strings.TrimSpace(trim.Replace(s))
		if next == s {
			return next
		}
		s = next
	}
}
