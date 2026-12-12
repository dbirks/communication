package domain

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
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

// cmdSpec is the exact argument shape a routine command may take. Anything
// outside it — an option it does not list, an operand where it takes none —
// is not routine: options are allowlisted, never blocklisted, because every
// build tool has some option that runs arbitrary code (npm --node-options,
// cargo --config, go -toolexec, make VAR=…).
type cmdSpec struct {
	head string // the command words, e.g. "go test"
	// goStyle commands spell every option with one dash and full names
	// (-count=1, -run X); posix commands cluster single letters (-rn).
	goStyle  bool
	flags    string // posix: value-less letters; goStyle: space-separated names
	valFlags string // options that take a value (attached or the next word)
	long     string // posix: value-less --names, space-separated
	longVal  string // posix: --names taking a value
	numeric  bool   // accepts -5 style counts (head, tail, git log)
	operands bool   // takes operands (paths, targets, test filters)
	// require lists options one of which must be present (cargo stays off
	// the network only with --offline or --frozen).
	require string
	// attached lists options whose value must be attached (--pretty=x, -j4):
	// the tool treats a value in the next word as optional, so the next word
	// would be read as the next option by the tool but as a value here.
	attached string
	// maxOperands caps the operands (0: no cap).
	maxOperands int
	// dashdash: the command reads every word after `--` as a path operand
	// (git diff, grep, cat…). Elsewhere `--` is refused: find, make, go and
	// script runners give the words after it other meanings.
	dashdash bool
}

