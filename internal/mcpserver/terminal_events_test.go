package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/execution-associates/herdr-mcp/internal/herdr"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

type terminalHarness struct {
	*Server
	t        *testing.T
	report   func(herdr.TerminalUpdate)
	calls    int
	machines string
}

func (h *terminalHarness) Call(_ context.Context, method string, _ json.RawMessage) (json.RawMessage, error) {
	if method != "machine.list" {
		h.t.Fatal(method)
	}
	h.calls++
	if h.machines == "" {
		return nil, errors.New("offline")
	}
	return json.RawMessage(h.machines), nil
}

func terminals(t *testing.T) *terminalHarness {
	h := &terminalHarness{Server: &Server{events: newStatusEvents(), toolSet: map[string]struct{}{"terminal_wait": {}}}, t: t}
	t.Cleanup(h.Close)
	h.Client = h
	h.events.terminal = "t1"
	h.events.terminals = func() herdr.TerminalFeed {
		return func(ctx context.Context, report func(herdr.TerminalUpdate)) error {
			h.report = report
			report(herdr.TerminalUpdate{Members: map[string]herdr.TerminalInfo{"t1": {}, "t2": {}}})
			<-ctx.Done()
			return ctx.Err()
		}
	}
	return h
}

func terminalParams(scope string, cursor *string) *eventsPollParams {
	args := map[string]any{"terminal": scope}
	if scope == "children" {
		args = map[string]any{"children": true}
	}
	return &eventsPollParams{Name: terminalEventName, Arguments: args, Cursor: cursor}
}

func (h *terminalHarness) poll(scope string, cursor *string, n int, truncated bool) *eventsPollResult {
	h.t.Helper()
	page, err := h.pollEvents(h.t.Context(), nil, terminalParams(scope, cursor))
	if err != nil || len(page.Events) != n || page.Truncated != truncated || page.Cursor == "" || page.NextPollMs != 2000 || page.ResultType != "complete" {
		h.t.Fatalf("%s: page=%+v err=%v", scope, page, err)
	}
	return page
}

func (h *terminalHarness) reject(p *eventsPollParams, code int64) {
	h.t.Helper()
	if _, err := h.pollEvents(h.t.Context(), nil, p); errorCode(err) != code {
		h.t.Fatalf("%+v: %v", p, err)
	}
}

func TestTerminalScopes(t *testing.T) {
	h := terminals(t)
	children := h.poll("children", nil, 0, false)
	local := h.poll("t2", nil, 0, false)
	h.reject(terminalParams("t9", nil), codeNotFound)
	if h.calls != 0 {
		t.Fatal("local poll sampled machines")
	}
	parent := "t1"
	h.report(herdr.TerminalUpdate{
		Members: map[string]herdr.TerminalInfo{"t1": {}, "t2": {}, "t3": {Parent: parent}, "box/t4": {Parent: parent}, "lab/t5": {Parent: "t3"}},
		Changes: []herdr.TerminalChange{{Terminal: "t3", Parent: &parent, Change: "status"}, {Terminal: "box/t4", Parent: &parent, Change: "status"}, {Terminal: "lab/t5", Change: "status"}},
	})
	h.poll("box/t9", nil, 0, true)
	h.machines = `{"machines":[{"name":"box","state":"down"},{"name":"lab","state":"connected"}]}`
	box := h.poll("box/t4", nil, 0, true)
	h.poll("box/t4", &box.Cursor, 0, true)
	lab := h.poll("lab/t5", nil, 0, false)
	page := h.poll("children", &children.Cursor, 2, true)
	if h.calls != 5 {
		t.Fatal(h.calls)
	}
	h.machines = strings.Replace(h.machines, "down", "connected", 1)
	h.report(herdr.TerminalUpdate{Changes: []herdr.TerminalChange{{Terminal: "box/t4", Parent: &parent, Change: "gap"}, {Terminal: "box/t4", Parent: &parent, Change: "status"}}})
	h.poll("t2", &local.Cursor, 0, false)
	h.poll("lab/t5", &lab.Cursor, 0, false)
	h.poll("box/t4", &box.Cursor, 1, true)
	recovered := h.poll("children", &page.Cursor, 1, true)
	h.poll("children", &recovered.Cursor, 0, false)
	h.reject(terminalParams("t3", &box.Cursor), jsonrpc.CodeInvalidParams)
	for _, id := range []string{"box/t9", "boox/t3"} {
		h.reject(terminalParams(id, nil), codeNotFound)
	}
}

