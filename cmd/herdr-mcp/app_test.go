package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestAppProcess(t *testing.T) {
	if os.Getenv("HERDR_MCP_APP_HELPER") != "1" {
		return
	}
	if os.Getenv("HERDR_MCP_APP") == "" {
		t.Fatal("missing app override")
	}
	if err := runStdio(os.Args[slices.Index(os.Args, "--")+1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func startApp(t *testing.T, missing bool, flags ...string) *mcp.ClientSession {
	t.Helper()
	root := hcEnvironment(t)
	fakeCore(t, filepath.Join(root, "hc.sock"))
	binary := filepath.Join(root, "fake-app")
	t.Setenv("HERDR_MCP_APP", binary)
	t.Setenv("HERDR_MCP_BEARER_TOKEN", "fixture")
	if !missing {
		if err := os.WriteFile(binary, []byte("#!/bin/sh\n[ -z \"${HERDR_MCP_BEARER_TOKEN+seen}\" ] || exit 1\necho ok\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAppProcess$", "--", "--backend", "hc")
	cmd.Args = append(cmd.Args, flags...)
	cmd.Env = append(os.Environ(), "HERDR_MCP_APP_HELPER=1")
	cmd.Stderr = os.Stderr
	client := mcp.NewClient(&mcp.Implementation{Name: "app-test", Version: "test"}, nil)
	session, err := client.Connect(t.Context(), &mcp.CommandTransport{Command: cmd, TerminateDuration: time.Second}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func TestAppTools(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		var flags, want []string
		if enabled {
			flags = []string{"--app-tools"}
			want = []string{"herdr_app_commands", "herdr_app_do", "herdr_app_ls", "herdr_app_shot", "herdr_app_status"}
		}
		session := startApp(t, false, flags...)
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
		if !enabled && session.InitializeResult().Instructions != hcInstructions {
			t.Fatal("instructions changed")
		}
	}
}

func TestAppPolicy(t *testing.T) {
	for _, deny := range []string{"terminal.run", "terminal.send", ""} {
		session := startApp(t, false, "--app-tools", "--deny-methods", deny)
		for key, value := range map[string]any{"argv": []string{"demo"}, "task": "demo"} {
			args := map[string]any{"command": "tab.new", "args": map[string]any{key: value}}
			result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "herdr_app_do", Arguments: args})
			refused := deny == "terminal.run" || deny == "terminal.send" && key == "task"
			if err != nil || result.IsError != refused {
				t.Fatalf("deny %q, %s: %v, %v", deny, key, result, err)
			}
		}
	}
}

func TestMissingApp(t *testing.T) {
	session := startApp(t, true, "--app-tools")
	for _, name := range []string{"herdr_app_ls", "terminal_list"} {
		result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name})
		if err != nil || result.IsError != (name == "herdr_app_ls") {
			t.Fatalf("%s: %v, %v", name, result, err)
		}
	}
}

func TestAppFlag(t *testing.T) {
	root := hcEnvironment(t)
	t.Setenv("HERDR_MCP_APP", filepath.Join(root, "missing"))
	for _, mode := range []string{"stdio", "serve", "doctor"} {
		want := "flag provided but not defined: -app-tools"
		if mode == "stdio" {
			want = "--app-tools needs --backend hc"
		}
		if err := run([]string{mode, "--app-tools"}); err == nil || err.Error() != want {
			t.Errorf("%s: %v", mode, err)
		}
	}
}