// routineCommands are builds, tests, linters, formatters, read-only
// inspection and local git. Nothing here may run a second command of the
// agent's choosing (no go run, sed, pnpm exec <any>, uv run, mise exec), and
// nothing that installs dependencies (pnpm install, npm ci, go mod download or
// tidy): those fetch new code and run its install scripts.
var routineCommands = []cmdSpec{
	{head: "go test", goStyle: true, flags: "v race short cover json failfast benchmem", valFlags: "count run skip timeout p parallel tags bench cpu shuffle", operands: true},
	{head: "go build", goStyle: true, flags: "v race trimpath", valFlags: "o tags", operands: true},
	{head: "go vet", goStyle: true, flags: "v", operands: true},
	{head: "go version"},
	{head: "gofmt", goStyle: true, flags: "l d s w", operands: true},
	{head: "pnpm test"}, {head: "pnpm build"}, {head: "pnpm lint"}, {head: "pnpm --version"},
	// run takes the script name only: further words go to the script.
	{head: "pnpm run", operands: true, maxOperands: 1},
	// pnpm exec tsc is not routine: even with --noEmit the repository's
	// tsconfig names files it writes (tsBuildInfoFile, generateTrace)
	// anywhere, outside the tree included.
	{head: "pnpm exec oxlint", long: "--fix", operands: true},
	{head: "pnpm exec oxfmt", long: "--check", operands: true},
	{head: "pnpm exec vitest", long: "--run", operands: true},
	{head: "pnpm exec eslint", long: "--fix", operands: true},
	{head: "npm test"}, {head: "npm run", operands: true, maxOperands: 1},
	{head: "node --version"}, {head: "yarn test"},
	{head: "cargo test", flags: "qv", valFlags: "p", long: "--all --workspace --release --all-targets --all-features --lib --tests --quiet --offline --frozen --locked", longVal: "--package --features --test", operands: true, require: "--offline --frozen"},
	{head: "cargo build", flags: "qv", valFlags: "p", long: "--all --workspace --release --all-targets --all-features --quiet --offline --frozen --locked", longVal: "--package --features", require: "--offline --frozen"},
	{head: "cargo check", flags: "qv", valFlags: "p", long: "--all --workspace --all-targets --all-features --quiet --offline --frozen --locked", longVal: "--package --features", require: "--offline --frozen"},
	{head: "cargo clippy", flags: "qv", valFlags: "p", long: "--all --workspace --all-targets --all-features --quiet --offline --frozen --locked", longVal: "--package --features", require: "--offline --frozen"},
	{head: "cargo fmt", long: "--all --check"},
	{head: "make", flags: "kns", valFlags: "j", attached: "j", operands: true},
	{head: "pytest", flags: "qvxs", valFlags: "k", long: "--lf --ff", longVal: "--tb --maxfail", operands: true},
	{head: "python -m pytest", flags: "qvxs", valFlags: "k", long: "--lf --ff", longVal: "--tb --maxfail", operands: true},
	{head: "mise ls"},
	{head: "git status", flags: "sb", long: "--short --porcelain --branch", operands: true},
	{head: "git diff", long: "--stat --cached --staged --name-only --name-status --shortstat --check", operands: true, dashdash: true},
	{head: "git log", flags: "p", valFlags: "n", numeric: true, long: "--oneline --stat --graph --name-only --decorate --reverse", longVal: "--format --pretty --since --until --author", attached: "--format --pretty", operands: true, dashdash: true},
	{head: "git show", long: "--stat --name-only --oneline", longVal: "--format --pretty", attached: "--format --pretty", operands: true, dashdash: true},
	{head: "git add", flags: "Au", long: "--all", operands: true, dashdash: true},
	{head: "git commit", flags: "a", valFlags: "m", long: "--no-edit", operands: true},
	{head: "git checkout -b", operands: true, maxOperands: 1},
	{head: "git switch -c", operands: true, maxOperands: 1},
	{head: "git branch", flags: "av", long: "--show-current --list", operands: true},
	{head: "git rev-parse", long: "--abbrev-ref --short --show-toplevel", operands: true},
	{head: "git restore", long: "--staged --worktree", operands: true, dashdash: true},
	{head: "git stash list"},
	{head: "ls", flags: "laRh1tSdFArs", operands: true, dashdash: true},
	{head: "cat", flags: "n", operands: true, dashdash: true},
	{head: "head", valFlags: "nc", numeric: true, operands: true},
	{head: "tail", valFlags: "nc", numeric: true, operands: true},
	{head: "grep", flags: "rnilcvEFwohHqsxz", valFlags: "eABCm", long: "--color", longVal: "--include --exclude --exclude-dir", operands: true, dashdash: true},
	{head: "rg", flags: "nilcwFSHN", valFlags: "tgeABCm", long: "--files --hidden --no-heading --count", longVal: "--type --glob --max-count --type-not", operands: true, dashdash: true},
	{head: "find", goStyle: true, flags: "print empty not o a", valFlags: "name iname path ipath type maxdepth mindepth newer size", operands: true},
	{head: "wc", flags: "lwcm", operands: true, dashdash: true},
	{head: "echo", flags: "ne", operands: true},
	{head: "pwd"}, {head: "which", operands: true},
	{head: "mkdir", flags: "p", operands: true}, {head: "touch", operands: true},
	{head: "tee", flags: "a", operands: true},
	// cp only plain (it follows a symlink and copies the file); mv and a
	// recursive cp move links as links, and a relative link from deeper in
	// the tree then points outside it.
	{head: "cp", flags: "p", operands: true, dashdash: true},
	{head: "sort", flags: "unr", operands: true}, {head: "uniq", flags: "c", operands: true},
	{head: "diff", flags: "urq", operands: true}, {head: "true"},
	{head: "test", goStyle: true, flags: "f d e z n s x r w eq ne lt gt le ge", operands: true},
	{head: "[", goStyle: true, flags: "f d e z n s x r w eq ne lt gt le ge", operands: true},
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
	`(?i)(^|[\s/'"=:(,{` + "`" + `])\.(claude|codex|pi|gemini|cursor[\w.-]*|vscode|agents|git[\w.-]*|github|husky|pnpmfile[\w.]*|pre-commit-config[\w.]*|bashrc|bash_profile|zshrc|profile|cargo|config|ssh|aws|azure|gnupg|kube|docker|npmrc|yarnrc|pypirc|netrc|pgpass|git-credentials|mcp\.json|env[\w.-]*)\b|` +
		`(?i)(^|[\s/'"=:(,{` + "`" + `])(CLAUDE|AGENTS|GEMINI)(\.[\w-]+)?\.md\b|(^|[\s/'"=:(,{` + "`" + `])(pnpm-workspace\.ya?ml|\.?mise(\.[\w-]+)*\.(toml|lock)|\.?miserc(\.[\w-]+)*\.toml|go\.work(\.sum)?|\.tool-versions|rust-toolchain(\.toml)?|devbox\.(json|lock)|devenv(\.local)?\.(nix|ya?ml|lock)|flake\.lock|\.envrc)\b|(^|[\s/'"=:(,{` + "`" + `])\.?devbox(\.d)?/|\.nix\b|(^|[\s/'"=:(,{` + "`" + `])SKILL\.md\b|\.(agent|prompt|instructions|chatmode)\.md\b|(^|[\s/'"=:(,{` + "`" + `])(\.?mise|node_modules|apm_modules|\.apm|\.?venv|\.yarn|\.devenv)/|(^|[\s/'"=:(,{` + "`" + `])(\.huskyrc|husky\.config|\.lintstagedrc|lint-staged\.config)|\.pth\b|(^|[\s/'"=:(,{` + "`" + `])apm(\.lock)?\.ya?ml\b|(^|[\s/'"=:(,{` + "`" + `])lefthook[\w.-]*|` +
		`(^|[\s'"=:(,{` + "`" + `])~|\$HOME|\$\{HOME|(^|[\s'"=:(,{` + "`" + `])/(etc|root|home|run|var|proc|sys|dev/(?:tcp|udp))\b|` +
		`credential|id_rsa|id_ed25519|\.pem\b|\.key\b|authorized_keys|known_hosts`)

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

