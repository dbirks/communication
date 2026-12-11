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
	"read": true, "search": true, "edit": true, "move": true,
}

// Commands whose every segment starts with one of these words is routine:
// builds, tests, linters, formatters, read-only inspection and local git.
// Nothing here may run an arbitrary second command of the agent's choosing
// (no `go run`, `sed`, `pnpm exec`, `uv run`, `mise exec`: those wrap or
// execute code named on the command line rather than the repository's own
// builds and tests).
var routineCommandHeads = []string{
	"go test", "go build", "go vet", "go mod download", "go mod tidy", "go version", "gofmt",
	"pnpm test", "pnpm build", "pnpm lint", "pnpm install", "pnpm run", "pnpm --version",
	"pnpm exec tsc", "pnpm exec oxlint", "pnpm exec oxfmt", "pnpm exec vitest", "pnpm exec eslint",
	"npm test", "npm run", "npm ci", "node --version", "yarn test",
	"cargo test", "cargo build", "cargo check", "cargo fmt", "cargo clippy",
	"make", "pytest", "python -m pytest", "mise ls",
	"git status", "git diff", "git log", "git show", "git add", "git commit", "git checkout -b",
	"git switch -c", "git branch", "git rev-parse", "git restore", "git stash list",
	"ls", "cat", "head", "tail", "grep", "rg", "find", "wc", "echo", "pwd", "which",
	"mkdir", "touch", "tee", "cp", "mv", "sort", "uniq", "diff", "true", "test", "[",
}

// Anything matching these is never routine, wherever it appears in the
// command: remote git, GitHub, network clients, secrets, privilege.
var neverRoutine = regexp.MustCompile(
	`(?i)\bgit\s+(push|remote|fetch|pull|clone|config)\b|\bgh\b|\bcurl\b|\bwget\b|\bssh\b|\bscp\b|` +
		`\bnc\b|\bsudo\b|\bsecret|\btoken\b|\bGH_TOKEN\b|\bpasswd\b|\.env\b|\bprintenv\b|(^|[\s;&|])env(\s|$)|` +
		`/proc/|\brm\s+-[a-z]*r|\bchmod\b|\bchown\b|\bdocker\b|\bkubectl\b|\beval\b|\bbase64\s+-d`)

// sensitivePath matches paths no routine prompt may touch, whatever its
// kind: agent and tool configuration (a write there can grant the agent a
// blanket permission), git internals and hooks, credentials, the home
// directory, and system trees.
var sensitivePath = regexp.MustCompile(
	`(?i)(^|[\s/'"=:(])\.(claude|codex|pi|gemini|cursor|vscode|git|github|config|ssh|aws|azure|gnupg|kube|docker|npmrc|yarnrc|pypirc|netrc|git-credentials|env)\b|` +
		`(^|[\s'"=:(])~|\$HOME|\$\{HOME|(^|[\s'"=:(])/(etc|root|home|run|var|proc|sys|dev/(?:tcp|udp))\b|` +
		`credential|id_rsa|id_ed25519|\.pem\b|\.key\b|authorized_keys|known_hosts`)

// benignRedirect is the redirection a routine command may carry: merging
// stderr into stdout, or discarding output. Every other `<` or `>` writes or
// reads a file the head check never sees.
var benignRedirect = regexp.MustCompile(`\s*(?:[12]?>&[12]|&>\s*/dev/null|[12]?>\s*/dev/null)`)

// Separators between command segments; every segment must be routine. A
// single `&` (background) separates too.
var segmentSplit = regexp.MustCompile(`\s*(?:&&|\|\||;|\||&|\n|\r)\s*`)

// toolFlags are per-command options that run a command, read a file of
// commands, or write outside the working tree: make's -f/-C/--eval, ripgrep's
// --pre preprocessor, git's --output/--ext-diff/--no-index, pytest's -p
// plugin import, and any -exec/-toolexec style flag (go test -exec).
var toolFlags = map[string]*regexp.Regexp{
	"make":   regexp.MustCompile(`^(-[a-zA-Z]*[fCIE]|--(file|makefile|directory|include-dir|eval)\b)`),
	"rg":     regexp.MustCompile(`^--pre(=|$)`),
	"git":    regexp.MustCompile(`^(--output\b|--ext-diff\b|--no-index\b|-c$|--exec-path\b|--git-dir\b|--work-tree\b)`),
	"pytest": regexp.MustCompile(`^(-p\b|--pyargs\b)`),
	"python": regexp.MustCompile(`^(-p\b)`),
	"sort":   regexp.MustCompile(`^(-o\b|--output\b)`),
}

var execFlag = regexp.MustCompile(`^--?[a-z]*exec`)

// quotedSpan matches one single- or double-quoted span; the shell never
// expands a glob inside one.
var quotedSpan = regexp.MustCompile(`'[^']*'|"[^"]*"`)

