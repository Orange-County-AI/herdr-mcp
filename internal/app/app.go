// Package app exposes the Herdr desktop window through herdr-app.
package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type Options struct {
	Binary    string
	Timeout   time.Duration
	Run, Task bool
}

func Register(server *mcp.Server, o Options) {
	if o.Timeout == 0 {
		o.Timeout = 30 * time.Second
	}
	commands := map[string][]string{
		"space.new":     {"name", "folder", "tab", "machine", "focus", "argv", "task"},
		"space.rename":  {"id", "name"},
		"space.move":    {"id", "index"},
		"space.select":  {"index", "id"},
		"space.next":    {},
		"space.prev":    {},
		"tab.new":       {"name", "space", "folder", "focus", "argv", "task"},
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
	disabled := func(key string) bool {
		return key == "argv" && !o.Run || key == "task" && (!o.Run || !o.Task)
	}
	allowed := make(map[string][]string, len(commands))
	for name, keys := range commands {
		allowed[name] = slices.DeleteFunc(slices.Clone(keys), disabled)
	}

	for verb, description := range map[string]string{
		"ls":       "List spaces, tabs, panes and terminals in the open Herdr window.",
		"status":   "Show layout, selection, focus, overlays and errors.",
		"commands": "List all installed window commands and the allowed arguments, even with the window closed.",
		"shot":     "Show the current Herdr window as a PNG.",
	} {
		add(server, verb, description, func(ctx context.Context, _ struct{}) (*mcp.CallToolResult, error) {
			if verb == "shot" {
				return o.shot(ctx)
			}
			data, err := o.call(ctx, verb)
			if err != nil {
				return nil, err
			}
			if verb == "commands" {
				data, err = json.Marshal(map[string]any{"commands": json.RawMessage(data), "allowed": allowed})
				if err != nil {
					return nil, err
				}
			}
			return text(data), nil
		})
	}

	type input struct {
		Command string          `json:"command"`
		Args    *map[string]any `json:"args,omitempty"`
	}
	const advice = "Runs one command listed under allowed by herdr_app_commands, in the user's open Herdr window; they see it at once. Create spaces, tabs and panes only when the user asks, and name new spaces and tabs. For something to look at later, pass focus: false to space.new or tab.new. Use IDs from herdr_app_ls: without one, most commands act on whatever is focused. To show a terminal you start with terminal_run, give it the label herdr.space=<id>."
	add(server, "do", advice, func(ctx context.Context, in input) (*mcp.CallToolResult, error) {
		keys, ok := allowed[in.Command]
		if !ok {
			return nil, errors.New("command not allowed; see herdr_app_commands")
		}
		if in.Args == nil {
			in.Args = &map[string]any{}
		}
		for key := range *in.Args {
			if !slices.Contains(commands[in.Command], key) {
				return nil, fmt.Errorf("argument not allowed; accepted arguments: %v", keys)
			}
			if disabled(key) {
				return nil, errors.New("the operator's method policy disables " + key)
			}
		}
		args, err := json.Marshal(in.Args)
		if err != nil {
			return nil, err
		}
		data, err := o.call(ctx, "do", in.Command, string(args))
		if err != nil {
			return nil, err
		}
		return text(data), nil
	})
}

func add[T any](server *mcp.Server, verb, description string, handle func(context.Context, T) (*mcp.CallToolResult, error)) {
	destructive := verb == "do"
	closedWorld := false
	tool := &mcp.Tool{
		Name:        "herdr_app_" + verb,
		Title:       "Herdr App " + strings.ToUpper(verb[:1]) + verb[1:],
		Description: description,
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    !destructive,
			DestructiveHint: &destructive,
			OpenWorldHint:   &closedWorld,
		},
	}
	mcp.AddTool(server, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in T) (*mcp.CallToolResult, any, error) {
		result, err := handle(ctx, in)
		if err != nil {
			logged := err
			if d, ok := err.(diagnostic); ok {
				logged = d.exit
			}
			log.Printf("%s: %q", tool.Name, logged)
		}
		return result, nil, err
	})
}

func text(data []byte) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}}
}

// CLI diagnostics can echo arguments. Only log the exit error.
type diagnostic struct {
	error
	exit error
}

func (o Options) call(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, o.Binary, args...)
	cmd.WaitDelay = 250 * time.Millisecond
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err == nil || errors.Is(err, exec.ErrWaitDelay) {
		return out, nil
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		if args[0] == "do" {
			return nil, fmt.Errorf("herdr-app gave no answer within %s, so %s may still have happened. Check herdr_app_ls and herdr_app_status before repeating it.", o.Timeout, args[1])
		}
		return nil, fmt.Errorf("herdr-app %s gave no answer within %s", args[0], o.Timeout)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if cmd.Process == nil {
		return nil, fmt.Errorf("could not start herdr-app: %w; install the Herdr desktop app or set HERDR_MCP_APP to its path", err)
	}
	var failure struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(out, &failure) == nil && failure.Error != "" {
		return nil, diagnostic{errors.New(failure.Error), err}
	}
	for _, message := range []string{stderr.String(), string(out)} {
		if msg := strings.TrimSpace(message); msg != "" {
			return nil, diagnostic{errors.New(msg), err}
		}
	}
	return nil, err
}

func (o Options) shot(ctx context.Context) (*mcp.CallToolResult, error) {
	dir, err := os.MkdirTemp("", "herdr-shot")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "frame.png")
	if _, err := o.call(ctx, "shot", path); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("herdr-app reported success but saved no screenshot")
	}
	if http.DetectContentType(data) != "image/png" {
		return nil, errors.New("herdr-app saved something that isn't a PNG")
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.ImageContent{Data: data, MIMEType: "image/png"}}}, nil
}
