package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/execution-associates/herdr-mcp/internal/herdr"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const eventsSchema = `{
  "protocol": 20,
  "schema_version": 1,
  "schemas": {
    "request": {
      "oneOf": [{
        "properties": {
          "method": {"const": "pane.get"},
          "params": {"$ref": "#/schemas/request/$defs/Params"}
        }
      }, {
        "properties": {
          "method": {"const": "events.wait"},
          "params": {"$ref": "#/schemas/request/$defs/Params"}
        }
      }],
      "$defs": {"Params": {"type": "object", "properties": {}}}
    }
  }
}`

// fakeHerdr answers pane.get and holds events.subscribe connections open.
type fakeHerdr struct {
	socket string

	mu         sync.Mutex
	statuses   map[string]string
	streams    map[string]net.Conn
	subscribes int
}

func newFakeHerdr(t *testing.T) *fakeHerdr {
	t.Helper()
	fake := &fakeHerdr{
		socket:   filepath.Join(t.TempDir(), "herdr.sock"),
		statuses: map[string]string{"p1": "idle"},
		streams:  map[string]net.Conn{},
	}
	listener, err := net.Listen("unix", fake.socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go fake.serve(conn)
		}
	}()
	return fake
}

func (f *fakeHerdr) serve(conn net.Conn) {
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		conn.Close()
		return
	}
	var request struct {
		Method string `json:"method"`
		Params struct {
			PaneID        string `json:"pane_id"`
			Subscriptions []struct {
				PaneID string `json:"pane_id"`
			} `json:"subscriptions"`
		} `json:"params"`
	}
	_ = json.Unmarshal(line, &request)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch request.Method {
	case "pane.get":
		defer conn.Close()
		if status, ok := f.statuses[request.Params.PaneID]; ok {
			fmt.Fprintf(conn, `{"id":"x","result":{"type":"pane_info","pane":{"agent_status":%q}}}`+"\n", status)
		} else {
			fmt.Fprintln(conn, `{"id":"x","error":{"code":"pane_not_found","message":"pane not found"}}`)
		}
	case "events.subscribe":
		f.subscribes++
		f.streams[request.Params.Subscriptions[0].PaneID] = conn
		fmt.Fprintln(conn, `{"id":"x","result":{"type":"subscription_started"}}`)
	default:
		conn.Close()
	}
}

func (f *fakeHerdr) report(pane, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses[pane] = status
	// The ID on the wire differs from the subscribed one, as after a pane move.
	fmt.Fprintf(f.streams[pane], `{"event":"pane.agent_status_changed","data":{"pane_id":"moved","agent_status":%q,"title":"secret"}}`+"\n", status)
}

func (f *fakeHerdr) drop(pane string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.streams[pane].Close()
}

type eventsHarness struct {
	t      *testing.T
	fake   *fakeHerdr
	server *Server

	mu    sync.Mutex
	clock time.Time
}

func newEventsHarness(t *testing.T, deny ...string) *eventsHarness {
	t.Helper()
	schema, err := herdr.ParseSchema([]byte(eventsSchema))
	if err != nil {
		t.Fatal(err)
	}
	h := &eventsHarness{t: t, fake: newFakeHerdr(t), clock: time.Unix(1_000_000, 0)}
	h.server, err = New(Options{
		Schema: schema, Client: &herdr.Client{SocketPath: h.fake.socket},
		Version: "test", Deny: deny, ExperimentalEvents: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.server.Close)
	h.server.events.mu.Lock()
	h.server.events.now = func() time.Time {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.clock
	}
	h.server.events.mu.Unlock()
	return h
}

func (h *eventsHarness) advance(d time.Duration) {
	h.mu.Lock()
	h.clock = h.clock.Add(d)
	h.mu.Unlock()
}

func (h *eventsHarness) try(pane string, cursor *string, edit ...func(*eventsPollParams)) (*eventsPollResult, error) {
	params := &eventsPollParams{Name: statusEventName, Arguments: map[string]any{"pane_id": pane}, Cursor: cursor}
	for _, apply := range edit {
		apply(params)
	}
	return h.server.pollEvents(context.Background(), nil, params)
}

func (h *eventsHarness) poll(cursor *string, edit ...func(*eventsPollParams)) *eventsPollResult {
	h.t.Helper()
	result, err := h.try("p1", cursor, edit...)
	if err != nil {
		h.t.Fatal(err)
	}
	return result
}

// waitFor blocks until the stream reader has caught up with what the fake sent.
func (h *eventsHarness) waitFor(condition func(*statusWatch) bool) {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h.server.events.mu.Lock()
		done := false
		for key, watch := range h.server.events.watches {
			if key.pane == "p1" {
				done = condition(watch)
			}
		}
		h.server.events.mu.Unlock()
		if done {
			return
		}
		time.Sleep(time.Millisecond)
	}
	h.t.Fatal("condition never held")
}

func lastIs(n uint64) func(*statusWatch) bool {
	return func(w *statusWatch) bool { return w.last == n }
}

func disconnected(w *statusWatch) bool { return w.stream == nil }

func statuses(result *eventsPollResult) string {
	var out []string
	for _, event := range result.Events {
		out = append(out, event.Data.(statusData).AgentStatus)
	}
	return strings.Join(out, ",")
}

func errorCode(err error) int64 {
	var rpc *jsonrpc.Error
	if errors.As(err, &rpc) {
		return rpc.Code
	}
	return 0
}

func TestEventsCursorsPagesAndRepeats(t *testing.T) {
	h := newEventsHarness(t)
	start := h.poll(nil)
	if len(start.Events) != 0 || start.Truncated || start.HasMore || start.Cursor == "" || start.ResultType != "complete" {
		t.Fatalf("start = %+v", start)
	}
	for _, status := range []string{"idle", "working", "working", "blocked", "done"} {
		h.fake.report("p1", status)
	}
	h.waitFor(lastIs(3))

	one := 1
	first := h.poll(&start.Cursor, func(p *eventsPollParams) { p.MaxEvents = &one })
	if statuses(first) != "working" || !first.HasMore || first.Truncated {
		t.Fatalf("first = %+v", first)
	}
	rest := h.poll(&first.Cursor)
	if statuses(rest) != "blocked,done" || rest.HasMore || rest.Truncated {
		t.Fatalf("rest = %+v", rest)
	}
	if again := h.poll(&first.Cursor); again.Events[0].EventID != rest.Events[0].EventID {
		t.Fatal("event id changed between polls")
	}
	if empty := h.poll(&rest.Cursor); len(empty.Events) != 0 || empty.Truncated || empty.Cursor != rest.Cursor {
		t.Fatalf("empty = %+v", empty)
	}
	if rest.Events[0].Data.(statusData).PaneID != "p1" {
		t.Fatalf("pane_id = %q", rest.Events[0].Data.(statusData).PaneID)
	}
	encoded, _ := json.Marshal(rest)
	if strings.Contains(string(encoded), "secret") {
		t.Fatalf("metadata leaked: %s", encoded)
	}
	if h.fake.subscribes != 1 {
		t.Fatalf("subscribes = %d", h.fake.subscribes)
	}
}

func TestEventsTruncation(t *testing.T) {
	h := newEventsHarness(t)
	start := h.poll(nil)

	// Overflow.
	for i := range eventsBuffer + 1 {
		h.fake.report("p1", []string{"working", "idle"}[i%2])
	}
	h.waitFor(lastIs(eventsBuffer + 1))
	many := 10_000
	over := h.poll(&start.Cursor, func(p *eventsPollParams) { p.MaxEvents = &many })
	if !over.Truncated || len(over.Events) != eventsBuffer {
		t.Fatalf("overflow: truncated=%t events=%d", over.Truncated, len(over.Events))
	}

	// Age cutoff.
	h.fake.report("p1", "blocked")
	h.waitFor(lastIs(eventsBuffer + 2))
	h.advance(time.Minute)
	age := int64(1000)
	aged := h.poll(&over.Cursor, func(p *eventsPollParams) { p.MaxAgeMs = &age })
	if !aged.Truncated || len(aged.Events) != 0 {
		t.Fatalf("age = %+v", aged)
	}

	// A cursor this watch never issued.
	for _, cursor := range []string{"deadbeef.0", strings.Split(aged.Cursor, ".")[0] + ".99999"} {
		if got := h.poll(&cursor); !got.Truncated || len(got.Events) != 0 {
			t.Fatalf("%s = %+v", cursor, got)
		}
	}

	// Idle expiry: kept within the lease, dropped past it.
	h.advance(eventsIdleLease - time.Second)
	h.server.events.sweep()
	if got := h.poll(&aged.Cursor); got.Truncated {
		t.Fatal("expired inside the lease")
	}
	h.advance(eventsIdleLease)
	h.server.events.sweep()
	expired := h.poll(&aged.Cursor)
	if !expired.Truncated {
		t.Fatal("idle expiry not reported")
	}

	// Schema reload.
	schema, _ := herdr.ParseSchema([]byte(eventsSchema))
	if _, _, err := h.server.Reload(schema); err != nil {
		t.Fatal(err)
	}
	if got := h.poll(&expired.Cursor); !got.Truncated {
		t.Fatal("reload not reported")
	}
}

func TestEventsSourceLoss(t *testing.T) {
	h := newEventsHarness(t)
	start := h.poll(nil)
	h.fake.report("p1", "done")
	h.waitFor(lastIs(1))
	h.fake.drop("p1")
	h.waitFor(disconnected)

	// What was received is delivered before anything reconnects.
	before := h.poll(&start.Cursor)
	if statuses(before) != "done" || before.Truncated || h.fake.subscribes != 1 {
		t.Fatalf("before = %+v subscribes=%d", before, h.fake.subscribes)
	}
	after := h.poll(&before.Cursor)
	if !after.Truncated || len(after.Events) != 0 || h.fake.subscribes != 2 {
		t.Fatalf("after = %+v subscribes=%d", after, h.fake.subscribes)
	}
	h.fake.report("p1", "working")
	h.waitFor(lastIs(3))
	if got := h.poll(&after.Cursor); statuses(got) != "working" || got.Truncated {
		t.Fatalf("resumed = %+v", got)
	}

	// A failed reconnect is an error and costs the cursor nothing.
	h.fake.drop("p1")
	h.waitFor(disconnected)
	h.fake.mu.Lock()
	delete(h.fake.statuses, "p1")
	h.fake.mu.Unlock()
	cursor := h.poll(&after.Cursor).Cursor
	if _, err := h.try("p1", &cursor); errorCode(err) != codeNotFound {
		t.Fatalf("closed pane err = %v", err)
	}
	h.fake.mu.Lock()
	h.fake.statuses["p1"] = "idle"
	h.fake.mu.Unlock()
	if got := h.poll(&cursor); !got.Truncated {
		t.Fatal("recovery not reported")
	}
}

// Herdr keeps a closed pane's subscription open and silent.
func TestEventsNoticeAClosedPaneOnALiveStream(t *testing.T) {
	h := newEventsHarness(t)
	start := h.poll(nil)
	h.fake.report("p1", "done")
	h.waitFor(lastIs(1))
	h.fake.mu.Lock()
	delete(h.fake.statuses, "p1")
	h.fake.mu.Unlock()
	last := h.poll(&start.Cursor)
	if statuses(last) != "done" {
		t.Fatalf("last = %+v", last)
	}
	if _, err := h.try("p1", &last.Cursor); errorCode(err) != codeNotFound {
		t.Fatalf("closed pane err = %v", err)
	}
	if n := len(h.server.events.watches); n != 0 {
		t.Fatalf("watches = %d", n)
	}
}

func TestEventsErrorsAlwaysCarryACode(t *testing.T) {
	h := newEventsHarness(t)
	_, err := h.try("p1", nil, func(p *eventsPollParams) { p.Arguments["machine"] = "minime" })
	if errorCode(err) != jsonrpc.CodeInternalError {
		t.Fatalf("err = %v", err)
	}
}

func TestEventsErrorsAndCapacity(t *testing.T) {
	h := newEventsHarness(t)
	bad := "nonsense"
	zero, negative := 0, int64(-1)
	for name, edit := range map[string]func(*eventsPollParams){
		"no pane":    func(p *eventsPollParams) { p.Arguments = nil },
		"extra":      func(p *eventsPollParams) { p.Arguments["status"] = "done" },
		"empty":      func(p *eventsPollParams) { p.Arguments["machine"] = " " },
		"cursor":     func(p *eventsPollParams) { p.Cursor = &bad },
		"max events": func(p *eventsPollParams) { p.MaxEvents = &zero },
		"max age":    func(p *eventsPollParams) { p.MaxAgeMs = &negative },
	} {
		if _, err := h.try("p1", nil, edit); errorCode(err) != jsonrpc.CodeInvalidParams {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := h.server.pollEvents(context.Background(), nil, nil); errorCode(err) != jsonrpc.CodeInvalidParams {
		t.Fatalf("no params: %v", err)
	}
	if _, err := h.try("nope", nil); errorCode(err) != codeNotFound {
		t.Fatalf("unknown pane: %v", err)
	}
	if _, err := h.try("p1", nil, func(p *eventsPollParams) { p.Name = "other" }); errorCode(err) != codeNotFound {
		t.Fatalf("unknown event: %v", err)
	}
	for i := range eventsMaxWatches {
		pane := fmt.Sprintf("w%d", i)
		h.fake.mu.Lock()
		h.fake.statuses[pane] = "idle"
		h.fake.mu.Unlock()
		if _, err := h.try(pane, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.try("p1", nil); errorCode(err) != codeResourceExhausted {
		t.Fatalf("capacity: %v", err)
	}
}

func TestEventsFollowEventsWaitPolicy(t *testing.T) {
	h := newEventsHarness(t, "events.wait")
	list, err := h.server.listEvents(context.Background(), nil, nil)
	if err != nil || len(list.Events) != 0 {
		t.Fatalf("list = %+v err=%v", list, err)
	}
	if _, err := h.try("p1", nil); errorCode(err) != codeNotFound || h.fake.subscribes != 0 {
		t.Fatalf("err = %v subscribes=%d", err, h.fake.subscribes)
	}
}

func TestEventsCloseReleasesStreams(t *testing.T) {
	h := newEventsHarness(t)
	h.poll(nil)
	h.server.Close()
	h.server.Close()
	h.fake.mu.Lock()
	conn := h.fake.streams["p1"]
	h.fake.mu.Unlock()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("stream still open: %v", err)
	}
	if _, err := h.try("p1", nil); err == nil {
		t.Fatal("polled after close")
	}
}

// The wire shape: what a 2026-07-28 client sees with the flag on and off.
func TestEventsOverTheProtocol(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			fake := newFakeHerdr(t)
			schema, _ := herdr.ParseSchema([]byte(eventsSchema))
			server, err := New(Options{Schema: schema, Client: &herdr.Client{SocketPath: fake.socket}, Version: "test", ExperimentalEvents: enabled})
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			client := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "1"}, nil)
			if err := mcp.AddSendingCustomMethod[*eventsPollParams, *eventsPollResult](client, "events/poll"); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			clientSide, serverSide := mcp.NewInMemoryTransports()
			serverSession, err := server.MCP.Connect(ctx, serverSide, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer serverSession.Close()
			session, err := client.Connect(ctx, clientSide, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			capabilities := session.InitializeResult().Capabilities
			if _, advertised := capabilities.Extensions[eventsExtension]; advertised != enabled {
				t.Fatalf("capabilities = %+v", capabilities)
			}
			if capabilities.Logging == nil || capabilities.Tools == nil {
				t.Fatalf("lost a default capability: %+v", capabilities)
			}
			result, err := mcp.CallCustomMethod[*eventsPollParams, *eventsPollResult](ctx, session, "events/poll",
				&eventsPollParams{Name: statusEventName, Arguments: map[string]any{"pane_id": "p1"}})
			if enabled && (err != nil || result.Cursor == "" || result.ResultType != "complete") {
				t.Fatalf("result = %+v err=%v", result, err)
			}
			if !enabled && errorCode(err) != jsonrpc.CodeMethodNotFound {
				t.Fatalf("disabled err = %v", err)
			}
		})
	}
}
