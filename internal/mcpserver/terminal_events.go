package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/execution-associates/herdr-mcp/internal/herdr"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

const terminalEventName = "terminal.status"
const terminalBuffer = 1000

var terminalAddress = regexp.MustCompile(`^([a-z0-9][a-z0-9_.-]{0,31}/)?t[1-9][0-9bcdfghjkmnpqrstvwxyz]*$`)

func terminalDescriptor() eventDescriptor {
	text := map[string]any{"type": "string"}
	nullable := map[string]any{"type": []string{"string", "null"}}
	number := map[string]any{"type": []string{"integer", "null"}}
	return eventDescriptor{
		Name: terminalEventName, Delivery: []string{"poll"},
		Description: "A terminal became idle, done, blocked or error, changed the kind of that status, finished, was lost or restarted. Becoming working is not reported. Each scope omits changes before its first poll. Poll children before starting helpers. For one terminal, check its state with tools after the first poll. If truncated, check again.",
		InputSchema: map[string]any{"type": "object", "additionalProperties": false,
			"properties": map[string]any{"terminal": map[string]any{"type": "string", "pattern": terminalAddress.String(), "description": "Address of one terminal: t3, or box/t3 on another machine. Not a name."},
				"children": map[string]any{"const": true, "description": "Follow every terminal started directly from yours, on any machine. Only works when herdr-mcp runs inside a terminal of the same hc core."}},
			"oneOf": []any{map[string]any{"required": []string{"terminal"}}, map[string]any{"required": []string{"children"}}}},
		PayloadSchema: map[string]any{"type": "object", "required": []string{"terminal", "machine", "parent", "change", "status"},
			"properties": map[string]any{"terminal": text, "machine": nullable, "parent": nullable, "status": nullable, "kind": text,
				"change": map[string]any{"enum": []string{"status", "finished", "lost", "restarted"}},
				"exit":   map[string]any{"type": "object", "required": []string{"code", "signal", "reason"}, "properties": map[string]any{"code": number, "signal": number, "reason": text}}}},
	}
}

type terminalWatch struct {
	eventLog
	polled  time.Time
	ready   chan struct{}
	cancel  context.CancelFunc
	err     error
	members map[string]herdr.TerminalInfo
	gaps    map[string]uint64
}

func (e *statusEvents) dropFeedLocked() {
	if w := e.feed; w != nil {
		w.cancel()
		w.signal()
		e.feed = nil
	}
}

func (e *statusEvents) runFeed(ctx context.Context, w *terminalWatch) {
	feed := e.terminals()
	delay := 500 * time.Millisecond
	for ctx.Err() == nil {
		err := feed(ctx, func(u herdr.TerminalUpdate) {
			e.mu.Lock()
			defer e.mu.Unlock()
			if e.feed != w {
				return
			}
			delay = 500 * time.Millisecond
			w.err = nil
			if u.Members != nil {
				w.members = u.Members
			}
			if u.Gap {
				w.last++
				w.lost = w.last
				clear(w.gaps)
			}
			// A gap needs a cursor position even when no event followed it.
			if len(u.Gaps) > 0 {
				w.last++
				for id, info := range u.Gaps {
					w.gaps[id] = w.last
					if info.Parent != "" && info.Parent == e.terminal {
						w.gaps["children:"+info.Parent] = w.last
					}
				}
				if len(w.gaps) > terminalBuffer {
					w.lost = w.last
					clear(w.gaps)
				}
			}
			for _, change := range u.Changes {
				w.append(terminalEventName, change, e.now(), terminalBuffer)
			}
			w.signal()
		})
		e.mu.Lock()
		w.err = err
		w.signal()
		e.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
			delay = min(2*delay, 5*time.Second)
		}
	}
}

func (w *terminalWatch) signal() {
	if w.ready != nil {
		close(w.ready)
		w.ready = nil
	}
}

const childrenError = "children needs herdr-mcp to run inside a terminal of the same hc core, where HC_TERMINAL_ID is set; name a terminal instead"

