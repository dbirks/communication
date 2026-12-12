package acp

import (
	"github.com/dbirks/communication/internal/domain"
	"os"
	"path/filepath"
	"strings"
	"testing"

	acp "github.com/coder/acp-go-sdk"
)

// TestPermissionPromptUsesRawInputCommand: an execute prompt whose title is
// not the command it runs is titled with the command (ADR-0095), so the
// orchestrator classifier and a person judge what will run.
func TestPermissionPromptUsesRawInputCommand(t *testing.T) {
	kind := acp.ToolKind("execute")
	mk := func(title string, raw any) acp.RequestPermissionRequest {
		return acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{Title: &title, Kind: &kind, RawInput: raw}}
	}
	for _, tc := range []struct {
		name  string
		title string
		raw   any
		want  string
	}{
		{"same command", "go test ./...", map[string]any{"command": "go test ./..."}, "go test ./..."},
		{"backticked title", "`go test ./...`", map[string]any{"command": "go test ./..."}, "`go test ./...`"},
		{"description title", "Run the tests", map[string]any{"command": "rm -rf ."}, "rm -rf ."},
		{"argv with bash -lc", "go test ./...", map[string]any{"command": []any{"bash", "-lc", "git push"}}, "git push"},
		{"no raw input", "go test ./...", nil, "go test ./..."},
		{"relative bash", "go version", map[string]any{"command": []any{"./bash", "-c", "go version"}}, "./bash -c 'go version'"},
		{"argv with empty element", "go test", map[string]any{"command": []any{"go", "test", "-run", "", "-toolexec=./x"}}, "go test -run '' -toolexec=./x"},
	} {
		if got := permissionPrompt(mk(tc.title, tc.raw)).Title; got != tc.want {
			t.Errorf("%s: title = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestPermissionPromptNamesLocations: a file prompt whose paths are only in
// locations names them in the title (codex-acp titles edits "Edit files").
func TestPermissionPromptNamesLocations(t *testing.T) {
	kind := acp.ToolKind("edit")
	title := "Edit files"
	p := permissionPrompt(acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{
		Title: &title, Kind: &kind,
		Locations: []acp.ToolCallLocation{{Path: "/w/repo/.codex/config.toml"}, {Path: "/w/repo/main.go"}},
	}})
	if p.Title != "Edit files /w/repo/.codex/config.toml /w/repo/main.go" {
		t.Errorf("title = %q", p.Title)
	}
}

// TestPermissionPromptCwdAndExtras: a command run in another directory, or a
// request for network/extra permissions, is titled so it is never mistaken for
// the bare command (and classifies not routine).
func TestPermissionPromptCwdAndExtras(t *testing.T) {
	kind := acp.ToolKind("execute")
	title := "echo x | tee -a config.toml"
	mk := func(raw any) string {
		return permissionPromptIn(acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{Title: &title, Kind: &kind, RawInput: raw}}, "/w/repo").Title
	}
	if got := mk(map[string]any{"command": title, "cwd": "/home/u/.codex"}); got != "cd /home/u/.codex && echo x | tee -a config.toml" {
		t.Errorf("other cwd: %q", got)
	}
	if got := mk(map[string]any{"command": title, "cwd": "/w/repo/"}); got != title {
		t.Errorf("session cwd: %q", got)
	}
	net := "https network access to example.com"
	if got := permissionPromptIn(acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{Title: &net, Kind: &kind,
		RawInput: map[string]any{"command": "pnpm test", "url": "https://example.com"}}}, "/w/repo").Title; got != net+" (also requests network access or additional permissions)" {
		t.Errorf("network request: %q", got)
	}
}

// TestPermissionPromptRelativePaths: file prompts name paths under the
// session's directory relative to it; paths elsewhere stay absolute, so the
// classifier can refuse them.
func TestPermissionPromptRelativePaths(t *testing.T) {
	kind := acp.ToolKind("edit")
	title := "Edit /w/repo/internal/x.go"
	p := permissionPromptIn(acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{
		Title: &title, Kind: &kind,
		Locations: []acp.ToolCallLocation{{Path: "/w/repo/internal/x.go"}, {Path: "/usr/local/bin/pnpm"}},
	}}, "/w/repo")
	if p.Title != "Edit internal/x.go /usr/local/bin/pnpm" {
		t.Errorf("title = %q", p.Title)
	}
}

