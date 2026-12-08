package environment

import (
	"sort"
	"strings"
)

// toolEgressHosts maps a resolved tool name to the package-registry hosts an
// agent needs to use that tool (ADR-0093 point 3: "egress hosts the agent
// needs"). The table is the worker's, not the repository's: a preparation's
// output is produced by repository-influenced code, so a hostname it reports
// is never trusted. Only the tool NAMES it resolved select rows here, and the
// worst a lying preparation can do is add one of these fixed public
// registries to its own chat's allowlist.
var toolEgressHosts = map[string][]string{
	"go":      {"proxy.golang.org", "sum.golang.org"},
	"node":    {"registry.npmjs.org"},
	"nodejs":  {"registry.npmjs.org"},
	"npm":     {"registry.npmjs.org"},
	"pnpm":    {"registry.npmjs.org"},
	"yarn":    {"registry.npmjs.org", "registry.yarnpkg.com"},
	"bun":     {"registry.npmjs.org"},
	"python":  {"pypi.org", "files.pythonhosted.org"},
	"uv":      {"pypi.org", "files.pythonhosted.org"},
	"pip":     {"pypi.org", "files.pythonhosted.org"},
	"rust":    {"index.crates.io", "static.crates.io"},
	"cargo":   {"index.crates.io", "static.crates.io"},
	"ruby":    {"rubygems.org", "index.rubygems.org"},
	"bundler": {"rubygems.org", "index.rubygems.org"},
	// The JVM row: Maven Central for dependencies, the Gradle plugin portal
	// (which redirects artifact downloads to plugins-artifacts), and the
	// Gradle wrapper's distribution hosts.
	"java":   jvmHosts,
	"gradle": jvmHosts,
	"maven":  jvmHosts,
	"kotlin": jvmHosts,
}

var jvmHosts = []string{
	"repo.maven.apache.org",
	"repo1.maven.org",
	"plugins.gradle.org",
	"plugins-artifacts.gradle.org",
	"services.gradle.org",
	"downloads.gradle.org",
}

// toolFamily folds a resolved tool name onto its table row: nixpkgs variants
// ("nodejs-slim", "python3", "openjdk", "gradle-unwrapped") share their family's registries.
func toolFamily(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	switch {
	case strings.HasPrefix(name, "nodejs"):
		return "nodejs"
	case strings.HasPrefix(name, "python"):
		return "python"
	case strings.HasPrefix(name, "rust"):
		return "rust"
	case strings.HasPrefix(name, "openjdk"), strings.HasPrefix(name, "jdk"),
		strings.HasPrefix(name, "temurin"), strings.HasPrefix(name, "zulu"),
		strings.HasPrefix(name, "corretto"):
		// nixpkgs "openjdk-25.0.1+8", devbox "jdk25", mise "java".
		return "java"
	case strings.HasPrefix(name, "gradle"):
		return "gradle"
	}
	return name
}

// AgentEgressHosts returns the registry hosts the agent needs for the tools a
// preparation resolved, sorted and deduplicated; nil when none apply.
func AgentEgressHosts(versions map[string]string) []string {
	seen := map[string]bool{}
	var out []string
	for name := range versions {
		for _, h := range toolEgressHosts[toolFamily(name)] {
			if !seen[h] {
				seen[h] = true
				out = append(out, h)
			}
		}
	}
	sort.Strings(out)
	return out
}
