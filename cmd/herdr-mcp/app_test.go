package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestAppTools(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		var flags, want []string
		if enabled {
			flags = []string{"--app-tools"}
			want = []string{"herdr_app_commands", "herdr_app_do", "herdr_app_ls", "herdr_app_shot", "herdr_app_status"}
		}
		root := hcEnvironment(t)
		fakeCore(t, filepath.Join(root, "hc.sock"))
		t.Setenv("HERDR_MCP_APP", filepath.Join(root, "missing"))
		session := startStdioHC(t.Context(), t, flags...)
		list, err := session.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, tool := range list.Tools {
			if strings.HasPrefix(tool.Name, "herdr_app_") {
				got = append(got, tool.Name)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("tools = %v, want %v", got, want)
		}
		if enabled {
			result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "terminal_list"})
			if err != nil || result.IsError {
				t.Fatalf("terminal_list: %v, %v", result, err)
			}
		}
	}
}

func TestAppPolicy(t *testing.T) {
	root := hcEnvironment(t)
	fakeCore(t, filepath.Join(root, "hc.sock"))
	binary := filepath.Join(root, "fake-app")
	t.Setenv("HERDR_MCP_APP", binary)
	if err := os.WriteFile(binary, []byte("#!/bin/sh\necho ok\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, deny := range []string{"terminal.run", "terminal.send", ""} {
		session := startStdioHC(t.Context(), t, "--app-tools", "--deny-methods", deny)
		for key, value := range map[string]any{"argv": []string{"demo"}, "task": "demo"} {
			if deny == "terminal.run" && key == "task" {
				continue
			}
			args := map[string]any{"command": "tab.new", "args": map[string]any{key: value}}
			result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "herdr_app_do", Arguments: args})
			refused := deny == "terminal.run" || deny == "terminal.send" && key == "task"
			if err != nil || result.IsError != refused {
				t.Fatalf("deny %q, %s: %v, %v", deny, key, result, err)
			}
		}
	}
}