func parseTerminalPoll(p *eventsPollParams, parent string) (string, pollRequest, error) {
	r, err := parseLimits(p, terminalBuffer)
	if err != nil {
		return "", r, err
	}
	scope, _ := p.Arguments["terminal"].(string)
	if len(p.Arguments) != 1 {
		return "", r, invalidParams("arguments must be exactly one of terminal (such as t3 or box/t3) or children: true")
	}
	if p.Arguments["children"] == true {
		if parent == "" {
			return "", r, invalidParams(childrenError)
		}
		scope = "children:" + parent
	} else if !terminalAddress.MatchString(scope) {
		return "", r, invalidParams("arguments must be a terminal address such as t3 or box/t3, not a name, or children: true")
	}
	if p.Cursor != nil {
		epoch, rest, _ := strings.Cut(*p.Cursor, ".")
		number, key, ok := strings.Cut(rest, ".")
		seq, err := strconv.ParseUint(number, 10, 64)
		if !ok || epoch == "" || err != nil || key != scope {
			return "", r, invalidParams("cursor is malformed or came from a poll with other arguments; send it only with the arguments it was returned for")
		}
		r.seq, r.epoch = seq, epoch
	}
	return scope, r, nil
}

func (s *Server) pollTerminals(ctx context.Context, p *eventsPollParams) (*eventsPollResult, error) {
	e := s.events
	scope, r, err := parseTerminalPoll(p, e.terminal)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil, rpcError(errors.New("the bridge is shutting down"))
	}
	// The lease owns the connection beyond the lifetime of this poll.
	if e.feed == nil {
		run, cancel := context.WithCancel(context.Background())
		e.feed = &terminalWatch{eventLog: newEventLog(), ready: make(chan struct{}), cancel: cancel, gaps: map[string]uint64{}}
		go e.runFeed(run, e.feed)
	}
	w := e.feed
	w.polled = e.now()
	ready := w.ready
	e.mu.Unlock()
	if ready != nil {
		select {
		case <-ctx.Done():
			return nil, rpcError(fmt.Errorf("hc has not sent its terminal list yet: %w", ctx.Err()))
		case <-ready:
		}
	}
	e.mu.Lock()
	if e.feed != w {
		e.mu.Unlock()
		return nil, rpcError(errors.New("the bridge is shutting down"))
	}
	children := strings.HasPrefix(scope, "children:")
	result := w.read(r, e.now(), func(event eventOccurrence) bool {
		c := event.Data.(herdr.TerminalChange)
		if children {
			return c.Parent != nil && *c.Parent == e.terminal
		}
		return c.Terminal == scope
	})
	result.Cursor += "." + scope
	if r.epoch == w.epoch && r.seq < w.gaps[scope] {
		result.Truncated = true
	}
	feedErr := w.err
	members := w.members
	e.mu.Unlock()
	if feedErr != nil {
		if len(result.Events) == 0 {
			return nil, rpcError(fmt.Errorf("the event connection to hc is down: %w", feedErr))
		}
		result.Truncated = true
		return result, nil
	}
	machines := map[string]bool{}
	check := func(id string, info herdr.TerminalInfo) {
		if name, _, remote := strings.Cut(id, "/"); remote && !info.Finished {
			machines[name] = true
		}
	}
	info, known := members[scope]
	if children {
		_, known = members[e.terminal]
		for id, member := range members {
			if member.Parent == e.terminal {
				check(id, member)
			}
		}
	} else {
		check(scope, info)
	}
	if len(machines) > 0 && !s.connected(ctx, machines) {
		result.Truncated = true
	}
	if !known && !result.Truncated && len(result.Events) == 0 {
		if children {
			return nil, invalidParams(childrenError)
		}
		return nil, &jsonrpc.Error{Code: codeNotFound, Message: "NotFound: no such terminal " + scope}
	}
	return result, nil
}

func (s *Server) connected(ctx context.Context, machines map[string]bool) bool {
	data, err := s.Client.Call(ctx, "machine.list", json.RawMessage(`{}`))
	var list struct {
		Machines []struct{ Name, State string }
	}
	if err != nil || json.Unmarshal(data, &list) != nil {
		return false
	}
	for _, m := range list.Machines {
		if m.State != "connected" && machines[m.Name] {
			return false
		}
	}
	return true
}