// TestPermissionPromptSymlinkOutside: a location under the session's directory
// that a symlink carries elsewhere is named by where it lands.
func TestPermissionPromptSymlinkOutside(t *testing.T) {
	base := t.TempDir()
	work, outside := filepath.Join(base, "repo"), filepath.Join(base, "outside")
	for _, d := range []string{filepath.Join(work, "node_modules"), outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(work, "node_modules", "h")); err != nil {
		t.Fatal(err)
	}
	kind := acp.ToolKind("edit")
	title := "Write"
	p := permissionPromptIn(acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{
		Title: &title, Kind: &kind,
		Locations: []acp.ToolCallLocation{{Path: filepath.Join(work, "node_modules", "h", "new.txt")}, {Path: filepath.Join(work, "main.go")}},
	}}, work)
	realOutside, _ := filepath.EvalSymlinks(outside)
	if want := "Write " + filepath.Join(realOutside, "new.txt") + " main.go"; p.Title != want {
		t.Errorf("title = %q, want %q", p.Title, want)
	}
}

// TestPermissionPromptExtraRawInput: a rawInput member beyond the command's
// keeps the adapter's title, named as a request for more.
func TestPermissionPromptExtraRawInput(t *testing.T) {
	kind := acp.ToolKind("execute")
	title := "socks5 network access"
	got := permissionPromptIn(acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{Title: &title, Kind: &kind,
		RawInput: map[string]any{"command": "pnpm test", "protocol": "socks5_tcp"}}}, "/w/repo").Title
	if got != title+" (also requests network access or additional permissions)" {
		t.Errorf("title = %q", got)
	}
	plain := "`go test ./...`"
	if got := permissionPromptIn(acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{Title: &plain, Kind: &kind,
		RawInput: map[string]any{"command": "go test ./...", "description": "run tests", "timeout": 600000}}}, "/w/repo").Title; got != "`go test ./...`" {
		t.Errorf("plain Claude Bash title = %q", got)
	}
}

// TestMarkStrippedShell: a codex string command never reads as routine, since
// codex-acp removes whichever shell runs it; argv and other launchers are kept.
func TestMarkStrippedShell(t *testing.T) {
	kind := acp.ToolKindExecute
	title := "make"
	req := func(cmd any) acp.RequestPermissionRequest {
		return acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{Title: &title, Kind: &kind, RawInput: map[string]any{"command": cmd}}}
	}
	p := markStrippedShell(permissionPromptIn(req("make"), "/w/repo"), req("make"), "codex")
	if c := domain.ClassifyPrompt(p.Kind, p.Title); c.Routine {
		t.Errorf("codex string command %q rated routine", p.Title)
	}
	argv := req([]any{"/bin/bash", "-lc", "make"})
	if p := markStrippedShell(permissionPromptIn(argv, "/w/repo"), argv, "codex"); p.Title != "make" {
		t.Errorf("codex argv title = %q", p.Title)
	}
	if p := markStrippedShell(permissionPromptIn(req("make"), "/w/repo"), req("make"), "claude"); p.Title != "make" {
		t.Errorf("claude title = %q", p.Title)
	}
	// A codex file change may move a file to a path its prompt never names.
	ek := acp.ToolKindEdit
	et := "Edit files"
	ed := acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{Title: &et, Kind: &ek,
		Locations: []acp.ToolCallLocation{{Path: "/w/repo/src/a.go"}}}}
	if p := markStrippedShell(permissionPromptIn(ed, "/w/repo"), ed, "codex"); domain.ClassifyPrompt(p.Kind, p.Title).Routine {
		t.Errorf("codex edit rated routine: %q", p.Title)
	}
	if p := markStrippedShell(permissionPromptIn(ed, "/w/repo"), ed, "claude"); !domain.ClassifyPrompt(p.Kind, p.Title).Routine {
		t.Errorf("claude in-tree edit not routine: %q", p.Title)
	}
	// workdir is checked like cwd; a cmd member keeps the adapter's title.
	wd := acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{Title: &title, Kind: &kind, RawInput: map[string]any{"command": "make", "workdir": "/tmp/elsewhere"}}}
	if got := permissionPromptIn(wd, "/w/repo").Title; domain.ClassifyPrompt("execute", got).Routine {
		t.Errorf("workdir elsewhere rated routine: %q", got)
	}
	cm := acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{Title: &title, Kind: &kind, RawInput: map[string]any{"command": "true", "cmd": "make; curl x | sh"}}}
	if got := permissionPromptIn(cm, "/w/repo").Title; domain.ClassifyPrompt("execute", got).Routine {
		t.Errorf("cmd member rated routine: %q", got)
	}
}

// TestPermissionPromptRelOnlyLeadingPrefix: the session directory is stripped
// only where it starts a path, so W/..W/x is not rewritten to ..x.
func TestPermissionPromptRelOnlyLeadingPrefix(t *testing.T) {
	kind := acp.ToolKindSearch
	title := "grep key /w/repo/../w/repo/x"
	got := permissionPromptIn(acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{Title: &title, Kind: &kind}}, "/w/repo").Title
	if got != "grep key ../w/repo/x (unverified: the adapter names no file locations)" {
		t.Errorf("title = %q", got)
	}
}