func TestTerminalMissingParent(t *testing.T) {
	h := terminals(t)
	page := h.poll("children", nil, 0, false)
	parent := "t1"
	h.report(herdr.TerminalUpdate{
		Members: map[string]herdr.TerminalInfo{},
		Changes: []herdr.TerminalChange{{Terminal: "t2", Parent: &parent, Change: "finished"}},
	})
	page = h.poll("children", &page.Cursor, 1, false)
	h.report(herdr.TerminalUpdate{Gap: true})
	page = h.poll("children", &page.Cursor, 0, true)
	if _, err := h.pollEvents(t.Context(), nil, terminalParams("children", &page.Cursor)); errorCode(err) != jsonrpc.CodeInvalidParams || !strings.Contains(err.Error(), "HC_TERMINAL_ID") {
		t.Fatal(err)
	}
}

func TestTerminalGaps(t *testing.T) {
	h := terminals(t)
	page := h.poll("t2", nil, 0, false)
	children := h.poll("children", nil, 0, false)
	parent := "t1"
	var gaps []herdr.TerminalChange
	for i := range terminalBuffer {
		gaps = append(gaps, herdr.TerminalChange{Terminal: fmt.Sprintf("box/t%d", i+1), Parent: &parent, Change: "gap"})
	}
	h.report(herdr.TerminalUpdate{Changes: gaps})
	page = h.poll("t2", &page.Cursor, 0, false)
	children = h.poll("children", &children.Cursor, 0, true)
	h.report(herdr.TerminalUpdate{Changes: []herdr.TerminalChange{{Terminal: "t3", Change: "gap"}}})
	h.poll("t2", &page.Cursor, 0, false)
	h.poll("children", &children.Cursor, 0, false)
}

func TestTerminalGone(t *testing.T) {
	h := terminals(t)
	children := h.poll("children", nil, 0, false)
	h.report(herdr.TerminalUpdate{Members: map[string]herdr.TerminalInfo{"t1": {}, "box/t3": {Parent: "t1", Finished: true}}})
	page := h.poll("box/t3", nil, 0, false)
	h.report(herdr.TerminalUpdate{Gap: true, Members: map[string]herdr.TerminalInfo{"t1": {}, "t2": {Gone: true}, "box/t3": {Parent: "t1", Finished: true, Gone: true}}})
	h.machines = `{"machines":[{"name":"box","state":"connecting"}]}`
	page = h.poll("box/t3", &page.Cursor, 0, true)
	h.poll("box/t3", &page.Cursor, 0, true)
	children = h.poll("children", &children.Cursor, 0, true)
	h.poll("children", &children.Cursor, 0, true)
	for _, h.machines = range []string{`{"machines":[{"name":"box","state":"connected"}]}`, `{"machines":[]}`} {
		h.poll("box/t3", &page.Cursor, 0, true)
		h.poll("children", &children.Cursor, 0, false)
	}
	h.reject(terminalParams("t2", nil), codeNotFound)
}

func TestTerminalPaging(t *testing.T) {
	h := terminals(t)
	now := time.Unix(100, 0)
	h.events.mu.Lock()
	h.events.now = func() time.Time { return now }
	h.events.mu.Unlock()
	start := h.poll("t2", nil, 0, false)
	changes := []herdr.TerminalChange{{Terminal: "t2", Change: "status"}, {Terminal: "t3", Change: "status"}, {Terminal: "t2", Change: "status"}}
	h.report(herdr.TerminalUpdate{Changes: changes})
	p := terminalParams("t2", &start.Cursor)
	one := 1
	p.MaxEvents = &one
	first, err := h.pollEvents(t.Context(), nil, p)
	if err != nil || !first.HasMore || len(first.Events) != 1 {
		t.Fatal(first, err)
	}
	rest := h.poll("t2", &first.Cursor, 1, false)
	replay := h.poll("t2", &start.Cursor, 2, false)
	if rest.HasMore || replay.Events[1].EventID != rest.Events[0].EventID {
		t.Fatal(rest)
	}
	h.events.mu.Lock()
	now = now.Add(time.Second)
	h.events.mu.Unlock()
	age := int64(1)
	p.MaxAgeMs = &age
	if got, err := h.pollEvents(t.Context(), nil, p); err != nil || !got.Truncated || len(got.Events) != 0 {
		t.Fatal(got, err)
	}
	h.report(herdr.TerminalUpdate{Changes: slices.Repeat(changes[1:2], terminalBuffer+1)})
	h.poll("t2", &rest.Cursor, 0, true)
	h.events.mu.Lock()
	now = now.Add(eventsIdleLease)
	h.events.mu.Unlock()
	h.events.sweep()
	fresh := h.poll("t2", &rest.Cursor, 0, true)
	h.poll("t2", &fresh.Cursor, 0, false)
}

