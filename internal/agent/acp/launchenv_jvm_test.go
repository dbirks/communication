package acp

import (
	"path/filepath"
	"strings"
	"testing"
)

// A JVM reads user.home from the passwd entry and java.io.tmpdir from /tmp,
// neither of which the agent's sandbox grants; LaunchEnv must point both at
// the unit's HOME and TMPDIR (JVM proof 1: Gradle failed to start in every
// production chat).
func TestLaunchEnvPointsTheJVMAtTheGrantedDirectories(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	scratch := filepath.Join(root, "scratch")
	env, err := LaunchEnv(EnvRequest{Home: home, Scratch: scratch})
	if err != nil {
		t.Fatalf("LaunchEnv: %v", err)
	}
	got := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		got[k] = v
	}
	tmp := filepath.Join(scratch, "tmp")
	if got["TMPDIR"] != tmp {
		t.Fatalf("TMPDIR = %q, want %q", got["TMPDIR"], tmp)
	}
	if want := filepath.Join(home, ".gradle"); got["GRADLE_USER_HOME"] != want {
		t.Errorf("GRADLE_USER_HOME = %q, want %q", got["GRADLE_USER_HOME"], want)
	}
	if want := "-Duser.home=" + home + " -Djava.io.tmpdir=" + tmp; got["JAVA_TOOL_OPTIONS"] != want {
		t.Errorf("JAVA_TOOL_OPTIONS = %q, want %q", got["JAVA_TOOL_OPTIONS"], want)
	}
}

func TestLaunchEnvSkipsJVMOptionsForAPathWithSpaces(t *testing.T) {
	home := filepath.Join(t.TempDir(), "my home")
	env, err := LaunchEnv(EnvRequest{Home: home})
	if err != nil {
		t.Fatalf("LaunchEnv: %v", err)
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "JAVA_TOOL_OPTIONS=") || strings.HasPrefix(kv, "GRADLE_USER_HOME=") {
			t.Errorf("unexpected %q for a home with a space", kv)
		}
	}
}