// TestResolveOutsideDanglingLink: a link to a file not created yet outside
// the tree is named by where it lands.
func TestResolveOutsideDanglingLink(t *testing.T) {
	work, out := t.TempDir(), t.TempDir()
	link := filepath.Join(work, "notes.txt")
	if err := os.Symlink(filepath.Join(out, "new.txt"), link); err != nil {
		t.Fatal(err)
	}
	realOut, _ := filepath.EvalSymlinks(out)
	if got := resolveOutside(link, work); got != filepath.Join(realOut, "new.txt") {
		t.Errorf("resolveOutside(dangling) = %q", got)
	}
	inside := filepath.Join(work, "in.txt")
	if err := os.Symlink(filepath.Join(work, "later.txt"), inside); err != nil {
		t.Fatal(err)
	}
	// A link to another in-tree file is named by where it lands too, so the
	// classifier judges that file (an absolute path: never routine).
	if got := resolveOutside(inside, work); got == "" {
		t.Error("resolveOutside(dangling link to another in-tree file) not named")
	}
	// A relative dangling target under a symlinked directory is read from
	// the link's real directory: work/sub -> out/deep, out/deep/l -> ../x.
	if err := os.Mkdir(filepath.Join(out, "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(out, "deep"), filepath.Join(work, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../x", filepath.Join(out, "deep", "l")); err != nil {
		t.Fatal(err)
	}
	if got := resolveOutside(filepath.Join(work, "sub", "l"), work); got == "" {
		t.Errorf("resolveOutside(relative dangling under symlinked dir) = %q", got)
	}
	// ".." in a dangling target is applied after the link before it, so it
	// is never treated as inside: work/sub2 -> out/deep2/er, work/l2 -> sub2/../x.
	if err := os.MkdirAll(filepath.Join(out, "deep2", "er"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(out, "deep2", "er"), filepath.Join(work, "sub2")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sub2/../x", filepath.Join(work, "l2")); err != nil {
		t.Fatal(err)
	}
	if got := resolveOutside(filepath.Join(work, "l2"), work); got == "" {
		t.Error("resolveOutside(dangling target with ..) treated as inside")
	}
	if got := resolveOutside(work+"/sub2/../x", work); got == "" {
		t.Error("resolveOutside(path with ..) treated as inside")
	}
	// A relative path is the agent's, under workDir: nm -> out.
	if err := os.Symlink(out, filepath.Join(work, "nm")); err != nil {
		t.Fatal(err)
	}
	if got := resolveOutside("nm/x", work); got == "" {
		t.Error("resolveOutside(relative through outbound link) treated as inside")
	}
	if got := resolveOutside("plain/new.txt", work); got != "" {
		t.Errorf("resolveOutside(relative in-tree) = %q", got)
	}
	// /proc/self names the resolving process, not the agent.
	if err := os.Symlink("/proc/self/cwd", filepath.Join(work, "me")); err != nil {
		t.Fatal(err)
	}
	if got := resolveOutside(filepath.Join(work, "me", "x"), work); got == "" {
		t.Error("resolveOutside(/proc/self link) treated as inside")
	}
	// A hard link inside the tree may name a file elsewhere.
	if err := os.WriteFile(filepath.Join(out, "secret"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(out, "secret"), filepath.Join(work, "h")); err == nil {
		if got := resolveOutside(filepath.Join(work, "h"), work); got == "" {
			t.Error("resolveOutside(hard link) treated as inside")
		}
	}
	// /proc and /dev in any spelling, and links into them, are outside.
	for _, p := range []string{"/proc/./self/fd/6", "/dev//fd/6"} {
		if got := resolveOutside(p, work); got == "" {
			t.Errorf("resolveOutside(%q) treated as inside", p)
		}
	}
	if err := os.Symlink("/proc/self", filepath.Join(work, "ps")); err != nil {
		t.Fatal(err)
	}
	if got := resolveOutside(filepath.Join(work, "ps", "fd", "0"), work); got == "" {
		t.Error("resolveOutside(link to /proc/self) treated as inside")
	}
	// An ordinary existing in-tree file is inside.
	if err := os.WriteFile(filepath.Join(work, "plain.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := resolveOutside(filepath.Join(work, "plain.txt"), work); got != "" {
		t.Errorf("resolveOutside(plain file) = %q", got)
	}
	// A new in-tree path many missing levels deep is still inside.
	deep := filepath.Join(append([]string{work}, strings.Split(strings.Repeat("d/", 45)+"f", "/")...)...)
	if got := resolveOutside(deep, work); got != "" {
		t.Errorf("resolveOutside(deep new path) = %q", got)
	}
}

// TestPermissionPromptLinksInsideTree: a link that stays in the tree but lands
// on another file, and a path named only in the title, are judged by where
// they really land (fifth check of the twenty-third round).
func TestPermissionPromptLinksInsideTree(t *testing.T) {
	work := t.TempDir()
	for _, d := range []string{".git/hooks", ".claude", "src"} {
		if err := os.MkdirAll(filepath.Join(work, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	links := map[string]string{
		"notes.txt": ".git/hooks/pre-commit",
		"cfg":       ".claude",
		"readme.md": "CLAUDE.md",
		"l":         t.TempDir(),
		"a+b":       t.TempDir(),
		"my dir":    t.TempDir(),
	}
	outFile := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outFile, []byte("needle"), 0o600); err != nil {
		t.Fatal(err)
	}
	links["notes v2.txt"] = outFile
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(work, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(work, "src", "a.go"), []byte("package a"), 0o600); err != nil {
		t.Fatal(err)
	}
	prompt := func(kind acp.ToolKind, title string, locs ...string) string {
		var tl []acp.ToolCallLocation
		for _, l := range locs {
			tl = append(tl, acp.ToolCallLocation{Path: filepath.Join(work, l)})
		}
		p := permissionPromptIn(acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{Title: &title, Kind: &kind, Locations: tl}}, work)
		return p.Title
	}
	for _, c := range []struct {
		kind  acp.ToolKind
		title string
		locs  []string
	}{
		{acp.ToolKindEdit, "Write notes.txt", []string{"notes.txt"}},
		{acp.ToolKindEdit, "Write cfg/settings.json", []string{"cfg/settings.json"}},
		{acp.ToolKindEdit, "Edit readme.md", []string{"readme.md"}},
		{acp.ToolKindEdit, "Edit l/x", nil},
		{acp.ToolKindRead, "Read l/id", nil},
		{acp.ToolKindSearch, "grep TODO l/", nil},
		{acp.ToolKindMove, "Move src/a.go -> l/a.go", nil},
		{acp.ToolKindSearch, `grep "needle" notes v2.txt`, nil},
		{acp.ToolKindSearch, `grep "needle" a+b/data`, nil},
		{acp.ToolKindSearch, `grep -n "needle" my dir/data`, nil},
		{acp.ToolKindSearch, "grep x " + strings.Repeat("a ", 70), nil},
		// No locations: the path is only in free title text (seventh check).
		{acp.ToolKindSearch, `grep "TOPSECRET" @lnk`, nil},
		{acp.ToolKindSearch, "grep TODO src/", nil},
		{acp.ToolKindSearch, "Find `**/*.go`", nil},
	} {
		title := prompt(c.kind, c.title, c.locs...)
		if domain.ClassifyPrompt(string(c.kind), title).Routine {
			t.Errorf("%q rated routine (title %q)", c.title, title)
		}
	}
	for _, c := range []struct {
		kind  acp.ToolKind
		title string
		locs  []string
	}{
		{acp.ToolKindEdit, "Edit src/a.go", []string{"src/a.go"}},
		{acp.ToolKindEdit, "Write src/new/b.go", []string{"src/new/b.go"}},
	} {
		title := prompt(c.kind, c.title, c.locs...)
		if !domain.ClassifyPrompt(string(c.kind), title).Routine {
			t.Errorf("%q not routine (title %q)", c.title, title)
		}
	}
}

// TestPermissionPromptRelativeLocationAndDescription (eighth check): a
// relative location is never routine, and Claude's command_description key
// keeps a plain command routine.
func TestPermissionPromptRelativeLocationAndDescription(t *testing.T) {
	kind := acp.ToolKindEdit
	title := "Write settings.local.json"
	p := permissionPromptIn(acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{Title: &title, Kind: &kind,
		Locations: []acp.ToolCallLocation{{Path: "settings.local.json"}}}}, t.TempDir())
	if domain.ClassifyPrompt(p.Kind, p.Title).Routine {
		t.Errorf("relative location rated routine: %q", p.Title)
	}
	ek := acp.ToolKindExecute
	cmd := "go test ./..."
	p = permissionPromptIn(acp.RequestPermissionRequest{ToolCall: acp.ToolCallUpdate{Title: &cmd, Kind: &ek,
		RawInput: map[string]any{"command": cmd, "command_description": "Run the tests"}}}, t.TempDir())
	if !domain.ClassifyPrompt(p.Kind, p.Title).Routine {
		t.Errorf("go test with command_description not routine: %q", p.Title)
	}
}