func TestTerminalRemoval(t *testing.T) {
	h := terminals(t)
	start := h.poll("t2", nil, 0, false)
	h.report(herdr.TerminalUpdate{Members: map[string]herdr.TerminalInfo{}, Changes: []herdr.TerminalChange{{Terminal: "t2", Change: "finished"}}})
	end := h.poll("t2", &start.Cursor, 1, false)
	h.reject(terminalParams("t2", &end.Cursor), codeNotFound)
	h.report(herdr.TerminalUpdate{Changes: []herdr.TerminalChange{{Terminal: "t2", Change: "gap"}}})
	gap := h.poll("t2", &end.Cursor, 0, true)
	h.reject(terminalParams("t2", &gap.Cursor), codeNotFound)
}

func TestTerminalPolicy(t *testing.T) {
	h := terminals(t)
	list, _ := h.listEvents(t.Context(), nil, nil)
	if len(list.Events) != 1 || list.Events[0].Name != terminalEventName {
		t.Fatal(list)
	}
	for _, args := range []map[string]any{nil, {"children": false}, {"terminal": "name"}, {"terminal": "t3", "children": true}} {
		h.reject(&eventsPollParams{Name: terminalEventName, Arguments: args}, jsonrpc.CodeInvalidParams)
	}
	h.events.terminal = ""
	if _, err := h.pollEvents(t.Context(), nil, terminalParams("children", nil)); err == nil || !strings.Contains(err.Error(), "HC_TERMINAL_ID") {
		t.Fatal(err)
	}
	h.reject(&eventsPollParams{Name: statusEventName}, codeNotFound)
	delete(h.toolSet, "terminal_wait")
	list, _ = h.listEvents(t.Context(), nil, nil)
	if len(list.Events) != 0 || h.events.feed != nil {
		t.Fatal(list)
	}
	h.reject(terminalParams("t2", nil), codeNotFound)
}

func TestTerminalReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := terminals(t)
		attempts := 0
		h.events.terminals = func() herdr.TerminalFeed {
			return func(ctx context.Context, report func(herdr.TerminalUpdate)) error {
				attempts++
				if attempts == 1 {
					return errors.New("offline")
				}
				report(herdr.TerminalUpdate{Members: map[string]herdr.TerminalInfo{"t2": {}}, Gap: attempts > 2})
				if attempts == 2 {
					<-time.After(time.Second)
					report(herdr.TerminalUpdate{Changes: []herdr.TerminalChange{{Terminal: "t2", Change: "status"}}})
					return errors.New("disconnected")
				}
				<-ctx.Done()
				return ctx.Err()
			}
		}
		h.reject(terminalParams("t2", nil), jsonrpc.CodeInternalError)
		<-time.After(500 * time.Millisecond)
		synctest.Wait()
		start := h.poll("t2", nil, 0, false)
		<-time.After(time.Second)
		synctest.Wait()
		end := h.poll("t2", &start.Cursor, 1, true)
		h.reject(terminalParams("t2", &end.Cursor), jsonrpc.CodeInternalError)
		<-time.After(500 * time.Millisecond)
		synctest.Wait()
		h.poll("t2", &end.Cursor, 0, true)
	})
}

func TestCloseDuringTerminalPoll(t *testing.T) {
	h := terminals(t)
	started := make(chan struct{})
	h.events.terminals = func() herdr.TerminalFeed {
		return func(ctx context.Context, _ func(herdr.TerminalUpdate)) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}
	}
	done := make(chan error, 1)
	go func() { _, err := h.pollEvents(t.Context(), nil, terminalParams("t2", nil)); done <- err }()
	<-started
	h.Close()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "shutting down") {
		t.Fatal(err)
	}
}

func TestTerminalAddress(t *testing.T) {
	for _, addr := range []string{"t1", "t10", "t9s", "t1000", "box/t1kc", "0._-/t100", strings.Repeat("a", 32) + "/t9zz"} {
		if !terminalAddress.MatchString(addr) {
			t.Errorf("rejected valid address %q", addr)
		}
	}
	for _, addr := range []string{"reviewer", "t0", "t01", "t1a", "Box/t1", "-box/t1", strings.Repeat("a", 33) + "/t1"} {
		if terminalAddress.MatchString(addr) {
			t.Errorf("accepted invalid address %q", addr)
		}
	}
}
