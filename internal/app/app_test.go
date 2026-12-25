package app

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func client(t *testing.T, o Options, script string) *mcp.ClientSession {
	t.Helper()
	root := t.TempDir()
	o.Binary = filepath.Join(root, "fake-app")
	t.Setenv("HERDR_MCP_APP", o.Binary)
	if script != "" {
		if err := os.WriteFile(o.Binary, []byte("#!/bin/sh\n"+script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	impl := &mcp.Implementation{Name: "test", Version: "test"}
	server := mcp.NewServer(impl, nil)
	Register(server, o)
	c, s := mcp.NewInMemoryTransports()
	ss, err := server.Connect(t.Context(), s, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	session, err := mcp.NewClient(impl, nil).Connect(t.Context(), c, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func call(t *testing.T, c *mcp.ClientSession, verb string, args any, wantError bool) mcp.Content {
	t.Helper()
	result, err := c.CallTool(t.Context(), &mcp.CallToolParams{Name: "herdr_app_" + verb, Arguments: args})
	if err != nil || result.IsError != wantError {
		t.Fatalf("%s: %+v, %v", verb, result, err)
	}
	return result.Content[0]
}

func TestRefused(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "called")
	t.Setenv("MARKER", marker)
	c := client(t, Options{}, `touch "$MARKER"`)
	for _, name := range []string{"layout.set", "terminal.send_key", "space.close", "future.command"} {
		call(t, c, "do", map[string]any{"command": name}, true)
	}
	for _, key := range []string{"mod", "future", "argv", "task"} {
		call(t, c, "do", map[string]any{"command": "tab.new", "args": map[string]any{key: "demo"}}, true)
	}
	for _, key := range []string{"argv", "task"} {
		args := map[string]any{"command": "space.rename", "args": map[string]any{key: "demo"}}
		if got := call(t, c, "do", args, true).(*mcp.TextContent).Text; !strings.Contains(got, "accepted arguments: [id name]") {
			t.Fatal(got)
		}
	}
	call(t, c, "shot", map[string]string{"file": "demo"}, true)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("ran app")
	}
}

func TestCommands(t *testing.T) {
	c := client(t, Options{Run: true}, `
case "$1" in
 commands) echo '[{"name":"future"}]' ;;
 do) printf '%s\n' "$@" ;;
esac`)
	var catalogue struct {
		Commands []struct{ Name string }
		Allowed  map[string][]string
	}
	data := call(t, c, "commands", nil, false).(*mcp.TextContent).Text
	if err := json.Unmarshal([]byte(data), &catalogue); err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"space.new":     {"name", "folder", "tab", "machine", "focus", "argv"},
		"space.rename":  {"id", "name"},
		"space.move":    {"id", "index"},
		"space.select":  {"index", "id"},
		"space.next":    {},
		"space.prev":    {},
		"tab.new":       {"name", "space", "folder", "focus", "argv"},
		"tab.rename":    {"id", "name"},
		"tab.move":      {"id", "index", "by"},
		"tab.select":    {"index", "id"},
		"tab.settle":    {"id"},
		"tab.unsettle":  {"id"},
		"tab.next":      {},
		"tab.prev":      {},
		"pane.split":    {"direction", "pane", "argv"},
		"pane.zoom":     {"pane"},
		"pane.rename":   {"pane", "name"},
		"pane.focus":    {"pane", "terminal"},
		"pane.go":       {"direction"},
		"pane.resize":   {"direction", "pane", "px"},
		"pane.swap":     {"direction", "pane", "target"},
		"terminal.open": {"folder", "place", "name", "argv"},
		"terminal.show": {"terminal", "pane"},
		"agent.focus":   {"terminal"},
		"agent.select":  {"index"},
		"agent.next":    {},
		"agent.prev":    {},
		"layout.switch": {"name"},
		"layout.show":   {"id"},
		"layout.hide":   {"id"},
		"layout.toggle": {"id"},
		"layout.resize": {"id", "px", "weight"},
		"layout.select": {"stack", "child"},
	}
	if len(catalogue.Commands) != 1 || catalogue.Commands[0].Name != "future" || !reflect.DeepEqual(catalogue.Allowed, want) {
		t.Fatal(data)
	}
	args := map[string]any{"command": "tab.new", "args": map[string]any{"name": "a b"}}
	if got := call(t, c, "do", args, false).(*mcp.TextContent).Text; got != "do\ntab.new\n{\"name\":\"a b\"}\n" {
		t.Fatal(got)
	}
}

func TestNullArgs(t *testing.T) {
	c := client(t, Options{}, `printf '%s' "$3"`)
	args := map[string]any{"command": "space.next", "args": nil}
	if got := call(t, c, "do", args, false).(*mcp.TextContent).Text; got != "{}" {
		t.Fatal(got)
	}
}

func TestFailures(t *testing.T) {
	for _, tc := range []struct{ verb, script, want string }{
		{"ls", "", "install the Herdr desktop app or set HERDR_MCP_APP to its path"},
		{"status", "echo 'no Herdr window at /demo' >&2; exit 1", "no Herdr window at /demo"},
		{"do", `echo '{"error":"bad tab"}'; echo fallback >&2; exit 1`, "bad tab"},
		{"ls", "echo stdout; echo stderr >&2; exit 1", "stderr"},
		{"ls", "echo stdout; exit 1", "stdout"},
		{"ls", "exit 3", "exit status 3"},
		{"do", "exec sleep 2", "tab.new may still have happened. Check herdr_app_ls and herdr_app_status before repeating it."},
		{"ls", "exec sleep 2", "herdr-app ls gave no answer within 100ms"},
	} {
		c := client(t, Options{Timeout: 100 * time.Millisecond}, tc.script)
		var args any
		if tc.verb == "do" {
			args = map[string]string{"command": "tab.new"}
		}
		got := call(t, c, tc.verb, args, true).(*mcp.TextContent).Text
		if !strings.Contains(got, tc.want) {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

func TestShot(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "path")
	t.Setenv("MARKER", marker)
	for script, want := range map[string]string{
		`printf '\211PNG\r\n\032\nabc' > "$2"`: "",
		"true":                                 "saved no screenshot",
		`echo invalid > "$2"`:                  "isn't a PNG",
		"exit 2":                               "exit status 2",
	} {
		c := client(t, Options{}, `printf %s "$2" > "$MARKER"
`+script)
		got := call(t, c, "shot", nil, want != "")
		if want != "" {
			if !strings.Contains(got.(*mcp.TextContent).Text, want) {
				t.Errorf("%+v", got)
			}
		} else if img := got.(*mcp.ImageContent); img.MIMEType != "image/png" || !bytes.Equal(img.Data, []byte("\x89PNG\r\n\x1a\nabc")) {
			t.Errorf("%+v", img)
		}
		path, err := os.ReadFile(marker)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Dir(string(path))); !os.IsNotExist(err) {
			t.Fatal("shot folder remains")
		}
	}
}

func TestChildKeepsOutputOpen(t *testing.T) {
	c := client(t, Options{Timeout: 100 * time.Millisecond}, `sleep 1 &
printf '%s' '{"ok":true}'`)
	if got := call(t, c, "ls", nil, false).(*mcp.TextContent).Text; got != `{"ok":true}` {
		t.Fatal(got)
	}
}
