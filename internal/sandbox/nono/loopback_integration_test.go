//go:build sandbox_integration

package nono

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// loopbackProbe binds port 0 on loopback, then connects to the port it got.
const loopbackProbe = `import socket
s = socket.socket()
try:
    s.bind(("127.0.0.1", 0)); s.listen(1); p = s.getsockname()[1]
except Exception as e:
    print("bind ERR", e); raise SystemExit
c = socket.socket()
try:
    c.connect(("127.0.0.1", p)); print("bind ok", p, "connect ok")
except Exception as e:
    print("bind ok", p, "connect ERR", e)
`

// TestLoopbackGrantUnderRealNono is ADR-0094's measurement as a test: in a
// network namespace whose ephemeral range is the granted range (what a chat
// pod's sysctl sets), an allowlisted agent-turn profile with the loopback
// grant lets a listen(":0") server be reached, and the same profile without
// the grant refuses the bind.
func TestLoopbackGrantUnderRealNono(t *testing.T) {
	bin := lookOrSkip(t, "nono")
	unshare := lookOrSkip(t, "unshare")
	ip := lookOrSkip(t, "ip")
	py := lookOrSkip(t, "python3")

	dir := t.TempDir()
	script := filepath.Join(dir, "probe.py")
	if err := os.WriteFile(script, []byte(loopbackProbe), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(name string, loopback PortRange) string {
		t.Helper()
		profDir := filepath.Join(dir, "policy-"+name)
		prof, err := writeProfileNetwork(profDir, ProfileAgentTurn, NetworkAllowlisted, []string{"example.org"}, loopback)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		// sh only sets up the namespace, then execs nono; every value arrives
		// as a positional argument.
		setup := `"$1" link set lo up && echo "40000 40999" > /proc/sys/net/ipv4/ip_local_port_range && shift && exec "$@"`
		cmd := exec.CommandContext(ctx, unshare, "-rn", "sh", "-c", setup, "sh", ip,
			bin, "run", "-s", "-p", prof.Path, "--allow", dir, "--read", "/usr", "--read", "/etc", "--", py, "-I", script)
		out, err := cmd.CombinedOutput()
		if err != nil && !strings.Contains(string(out), "bind") {
			t.Skipf("no user+network namespace or nono refused on this host: %v: %s", err, out)
		}
		return string(out)
	}

	granted := run("granted", PortRange{40000, 40999})
	if !strings.Contains(granted, "connect ok") {
		t.Fatalf("with the loopback grant, a listen(:0) server was not reachable: %s", granted)
	}
	refused := run("none", PortRange{})
	if !strings.Contains(refused, "bind ERR") {
		t.Fatalf("without the grant, the bind was not refused: %s", refused)
	}
	t.Logf("granted: %s; refused: %s", strings.TrimSpace(granted), strings.TrimSpace(refused))
}

func lookOrSkip(t *testing.T, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s not on PATH: %v", name, err)
	}
	return p
}
