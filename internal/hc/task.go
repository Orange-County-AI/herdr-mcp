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
	deadline := c.firstMessageDeadline()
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
	var on string
	_ = json.Unmarshal(args["on"], &on)
	var argv []any
	if on == "" && json.Unmarshal(args["argv"], &argv) == nil && len(argv) > 0 {
		var list struct {
			Templates []struct{ Name, Error string }
		}
		raw, err := c.Call(ctx, "templates.list", json.RawMessage(`{}`))
		if err == nil {
			err = json.Unmarshal(raw, &list)
		}
		if err != nil {
			return nil, fmt.Errorf("nothing was started: %w", err)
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
		first = c.firstMessage(ctx, address, task, deadline)
	}
	result["first_message"], _ = encodeResult(first)
	return encodeResult(result)
}

func notTyped(reason string) map[string]any {
	return map[string]any{"sent": false, "reason": reason}
}

// Count lookup and launch against the 55 s budget without cancelling the launch.
func (c *Client) firstMessageDeadline() time.Time {
	started := time.Now()
	limit := 55 * time.Second
	if c.CallTimeout != nil {
		limit = c.CallTimeout("first_message", nil)
	}
	return started.Add(limit)
}

func (c *Client) firstMessage(ctx context.Context, address, task string, deadline time.Time) map[string]any {
	const readyTimeout = 45 * time.Second
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if failed := c.awaitReady(ctx, address, readyTimeout); failed != nil {
		return failed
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

// awaitReady returns nil once the agent reports idle, or why the task was not typed.
func (c *Client) awaitReady(ctx context.Context, address string, readyTimeout time.Duration) map[string]any {
	deadline := time.Now().Add(readyTimeout)
	for remaining := readyTimeout.Seconds(); ; remaining = time.Until(deadline).Seconds() {
		if remaining <= 0 {
			return notTyped(fmt.Sprintf("the agent did not report idle within %g s", readyTimeout.Seconds()))
		}
		params, _ := json.Marshal(map[string]any{"terminal": address, "timeout": remaining})
		var wait struct{ Reason, Status string }
		raw, err := c.Call(ctx, "terminal.wait", params)
		if err == nil {
			err = json.Unmarshal(raw, &wait)
		}
		if err != nil {
			return notTyped("the readiness wait failed, so the task was not typed: " + taskReason(err))
		}
		if wait.Reason == "message" {
			continue
		}
		if wait.Reason == "status" && wait.Status == "idle" {
			return nil
		}
		if wait.Status == "" {
			wait.Status = "null"
		}
		return notTyped(fmt.Sprintf("the agent did not report ready: the wait ended with reason %s, status %s", wait.Reason, wait.Status))
	}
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
	var api *herdr.APIError
	if errors.As(err, &unavailable) || errors.As(err, &api) && refusedBeforeTyping(api) {
		return notTyped(reason)
	}
	return map[string]any{"sent": nil, "reason": reason}
}

func refusedBeforeTyping(api *herdr.APIError) bool {
	switch api.Kind {
	case "status_mismatch", "blocked", "finished", "not_found", "machine_unknown", "needs_update", "invalid_params":
		return true
	case "unavailable":
		// A lost program or an unreachable machine. Other unavailable errors can follow typing.
		switch api.Hint {
		case "retry after the restarted event", "hc machine ls shows when it comes back", "try again in a moment":
			return true
		}
		// The login hint differs by platform, so match the message.
		if strings.HasSuffix(api.Message, " needs a login typed by a person") {
			return true
		}
	}
	return strings.HasPrefix(api.Hint, "nothing was typed")
}
