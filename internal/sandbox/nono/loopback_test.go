package nono

import (
	"encoding/json"
	"testing"
)

func loopbackNetwork(t *testing.T, kind string, net NetworkEnforcement, allow []string, r PortRange) *profileNetwork {
	t.Helper()
	data, err := ProfileJSONLoopback(kind, net, allow, r)
	if err != nil {
		t.Fatal(err)
	}
	var src profileSource
	if err := json.Unmarshal(data, &src); err != nil {
		t.Fatal(err)
	}
	return src.Network
}

// ADR-0094: the loopback grant joins an allowlisted agent-turn profile only.
func TestLoopbackGrantJoinsOnlyAnAllowlistedAgentTurn(t *testing.T) {
	r := PortRange{40000, 40999}
	n := loopbackNetwork(t, ProfileAgentTurn, NetworkAllowlisted, []string{"api.anthropic.com"}, r)
	if n == nil || len(n.ListenPort) != 1 || n.ListenPort[0] != 0 || len(n.OpenPortRange) != 1 || n.OpenPortRange[0] != [2]int{40000, 40999} {
		t.Fatalf("allowlisted agent turn network = %+v, want listen_port [0] and open_port_range [[40000 40999]]", n)
	}
	if n := loopbackNetwork(t, ProfileAgentTurn, NetworkAllowlisted, []string{"api.anthropic.com"}, PortRange{}); n.ListenPort != nil || n.OpenPortRange != nil {
		t.Fatalf("a zero range granted ports: %+v", n)
	}
	if n := loopbackNetwork(t, ProfileCommand, "", nil, r); n != nil {
		t.Fatalf("an egress-denied command profile gained a network body: %+v", n)
	}
	if n := loopbackNetwork(t, ProfileAgentTurn, NetworkOpen, nil, r); n != nil {
		t.Fatalf("an open profile gained a network body: %+v", n)
	}
	for _, bad := range []PortRange{{0, 10}, {50, 2000}, {41000, 40000}, {40000, 70000}} {
		if bad.Valid() {
			t.Errorf("PortRange %v is valid, want invalid", bad)
		}
	}
}

// The grant changes the profile bytes, so it changes the digest a run records.
func TestLoopbackGrantChangesTheDigestedBytes(t *testing.T) {
	a, err := ProfileJSONNetwork(ProfileAgentTurn, NetworkAllowlisted, []string{"api.anthropic.com"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := ProfileJSONLoopback(ProfileAgentTurn, NetworkAllowlisted, []string{"api.anthropic.com"}, PortRange{40000, 40999})
	if err != nil {
		t.Fatal(err)
	}
	if string(a) == string(b) {
		t.Fatal("the loopback grant left the profile bytes unchanged")
	}
}
