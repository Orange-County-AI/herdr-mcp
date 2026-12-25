package mcpserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/execution-associates/herdr-mcp/internal/herdr"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Experimental, poll-only MCP Events (SEP-3415) for pane or terminal status.
// Everything lives in memory: whatever cannot be replayed is reported to the
// client as truncated.

const (
	eventsExtension = "io.modelcontextprotocol/events"
	statusEventName = "pane.agent_status_changed"

	eventsDefaultPage = 100
	eventsBuffer      = 256
	eventsMaxWatches  = 32
	// The spec lets a client poll less often than nextPollMs, so the lease is
	// far longer than the interval.
	eventsIdleLease   = 5 * time.Minute
	eventsSweep       = 30 * time.Second
	eventsNextPollMs  = 2000
	eventsPollTimeout = 30 * time.Second

	codeNotFound          = -32023
	codeResourceExhausted = -32025
)

type eventsListParams struct {
	mcp.ParamsBase
	Cursor string `json:"cursor,omitempty"`
}

type eventsListResult struct {
	mcp.ResultBase
	ResultType string            `json:"resultType"`
	Events     []eventDescriptor `json:"events"`
}

type eventDescriptor struct {
	Name          string         `json:"name"`
	Description   string         `json:"description"`
	Delivery      []string       `json:"delivery"`
	InputSchema   map[string]any `json:"inputSchema"`
	PayloadSchema map[string]any `json:"payloadSchema"`
}

type eventsPollParams struct {
	mcp.ParamsBase
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments,omitempty"`
	Cursor    *string        `json:"cursor,omitempty"`
	MaxAgeMs  *int64         `json:"maxAgeMs,omitempty"`
	MaxEvents *int           `json:"maxEvents,omitempty"`
}

type eventsPollResult struct {
	mcp.ResultBase
	ResultType string            `json:"resultType"`
	Events     []eventOccurrence `json:"events"`
	Cursor     string            `json:"cursor"`
	Truncated  bool              `json:"truncated"`
	HasMore    bool              `json:"hasMore"`
	NextPollMs int               `json:"nextPollMs"`
}

type eventOccurrence struct {
	EventID   string `json:"eventId"`
	Name      string `json:"name"`
	Timestamp string `json:"timestamp"`
	Data      any    `json:"data"`

	seq      uint64
	received time.Time
}

type statusData struct {
	PaneID      string `json:"pane_id"`
	AgentStatus string `json:"agent_status"`
}

type watchKey struct{ socket, pane string }

// statusWatch is the buffer for one pane on one socket. It outlives its stream,
// so events already received survive the source going away.
type statusWatch struct {
	// starting serialises stream start-up; every other field is guarded by
	// statusEvents.mu.
	starting sync.Mutex

	eventLog
	status string
	stream *herdr.StatusStream
	polled time.Time
	closed bool
}

type eventLog struct {
	epoch  string
	last   uint64 // highest sequence assigned
	lost   uint64 // cursors below this may have missed something
	events []eventOccurrence
}

type statusEvents struct {
	terminals func() herdr.TerminalFeed
	terminal  string
	feed      *terminalWatch
	mu        sync.Mutex
	watches   map[watchKey]*statusWatch
	closed    bool
	stop      chan struct{}

	lease time.Duration
	now   func() time.Time
}

func newStatusEvents() *statusEvents {
	events := &statusEvents{
		watches: map[watchKey]*statusWatch{},
		stop:    make(chan struct{}),
		lease:   eventsIdleLease,
		now:     time.Now,
	}
	go func() {
		ticker := time.NewTicker(eventsSweep)
		defer ticker.Stop()
		for {
			select {
			case <-events.stop:
				return
			case <-ticker.C:
				events.sweep()
			}
		}
	}()
	return events
}

func (e *statusEvents) sweep() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.feed != nil && e.now().Sub(e.feed.polled) >= e.lease {
		e.dropFeedLocked()
	}
	for key, watch := range e.watches {
		if e.now().Sub(watch.polled) >= e.lease {
			e.dropLocked(key, watch)
		}
	}
}

func (e *statusEvents) dropLocked(key watchKey, watch *statusWatch) {
	watch.closed = true
	if watch.stream != nil {
		_ = watch.stream.Close()
		watch.stream = nil
	}
	if e.watches[key] == watch {
		delete(e.watches, key)
	}
}

