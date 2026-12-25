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
	script := "#!/bin/sh\n[ \"$*\" = schema ] || exit 1\necho \"$HC_SOCKET\" > '" + root + "/schema-socket'\necho \"${HERDR_MCP_BEARER_TOKEN+seen}\" > '" + root + "/schema-token'\ncat '" + fixture + "'\n"
	if err := os.WriteFile(filepath.Join(root, "hc"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"HC_SESSION", "HC_TERMINAL_ID", "HC_TERMINAL_SOCKET", "HERDR_MCP_DENY_METHODS", "HERDR_MCP_HC_ENABLE_METHODS"} {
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
func fakeCore(t *testing.T, socket string, feeds ...chan net.Conn) <-chan map[string]any {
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
						switch request["method"] {
						case "events.subscribe":
							result = `{"seq":0,"terminals":[{"address":"t3","pid":12}]}`
							if len(feeds) > 0 {
								feeds[0] <- conn
							}
						case "templates.list":
							result = `{"templates":[]}`
						case "terminal.run":
							result = `{"address":"t7"}`
						case "terminal.wait":
							result = `{"reason":"status","status":"idle"}`
						case "terminal.send":
							result = `{"started":true,"turn":0}`
						case "machine.exec":
							result = `{"stdout":"YTw+Jgo=","stderr":"","code":0}`
						case "terminal.read":
							result = `{"text":"building\n","complete":false,"why":"working"}`
						default:
							result = `{"terminals":[]}`
						}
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
	if err := mcp.AddSendingCustomMethod[*hcPoll, *hcPage](client, "events/poll"); err != nil {
		t.Fatal(err)
	}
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
	args := []string{"--backend", "hc"}
	if os.Getenv("TEST_HC_EVENTS") == "1" {
		args = append(args, "--experimental-events")
	}
	if err := runStdio(args); err != nil {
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
	for _, tool := range tools.Tools {
		names[tool.Name] = true
	}
	if got := session.InitializeResult().Instructions; got != hcInstructions {
		t.Fatalf("instructions = %q", got)
	}
	if !names["terminal_list"] || !names["terminal_send"] || names["server_stop"] {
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
	task := call("terminal_run", map[string]any{"argv": []string{"claude"}, "task": "fix it"})
	if task.IsError {
		t.Fatalf("terminal_run = %+v", task.Content[0])
	}
	seen("templates.list")
	seen("terminal.run")
	seen("terminal.wait")
	if params := seen("terminal.send"); params["text"] != "fix it" {
		t.Fatalf("terminal.send = %v", params)
	}
	// "machine" is this method's own argument, not classic's routing selector.
	if result := call("machine_connect", map[string]any{"machine": "box"}); result.IsError {
		t.Fatalf("machine_connect = %+v", result.Content[0])
	}
	if params := seen("machine.connect"); params["machine"] != "box" {
		t.Fatalf("machine.connect lost its argument: %v", params)
	}
	if result := call("machine_exec", map[string]any{"argv": []string{"cat"}, "input": "a<>&\n"}); result.IsError || result.StructuredContent == nil {
		t.Fatalf("machine_exec = %+v", result)
	}
	if params := seen("machine.exec"); params["input"] != "YTw+Jgo=" {
		t.Fatalf("machine.exec params = %v", params)
	}

	result := call("terminal_read", map[string]any{"terminal": "t7", "lines": 10})
	if result.IsError || result.StructuredContent != nil {
		t.Fatalf("terminal_read = %+v", result)
	}
	seen("terminal.read")
	var blocks []string
	for _, content := range result.Content {
		blocks = append(blocks, content.(*mcp.TextContent).Text)
	}
	want := []string{"building\n", "[incomplete: only the screen, no history, because its status is working; read again once that changes]"}
	if !slices.Equal(blocks, want) {
		t.Errorf("terminal_read = %q, want %q", blocks, want)
	}
}

// serveHC builds the runtime as `serve --backend hc` does, and lists the methods
// it offers.
func serveHC(ctx context.Context, t *testing.T, arguments ...string) (*runtimeBundle, *commonFlags, map[string]bool) {
	t.Helper()
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	common := addCommonFlags(flags)
	addBackendFlag(flags, common)
	if err := flags.Parse(append([]string{"--backend", "hc"}, arguments...)); err != nil {
		t.Fatal(err)
	}
	if err := selectBackend(flags, common); err != nil {
		t.Fatal(err)
	}
	bundle, err := buildRuntime(ctx, *common, false)
	if err != nil {
		t.Fatal(err)
	}
	methods := map[string]bool{}
	for _, method := range bundle.Server.Methods {
		methods[method.Method] = true
	}
	return bundle, common, methods
}

// serve builds the same runtime without stdio's identity, so it is its own
// caller, and an operator's deny list adds to hc's.
func TestServeBackendHCSendsItsOwnCallerAndHonoursItsPolicy(t *testing.T) {
	root := hcEnvironment(t)
	requests := fakeCore(t, filepath.Join(root, "hc.sock"))
	t.Setenv("HC_TERMINAL_ID", "t3")
	t.Setenv("HERDR_MCP_DENY_METHODS", "file.*")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bundle, common, methods := serveHC(ctx, t)
	if bundle.Machines != nil || common.schemaRefresh != 0 {
		t.Fatal("hc got classic machine routing or schema refresh")
	}
	if methods["file.write"] || methods["server.stop"] {
		t.Fatalf("the operator's deny list did not add to hc's: %v", methods)
	}
	if _, err := bundle.Queue.Call(ctx, "terminal.send", json.RawMessage(`{"terminal":"t7","text":"hi"}`)); err != nil {
		t.Fatal(err)
	}
	if params := (<-requests)["params"].(map[string]any); params["caller"] != fmt.Sprintf("herdr-mcp:%d", os.Getpid()) {
		t.Fatalf("serve caller: %v", params)
	}
}

// A deny setting written for something else must not turn on stopping the core
// or changing its machines.
func TestBackendHCDenySettingsOnlyAdd(t *testing.T) {
	guarded := []string{"server.stop", "server.restart", "machine.add", "machine.rename", "machine.rm"}
	for name, test := range map[string]struct {
		environment map[string]string
		arguments   []string
		offered     []string // of the guarded methods
		noFileWrite bool
		noSend      bool
	}{
		// The README's classic example is the classic default.
		"classic's deny value": {environment: map[string]string{"HERDR_MCP_DENY_METHODS": defaultDenyMethods}},
		"set but empty":        {environment: map[string]string{"HERDR_MCP_DENY_METHODS": ""}},
		"an unrelated flag":    {arguments: []string{"--deny-methods", "file.*"}, noFileWrite: true},
		"deny send":            {arguments: []string{"--deny-methods", "terminal.send"}, noSend: true},
		"one enabled": {
			environment: map[string]string{"HERDR_MCP_HC_ENABLE_METHODS": "server.stop"},
			offered:     []string{"server.stop"},
		},
		"no globs, and a deny pattern beats an enabled name": {
			environment: map[string]string{"HERDR_MCP_HC_ENABLE_METHODS": "server.*, server.stop"},
			arguments:   []string{"--deny-methods", "server.stop"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			hcEnvironment(t)
			for variable, value := range test.environment {
				t.Setenv(variable, value)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			bundle, _, methods := serveHC(ctx, t, test.arguments...)
			if test.noSend {
				if !methods["terminal.run"] || methods["terminal.send"] {
					t.Fatalf("tools = %v", methods)
				}
				for _, method := range bundle.Server.Methods {
					if method.Method == "terminal.run" {
						if _, ok := method.InputSchema["properties"].(map[string]any)["task"]; ok {
							t.Fatal("task bypasses denied terminal.send")
						}
					}
				}
			}
			for _, method := range guarded {
				if methods[method] != slices.Contains(test.offered, method) {
					t.Errorf("%s offered = %t", method, methods[method])
				}
			}
			if !methods["terminal.list"] || methods["file.write"] == test.noFileWrite {
				t.Errorf("tools = %v", methods)
			}
		})
	}
}

// hc before 0.1.23 starts its core with `hc schema`'s environment, which that
// core's terminals inherit.
func TestBackendHCKeepsItsBearerTokenFromHC(t *testing.T) {
	root := hcEnvironment(t)
	t.Setenv("HERDR_MCP_BEARER_TOKEN", "x")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveHC(ctx, t)
	seen, err := os.ReadFile(filepath.Join(root, "schema-token"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(seen)) != "" {
		t.Fatal("hc schema saw HERDR_MCP_BEARER_TOKEN")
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
	// As the commands build them, so --socket holds the classic socket.
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	common := addCommonFlags(flags)
	common.backend, common.outageGrace = "hc", -1
	bundle, err := buildRuntime(ctx, *common, false)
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

type hcPoll struct {
	mcp.ParamsBase
	Name      string            `json:"name"`
	Arguments map[string]string `json:"arguments"`
	Cursor    string            `json:"cursor,omitempty"`
}
type hcPage struct {
	mcp.ResultBase
	Cursor string `json:"cursor"`
	Events []struct {
		Data struct {
			Status string `json:"status"`
		} `json:"data"`
	} `json:"events"`
}

func TestStdioHCEvents(t *testing.T) {
	root := hcEnvironment(t)
	t.Setenv("TEST_HC_EVENTS", "1")
	feeds := make(chan net.Conn, 1)
	fakeCore(t, filepath.Join(root, "hc.sock"), feeds)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session := startStdioHC(ctx, t)
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name == "events_subscribe" {
			t.Fatal(tool.Name)
		}
	}
	p := &hcPoll{Name: "terminal.status", Arguments: map[string]string{"terminal": "t3"}}
	poll := func() *hcPage {
		page, err := mcp.CallCustomMethod[*hcPoll, *hcPage](ctx, session, "events/poll", p)
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	first := poll()
	if first.Cursor == "" || len(first.Events) != 0 {
		t.Fatal(first)
	}
	p.Cursor = first.Cursor
	select {
	case conn := <-feeds:
		fmt.Fprintln(conn, `{"jsonrpc":"2.0","method":"event","params":{"type":"status","seq":1,"terminal":"t3","data":{"status":{"state":"blocked"}}}}`)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for {
		if page := poll(); len(page.Events) > 0 {
			if page.Events[0].Data.Status != "blocked" {
				t.Fatal(page)
			}
			return
		}
	}
}
