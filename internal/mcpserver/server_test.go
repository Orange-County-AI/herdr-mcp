package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/execution-associates/herdr-mcp/internal/hc"
	"github.com/execution-associates/herdr-mcp/internal/herdr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const bridgeSchema = `{
  "protocol": 20,
  "schema_version": 1,
  "schemas": {
    "request": {
      "oneOf": [{
        "properties": {
          "method": {"const": "pane.read"},
          "params": {"$ref": "#/schemas/request/$defs/PaneReadParams"}
        }
      }],
      "$defs": {
        "PaneReadParams": {
          "type": "object",
          "properties": {"pane_id": {"type": "string"}},
          "required": ["pane_id"]
        }
      }
    }
  }
}`

func TestDynamicToolBridgesToSocket(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "herdr.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	requestSeen := make(chan map[string]any, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		line, _ := bufio.NewReader(conn).ReadBytes('\n')
		var request map[string]any
		_ = json.Unmarshal(line, &request)
		requestSeen <- request
		_, _ = fmt.Fprintln(conn, `{"id":"bridge","result":{"type":"pane_read","read":{"text":"hello"}}}`)
	}()

	schema, err := herdr.ParseSchema([]byte(bridgeSchema))
	if err != nil {
		t.Fatal(err)
	}
	server, err := New(Options{Schema: schema, Client: &herdr.Client{SocketPath: socket}, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	ctx := context.Background()
	serverSession, err := server.MCP.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "test"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clientSession.Close()

	tools, err := clientSession.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 1 || tools.Tools[0].Name != "pane_read" {
		t.Fatalf("tools = %+v", tools.Tools)
	}
	// A tool says what its method's name says it changes, hc's names included.
	if !tools.Tools[0].Annotations.ReadOnlyHint {
		t.Fatalf("pane_read annotations = %+v", tools.Tools[0].Annotations)
	}
	for method, want := range map[string]bool{
		"doc.set": true, "file.write": true, "machine.exec": true, "terminal.interrupt": true, "terminal.keys": true,
		"terminal.kill": true, "terminal.rm": true, "terminal.run": true, "terminal.send": true,
		"machine.connect": false, "machine.list": false, "server.status": false,
		"terminal.list": false, "terminal.put": false, "terminal.wait": false,
	} {
		hint := annotations(method).DestructiveHint
		if got := hint != nil && *hint; got != want {
			t.Errorf("%s destructive = %v, want %v", method, got, want)
		}
	}
	if !annotations("server.status").ReadOnlyHint {
		t.Errorf("server.status is not read-only")
	}
	// A wait removes a finished terminal started with rm.
	if wait := annotations("terminal.wait"); wait.ReadOnlyHint || wait.IdempotentHint {
		t.Errorf("terminal.wait is advertised as read-only or idempotent")
	}
	result, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "pane_read",
		Arguments: map[string]any{"pane_id": "p1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("tool result = %+v", result)
	}
	structured, ok := result.StructuredContent.(map[string]any)
	if !ok || structured["type"] != "pane_read" {
		t.Fatalf("structured result = %#v", result.StructuredContent)
	}
	request := <-requestSeen
	if request["method"] != "pane.read" {
		t.Fatalf("socket method = %v", request["method"])
	}
}

type fixedResult string

func (r fixedResult) Call(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(r), nil
}

func TestResultObjectReachesTheClientAsSent(t *testing.T) {
	call := func(result string) *mcp.CallToolResult {
		server := &Server{Client: fixedResult(result)}
		return server.dispatch(context.Background(), "doc.get", map[string]any{"type": "object"}, nil)
	}
	encoded, err := json.Marshal(call(`{"id":9007199254740993}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"structuredContent":{"id":9007199254740993}`) {
		t.Fatalf("result = %s", encoded)
	}
	if !call(`[1]`).IsError {
		t.Fatal("a non-object result was accepted")
	}

	// Arguments reach the backend unrounded too.
	input := map[string]any{"type": "object", "properties": map[string]any{
		"id":    map[string]any{"type": "integer"},
		"level": map[string]any{"enum": []any{float64(1), float64(2)}},
		"rows":  map[string]any{"type": "integer"},
		"cols":  map[string]any{"type": "integer"},
		"value": map[string]any{},
	}}
	transport := &recordingTransport{}
	server := &Server{Client: transport}
	server.dispatch(context.Background(), "doc.set", input, json.RawMessage(`{"id":9007199254740993,"level":2,"rows":100.0,"cols":1e2,"value":{"ids":[9007199254740993,1e2]}}`))
	want := []string{`doc.set {"cols":100,"id":9007199254740993,"level":2,"rows":100,"value":{"ids":[9007199254740993,100]}}`}
	if !slices.Equal(transport.methods, want) {
		t.Fatalf("sent = %q", transport.methods)
	}
}

func TestErrorResultAddsKindAndHintOnlyWhenSent(t *testing.T) {
	for _, test := range []struct {
		err  error
		want string
	}{
		{
			// Wrapped, as an agent method's enriched error is.
			fmt.Errorf("%w; more", &herdr.APIError{Message: "no terminal t9", Kind: "not_found", Hint: "see hc ls"}),
			`{"error":"no terminal t9; more","hint":"see hc ls","kind":"not_found","method":"terminal.get"}`,
		},
		{
			&herdr.APIError{Message: "boom", Kind: "internal"},
			`{"error":"boom","kind":"internal","method":"terminal.get"}`,
		},
		{
			&herdr.APIError{Message: "t7 is blocked", Kind: "blocked", Hint: "answer it, or --force"},
			`{"error":"t7 is blocked","hint":"answer it, or --force","kind":"blocked","method":"terminal.get"}` +
				"\n[next block]\nA person decides this. Use force or terminal_keys only when your user tells you the answer.",
		},
		// Classic Herdr's errors and the bridge's own.
		{&herdr.APIError{Code: "pane_not_found", Message: "gone"}, `{"error":"pane_not_found: gone","method":"terminal.get"}`},
		{fmt.Errorf("the outcome is unknown"), `{"error":"the outcome is unknown","method":"terminal.get"}`},
	} {
		var blocks []string
		for _, content := range errorResult("terminal.get", test.err).Content {
			blocks = append(blocks, content.(*mcp.TextContent).Text)
		}
		if got := strings.Join(blocks, "\n[next block]\n"); got != test.want {
			t.Errorf("result = %s, want %s", got, test.want)
		}
	}
}

// bridgeSchemaWithLinkResolve is bridgeSchema plus one method, at the SAME
// protocol number. This is the production failure in miniature: Herdr 0.9.1
// added pane.link.resolve inside protocol 22, so a bridge comparing only
// protocols served the old tool list while reporting itself healthy.
const bridgeSchemaWithLinkResolve = `{
  "protocol": 20,
  "schema_version": 1,
  "schemas": {
    "request": {
      "oneOf": [{
        "properties": {
          "method": {"const": "pane.read"},
          "params": {"$ref": "#/schemas/request/$defs/PaneReadParams"}
        }
      }, {
        "properties": {
          "method": {"const": "pane.link.resolve"},
          "params": {"$ref": "#/schemas/request/$defs/PaneLinkResolveParams"}
        }
      }],
      "$defs": {
        "PaneReadParams": {
          "type": "object",
          "properties": {"pane_id": {"type": "string"}},
          "required": ["pane_id"]
        },
        "PaneLinkResolveParams": {
          "type": "object",
          "properties": {"pane_id": {"type": "string"}},
          "required": ["pane_id"]
        }
      }
    }
  }
}`

func TestReloadPicksUpAMethodAddedWithinOneProtocol(t *testing.T) {
	before, err := herdr.ParseSchema([]byte(bridgeSchema))
	if err != nil {
		t.Fatal(err)
	}
	after, err := herdr.ParseSchema([]byte(bridgeSchemaWithLinkResolve))
	if err != nil {
		t.Fatal(err)
	}
	if before.Protocol != after.Protocol {
		t.Fatalf("fixture protocols differ (%d, %d); the point is that they do not", before.Protocol, after.Protocol)
	}
	if before.Digest == after.Digest {
		t.Fatal("digests match for different documents; drift would be undetectable")
	}

	server, err := New(Options{Schema: before, Client: &recordingTransport{}, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if server.ToolCount() != 1 {
		t.Fatalf("tools before reload = %d, want 1", server.ToolCount())
	}

	added, removed, err := server.Reload(after)
	if err != nil {
		t.Fatal(err)
	}
	if len(added) != 1 || added[0] != "pane_link_resolve" {
		t.Fatalf("added = %v", added)
	}
	if len(removed) != 0 {
		t.Fatalf("removed = %v", removed)
	}
	if server.ToolCount() != 2 {
		t.Fatalf("tools after reload = %d, want 2", server.ToolCount())
	}
}

func TestReloadRemovesToolsTheNewSchemaDropped(t *testing.T) {
	before, err := herdr.ParseSchema([]byte(bridgeSchemaWithLinkResolve))
	if err != nil {
		t.Fatal(err)
	}
	after, err := herdr.ParseSchema([]byte(bridgeSchema))
	if err != nil {
		t.Fatal(err)
	}
	server, err := New(Options{Schema: before, Client: &recordingTransport{}, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	added, removed, err := server.Reload(after)
	if err != nil {
		t.Fatal(err)
	}
	if len(added) != 0 || len(removed) != 1 || removed[0] != "pane_link_resolve" {
		t.Fatalf("added = %v, removed = %v", added, removed)
	}
	if server.ToolCount() != 1 {
		t.Fatalf("tools = %d, want 1", server.ToolCount())
	}
}

// Routing must be reflected in the schemas clients see, and machine_list must
// exist, or a caller has no way to discover what "machine" accepts.
func TestMachineRoutingAddsTheArgumentAndTheDiscoveryTool(t *testing.T) {
	schema, err := herdr.ParseSchema([]byte(bridgeSchema))
	if err != nil {
		t.Fatal(err)
	}
	server, err := New(Options{
		Schema:   schema,
		Client:   &recordingTransport{},
		Version:  "test",
		Machines: &stubRouter{caller: &recordingTransport{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	properties, _ := server.Methods[0].InputSchema["properties"].(map[string]any)
	if _, ok := properties["machine"]; ok {
		t.Fatal("Methods carries the injected schema; it should stay the raw Herdr one")
	}
	if server.ToolCount() != 1 {
		t.Fatalf("socket tools = %d, want 1", server.ToolCount())
	}
	result := server.listMachines(context.Background())
	if result.IsError {
		t.Fatalf("machine_list failed: %v", result.Content)
	}
	structured, ok := result.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("machine_list structured content = %T", result.StructuredContent)
	}
	if _, ok := structured["machines"]; !ok {
		t.Fatalf("machine_list result = %v", structured)
	}
}

func TestDenySendRemovesTask(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "hc")
	fixture, err := filepath.Abs("../hc/testdata/openrpc.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("#!/bin/sh\ncat '"+fixture+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	schema, _, err := hc.LoadSchema(context.Background(), binary)
	if err != nil {
		t.Fatal(err)
	}
	server, err := New(Options{Schema: schema, Client: &recordingTransport{}, Deny: []string{"terminal.send"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range server.Methods {
		if method.Method == "terminal.run" {
			if method.InputSchema["properties"].(map[string]any)["task"] != nil {
				t.Fatal("task bypasses denied terminal.send")
			}
			return
		}
	}
	t.Fatal("terminal.run missing")
}