// reset drops every watch; outstanding cursors then report truncated.
func (e *statusEvents) reset() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.dropFeedLocked()
	for key, watch := range e.watches {
		e.dropLocked(key, watch)
	}
}

func (e *statusEvents) close() {
	e.mu.Lock()
	if !e.closed {
		e.closed = true
		close(e.stop)
	}
	e.mu.Unlock()
	e.reset()
}

func (e *statusEvents) watch(key watchKey) (*statusWatch, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, errors.New("the bridge is shutting down")
	}
	watch := e.watches[key]
	if watch == nil {
		if len(e.watches) >= eventsMaxWatches {
			return nil, &jsonrpc.Error{
				Code:    codeResourceExhausted,
				Message: "ResourceExhausted: too many watched panes",
				Data:    json.RawMessage(fmt.Sprintf(`{"limit":"subscriptions","max":%d}`, eventsMaxWatches)),
			}
		}
		watch = &statusWatch{eventLog: newEventLog()}
		e.watches[key] = watch
	}
	watch.polled = e.now()
	return watch, nil
}

func newEventLog() eventLog {
	var random [8]byte
	rand.Read(random[:])
	return eventLog{epoch: hex.EncodeToString(random[:])}
}

type pollRequest struct {
	epoch     string // empty for a null cursor
	seq       uint64
	maxEvents int
	maxAge    *int64
}

// pending reports whether events are already buffered for this cursor.
func (e *statusEvents) pending(watch *statusWatch, request pollRequest) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return request.epoch == watch.epoch && len(watch.events) > 0 &&
		watch.events[len(watch.events)-1].seq > request.seq
}

func (e *statusEvents) poll(ctx context.Context, caller herdr.Transport, socket, pane string, request pollRequest) (*eventsPollResult, error) {
	key := watchKey{socket, pane}
	for {
		watch, err := e.watch(key)
		if err != nil {
			return nil, err
		}
		watch.starting.Lock()
		e.mu.Lock()
		closed := watch.closed
		e.mu.Unlock()
		if closed {
			watch.starting.Unlock()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			continue
		}
		// What is buffered is handed over without asking Herdr anything, so a
		// last transition outlives its pane and its connection.
		if !e.pending(watch, request) {
			err = e.refresh(ctx, caller, key, watch)
		}
		watch.starting.Unlock()
		if err != nil {
			return nil, err
		}
		return e.read(watch, request), nil
	}
}

// refresh checks the pane still exists and (re)opens its stream. The check is
// needed on every quiet poll: Herdr leaves a closed pane's subscription open
// and silent. It also runs the transport's protocol check before anything else
// is sent to a routed socket.
func (e *statusEvents) refresh(ctx context.Context, caller herdr.Transport, key watchKey, watch *statusWatch) error {
	_, err := paneStatus(ctx, caller, key.pane)
	e.mu.Lock()
	connected, started := watch.stream != nil, watch.status != ""
	e.mu.Unlock()
	if err == nil && !connected {
		err = e.connect(ctx, caller, key, watch)
	}
	if err != nil {
		var apiErr *herdr.APIError
		gone := errors.As(err, &apiErr) && apiErr.Code == "pane_not_found"
		// A gone pane, or a watch that never started, is not worth a slot.
		if gone || !started {
			e.mu.Lock()
			e.dropLocked(key, watch)
			e.mu.Unlock()
		}
	}
	return err
}

