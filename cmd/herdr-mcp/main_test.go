package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const stdioTestSchema = `{"protocol":20,"schema_version":1,"schemas":{"request":{"oneOf":[{"properties":{"method":{"const":"pane.read"},"params":{"$ref":"#/schemas/request/$defs/Params"}}}],"$defs":{"Params":{"type":"object","properties":{"pane_id":{"type":"string"}},"required":["pane_id"]}}}}}`

func TestStdioIgnoresHTTPConfiguration(t *testing.T) {
	root := t.TempDir()
	fakeHerdr := filepath.Join(root, "fake-herdr")
	if err := os.WriteFile(fakeHerdr, []byte("#!/bin/sh\ncat <<'SCHEMA'\n"+stdioTestSchema+"\nSCHEMA\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStdioProcess$")
	// Deliberately invalid HTTP configuration proves stdio doesn't load auth,
	// certificates or bind a listener. It uses a synthetic binary and no sessions.
	command.Env = append(os.Environ(), "HERDR_MCP_STDIO_TEST_HELPER=1", "HERDR_MCP_STDIO_TEST_BINARY="+fakeHerdr, "HERDR_MCP_STDIO_TEST_SOCKET="+filepath.Join(root, "missing.sock"), "HERDR_MCP_BEARER_TOKEN=", "HERDR_MCP_TLS_CERT_FILE=/missing/cert", "HERDR_MCP_LISTEN=0.0.0.0:8091", "XDG_CACHE_HOME="+root)
	command.Stderr = os.Stderr
	client := mcp.NewClient(&mcp.Implementation{Name: "stdio-test", Version: "test"}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: command, TerminateDuration: time.Second}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	result, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Tools) != 1 || result.Tools[0].Name != "pane_read" {
		t.Fatalf("tools=%+v", result.Tools)
	}
}

