package domain

import (
	"regexp"
	"strings"
)

// OrchestratorAnswers is a repository's ADR-0095 § 6 answer level: how far the
// project's orchestrator may answer permission prompts raised by sessions in
// that repository.
type OrchestratorAnswers string

const (
	// OrchestratorAnswersOff: never; prompts stay with people. The default.
	OrchestratorAnswersOff OrchestratorAnswers = "off"
	// OrchestratorAnswersRoutine: only prompts ClassifyPrompt calls routine.
	OrchestratorAnswersRoutine OrchestratorAnswers = "routine"
	// OrchestratorAnswersAll: any prompt in the repository.
	OrchestratorAnswersAll OrchestratorAnswers = "all"
)

// ParseOrchestratorAnswers accepts exactly the three stored words.
func ParseOrchestratorAnswers(s string) (OrchestratorAnswers, bool) {
	switch OrchestratorAnswers(s) {
	case OrchestratorAnswersOff, OrchestratorAnswersRoutine, OrchestratorAnswersAll:
		return OrchestratorAnswers(s), true
	}
	return "", false
}

// PromptClass is what ClassifyPrompt decided about one permission prompt.
type PromptClass struct {
	Routine bool
	// Reason names why a prompt is not routine (empty when it is).
	Reason string
}

// Tool kinds the ACP agents report that act only inside the session's
// sandbox without running anything: reading, searching, editing its own files.
var routinePromptKinds = map[string]bool{
	"read": true, "search": true, "edit": true, "think": true, "move": true,
}

// Commands whose every segment starts with one of these words is routine:
// builds, tests, linters, formatters, read-only inspection and local git.
var routineCommandHeads = []string{
	"go test", "go build", "go vet", "go run", "go mod download", "go mod tidy", "go version", "gofmt",
	"pnpm test", "pnpm build", "pnpm lint", "pnpm install", "pnpm exec", "pnpm run", "pnpm --dir", "pnpm --version",
	"npm test", "npm run", "npm ci", "node --version", "yarn test",
	"cargo test", "cargo build", "cargo check", "cargo fmt", "cargo clippy",
	"make", "pytest", "python -m pytest", "uv run", "mise exec", "mise ls",
	"git status", "git diff", "git log", "git show", "git add", "git commit", "git checkout -b",
	"git switch -c", "git branch", "git rev-parse", "git restore", "git stash list",
	"ls", "cat", "head", "tail", "grep", "rg", "find", "wc", "sed -n", "echo", "pwd", "which",
	"mkdir", "touch", "tee", "cp", "mv", "sort", "uniq", "diff", "true", "test", "[",
}

// Anything matching these is never routine, wherever it appears in the
// command: remote git, GitHub, network clients, secrets, privilege.
var neverRoutine = regexp.MustCompile(
	`(?i)\bgit\s+(push|remote|fetch|pull|clone|config)\b|\bgh\b|\bcurl\b|\bwget\b|\bssh\b|\bscp\b|` +
		`\bnc\b|\bsudo\b|\bsecret|\btoken\b|\bGH_TOKEN\b|\bpasswd\b|\.env\b|\bprintenv\b|(^|[\s;&|])env(\s|$)|` +
		`/proc/|\brm\s+-[a-z]*r|\bchmod\b|\bchown\b|\bdocker\b|\bkubectl\b|\beval\b|\bbase64\s+-d`)

// Separators between command segments; every segment must be routine.
var segmentSplit = regexp.MustCompile(`\s*(?:&&|\|\||;|\||\n)\s*`)

// ClassifyPrompt decides whether a permission prompt is routine for the
// `routine` answer level (ADR-0095 § 6). It fails closed: a kind it does not
// know, an empty command, or any segment it cannot place is not routine.
// kind is the ACP tool kind of the prompt; title is its title, which for
// `execute` prompts is the command line.
func ClassifyPrompt(kind, title string) PromptClass {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind != "execute" {
		if routinePromptKinds[kind] {
			return PromptClass{Routine: true}
		}
		return PromptClass{Reason: "tool kind " + quoteOrNone(kind) + " is not routine"}
	}
	cmd := strings.TrimSpace(title)
	// Some adapter versions title a shell prompt as the command in one pair of
	// backticks; unwrap that pair (only when no other backtick is inside) and
	// classify the command itself. Substitution inside it is refused below.
	if len(cmd) >= 2 && strings.HasPrefix(cmd, "`") && strings.HasSuffix(cmd, "`") &&
		!strings.Contains(cmd[1:len(cmd)-1], "`") {
		cmd = strings.TrimSpace(cmd[1 : len(cmd)-1])
	}
	if cmd == "" {
		return PromptClass{Reason: "an execute prompt without a command is not routine"}
	}
	// A title cut short ("…") hides the rest of the command: unclassifiable.
	if strings.HasSuffix(cmd, "…") {
		return PromptClass{Reason: "the command is truncated, so it cannot be checked"}
	}
	// Command and process substitution run a second command the head check
	// never sees (`echo $(rm file)`): not classifiable, so not routine.
	for _, sub := range []string{"$(", "<(", ">(", "`"} {
		if strings.Contains(cmd, sub) {
			return PromptClass{Reason: "the command uses " + sub + " substitution, which cannot be checked"}
		}
	}
	if m := neverRoutine.FindString(cmd); m != "" {
		return PromptClass{Reason: "the command uses " + strings.TrimSpace(m) + ", which is never routine"}
	}
	for _, seg := range segmentSplit.Split(cmd, -1) {
		seg = strings.TrimSpace(seg)
		// Strip leading VAR=value assignments ("B=x git checkout -b $B").
		for {
			f := strings.Fields(seg)
			if len(f) == 0 || !strings.Contains(f[0], "=") || strings.HasPrefix(f[0], "=") {
				break
			}
			seg = strings.TrimSpace(strings.TrimPrefix(seg, f[0]))
		}
		if seg == "" {
			continue
		}
		if !hasRoutineHead(seg) {
			head := strings.Fields(seg)[0]
			return PromptClass{Reason: "the command runs " + head + ", which is not on the routine list"}
		}
	}
	return PromptClass{Routine: true}
}

func hasRoutineHead(seg string) bool {
	for _, h := range routineCommandHeads {
		if seg == h || strings.HasPrefix(seg, h+" ") || strings.HasPrefix(seg, h+"\t") {
			return true
		}
	}
	return false
}

func quoteOrNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return `"` + s + `"`
}

// MayOrchestratorAnswer decides one prompt under a repository's level.
func MayOrchestratorAnswer(level OrchestratorAnswers, kind, title string) (bool, string) {
	switch level {
	case OrchestratorAnswersAll:
		return true, ""
	case OrchestratorAnswersRoutine:
		c := ClassifyPrompt(kind, title)
		if c.Routine {
			return true, ""
		}
		return false, "this repository lets the orchestrator answer routine prompts only: " + c.Reason
	default:
		return false, "this repository does not let the orchestrator answer prompts (answer level off)"
	}
}