// connect subscribes first and reads the baseline second, so a change between
// the two is either in the baseline or arrives on the stream.
func (e *statusEvents) connect(ctx context.Context, caller herdr.Transport, key watchKey, watch *statusWatch) error {
	stream, err := herdr.SubscribePaneStatus(ctx, key.socket, key.pane)
	if err != nil {
		return err
	}
	status, err := paneStatus(ctx, caller, key.pane)
	if err != nil {
		_ = stream.Close()
		return err
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if watch.closed {
		_ = stream.Close()
		return errors.New("the watch was reset while connecting; poll again")
	}
	if watch.status != "" { // a reconnect: whatever happened in between is gone
		watch.last++
		watch.lost = watch.last
	}
	watch.status, watch.stream = status, stream
	go e.consume(watch, key.pane, stream)
	return nil
}

func paneStatus(ctx context.Context, caller herdr.Transport, pane string) (string, error) {
	params, err := json.Marshal(map[string]string{"pane_id": pane})
	if err != nil {
		return "", err
	}
	result, err := caller.Call(ctx, "pane.get", params)
	if err != nil {
		return "", err
	}
	var decoded struct {
		Pane struct {
			AgentStatus string `json:"agent_status"`
		} `json:"pane"`
	}
	if err := json.Unmarshal(result, &decoded); err != nil || decoded.Pane.AgentStatus == "" {
		return "", errors.New("pane.get returned no agent_status")
	}
	return decoded.Pane.AgentStatus, nil
}

// consume labels events with the pane the client asked for: after a move Herdr
// keeps the old ID working but reports the new one.
func (e *statusEvents) consume(watch *statusWatch, pane string, stream *herdr.StatusStream) {
	defer stream.Close()
	for {
		status, err := stream.Next()
		e.mu.Lock()
		if watch.stream != stream {
			e.mu.Unlock()
			return
		}
		if err != nil {
			watch.stream = nil
			e.mu.Unlock()
			return
		}
		e.appendLocked(watch, pane, status)
		e.mu.Unlock()
	}
}

// appendLocked drops repeats: Herdr also reports title and label changes, which
// carry nothing once the payload is only the status.
func (e *statusEvents) appendLocked(watch *statusWatch, pane, status string) {
	if status == watch.status {
		return
	}
	watch.status = status
	watch.eventLog.append(statusEventName, statusData{PaneID: pane, AgentStatus: status}, e.now(), eventsBuffer)
}

func (watch *eventLog) append(name string, data any, received time.Time, limit int) {
	watch.last++

	watch.events = append(watch.events, eventOccurrence{
		EventID:   watch.epoch + "-" + strconv.FormatUint(watch.last, 10),
		Name:      name,
		Timestamp: received.UTC().Format(time.RFC3339Nano),
		Data:      data,
		seq:       watch.last,
		received:  received,
	})
	if extra := len(watch.events) - limit; extra > 0 {
		watch.lost = max(watch.lost, watch.events[extra-1].seq)
		watch.events = append(watch.events[:0], watch.events[extra:]...)
	}
}

func (e *statusEvents) read(watch *statusWatch, request pollRequest) *eventsPollResult {
	e.mu.Lock()
	defer e.mu.Unlock()
	return watch.eventLog.read(request, e.now(), nil)
}

func (watch *eventLog) read(request pollRequest, now time.Time, matches func(eventOccurrence) bool) *eventsPollResult {
	result := &eventsPollResult{
		ResultType: "complete",
		Events:     []eventOccurrence{},
		NextPollMs: eventsNextPollMs,
	}
	position := watch.last
	switch {
	case request.epoch == "": // start from now
	case request.epoch != watch.epoch || request.seq > watch.last:
		result.Truncated = true
	default:
		result.Truncated = request.seq < watch.lost
		for _, event := range watch.events {
			if event.seq <= request.seq || matches != nil && !matches(event) {
				continue
			}
			if request.maxAge != nil && now.Sub(event.received).Milliseconds() > *request.maxAge {
				result.Truncated = true
				continue
			}
			if len(result.Events) == request.maxEvents {
				result.HasMore = true
				position = result.Events[len(result.Events)-1].seq
				break
			}
			result.Events = append(result.Events, event)
		}
	}
	result.Cursor = watch.epoch + "." + strconv.FormatUint(position, 10)
	return result
}

func invalidParams(format string, args ...any) error {
	return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: fmt.Sprintf(format, args...)}
}

func parsePoll(params *eventsPollParams) (pane, selector string, request pollRequest, err error) {
	for key, value := range params.Arguments {
		text, ok := value.(string)
		if !ok || strings.TrimSpace(text) == "" {
			return "", "", request, invalidParams("argument %q must be a non-empty string", key)
		}
		switch key {
		case "pane_id":
			pane = strings.TrimSpace(text)
		case machineArgument:
			selector = strings.TrimSpace(text)
		default:
			return "", "", request, invalidParams("unknown argument %q", key)
		}
	}
	if pane == "" {
		return "", "", request, invalidParams("arguments.pane_id is required")
	}
	request, err = parseLimits(params, eventsBuffer)
	if err != nil {
		return "", "", request, err
	}
	if params.Cursor != nil {
		epoch, number, found := strings.Cut(*params.Cursor, ".")
		seq, parseErr := strconv.ParseUint(number, 10, 64)
		if !found || epoch == "" || parseErr != nil {
			return "", "", request, invalidParams("cursor was not issued by this server")
		}
		request.epoch, request.seq = epoch, seq
	}
	return pane, selector, request, nil
}