// ClassifyPrompt decides whether a permission prompt is routine for the
// `routine` answer level (ADR-0095 § 6). It fails closed: a kind it does not
// know, an empty command, or any segment it cannot place is not routine.
// kind is the ACP tool kind of the prompt; title is its title, which for
// `execute` prompts is the command line and for file kinds names the path.
// UnverifiedNote is how an adapter-specific gap is named in a prompt title:
// the title does not show everything the tool call does, so ClassifyPrompt
// never rates it routine whatever else it says.
const UnverifiedNote = " (unverified: "

// MarkUnverified appends an UnverifiedNote saying why to a title.
func MarkUnverified(title, why string) string {
	return strings.TrimSpace(title) + UnverifiedNote + why + ")"
}

func ClassifyPrompt(kind, title string) PromptClass {
	if strings.Contains(title, UnverifiedNote) {
		return PromptClass{Reason: "the title does not show everything this tool call does"}
	}
	// A cut title ends with the cut ellipsis (…): whatever was cut is hidden
	// from this gate, so it is never routine whatever else it says. (The
	// execute arm refuses a truncated command again below; this check also
	// covers the file kinds, which do not get that check.)
	if strings.HasSuffix(strings.TrimRightFunc(title, func(r rune) bool { return unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) }), "…") {
		return PromptClass{Reason: "the title was cut"}
	}
	// Redaction rewrote the title, possibly over the unverified note or the
	// cut mark: whatever was there is hidden from this gate. Any title that
	// mentions "redacted" in any case or bracket counts; an agent that writes
	// it into its own titles only opts out of routine answering (the prompt
	// goes to a human).
	if strings.Contains(strings.ToLower(title), "redacted") {
		return PromptClass{Reason: "part of the title was redacted"}
	}
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind != "execute" {
		if !routinePromptKinds[kind] {
			return PromptClass{Reason: "tool kind " + quoteOrNone(kind) + " is not routine"}
		}
		if m := sensitivePath.FindString(title); m != "" {
			return PromptClass{Reason: "the " + kind + " touches " + strings.TrimSpace(m) + ", which is never routine"}
		}
		if m := neverRoutine.FindString(title); m != "" {
			return PromptClass{Reason: "the " + kind + " names " + strings.TrimSpace(m) + ", which is never routine"}
		}
		// Every path it names is inside the working tree: the worker writes
		// paths under the session's directory as relative ones, so an
		// absolute, home or .. path is somewhere else.
		for _, w := range strings.FieldsFunc(title, func(r rune) bool {
			// A path glued to a prefix (path:/opt/x, [/etc/x]) is still a path.
			// Anything but a path character separates words, so a path
			// glued to punctuation, a control character or a lookalike
			// is still checked on its own.
			return !(unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("/._-~$*?", r))
		}) {
			if outsideTree(strings.Trim(w, "`'\",:;()")) {
				return PromptClass{Reason: "the " + kind + " touches " + w + ", outside the working tree"}
			}
		}
		// A file prompt must name a file: at least one path-like word ("Edit
		// files" or a bare verb hides what it touches).
		named := kind == "search"
		for _, w := range strings.Fields(title) {
			if strings.ContainsAny(w, "/.") {
				named = true
			}
		}
		if !named {
			return PromptClass{Reason: "a " + kind + " prompt without a path is not routine"}
		}
		return PromptClass{Routine: true}
	}
	// The title is the command exactly as bash reads it (the worker titles
	// an execute prompt with rawInput's command). A backticked title is
	// command substitution, which runs its output, and is refused below.
	cmd := strings.TrimSpace(title)
	if cmd == "" {
		return PromptClass{Reason: "an execute prompt without a command is not routine"}
	}
	// A title cut short ("…") hides the rest of the command: unclassifiable.
	// ASCII dots too, except Go's package pattern (./..., ./internal/...).
	if strings.HasSuffix(cmd, "…") || (strings.HasSuffix(cmd, "...") && !strings.HasSuffix(cmd, "/...")) {
		return PromptClass{Reason: "the command is truncated, so it cannot be checked"}
	}
	// Command and process substitution run a second command the head check
	// never sees (`echo $(rm file)`): not classifiable, so not routine.
	for _, sub := range []string{"$(", "<(", ">(", "`"} {
		if strings.Contains(cmd, sub) {
			return PromptClass{Reason: "the command uses " + sub + " substitution, which cannot be checked"}
		}
	}
	// A $ expands a variable the classifier cannot see ($GITHUB_TOKEN,
	// $TMPDIR outside the tree): never routine.
	if strings.Contains(cmd, "$") {
		return PromptClass{Reason: "the command expands a variable ($), which cannot be checked"}
	}
	// A backslash escapes a quote or a separator (\' made a glob look quoted):
	// not routine. Quotes are handled by lexShell below.
	if strings.Contains(cmd, `\`) {
		return PromptClass{Reason: "the command uses a backslash escape, which cannot be checked"}
	}
	// lexShell splits the command into segments of words exactly as bash
	// would (quotes joined, only space and tab separating, redirections as
	// their own tokens), refusing anything it cannot reproduce.
	segs, why := lexShell(cmd)
	if why != "" {
		return PromptClass{Reason: why}
	}
	var all []string
	for _, seg := range segs {
		all = append(all, seg...)
	}
	for _, form := range []string{cmd, strings.Join(all, " ")} {
		if m := neverRoutine.FindString(form); m != "" {
			return PromptClass{Reason: "the command uses " + strings.TrimSpace(m) + ", which is never routine"}
		}
		if m := sensitivePath.FindString(form); m != "" {
			return PromptClass{Reason: "the command touches " + strings.TrimSpace(m) + ", which is never routine"}
		}
	}
	if len(segs) == 0 {
		return PromptClass{Reason: "the command has no complete segment to check"}
	}
	// A line that writes a file and also runs a tool may write what the tool
	// then loads (tee package.json && pnpm test, tee Makefile && make): that
	// is inline code, not repository code. Writing and running are each
	// routine alone, never together.
	writes, runs := false, false
	for _, words := range segs {
		switch words[0] {
		case "tee", "cp", "mv", "uniq", "touch", "mkdir":
			writes = true
		case "gofmt":
			// Go's flag package takes -w and --w alike.
			writes = writes || slices.Contains(words, "-w") || slices.Contains(words, "--w")
		case "go", "pnpm", "npm", "yarn", "node", "cargo", "make", "pytest", "python", "mise", "git":
			runs = true
		}
	}
	if writes && runs {
		return PromptClass{Reason: "the command writes a file and runs a tool in one line, which is not routine"}
	}
	for _, words := range segs {
		for _, w := range words[1:] {
			// @file reads more arguments from a file (pytest, and argparse
			// tools generally): options the allowlist never sees.
			if strings.HasPrefix(w, "@") {
				return PromptClass{Reason: "the argument " + w + " reads arguments from a file, which is not routine"}
			}
			// git's %G formats verify signatures by running gpg.
			if strings.Contains(w, "%G") {
				return PromptClass{Reason: "the format " + w + " runs gpg, which is not routine"}
			}
		}
	}
	for _, words := range segs {
		head := words[0]
		// An environment assignment can change what the command runs
		// (GIT_EXTERNAL_DIFF=, LD_PRELOAD=, PATH=): never routine.
		if strings.Contains(head, "=") {
			return PromptClass{Reason: "the command sets " + head + ", which is not routine"}
		}
		// `pnpm --dir <dir> …` is the same command run in a subdirectory:
		// check the directory, then classify `pnpm …` itself.
		if head == "pnpm" && len(words) >= 3 && (words[1] == "--dir" || words[1] == "-C") {
			// pnpm reads an option there as an option, not the directory
			// (pnpm --dir --config.x=… test set any pnpm setting).
			if words[2] == "" || strings.HasPrefix(words[2], "-") {
				return PromptClass{Reason: "the command gives pnpm an option instead of a directory, which is not routine"}
			}
			if outsideTree(words[2]) {
				return PromptClass{Reason: "the command names " + words[2] + ", outside the working tree"}
			}
			words = append([]string{"pnpm"}, words[3:]...)
		}
		if reason := checkCommand(words); reason != "" {
			return PromptClass{Reason: reason}
		}
	}
	return PromptClass{Routine: true}
}

// benignRedirects are the only redirections a routine command may carry:
// merging the two output streams, or discarding output. Each must be written
// as one token, without spaces.
var benignRedirects = map[string]bool{
	"2>&1": true, "1>&2": true, ">&2": true,
	">/dev/null": true, "1>/dev/null": true, "2>/dev/null": true, "&>/dev/null": true,
}

// lexShell splits a command line into segments (separated by ;, &&, ||, |,
// &, newlines) of words, the way bash would for the subset a routine command
// may use: single and double quotes (the caller has refused $, ` and \, so
// nothing inside double quotes expands), space and tab as the only word
// separators, and the benignRedirects as tokens that are dropped. It returns
// a reason instead when the line uses anything else: another whitespace or
// control character, an unterminated quote, a word that is empty after
// unquoting, an unquoted glob, brace or tilde expansion, an unquoted #, any
// other redirection, or an operator with nothing after it.
func lexShell(cmd string) ([][]string, string) {
	rs := []rune(cmd)
	var segs [][]string
	var words []string
	var cur strings.Builder
	inWord, quoted, glob := false, false, false
	pendingOp := false // a | && || that still needs a command after it
	flush := func() string {
		if !inWord {
			return ""
		}
		w := cur.String()
		if quoted && w == "" {
			return "the command has an empty quoted argument, which cannot be checked"
		}
		if glob && w != "[" {
			return "the command uses the glob " + w + ", which cannot be checked"
		}
		words = append(words, w)
		cur.Reset()
		inWord, quoted, glob = false, false, false
		pendingOp = false
		return ""
	}
	endSeg := func(op bool) {
		if len(words) > 0 {
			segs = append(segs, words)
		}
		words = nil
		pendingOp = op
	}
	for i := 0; i < len(rs); {
		r := rs[i]
		next := rune(0)
		if i+1 < len(rs) {
			next = rs[i+1]
		}
		switch {
		case r == ' ' || r == '\t':
			if why := flush(); why != "" {
				return nil, why
			}
			i++
		case r == '\n' || r == ';':
			if why := flush(); why != "" {
				return nil, why
			}
			endSeg(false)
			i++
		case r == '|':
			if why := flush(); why != "" {
				return nil, why
			}
			if next == '|' {
				i++
			}
			endSeg(true)
			i++
		case r == '&' && next == '&':
			if why := flush(); why != "" {
				return nil, why
			}
			endSeg(true)
			i += 2
		case r == '>' || r == '<' || (r == '&' && next == '>'):
			// A redirection: an optional 1 or 2 already in the word, then
			// the operator and its target up to the next blank or separator.
			prefix := ""
			if inWord {
				if quoted || (cur.String() != "1" && cur.String() != "2") {
					return nil, "the command redirects to or from a file, which is not routine"
				}
				prefix = cur.String()
			}
			j := i
			for j < len(rs) && !strings.ContainsRune(" \t\n\r;|", rs[j]) && !(rs[j] == '&' && j+1 < len(rs) && rs[j+1] == '&') {
				j++
			}
			tok := prefix + string(rs[i:j])
			// The spaced form `> /dev/null`: the target is the next word.
			if tok == ">" || tok == "1>" || tok == "2>" || tok == "&>" {
				for j < len(rs) && (rs[j] == ' ' || rs[j] == '\t') {
					j++
				}
				k := j
				for k < len(rs) && !strings.ContainsRune(" \t\n\r;|&", rs[k]) {
					k++
				}
				tok += string(rs[j:k])
				j = k
			}
			if !benignRedirects[tok] {
				return nil, "the command redirects to or from a file, which is not routine"
			}
			cur.Reset()
			inWord, quoted, glob = false, false, false
			i = j
		case r == '&':
			if why := flush(); why != "" {
				return nil, why
			}
			endSeg(false)
			i++
		case r == '\'' || r == '"':
			j := i + 1
			for j < len(rs) && rs[j] != r {
				j++
			}
			if j >= len(rs) {
				return nil, "the command has an unterminated quote, which cannot be checked"
			}
			for _, q := range rs[i+1 : j] {
				if q != ' ' && q != '\t' && (unicode.IsSpace(q) || unicode.IsControl(q)) {
					return nil, "the command has a control or non-ASCII space character, which cannot be checked"
				}
			}
			cur.WriteString(string(rs[i+1 : j]))
			inWord, quoted = true, true
			i = j + 1
		case r == '#':
			return nil, "the command has an unquoted #, which cannot be checked"
		case unicode.IsSpace(r) || unicode.IsControl(r):
			return nil, "the command has a control or non-ASCII space character, which cannot be checked"
		case r == '~' && (!inWord || strings.HasSuffix(cur.String(), "=") || strings.HasSuffix(cur.String(), ":")):
			return nil, "the command uses ~ expansion, which is never routine"
		case r == '(' || r == ')':
			// Subshells and function definitions (`cat () (pnpm install); cat`)
			// run commands the segment heads never show.
			return nil, "the command uses ( or ), which cannot be checked"
		case r == '{' || r == '}':
			return nil, "the command uses brace expansion, which cannot be checked"
		default:
			if r == '*' || r == '?' || r == '[' {
				glob = true
			}
			cur.WriteRune(r)
			inWord = true
			i++
		}
	}
	if why := flush(); why != "" {
		return nil, why
	}
	if pendingOp {
		return nil, "the command ends with an operator, so it is incomplete"
	}
	endSeg(false)
	return segs, ""
}

// checkCommand matches one segment against routineCommands and checks every
// argument against the spec's shape. It returns "" when routine, else why not.
func checkCommand(words []string) string {
	var spec *cmdSpec
	for i := range routineCommands {
		hw := strings.Fields(routineCommands[i].head)
		if len(words) < len(hw) || strings.Join(words[:len(hw)], " ") != routineCommands[i].head {
			continue
		}
		if spec == nil || len(hw) > len(strings.Fields(spec.head)) {
			spec = &routineCommands[i]
		}
	}
	if spec == nil {
		return "the command runs " + strings.Join(words[:min(2, len(words))], " ") + ", which is not on the routine list"
	}
	args := words[len(strings.Fields(spec.head)):]
	has := func(list, name string) bool {
		for _, f := range strings.Fields(list) {
			if f == name {
				return true
			}
		}
		return false
	}
	value := func(v string) string {
		if outsideTree(v) {
			return "the command names " + v + ", outside the working tree"
		}
		return ""
	}
	bad := func(w string) string { return "the option " + w + " of " + spec.head + " is not routine" }
	operands := 0
	endOpts := false
	// operand checks one operand: allowed at all, under the cap, and the
	// per-command rules (make variables, vitest subcommands, the tree).
	operand := func(w string) string {
		if !spec.operands {
			return "the command " + spec.head + " takes no argument " + w + " when routine"
		}
		operands++
		if spec.maxOperands > 0 && operands > spec.maxOperands {
			return "the command " + spec.head + " takes at most " + strconv.Itoa(spec.maxOperands) + " argument when routine"
		}
		// vitest's operands are file filters; a bare word may be one of
		// its subcommands (init installs dependencies).
		if spec.head == "pnpm exec vitest" && w != "run" && !strings.ContainsAny(w, "/.") {
			return "the vitest argument " + w + " is not routine"
		}
		// cp/mv of a directory's contents (src/.) move dotfiles whose names
		// never appear on the line.
		if (spec.head == "cp" || spec.head == "mv") && hasDotPart(w) {
			return "copying a directory's contents with " + w + " is not routine"
		}
		if spec.head == "make" && strings.Contains(w, "=") {
			return "the make variable " + w + " is not routine"
		}
		return value(w)
	}
	for i := 0; i < len(args); i++ {
		w := args[i]
		// The value-taking option at the end of the line has no value.
		// A value in the next word never starts with "-": a tool whose value
		// is optional would read that word as its next option (make -j -E).
		next := func() (string, bool) {
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				return "", false
			}
			i++
			return args[i], true
		}
		switch {
		case w == "--" && spec.dashdash && !endOpts:
			// Every later word is a path operand (git diff HEAD -- path).
			endOpts = true
		case w == "--" || w == "-":
			return bad(w)
		case endOpts:
			if r := operand(w); r != "" {
				return r
			}
		case spec.goStyle && strings.HasPrefix(w, "-") && len(w) > 1:
			name, v, hasVal := strings.Cut(strings.TrimLeft(w, "-"), "=")
			switch {
			case has(spec.flags, name) && !hasVal:
			case has(spec.valFlags, name):
				if !hasVal && has(spec.attached, name) {
					return bad(w)
				}
				if !hasVal {
					var ok bool
					if v, ok = next(); !ok {
						return bad(w)
					}
				}
				if r := value(v); r != "" {
					return r
				}
			default:
				return bad(w)
			}
		case strings.HasPrefix(w, "--"):
			name, v, hasVal := strings.Cut(w, "=")
			switch {
			case has(spec.long, name) && !hasVal:
			case has(spec.longVal, name):
				if !hasVal && has(spec.attached, name) {
					return bad(w)
				}
				if !hasVal {
					var ok bool
					if v, ok = next(); !ok {
						return bad(w)
					}
				}
				if r := value(v); r != "" {
					return r
				}
			default:
				return bad(w)
			}
		case strings.HasPrefix(w, "-") && len(w) > 1:
			letters := w[1:]
			if spec.numeric && strings.Trim(letters, "0123456789") == "" {
				continue
			}
			for j := 0; j < len(letters); j++ {
				c := letters[j]
				if strings.IndexByte(spec.flags, c) >= 0 {
					continue
				}
				if strings.IndexByte(spec.valFlags, c) < 0 {
					return bad(w)
				}
				// A value letter ends the cluster: the rest is its value
				// (only digits may be attached), else the next word is.
				rest := letters[j+1:]
				if rest != "" {
					if strings.Trim(rest, "0123456789") != "" {
						return bad(w)
					}
				} else if has(spec.attached, string(c)) {
					return bad(w)
				} else if v, ok := next(); !ok {
					return bad(w)
				} else if r := value(v); r != "" {
					return r
				}
				break
			}
		default:
			if r := operand(w); r != "" {
				return r
			}
		}
	}
	if spec.require != "" {
		for _, need := range strings.Fields(spec.require) {
			for _, w := range args {
				if w == need {
					return ""
				}
			}
		}
		return spec.head + " is routine only with one of " + spec.require
	}
	return ""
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

// hasDotPart reports whether a path has a "." element (".", "dir/.",
// "dir/./", "./x" aside): cp/mv of such a source copies a directory's
// contents, dotfiles included, without naming them.
func hasDotPart(w string) bool {
	for _, part := range strings.Split(strings.TrimRight(w, "/"), "/")[1:] {
		if part == "." {
			return true
		}
	}
	return strings.TrimRight(w, "/") == "."
}
