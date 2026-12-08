package k8s

import "testing"

// ADR-0094: an agent pod pins its ephemeral port range to the range the chat's
// nono profile grants on loopback, through the namespaced safe sysctl.
func TestPodPinsTheLoopbackEphemeralRange(t *testing.T) {
	pod, err := sampleInput().Pod()
	if err != nil {
		t.Fatal(err)
	}
	sc := pod.Spec.SecurityContext
	if sc == nil || len(sc.Sysctls) != 1 {
		t.Fatalf("pod sysctls = %+v, want exactly the ip_local_port_range pin", sc)
	}
	got := sc.Sysctls[0]
	if got.Name != "net.ipv4.ip_local_port_range" || got.Value != "40000 40999" {
		t.Fatalf("sysctl = %s=%q, want net.ipv4.ip_local_port_range=\"40000 40999\"", got.Name, got.Value)
	}
}
