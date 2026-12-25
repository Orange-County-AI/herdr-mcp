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
	var fixture struct {
		Methods []struct{ Name, Description string }
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	for _, method := range fixture.Methods {
		got := schema.Descriptions[method.Name]
		switch method.Name {
		case "machine.exec":
			want := strings.Replace(method.Description, "(base64)", "as text", 1)
			if !strings.HasPrefix(got, want) || !strings.Contains(got, "stdout_base64") || !strings.Contains(got, "stderr_base64") {
				t.Errorf("machine.exec description = %q", got)
			}
		case "terminal.put", "file.write":
			if got != method.Description {
				t.Errorf("%s description = %q, want %q", method.Name, got, method.Description)
			}
		}
	}
	methods, err := schema.Methods(nil, DefaultDenyMethods)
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
	for _, name := range []string{"server_stop", "server_restart", "machine_add", "machine_rename", "machine_rm"} {
		if _, present := tools[name]; present {
			t.Fatalf("%s should be left out", name)
		}
	}
	for _, name := range []string{"terminal_put", "terminal_list", "machine_exec", "file_write"} {
		if _, present := tools[name]; !present {
			t.Fatalf("%s is missing", name)
		}
	}
	for _, test := range []struct {
		name     string
		args     []string
		required []any
	}{
		{"machine_exec", []string{"input"}, nil},
		{"file_write", []string{"text"}, []any{"text", "path"}},
		{"terminal_put", []string{"text", "base64"}, []any{"name", "terminal"}},
	} {
		input := tools[test.name].InputSchema
		props := input["properties"].(map[string]any)
		required, _ := input["required"].([]any)
		if props["data"] != nil || !slices.Equal(required, test.required) {
			t.Errorf("%s input = %v", test.name, input)
		}
		for _, arg := range test.args {
			if props[arg] == nil {
				t.Errorf("%s missing %s", test.name, arg)
			} else if test.name == "terminal_put" && !strings.Contains(props[arg].(map[string]any)["description"].(string), "exactly one of text or base64") {
				t.Errorf("terminal_put %s = %v", arg, props[arg])
			}
		}
		encoded, _ := json.Marshal(input)
		if test.name != "terminal_put" && strings.Contains(string(encoded), "base64") {
			t.Errorf("%s input = %s", test.name, encoded)
		}
	}
	// No deny list brings back what the bridge never offers.
	all, err := schema.Methods(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range all {
		switch method.Method {
		case "hello", "rpc.discover", "events.subscribe", "terminal.attach", "terminal.put_begin":
			t.Fatalf("%s was generated", method.Method)
		}
	}
	definitions, _ := tools["terminal_run"].InputSchema["$defs"].(map[string]any)
	if len(definitions) != 1 || definitions["InitialSize"] == nil {
		t.Fatalf("terminal.run definitions = %v, want InitialSize alone", definitions)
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
