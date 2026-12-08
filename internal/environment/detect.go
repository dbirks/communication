package environment

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Kind identifies the toolchain declaration a repository uses.
type Kind string

// The five repository kinds and the sentinel for no declared environment.
const (
	KindMise         Kind = "mise"
	KindToolVersions Kind = "tool-versions"
	KindDevbox       Kind = "devbox"
	KindDevenv       Kind = "devenv"
	KindFlake        Kind = "flake"
	KindNone         Kind = "none"
)

// Override is the repository setting: "auto" (or ""), "none", or one Kind.
// It is stored per repository and shown on the repository page; the
// "tool-versions" override is the only way an asdf: backend is permitted
// later — Detect only carries the kind.
//
// Detection reports the winning declaration.
type Detection struct {
	// Kind is the declared environment kind, KindNone when none matched
	// (or the override is "none").
	Kind Kind
	// File is the winning declaration file, repository-relative and
	// slash-separated; "" for KindNone.
	File string
	// Others are the other matched files, in precedence order. They are
	// noted, not refused (ADR-0093).
	Others []string
}

// ParseOverride normalizes a repository environment override. It accepts
// "", "auto", "none" and the five kinds (surrounding whitespace ignored)
// and returns the canonical form; anything else is an error.
func ParseOverride(s string) (string, error) {
	s = strings.TrimSpace(s)
	switch s {
	case "", "auto":
		return "auto", nil
	case "none", "mise", "tool-versions", "devbox", "devenv", "flake":
		return s, nil
	}
	return "", fmt.Errorf("environment: invalid override %q", s)
}

// flakeScanLimit caps how much of flake.nix is read to look for devShells.
// The file is never evaluated, only searched as text.
const flakeScanLimit = 1 << 20 // 1 MiB

// candidate is one declaration file in precedence order.
type candidate struct {
	kind Kind
	file string // repository-relative, slash-separated
}

// declarationFiles is the precedence order: first match wins, the rest are
// reported in Others. The mise family files share KindMise; the first one
// found in this order counts as the mise file.
var declarationFiles = []candidate{
	{KindMise, "mise.toml"},
	{KindMise, ".mise.toml"},
	{KindMise, "mise/config.toml"},
	{KindMise, ".config/mise.toml"},
	{KindToolVersions, ".tool-versions"},
	{KindDevbox, "devbox.json"},
	{KindDevenv, "devenv.nix"},
	{KindFlake, "flake.nix"},
}

type detector struct{ repoDir string }

// matches reports whether c is a regular (non-symlink) file in the
// repository. Symlinks are skipped and never listed because a repository
// could point them outside the checkout.
func (d detector) matches(c candidate) bool {
	path := filepath.Join(d.repoDir, filepath.FromSlash(c.file))
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if c.kind == KindFlake {
		return flakeDeclaresDevShell(path)
	}
	return true
}

// Detect inspects repoDir for toolchain declaration files and applies the
// repository override. Precedence is mise (any of the mise family files) ->
// .tool-versions -> devbox.json -> devenv.nix -> flake.nix (only when its
// text contains devShells/devShell); the first match wins and the rest are
// reported in Others. Override "none" yields KindNone with Others still
// listed. Override naming a kind yields that kind when its file exists and
// matches, otherwise an error.
func Detect(repoDir, override string) (Detection, error) {
	norm, err := ParseOverride(override)
	if err != nil {
		return Detection{}, err
	}
	info, err := os.Lstat(repoDir)
	if err != nil {
		return Detection{}, fmt.Errorf("environment: repository directory: %w", err)
	}
	if !info.IsDir() {
		return Detection{}, fmt.Errorf("environment: %s is not a directory", repoDir)
	}

	d := detector{repoDir: repoDir}
	matched := make([]candidate, 0, len(declarationFiles))
	for _, c := range declarationFiles {
		if d.matches(c) {
			matched = append(matched, c)
		}
	}

	switch norm {
	case "auto":
		if len(matched) == 0 {
			return Detection{Kind: KindNone}, nil
		}
		first := matched[0]
		return Detection{Kind: first.kind, File: first.file, Others: matchedFiles(matched, first)}, nil
	case "none":
		return Detection{Kind: KindNone, Others: matchedFiles(matched, candidate{})}, nil
	default:
		kind := Kind(norm)
		for _, c := range matched {
			if c.kind == kind {
				return Detection{Kind: kind, File: c.file, Others: matchedFiles(matched, c)}, nil
			}
		}
		return Detection{}, fmt.Errorf("repository override %q: %s not found", norm, overrideFile(kind))
	}
}

// matchedFiles returns the repository-relative names of matched excluding
// one exact candidate.
func matchedFiles(matched []candidate, exclude candidate) []string {
	var files []string
	for _, c := range matched {
		if c == exclude {
			continue
		}
		files = append(files, c.file)
	}
	return files
}

// overrideFile names the declaration file expected for a kind in override
// errors.
func overrideFile(k Kind) string {
	switch k {
	case KindMise:
		return "mise.toml, .mise.toml, mise/config.toml or .config/mise.toml"
	case KindToolVersions:
		return ".tool-versions"
	case KindDevbox:
		return "devbox.json"
	case KindDevenv:
		return "devenv.nix"
	case KindFlake:
		return "flake.nix"
	}
	return string(k)
}

// flakeDeclaresDevShell reads at most flakeScanLimit bytes of a flake.nix
// and reports whether it mentions devShells or devShell. The file is never
// evaluated.
func flakeDeclaresDevShell(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, flakeScanLimit))
	if err != nil {
		return false
	}
	s := string(b)
	return strings.Contains(s, "devShells") || strings.Contains(s, "devShell")
}