// outsideTree reports whether a word (or the value after its `=`) names a
// path outside the working tree: absolute, home-relative, or with a `..`
// component. /dev/null is the one absolute path a routine command may name.
func outsideTree(word string) bool {
	for _, w := range []string{word, word[strings.Index(word, "=")+1:]} {
		if w == "/dev/null" {
			continue
		}
		if strings.HasPrefix(w, "/") || strings.HasPrefix(w, "~") {
			return true
		}
		for _, part := range strings.Split(w, "/") {
			if part == ".." {
				return true
			}
		}
	}
	return false
}

// findActions are `find` primaries that run commands or write files.
var findActions = regexp.MustCompile(`(^|\s)-(exec|execdir|ok|okdir|delete|fprint|fprint0|fprintf|fls)\b`)

// ClassifyPrompt decides whether a permission prompt is routine for the
// `routine` answer level (ADR-0095 § 6). It fails closed: a kind it does not
// know, an empty command, or any segment it cannot place is not routine.
// kind is the ACP tool kind of the prompt; title is its title, which for
// `execute` prompts is the command line and for file kinds names the path.
func ClassifyPrompt(kind, title string) PromptClass {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind != "execute" {
		if !routinePromptKinds[kind] {
			return PromptClass{Reason: "tool kind " + quoteOrNone(kind) + " is not routine"}
		}
		if m := sensitivePath.FindString(title); m != "" {
			return PromptClass{Reason: "the " + kind + " touches " + strings.TrimSpace(m) + ", which is never routine"}
		}
		if strings.TrimSpace(title) == "" {
			return PromptClass{Reason: "a " + kind + " prompt without a path is not routine"}
		}
		return PromptClass{Routine: true}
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
	// Quoting and escapes can hide a word (`g''it push`, `gi\t push`): the
	// shell joins the pieces, so every check also runs on the command with
	// quotes and backslashes removed, and segments are read from that form.
	bare := strings.NewReplacer(`'`, "", `"`, "", `\`, "").Replace(cmd)
	for _, form := range []string{cmd, bare} {
		if m := neverRoutine.FindString(form); m != "" {
			return PromptClass{Reason: "the command uses " + strings.TrimSpace(m) + ", which is never routine"}
		}
		if m := sensitivePath.FindString(form); m != "" {
			return PromptClass{Reason: "the command touches " + strings.TrimSpace(m) + ", which is never routine"}
		}
	}
	// Globs the shell expands (unquoted *, ?, [, {) name files the classifier
	// never sees (`cat .*` reads .env): refused outside quotes, except as the
	// pattern operand of find's -name/-path family.
	unquoted := quotedSpan.ReplaceAllString(cmd, "''")
	uw := strings.Fields(unquoted)
	for i, w := range uw {
		if i > 0 && (uw[i-1] == "-name" || uw[i-1] == "-iname" || uw[i-1] == "-path" || uw[i-1] == "-ipath") {
			continue
		}
		if w == "[" || w == "]" {
			continue
		}
		if strings.ContainsAny(w, "*?[{") {
			return PromptClass{Reason: "the command uses the glob " + w + ", which cannot be checked"}
		}
	}
	rest := benignRedirect.ReplaceAllString(bare, "")
	if strings.ContainsAny(rest, "<>") {
		return PromptClass{Reason: "the command redirects to or from a file, which is not routine"}
	}
	for _, seg := range segmentSplit.Split(rest, -1) {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		head := strings.Fields(seg)[0]
		// An environment assignment can change what the command runs
		// (GIT_EXTERNAL_DIFF=, LD_PRELOAD=, PATH=): never routine.
		if strings.Contains(head, "=") {
			return PromptClass{Reason: "the command sets " + head + ", which is not routine"}
		}
		if head == "find" && findActions.MatchString(seg) {
			return PromptClass{Reason: "find with an action that runs or writes is not routine"}
		}
		words := strings.Fields(seg)
		// `pnpm --dir <dir> …` is the same command run in a subdirectory:
		// check the directory, then classify `pnpm …` itself.
		if head == "pnpm" && len(words) >= 3 && (words[1] == "--dir" || words[1] == "-C") {
			if outsideTree(words[2]) {
				return PromptClass{Reason: "the command names " + words[2] + ", outside the working tree"}
			}
			words = append([]string{"pnpm"}, words[3:]...)
			seg = strings.Join(words, " ")
		}
		for _, w := range words[1:] {
			if outsideTree(w) {
				return PromptClass{Reason: "the command names " + w + ", outside the working tree"}
			}
			if execFlag.MatchString(w) {
				return PromptClass{Reason: "the option " + w + " runs another command, which is not routine"}
			}
			if re := toolFlags[head]; re != nil && re.MatchString(w) {
				return PromptClass{Reason: "the option " + w + " of " + head + " is not routine"}
			}
		}
		if !hasRoutineHead(seg) {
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
