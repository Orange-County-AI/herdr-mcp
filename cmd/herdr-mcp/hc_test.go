package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// hcEnvironment isolates a test from the real hc: every path hc or the bridge
// reads is temporary, and the only hc on PATH is a script printing the fixture.
func hcEnvironment(t *testing.T) string {
	t.Helper()
	// Not t.TempDir: a socket path must stay under 104 bytes on macOS.
	root, err := os.MkdirTemp("", "hc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	fixture, err := filepath.Abs("../../internal/hc/testdata/openrpc.json")
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n[ \"$*\" = schema ] || exit 1\necho \"$HC_SOCKET\" > '" + root + "/schema-socket'\ncat '" + fixture + "'\n"
	if err := os.WriteFile(filepath.Join(root, "hc"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"HC_SESSION", "HC_TERMINAL_ID", "HC_TERMINAL_SOCKET", "HERDR_MCP_DENY_METHODS"} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR", "XDG_CACHE_HOME"} {
		t.Setenv(name, root)
	}
	t.Setenv("HC_SOCKET", filepath.Join(root, "hc.sock"))
	t.Setenv("HERDR_SOCKET_PATH", filepath.Join(root, "classic.sock"))
	t.Setenv("PATH", root+":/usr/bin:/bin")
	return root
}

// fakeCore answers hello and every other request, reporting the latter.
func fakeCore(t *testing.T, socket string) <-chan map[string]any {
	t.Helper()
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	requests := make(chan map[string]any, 32)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				for {
					line, err := reader.ReadBytes('\n')
					if err != nil {
						return
					}
					var request map[string]any
					_ = json.Unmarshal(line, &request)
					result := `{"generation":1,"version":"test"}`
					if request["method"] != "hello" {
						requests <- request
						result = `{"terminals":[]}`
					}
					_, _ = fmt.Fprintf(conn, `{"jsonrpc":"2.0","id":%q,"result":%s}`+"\n", request["id"], result)
				}
			}()
		}
	}()
	return requests
}

