package hc

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/execution-associates/herdr-mcp/internal/herdr"
)

func TestSchemaBecomesStandaloneTools(t *testing.T) {
	data, err := os.ReadFile("testdata/openrpc.json")
	if err != nil {
		t.Fatal(err)
	}
	schema, takesCaller, err := parseSchema(data)
	if err != nil {
		t.Fatal(err)
	}
	methods, err := schema.Methods(nil, strings.Split(DefaultDenyMethods, ","))
	if err != nil {
		t.Fatal(err)
	}
	tools := map[string]herdr.MethodDefinition{}
	for _, method := range methods {
		tools[method.ToolName] = method
		input, _ := json.Marshal(method.InputSchema)
		if strings.Contains(string(input), `"caller"`) || strings.Contains(string(input), "components") {
			t.Fatalf("%s input = %s", method.Method, input)
		}
	}
	for _, name := range []string{"hello", "rpc_discover", "server_stop", "server_restart", "machine_add", "machine_rename", "machine_rm", "events_subscribe", "terminal_attach", "terminal_put_begin"} {
		if _, present := tools[name]; present {
			t.Fatalf("%s should be left out", name)
		}
	}
	for _, name := range []string{"terminal_put", "terminal_list", "machine_exec", "file_write"} {
		if _, present := tools[name]; !present {
			t.Fatalf("%s is missing", name)
		}
	}
	// No deny list brings back what a plain connection cannot serve.
	all, err := schema.Methods(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range all {
		if method.Method == "events.subscribe" || method.Method == "terminal.attach" || method.Method == "terminal.put_begin" {
			t.Fatalf("%s was generated", method.Method)
		}
	}
	definitions, _ := tools["terminal_run"].InputSchema["$defs"].(map[string]any)
	if len(definitions) != 1 || definitions["InitialSize"] == nil {
		t.Fatalf("terminal.run definitions = %v, want InitialSize alone", definitions)
	}
	if tools["terminal_list"].InputSchema["$defs"] != nil {
		t.Fatal("terminal.list carries definitions it does not reference")
	}
	required, _ := tools["terminal_send"].InputSchema["required"].([]any)
	if !slices.Equal(required, []any{"terminal", "text"}) {
		t.Fatalf("terminal.send required = %v", required)
	}
	for _, method := range []string{"terminal.run", "terminal.send", "terminal.wait", "terminal.kill"} {
		if !takesCaller[method] {
			t.Fatalf("%s takes a caller", method)
		}
	}
	if takesCaller["terminal.list"] || takesCaller["terminal.interrupt"] {
		t.Fatalf("takesCaller = %v", takesCaller)
	}
	if schema.Protocol != 1 || schema.Descriptions["terminal.list"] == "" {
		t.Fatalf("protocol = %d, descriptions = %v", schema.Protocol, schema.Descriptions)
	}
}