func TestStdioProcess(t *testing.T) {
	if os.Getenv("HERDR_MCP_STDIO_TEST_HELPER") != "1" {
		return
	}
	err := runStdio([]string{"--herdr-bin", os.Getenv("HERDR_MCP_STDIO_TEST_BINARY"), "--socket", os.Getenv("HERDR_MCP_STDIO_TEST_SOCKET"), "--machines=false", "--schema-refresh=0"})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestServeRejectsConfigurationBeforeHerdr(t *testing.T) {
	t.Setenv("HERDR_MCP_BEARER_TOKEN", "")
	for _, args := range [][]string{
		{"--herdr-bin", "/does/not/exist"},
		{"--tls-cert-file", "/does/not/exist", "--herdr-bin", "/does/not/exist"},
		{"--listen", "0.0.0.0:8091", "--herdr-bin", "/does/not/exist"},
	} {
		if err := runServe(args); err == nil || !strings.Contains(err.Error(), "bearer secret") {
			t.Fatalf("wrong failure boundary: %v", err)
		}
	}
}

func TestHTTPFlagsDoNotAcceptCredentialValues(t *testing.T) {
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	cfg, hosts := addHTTPFlags(flags, "127.0.0.1:8091")
	if flags.Lookup("bearer-token") != nil {
		t.Fatal("credential argv flag exists")
	}
	if err := flags.Parse([]string{"--allow-private", "--listen", "192.168.1.2:8091", "--bearer-token-file", "/private/secret", "--tls-cert-file", "/private/cert", "--tls-key-file", "/private/key", "--allowed-hosts", "mcp.test:8091"}); err != nil {
		t.Fatal(err)
	}
	if !cfg.AllowPrivate || cfg.Listen != "192.168.1.2:8091" || cfg.BearerTokenFile != "/private/secret" || cfg.TLSCertFile != "/private/cert" || cfg.TLSKeyFile != "/private/key" || *hosts != "mcp.test:8091" {
		t.Fatal("serve flags inconsistent")
	}
}

var policyMethods = []string{"ping", "session.snapshot", "agent.list", "agent.rename", "events.subscribe", "events.wait", "pane.read", "pane.wait_for_output", "server.stop"}

// fakeHerdr writes a binary that prints a schema offering policyMethods.
func fakeHerdr(t *testing.T) string {
	t.Helper()
	variants := make([]string, len(policyMethods))
	for i, method := range policyMethods {
		variants[i] = fmt.Sprintf(`{"properties":{"method":{"const":%q},"params":{"$ref":"#/schemas/request/$defs/Params"}}}`, method)
	}
	schema := `{"protocol":20,"schema_version":1,"schemas":{"request":{"oneOf":[` + strings.Join(variants, ",") + `],"$defs":{"Params":{"type":"object"}}}}}`
	path := filepath.Join(t.TempDir(), "fake-herdr")
	if err := os.WriteFile(path, []byte("#!/bin/sh\ncat <<'SCHEMA'\n"+schema+"\nSCHEMA\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// The method policy is followed from the real command line and environment to
// the tool list a stdio client receives.
func TestStdioAppliesMethodPolicy(t *testing.T) {
	const everything = "agent_list,agent_rename,events_wait,pane_read,pane_wait_for_output,ping,server_stop,session_snapshot"
	const readmeAllow = "ping,session.snapshot,agent.*,events.wait,pane.read,pane.wait_for_output"
	const readmeDeny = "agent.view.*,agent.rename"
	const readmeTools = "agent_list,events_wait,pane_read,pane_wait_for_output,ping,session_snapshot"
	unset := "\x00"
	for _, test := range []struct {
		name string
		env  string
		args []string
		want string
	}{
		{name: "unset", env: unset, want: everything},
		{name: "empty variable", env: "", want: everything},
		{name: "variable", env: "pane.read, ping", want: "pane_read,ping"},
		{name: "flag", env: unset, args: []string{"--allow-methods", "pane.*"}, want: "pane_read,pane_wait_for_output"},
		{name: "flag beats variable", env: "ping", args: []string{"--allow-methods=pane.read"}, want: "pane_read"},
		{name: "empty flag beats variable", env: "ping", args: []string{"--allow-methods="}, want: everything},
		{name: "deny wins", env: "pane.*", args: []string{"--deny-methods", "pane.read"}, want: "pane_wait_for_output"},
		{name: "README flags", env: unset, args: []string{"--allow-methods", readmeAllow, "--deny-methods", readmeDeny}, want: readmeTools},
		{name: "README variable", env: readmeAllow, args: []string{"--deny-methods", readmeDeny}, want: readmeTools},
	} {
		t.Run(test.name, func(t *testing.T) {
			binary := fakeHerdr(t)
			root := filepath.Dir(binary)
			args := append([]string{"--herdr-bin", binary, "--socket", filepath.Join(root, "missing.sock"), "--machines=false", "--schema-refresh=0"}, test.args...)
			encoded, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStdioPolicyProcess$")
			command.Env = []string{"HERDR_MCP_STDIO_POLICY_ARGS=" + string(encoded), "XDG_CACHE_HOME=" + root, "HOME=" + root, "PATH=" + os.Getenv("PATH")}
			if test.env != unset {
				command.Env = append(command.Env, "HERDR_MCP_ALLOW_METHODS="+test.env)
			}
			command.Stderr = os.Stderr
			client := mcp.NewClient(&mcp.Implementation{Name: "stdio-test", Version: "test"}, nil)
			session, err := client.Connect(ctx, &mcp.CommandTransport{Command: command, TerminateDuration: time.Second}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			result, err := session.ListTools(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			names := make([]string, len(result.Tools))
			for i, tool := range result.Tools {
				names[i] = tool.Name
			}
			sort.Strings(names)
			if got := strings.Join(names, ","); got != test.want {
				t.Fatalf("tools = %s, want %s", got, test.want)
			}
		})
	}
}

func TestStdioPolicyProcess(t *testing.T) {
	encoded := os.Getenv("HERDR_MCP_STDIO_POLICY_ARGS")
	if encoded == "" {
		return
	}
	var args []string
	if err := json.Unmarshal([]byte(encoded), &args); err != nil {
		t.Fatal(err)
	}
	if err := runStdio(args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestServeRejectsBadAllowList(t *testing.T) {
	binary := fakeHerdr(t)
	t.Setenv("XDG_CACHE_HOME", filepath.Dir(binary))
	// Hold the port, so that a policy which is wrongly accepted fails to listen
	// instead of serving forever.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	args := []string{"--listen", listener.Addr().String(), "--herdr-bin", binary, "--socket", filepath.Join(filepath.Dir(binary), "missing.sock"), "--machines=false"}
	for value, want := range map[string]string{"pane.[": "invalid method pattern", "nothing.*": "expose no Herdr API methods"} {
		t.Setenv("HERDR_MCP_ALLOW_METHODS", value)
		if err := runServe(args); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("variable %q: %v", value, err)
		}
		t.Setenv("HERDR_MCP_ALLOW_METHODS", "")
		if err := runServe(append(args, "--allow-methods", value)); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("flag %q: %v", value, err)
		}
	}
}
