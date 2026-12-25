// A first start has no proxy log yet. Measuring the log must not let the shell's own failed redirect
// ("proxy-<port>.log: No such file or directory") reach stderr: the install skill relays anything
// start-proxy.sh prints on stderr as a "Log error", so a working first install looked broken (#837).
package plugin

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestFirstStartWritesNoLogErrorToStderr(t *testing.T) {
	e := newHealEnv(t)
	e.write(map[string]any{}, nil)
	e.recordInstall(afterFlag)
	requireTool(t, "bash")
	fake := filepath.Join(t.TempDir(), "fake-proxy")
	if err := os.WriteFile(fake, []byte("#!/usr/bin/env bash\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(e.state, "proxy-"+e.port+".log")
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("the log must not exist before the first start: %v", err)
	}
	cmd := exec.Command("bash", filepath.Join(scriptsDir(t), "start-proxy.sh"))
	cmd.Dir = e.proj
	cmd.Env = append(sandboxEnv(t), "HOME="+e.home, "CLAUDE_CONFIG_DIR="+filepath.Join(e.home, ".claude"),
		"CLAUDE_PROJECT_DIR="+e.proj, "CONTEXT_GURU_STATE="+e.state, "CONTEXT_GURU_BIN="+fake,
		"CONTEXT_GURU_HEALTH_BUDGET=1", "CLAUDE_PLUGIN_OPTION_PORT="+e.port, "ANTHROPIC_BASE_URL="+e.url,
		"TMPDIR="+t.TempDir())
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 0 {
			t.Fatalf("start-proxy.sh must exit 0, got %v: %s", err, stderr.String())
		}
	}
	for _, bad := range []string{"No such file or directory", "proxy-" + e.port + ".log:"} {
		if strings.Contains(stderr.String(), bad) {
			t.Errorf("the first start printed %q on stderr (stdout %q)", stderr.String(), stdout.String())
		}
	}
	if _, err := os.Stat(logPath); err != nil {
		t.Errorf("the first start should have created the proxy log: %v", err)
	}
}