func parseLimits(params *eventsPollParams, limit int) (request pollRequest, err error) {
	request.maxEvents = eventsDefaultPage
	if params.MaxEvents != nil {
		if *params.MaxEvents < 1 {
			return request, invalidParams("maxEvents must be at least 1")
		}
		request.maxEvents = min(*params.MaxEvents, limit)
	}
	if params.MaxAgeMs != nil && *params.MaxAgeMs < 0 {
		return request, invalidParams("maxAgeMs must not be negative")
	}
	request.maxAge = params.MaxAgeMs
	return request, nil
}

func (s *Server) eventName() string {
	if s.events.terminals != nil {
		return terminalEventName
	}
	return statusEventName
}

func (s *Server) eventsAllowed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	method := "events_wait"
	if s.events.terminals != nil {
		method = "terminal_wait"
	}
	_, allowed := s.toolSet[method]
	return allowed
}

func (s *Server) listEvents(context.Context, *mcp.ServerSession, *eventsListParams) (*eventsListResult, error) {
	result := &eventsListResult{ResultType: "complete", Events: []eventDescriptor{}}
	if !s.eventsAllowed() {
		return result, nil
	}
	if s.events.terminals != nil {
		result.Events = append(result.Events, terminalDescriptor())
		return result, nil
	}
	properties := map[string]any{"pane_id": map[string]any{"type": "string", "description": "Pane to watch."}}
	if s.Machines != nil {
		properties[machineArgument] = map[string]any{"type": "string", "description": machineArgumentDescription}
	}
	result.Events = append(result.Events, eventDescriptor{
		Name:        statusEventName,
		Description: "A pane's agent status changed.",
		Delivery:    []string{"poll"},
		InputSchema: map[string]any{
			"type": "object", "properties": properties,
			"required": []string{"pane_id"}, "additionalProperties": false,
		},
		PayloadSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pane_id":      map[string]any{"type": "string"},
				"agent_status": map[string]any{"type": "string"},
			},
			"required": []string{"pane_id", "agent_status"},
		},
	})
	return result, nil
}

func (s *Server) pollEvents(ctx context.Context, _ *mcp.ServerSession, params *eventsPollParams) (*eventsPollResult, error) {
	// The SDK passes nil when a request has no params.
	if params == nil {
		return nil, invalidParams("params are required")
	}
	if params.Name != s.eventName() || !s.eventsAllowed() {
		return nil, &jsonrpc.Error{Code: codeNotFound, Message: "NotFound: no such event", Data: json.RawMessage(`{"kind":"event"}`)}
	}
	ctx, cancel := context.WithTimeout(ctx, eventsPollTimeout)
	defer cancel()
	if s.events.terminals != nil {
		return s.pollTerminals(ctx, params)
	}
	pane, selector, request, err := parsePoll(params)
	if err != nil {
		return nil, err
	}
	// Resolved on every poll, like a tool call: a removed or edited route must
	// not keep serving, and resolving keeps an SSH forward from idling out.
	caller, err := s.callerFor(ctx, "events.wait", selector)
	if err != nil {
		return nil, rpcError(err)
	}
	socket, ok := herdr.SocketOf(caller)
	if !ok {
		return nil, rpcError(errors.New("this transport cannot hold an event stream"))
	}
	result, err := s.events.poll(ctx, caller, socket, pane, request)
	if err != nil {
		return nil, rpcError(err)
	}
	return result, nil
}

// rpcError gives every failure a code; the SDK sends a plain error as code 0.
func rpcError(err error) error {
	var rpc *jsonrpc.Error
	if errors.As(err, &rpc) {
		return rpc
	}
	var apiErr *herdr.APIError
	if errors.As(err, &apiErr) && apiErr.Code == "pane_not_found" {
		return &jsonrpc.Error{Code: codeNotFound, Message: "NotFound: " + apiErr.Message}
	}
	return &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: err.Error()}
}

func (s *Server) registerEvents(options Options) error {
	s.events = newStatusEvents()
	s.events.terminals, s.events.terminal = options.Terminals, options.Terminal
	if err := mcp.AddReceivingCustomMethod(s.MCP, "events/list", s.listEvents); err != nil {
		return err
	}
	return mcp.AddReceivingCustomMethod(s.MCP, "events/poll", s.pollEvents)
}

// Close releases event streams. It is a no-op without experimental events.
func (s *Server) Close() {
	if s.events != nil {
		s.events.close()
	}
}
