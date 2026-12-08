package worker

import (
	"reflect"
	"testing"

	"github.com/dbirks/communication/internal/sandbox/nono"
)

func TestWithEnvEgress(t *testing.T) {
	env := []string{"proxy.golang.org", "registry.npmjs.org"}
	cases := []struct {
		name      string
		kind      string
		net       nono.NetworkEnforcement
		hosts     []string
		wantNet   nono.NetworkEnforcement
		wantHosts []string
	}{
		{"default agent turn widens the shipped default", nono.ProfileAgentTurn, "", nil,
			nono.NetworkAllowlisted, []string{"api.anthropic.com", "proxy.golang.org", "registry.npmjs.org"}},
		{"allowlist widens", nono.ProfileAgentTurn, nono.NetworkAllowlisted, []string{"github.com"},
			nono.NetworkAllowlisted, []string{"github.com", "proxy.golang.org", "registry.npmjs.org"}},
		{"open stays open", nono.ProfileAgentTurn, nono.NetworkOpen, nil, nono.NetworkOpen, nil},
		{"denied kind stays denied", nono.ProfileCommand, nono.NetworkDenied, nil, nono.NetworkDenied, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			net, hosts, err := withEnvEgress(c.kind, c.net, c.hosts, env)
			if err != nil {
				t.Fatal(err)
			}
			if net != c.wantNet || !reflect.DeepEqual(hosts, c.wantHosts) {
				t.Fatalf("got %q %v, want %q %v", net, hosts, c.wantNet, c.wantHosts)
			}
		})
	}
	if net, hosts, _ := withEnvEgress(nono.ProfileAgentTurn, "", nil, nil); net != "" || hosts != nil {
		t.Fatalf("no env hosts must leave the axis alone, got %q %v", net, hosts)
	}
}

func TestBoundRepos(t *testing.T) {
	all := []Repo{{ID: "a", Name: "api"}, {ID: "b", Name: "web"}}
	if got := boundRepos(all, ""); len(got) != 2 {
		t.Fatalf("unbound chat got %d repos, want 2", len(got))
	}
	if got := boundRepos(all, "b"); len(got) != 1 || got[0].Name != "web" {
		t.Fatalf("bound chat got %+v, want only web", got)
	}
	if got := boundRepos(all, "gone"); len(got) != 2 {
		t.Fatalf("a binding that names no project repo got %d repos, want all 2", len(got))
	}
}
