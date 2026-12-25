package hc

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// isolate points every variable LoadConfig and TerminalID read at a temporary
// home, so no test can see the real core.
func isolate(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, name := range []string{"HC_SOCKET", "HC_SESSION", "HC_TERMINAL_ID", "HC_TERMINAL_SOCKET", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR"} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	t.Setenv("HOME", root)
	previous := runUserDir
	runUserDir = filepath.Join(root, "run-user")
	t.Cleanup(func() { runUserDir = previous })
	return root
}

func writeConfig(t *testing.T, directory, content string) {
	t.Helper()
	path := filepath.Join(directory, "herdr-core", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func load(t *testing.T) Config {
	t.Helper()
	config, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func TestLoadConfigFollowsHCSocketRules(t *testing.T) {
	root := isolate(t)
	want := func(socket string) {
		t.Helper()
		if got := load(t).Socket; got != socket {
			t.Fatalf("socket = %q, want %q", got, socket)
		}
	}
	want(filepath.Join(root, ".local", "state", "herdr-core", "default", "default.sock"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("HC_SESSION", "  work ")
	want(filepath.Join(root, "state", "herdr-core", "work", "work.sock"))

	user := filepath.Join(runUserDir, strconv.Itoa(os.Getuid()))
	if err := os.MkdirAll(user, 0o700); err != nil {
		t.Fatal(err)
	}
	want(filepath.Join(user, "herdr-core", "work.sock"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(root, "runtime"))
	want(filepath.Join(root, "runtime", "herdr-core", "work.sock"))

	writeConfig(t, filepath.Join(root, ".config"), `socket = "/from/config.sock"`)
	want("/from/config.sock")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg"))
	writeConfig(t, filepath.Join(root, "xdg"), "socket = \"/broken.sock\"\nnot toml")
	want(filepath.Join(root, "runtime", "herdr-core", "work.sock"))
	// hc's keys are case-sensitive, so it ignores these.
	writeConfig(t, filepath.Join(root, "xdg"), "SOCKET = \"/other.sock\"\nWait_Timeout = 600\nMACHINE_TIMEOUT = 600\n")
	want(filepath.Join(root, "runtime", "herdr-core", "work.sock"))
	if config := load(t); config.WaitTimeout != 180*time.Second || config.MachineTimeout != 30*time.Second {
		t.Fatalf("miscased keys were read: %+v", config)
	}
	writeConfig(t, filepath.Join(root, "xdg"), "wait_timeout = 600\nmachine_timeout = 2.5\nshell = [\"sh\"]\n")
	if config := load(t); config.WaitTimeout != 10*time.Minute || config.MachineTimeout != 30*time.Second {
		t.Fatalf("configured = %+v", config)
	}
	writeConfig(t, filepath.Join(root, "xdg"), "socket = \"/kept.sock\"\nwait_timeout = \"600\"\nmachine_timeout = 600\n")
	want("/kept.sock")
	if config := load(t); config.WaitTimeout != 180*time.Second || config.MachineTimeout != 10*time.Minute {
		t.Fatalf("beside a bad timeout = %+v", config)
	}
	writeConfig(t, filepath.Join(root, "xdg"), "socket = 5\nwait_timeout = 600\n")
	want(filepath.Join(root, "runtime", "herdr-core", "work.sock"))
	if config := load(t); config.SocketFromFile || config.WaitTimeout != 10*time.Minute {
		t.Fatalf("beside a bad socket = %+v", config)
	}
	writeConfig(t, filepath.Join(root, "xdg"), `socket = "/from/xdg.sock"`)
	want("/from/xdg.sock")
	t.Setenv("HC_SOCKET", "/from/env.sock")
	want("/from/env.sock")
}

func TestTerminalIDBelongsToTheCoreInUse(t *testing.T) {
	isolate(t)
	t.Setenv("HC_TERMINAL_ID", "t3")
	if got := TerminalID("/a.sock"); got != "t3" {
		t.Fatalf("without HC_TERMINAL_SOCKET: %q", got)
	}
	t.Setenv("HC_TERMINAL_SOCKET", "/a.sock")
	if got := TerminalID("/a.sock"); got != "t3" {
		t.Fatalf("own core: %q", got)
	}
	if got := TerminalID("/b.sock"); got != "" {
		t.Fatalf("another core got %q", got)
	}
}
