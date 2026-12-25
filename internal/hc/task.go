package hc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/execution-associates/herdr-mcp/internal/herdr"
)

func (c *Client) runTask(ctx context.Context, args map[string]json.RawMessage) (json.RawMessage, error) {
	var task string
	if json.Unmarshal(args["task"], &task) != nil {
		return nil, errors.New("task must be a string")
	}
	delete(args, "task")
	run := func() (json.RawMessage, error) {
		params, err := json.Marshal(args)
		if err != nil {
			return nil, err
		}
		return c.call(ctx, "terminal.run", params)
	}
	if strings.TrimSpace(task) == "" {
		return run()
	}
	if args["on"] == nil || string(args["on"]) == "null" {
		raw, err := c.Call(ctx, "templates.list", json.RawMessage(`{}`))
		if err != nil {
			return nil, err
		}
		var list struct{ Templates []struct{ Name string } }
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, err
		}
		var argv []string
		if json.Unmarshal(args["argv"], &argv) == nil && len(argv) > 0 {
			for _, t := range list.Templates {
				if t.Name == argv[0] {
					args["argv"], _ = json.Marshal(append(argv, task))
					return run()
				}
			}
		}
	}
	if string(args["wait"]) == "true" {
		return nil, errors.New("nothing was started: with task, wait works only for a template on this machine; retry without wait, then call terminal_wait")
	}
	raw, err := run()
	if err != nil {
		return nil, err
	}

	// Once launched, keep the address even if the core disappears. Returning
	// an unavailable error here would let the queue launch the agent again.
	var result map[string]json.RawMessage
	if json.Unmarshal(raw, &result) != nil || result == nil {
		return raw, nil
	}
	var address string
	_ = json.Unmarshal(result["address"], &address)
	var first map[string]any
	switch {
	case result["template"] != nil && string(result["template"]) != "null":
		first = notTyped("argv[0] is a template on that machine, so it started without the task; read the screen, then send the task with terminal_send")
	case address == "":
		first = notTyped("hc returned no address to send the task to")
	default:
		first = c.firstMessage(ctx, address, task)
	}
	result["first_message"], _ = encodeResult(first)
	return encodeResult(result)
}

func notTyped(reason string) map[string]any {
	return map[string]any{"sent": false, "reason": reason}
}

func (c *Client) firstMessage(ctx context.Context, address, task string) map[string]any {
	deadline := time.Now().Add(time.Minute)
	for remaining := 60.0; ; remaining = time.Until(deadline).Seconds() {
		if remaining <= 0 {
			return notTyped("the agent did not report ready within 60 s")
		}
		params, _ := json.Marshal(map[string]any{"terminal": address, "timeout": remaining})
		raw, err := c.Call(ctx, "terminal.wait", params)
		if err != nil {
			return notTyped(taskReason(err))
		}
		var wait struct{ Reason, Status string }
		if err := json.Unmarshal(raw, &wait); err != nil {
			return notTyped(err.Error())
		}
		if wait.Reason == "message" {
			continue
		}
		if wait.Reason == "status" && (wait.Status == "idle" || wait.Status == "done") {
			break
		}
		if wait.Status == "" {
			wait.Status = "null"
		}
		return notTyped(fmt.Sprintf("the agent did not report ready: the wait ended with reason %s, status %s", wait.Reason, wait.Status))
	}

	params, _ := json.Marshal(map[string]string{"terminal": address, "text": task})
	raw, err := c.Call(ctx, "terminal.send", params)
	var api *herdr.APIError
	if errors.As(err, &api) && strings.Contains(api.Message, "is still starting: its output has not settled") && strings.HasPrefix(api.Hint, "nothing was typed") {
		raw, err = c.Call(ctx, "terminal.send", params)
	}
	if err != nil {
		return sendFailure(err)
	}
	var send struct {
		Started *bool
		Turn    uint64
	}
	if err := json.Unmarshal(raw, &send); err != nil {
		return sendFailure(err)
	}
	return map[string]any{"sent": true, "started": send.Started, "turn": send.Turn}
}

func taskReason(err error) string {
	var api *herdr.APIError
	if errors.As(err, &api) {
		if api.Kind == "blocked" {
			return api.Message + "; a person is needed"
		}
		if api.Hint != "" {
			return api.Message + "; " + api.Hint
		}
	}
	return err.Error()
}

func sendFailure(err error) map[string]any {
	reason := taskReason(err)
	var unavailable *herdr.UnavailableError
	if errors.As(err, &unavailable) {
		return notTyped(reason)
	}
	var api *herdr.APIError
	if errors.As(err, &api) {
		switch api.Kind {
		case "blocked", "finished", "not_found", "machine_unknown", "needs_update", "invalid_params":
			return notTyped(reason)
		}
		if strings.HasPrefix(api.Hint, "nothing was typed") {
			return notTyped(reason)
		}
	}
	return map[string]any{"sent": nil, "reason": reason}
}
