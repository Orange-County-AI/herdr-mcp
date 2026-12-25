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
	lookup := func(method string, dst any) error {
		raw, err := c.Call(ctx, method, json.RawMessage(`{}`))
		if err == nil {
			err = json.Unmarshal(raw, dst)
		}
		if err != nil {
			return fmt.Errorf("nothing was started: %w", err)
		}
		return nil
	}
	var on string
	if json.Unmarshal(args["on"], &on) == nil && on != "" {
		var status struct{ Core struct{ Name, ID string } }
		if err := lookup("server.status", &status); err != nil {
			return nil, err
		}
		if on == status.Core.Name || on == status.Core.ID {
			delete(args, "on")
			on = ""
		}
	}
	var argv []string
	if on == "" && json.Unmarshal(args["argv"], &argv) == nil && len(argv) > 0 {
		var list struct {
			Templates []struct{ Name, Error string }
		}
		if err := lookup("templates.list", &list); err != nil {
			return nil, err
		}
		for _, t := range list.Templates {
			if t.Name == argv[0] && t.Error == "" {
				args["argv"], _ = json.Marshal(append(argv, task))
				return run()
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
		const reason = "argv[0] is a template on that machine, so it started without the task"
		var message struct {
			Sent   *bool
			Reason string
		}
		if json.Unmarshal(result["first_message"], &message) == nil && message.Sent != nil && !*message.Sent {
			first = notTyped(reason + "; the template's instructions were not sent either (" + message.Reason + "); do not send the task alone")
		} else {
			first = notTyped(reason + "; read the screen, then send the task with terminal_send")
		}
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
	// Leave time to send and return the address before a client gives up after 60 s.
	const readyTimeout = 45 * time.Second
	deadline := time.Now().Add(readyTimeout)
	for remaining := readyTimeout.Seconds(); ; remaining = time.Until(deadline).Seconds() {
		if remaining <= 0 {
			return notTyped(fmt.Sprintf("the agent did not report idle within %g s", readyTimeout.Seconds()))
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
		if wait.Reason == "status" && wait.Status == "idle" {
			break
		}
		if wait.Status == "" {
			wait.Status = "null"
		}
		return notTyped(fmt.Sprintf("the agent did not report ready: the wait ended with reason %s, status %s", wait.Reason, wait.Status))
	}

	params, _ := json.Marshal(map[string]string{"terminal": address, "text": task, "if": "idle"})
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
		case "status_mismatch", "blocked", "finished", "not_found", "machine_unknown", "needs_update", "invalid_params":
			return notTyped(reason)
		}
		if strings.HasPrefix(api.Hint, "nothing was typed") {
			return notTyped(reason)
		}
	}
	return map[string]any{"sent": nil, "reason": reason}
}
