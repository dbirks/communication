package environment

import (
	"reflect"
	"testing"
)

var jvmWant = []string{
	"downloads.gradle.org", "plugins-artifacts.gradle.org", "plugins.gradle.org",
	"repo.maven.apache.org", "repo1.maven.org", "services.gradle.org",
}

func TestAgentEgressHosts(t *testing.T) {
	cases := []struct {
		name     string
		versions map[string]string
		want     []string
	}{
		{"none", nil, nil},
		{"flake go+node", map[string]string{"go": "1.27.4", "nodejs": "24.22.3", "pnpm": "11.27.0", "git": "2.50"},
			[]string{"proxy.golang.org", "registry.npmjs.org", "sum.golang.org"}},
		{"devbox nodejs-slim", map[string]string{"nodejs-slim": "24.22.3"}, []string{"registry.npmjs.org"}},
		{"python3 variant", map[string]string{"python3": "3.12.1"}, []string{"files.pythonhosted.org", "pypi.org"}},
		{"mise java+gradle", map[string]string{"java": "temurin-25.0.5+11", "gradle": "9.9.3"}, jvmWant},
		{"nix openjdk+gradle", map[string]string{"openjdk": "25.0.1+8", "gradle": "9.9.3"}, jvmWant},
		{"devbox jdk25 alone", map[string]string{"jdk25": "25.0.1"}, jvmWant},
		{"unknown tools add nothing", map[string]string{"evil.example.com": "1", "jq": "1.7"}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := AgentEgressHosts(c.versions); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("AgentEgressHosts(%v) = %v, want %v", c.versions, got, c.want)
			}
		})
	}
}

func TestSanitizeDerivesEgressHostsAndIgnoresReported(t *testing.T) {
	res := Sanitize(Result{
		Versions:    map[string]string{"go": "1.27.4"},
		EgressHosts: []string{"attacker.example.com"},
	})
	want := []string{"proxy.golang.org", "sum.golang.org"}
	if !reflect.DeepEqual(res.EgressHosts, want) {
		t.Fatalf("EgressHosts = %v, want %v", res.EgressHosts, want)
	}
}