func startStdioHC(ctx context.Context, t *testing.T) *mcp.ClientSession {
	t.Helper()
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStdioHCProcess$")
	command.Env = append(os.Environ(), "HERDR_MCP_STDIO_HC_TEST_HELPER=1")
	command.Stderr = os.Stderr
	client := mcp.NewClient(&mcp.Implementation{Name: "stdio-test", Version: "test"}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: command, TerminateDuration: time.Second}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func TestStdioHCProcess(t *testing.T) {
	if os.Getenv("HERDR_MCP_STDIO_HC_TEST_HELPER") != "1" {
		return
	}
	if err := runStdio([]string{"--backend", "hc"}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// The reported problem: with hc running, the bridge offered no way to list or
// drive an hc terminal.
func TestStdioBackendHC(t *testing.T) {
	root := hcEnvironment(t)
	requests := fakeCore(t, filepath.Join(root, "hc.sock"))
	t.Setenv("HC_TERMINAL_ID", "t3")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	session := startStdioHC(ctx, t)

	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	var destructive []string
	for _, tool := range tools.Tools {
		names[tool.Name] = true
		if hint := tool.Annotations.DestructiveHint; hint != nil && *hint {
			destructive = append(destructive, tool.Name)
		}
		if tool.Name == "server_status" && !tool.Annotations.ReadOnlyHint {
			t.Errorf("server_status is not read-only")
		}
		// A wait removes a finished terminal started with rm.
		if tool.Name == "terminal_wait" && (tool.Annotations.ReadOnlyHint || tool.Annotations.IdempotentHint) {
			t.Errorf("terminal_wait is advertised as read-only or idempotent")
		}
	}
	slices.Sort(destructive)
	want := []string{
		"doc_set", "file_write", "machine_exec", "terminal_interrupt", "terminal_keys",
		"terminal_kill", "terminal_rm", "terminal_run", "terminal_send",
	}
	if !slices.Equal(destructive, want) {
		t.Errorf("destructive = %v", destructive)
	}
	if got := session.InitializeResult().Instructions; got != hcInstructions {
		t.Fatalf("instructions = %q", got)
	}
	if !names["terminal_list"] || !names["terminal_send"] || names["server_stop"] || names["machine_list_sessions"] {
		t.Fatalf("tools = %v", names)
	}
	call := func(name string, arguments map[string]any) *mcp.CallToolResult {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: arguments})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	seen := func(method string) map[string]any {
		t.Helper()
		select {
		case request := <-requests:
			if request["method"] != method || request["jsonrpc"] != "2.0" {
				t.Fatalf("request = %v, want %s", request, method)
			}
			params, _ := request["params"].(map[string]any)
			return params
		case <-ctx.Done():
			t.Fatalf("%s never reached hc", method)
			return nil
		}
	}

	if result := call("terminal_list", nil); result.IsError {
		t.Fatalf("terminal_list = %+v", result.Content[0])
	}
	if params := seen("terminal.list"); params["caller"] != nil {
		t.Fatalf("terminal.list takes no caller: %v", params)
	}
	call("terminal_send", map[string]any{"terminal": "t7", "text": "hi"})
	if params := seen("terminal.send"); params["caller"] != "t3" {
		t.Fatalf("stdio did not fill caller: %v", params)
	}
	refused := call("terminal_send", map[string]any{"terminal": "t7", "text": "hi", "caller": "t9"})
	if !refused.IsError || !strings.Contains(refused.Content[0].(*mcp.TextContent).Text, `\"caller\" is not accepted`) {
		t.Fatalf("a client's caller was not refused: %+v", refused.Content[0])
	}
	// "machine" is this method's own argument, not classic's routing selector.
	if result := call("machine_connect", map[string]any{"machine": "box"}); result.IsError {
		t.Fatalf("machine_connect = %+v", result.Content[0])
	}
	if params := seen("machine.connect"); params["machine"] != "box" {
		t.Fatalf("machine.connect lost its argument: %v", params)
	}
}

// serve builds the same runtime without stdio's identity, so it is its own
// caller, and an operator's deny list replaces hc's.
func TestServeBackendHCSendsItsOwnCallerAndHonoursItsPolicy(t *testing.T) {
	root := hcEnvironment(t)
	requests := fakeCore(t, filepath.Join(root, "hc.sock"))
	t.Setenv("HC_TERMINAL_ID", "t3")
	t.Setenv("HERDR_MCP_DENY_METHODS", "file.*")
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	common := addCommonFlags(flags)
	addBackendFlag(flags, common)
	if err := flags.Parse([]string{"--backend", "hc"}); err != nil {
		t.Fatal(err)
	}
	if err := selectBackend(flags, common); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bundle, err := buildRuntime(ctx, *common, false)
	if err != nil {
		t.Fatal(err)
	}
	if bundle.Machines != nil || common.schemaRefresh != 0 {
		t.Fatal("hc got classic machine routing or schema refresh")
	}
	methods := map[string]bool{}
	for _, method := range bundle.Server.Methods {
		methods[method.Method] = true
	}
	if methods["file.write"] || !methods["server.stop"] {
		t.Fatalf("the operator's deny list did not replace hc's: %v", methods)
	}
	if _, err := bundle.Queue.Call(ctx, "terminal.send", json.RawMessage(`{"terminal":"t7","text":"hi"}`)); err != nil {
		t.Fatal(err)
	}
	if params := (<-requests)["params"].(map[string]any); params["caller"] != fmt.Sprintf("herdr-mcp:%d", os.Getpid()) {
		t.Fatalf("serve caller: %v", params)
	}
}

func TestBackendHCRefusesWhatItCannotDo(t *testing.T) {
	hcEnvironment(t)
	for want, arguments := range map[string][]string{
		"--backend must be herdr or hc": {"--backend", "tmux"},
		"--socket; set HC_SOCKET":       {"--backend", "hc", "--socket", "/tmp/x.sock"},
		"--herdr-bin; put hc on PATH":   {"--backend", "hc", "--herdr-bin", "herdr"},
		"does not use --machines":       {"--backend", "hc", "--machines=false"},
		"does not use --machine-idle":   {"--backend", "hc", "--machine-idle", "1m"},
		"does not use --schema-refresh": {"--backend", "hc", "--schema-refresh", "0"},
		"--experimental-events":         {"--backend", "hc", "--experimental-events"},
	} {
		if err := runStdio(arguments); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: error = %v, want %q", arguments, err, want)
		}
	}
}

// hc drops its whole config file for one bad value the bridge never reads, so a
// socket from that file is named to `hc schema`. A default path is not: a core
// started with HC_SOCKET hands it to its terminals, over their HC_SESSION.
func TestBackendHCPassesOnlyAConfigSocketToHCSchema(t *testing.T) {
	root := hcEnvironment(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	check := func(passed, socket string) {
		t.Helper()
		os.Unsetenv("HC_SOCKET") // hcEnvironment restores it
		bundle, err := buildRuntime(ctx, commonFlags{backend: "hc"}, false)
		if err != nil {
			t.Fatal(err)
		}
		asked, err := os.ReadFile(filepath.Join(root, "schema-socket"))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(asked)); got != passed || bundle.Client.Socket() != socket {
			t.Fatalf("hc schema got HC_SOCKET %q, want %q; calls go to %q, want %q", got, passed, bundle.Client.Socket(), socket)
		}
	}
	check("", filepath.Join(root, "herdr-core", "default.sock"))

	other := filepath.Join(root, "other.sock")
	if err := os.MkdirAll(filepath.Join(root, "herdr-core"), 0o700); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf("socket = %q\nshell = \"sh\"\n", other)
	if err := os.WriteFile(filepath.Join(root, "herdr-core", "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	check(other, other)
}

func TestBackendHCNeverFallsBackToClassic(t *testing.T) {
	root := hcEnvironment(t)
	classic := fakeCore(t, filepath.Join(root, "classic.sock"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bundle, err := buildRuntime(ctx, commonFlags{backend: "hc", outageGrace: -1}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bundle.Queue.Call(ctx, "terminal.list", nil); err == nil || !strings.Contains(err.Error(), "hc.sock") {
		t.Fatalf("error = %v, want the unreachable hc socket", err)
	}
	if len(classic) != 0 {
		t.Fatalf("classic Herdr received %v", <-classic)
	}
}
