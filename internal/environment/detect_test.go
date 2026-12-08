package environment

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const (
	flakeWithDevShell = "{\n  outputs = { self }: {\n    devShells.x86_64-linux.default = { packages = [ ]; };\n  };\n}\n"
	flakeWithout      = "# a flake that builds a package, no dev shells\n{ outputs = { self }: { packages.x86_64-linux.app = self; };\n}\n"
)

func writeRepo(t *testing.T, repo string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(repo, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDetect(t *testing.T) {
	tests := []struct {
		name     string
		files    map[string]string
		override string
		want     Detection
		wantErr  string
	}{
		{"empty repo", map[string]string{}, "", Detection{Kind: KindNone}, ""},
		{"mise only", map[string]string{"mise.toml": "[tools]\ngo = \"1.24\"\n"}, "",
			Detection{Kind: KindMise, File: "mise.toml"}, ""},
		{"mise family: first counts, rest in Others", map[string]string{
			"mise.toml": "a", ".mise.toml": "b", "mise/config.toml": "c", ".config/mise.toml": "d",
		}, "",
			Detection{Kind: KindMise, File: "mise.toml", Others: []string{".mise.toml", "mise/config.toml", ".config/mise.toml"}}, ""},
		{"mise family without top", map[string]string{".mise.toml": "b", ".config/mise.toml": "d"}, "",
			Detection{Kind: KindMise, File: ".mise.toml", Others: []string{".config/mise.toml"}}, ""},
		{"pair mise + tool-versions", map[string]string{"mise.toml": "a", ".tool-versions": "go 1.24.0\n"}, "",
			Detection{Kind: KindMise, File: "mise.toml", Others: []string{".tool-versions"}}, ""},
		{"pair tool-versions + devbox", map[string]string{".tool-versions": "nodejs 22.11.0\n", "devbox.json": "{}\n"}, "",
			Detection{Kind: KindToolVersions, File: ".tool-versions", Others: []string{"devbox.json"}}, ""},
		{"pair devbox + devenv", map[string]string{"devbox.json": "{}\n", "devenv.nix": "{}\n"}, "",
			Detection{Kind: KindDevbox, File: "devbox.json", Others: []string{"devenv.nix"}}, ""},
		{"pair devenv + flake", map[string]string{"devenv.nix": "{}\n", "flake.nix": flakeWithDevShell}, "",
			Detection{Kind: KindDevenv, File: "devenv.nix", Others: []string{"flake.nix"}}, ""},
		{"everything present", map[string]string{
			"mise.toml": "a", ".tool-versions": "b", "devbox.json": "c", "devenv.nix": "d", "flake.nix": flakeWithDevShell,
		}, "",
			Detection{Kind: KindMise, File: "mise.toml",
				Others: []string{".tool-versions", "devbox.json", "devenv.nix", "flake.nix"}}, ""},
		{"tool-versions only", map[string]string{".tool-versions": "go 1.24.0\n"}, "",
			Detection{Kind: KindToolVersions, File: ".tool-versions"}, ""},
		{"devbox only", map[string]string{"devbox.json": "{}\n"}, "",
			Detection{Kind: KindDevbox, File: "devbox.json"}, ""},
		{"devenv only", map[string]string{"devenv.nix": "{}\n"}, "",
			Detection{Kind: KindDevenv, File: "devenv.nix"}, ""},
		{"flake only", map[string]string{"flake.nix": flakeWithDevShell}, "",
			Detection{Kind: KindFlake, File: "flake.nix"}, ""},
		{"flake without devShells is none", map[string]string{"flake.nix": flakeWithout}, "",
			Detection{Kind: KindNone}, ""},
		{"override none lists Others", map[string]string{"mise.toml": "a", "devbox.json": "c"}, "none",
			Detection{Kind: KindNone, Others: []string{"mise.toml", "devbox.json"}}, ""},
		{"override kind wins over precedence", map[string]string{"mise.toml": "a", "devbox.json": "c"}, "devbox",
			Detection{Kind: KindDevbox, File: "devbox.json", Others: []string{"mise.toml"}}, ""},
		{"override mise via family file", map[string]string{".mise.toml": "b"}, "mise",
			Detection{Kind: KindMise, File: ".mise.toml"}, ""},
		{"override missing kind", map[string]string{"mise.toml": "a"}, "devbox", Detection{},
			`repository override "devbox": devbox.json not found`},
		{"override flake without devShells", map[string]string{"flake.nix": flakeWithout}, "flake", Detection{},
			`repository override "flake": flake.nix not found`},
		{"override explicit auto", map[string]string{"devbox.json": "{}\n"}, "auto",
			Detection{Kind: KindDevbox, File: "devbox.json"}, ""},
		{"override trimmed", map[string]string{"devbox.json": "{}\n"}, "  devbox  ",
			Detection{Kind: KindDevbox, File: "devbox.json"}, ""},
		{"invalid override", map[string]string{}, "asdf", Detection{}, "invalid override \"asdf\""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := t.TempDir()
			writeRepo(t, repo, tt.files)
			got, err := Detect(repo, tt.override)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want error containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Detect: %v", err)
			}
			if got.Kind != tt.want.Kind || got.File != tt.want.File || !reflect.DeepEqual(got.Others, tt.want.Others) {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestDetectSymlinkSkippedAndNotListed(t *testing.T) {
	repo := t.TempDir()
	outside := t.TempDir()
	realMise := filepath.Join(outside, "mise.toml")
	if err := os.WriteFile(realMise, []byte("[tools]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realMise, filepath.Join(repo, "mise.toml")); err != nil {
		t.Fatal(err)
	}
	realTV := filepath.Join(outside, "tool-versions")
	if err := os.WriteFile(realTV, []byte("go 1.24.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realTV, filepath.Join(repo, ".tool-versions")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "devbox.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := Detect(repo, "")
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	want := Detection{Kind: KindDevbox, File: "devbox.json"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v (symlinks must be skipped and not listed)", got, want)
	}
}

func TestDetectSymlinkOnlyIsNone(t *testing.T) {
	repo := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "t"), []byte("go 1.24.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "t"), filepath.Join(repo, ".tool-versions")); err != nil {
		t.Fatal(err)
	}
	got, err := Detect(repo, "")
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if got.Kind != KindNone || got.File != "" || len(got.Others) != 0 {
		t.Fatalf("got %+v, want none with no files", got)
	}
}

func TestDetectNonRegularFileSkipped(t *testing.T) {
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, "devbox.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := Detect(repo, "")
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if got.Kind != KindNone {
		t.Fatalf("got %+v, want none (directory is not a declaration file)", got)
	}
}

func TestDetectFlakeScanLimit(t *testing.T) {
	// devShells beyond the 1 MiB scan limit is not seen.
	repo := t.TempDir()
	pad := strings.Repeat("x", flakeScanLimit)
	if err := os.WriteFile(filepath.Join(repo, "flake.nix"), []byte(pad+"\ndevShells = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Detect(repo, "")
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if got.Kind != KindNone {
		t.Fatalf("got %+v, want none (devShells past scan limit)", got)
	}

	// devShells within the limit is seen even in a large file.
	repo2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo2, "flake.nix"), []byte("{ devShells = 1; }\n"+pad), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = Detect(repo2, "")
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if got.Kind != KindFlake {
		t.Fatalf("got %+v, want flake", got)
	}
}

func TestDetectBadRepoDir(t *testing.T) {
	if _, err := Detect(filepath.Join(t.TempDir(), "does-not-exist"), ""); err == nil {
		t.Fatal("expected error for missing repo dir")
	}
}

func TestParseOverride(t *testing.T) {
	accepted := map[string]string{
		"":              "auto",
		" ":             "auto", // whitespace-trimmed
		"auto":          "auto",
		"none":          "none",
		"mise":          "mise",
		"tool-versions": "tool-versions",
		"devbox":        "devbox",
		"devenv":        "devenv",
		"flake":         "flake",
	}
	for in, want := range accepted {
		got, err := ParseOverride(in)
		if err != nil || got != want {
			t.Errorf("ParseOverride(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"asdf", "MISE", "tool", "devboxs", "auto2", "none x"} {
		if _, err := ParseOverride(in); err == nil {
			t.Errorf("ParseOverride(%q) = no error", in)
		}
	}
}
