package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/execution-associates/herdr-mcp/internal/herdr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const instructions = `This server exposes the active Herdr terminal session's socket API.
Each MCP tool maps directly to one Herdr method: underscores in the tool name correspond to dots in the socket method name (agent_read calls agent.read).

Common agent workflow: worktree_create or workspace_create creates a root_pane.pane_id; pane_split creates another pane_id; agent_start requires that existing pane_id and does not create panes. agent_start waits for interactive readiness when possible. Then call agent_prompt with target (agent name or pane_id) and text; use agent_wait to wait for status and agent_read with source=recent_unwrapped to read output.

Read source values are visible (rendered viewport), recent (scrollback with soft wraps), recent_unwrapped (scrollback with wraps joined; best for logs), and detection (agent detector buffer).
Use session_snapshot or the list methods to discover stable workspace, tab, pane, and agent identifiers before mutating state.
Prefer agent_prompt, agent_wait, and agent_read for agent conversations. pane_send_text and pane_send_keys are lower-level terminal input and can interleave with an agent's active turn.
Close, remove, unlink, uninstall, release, and server-stop methods are destructive. Only call them when the user explicitly intends that state change.
events_subscribe and harness-internal lifecycle reporting are intentionally omitted from this client-facing tool surface.

Session routing: most tools take an optional machine argument. Call machine_list for a live roster of local sessions and saved SSH machines with their sessions or per-host discovery errors. Copy a selector: local:<name> reaches a local socket without SSH, ssh:<profile-id>/<session> reaches that remote session, and ssh:<profile-id> uses the saved profile's configured session. Components are percent-encoded when necessary. Existing machine labels/IDs and unambiguous bare local session names work; name collisions require explicit selectors. Omit machine for the bridge startup socket. IDs are scoped per session: discover them on the intended session and keep the same selector on follow-up calls. Stopped sessions, missing sockets and protocol mismatches fail explicitly; routing never starts a server or falls back to another socket. Connections to remote sessions use SSH on first use. A connection error does not prove a mutation was not applied; inspect state on the same session before retrying. Client-scoped tools (window title, popup, announcements, live handoff) act on the attached startup client and take no machine argument.`

// defaultSlowCallThreshold is the point past which a *successful* call still
// earns a log line. This server writes no response bytes until the tool
// returns, so a call that runs this long is one an HTTP intermediary may
// already have given up on -- the client sees a dead request while the server
// sees a success, and only the log connects the two.
const defaultSlowCallThreshold = 60 * time.Second

// Caller is the Herdr transport tool calls dispatch through. Production passes
// a *herdr.Queue so calls are admission-controlled and survive an outage; tests
// pass a bare *herdr.Client.
type Caller interface {
	Call(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error)
}

// Server wraps a dynamically registered MCP server and its source schema.
type Server struct {
	MCP     *mcp.Server
	Schema  *herdr.Schema
	Methods []herdr.MethodDefinition
	Client  Caller
	Version string
	// Logf receives one line per failed or slow tool call. Tool failures travel
	// to the client inside the result content, and some clients render an
	// errored result without that content at all, so this log is the only place
	// an operator can find out what actually broke.
	Logf func(format string, args ...any)
	// SlowCallThreshold overrides defaultSlowCallThreshold.
	SlowCallThreshold time.Duration
	// Machines routes a call carrying a "machine" argument to the selected Herdr
	// session. Nil disables routing and leaves the tool schemas local-only.
	Machines MachineRouter
	readable func(string, json.RawMessage) []string

	// events is nil unless experimental events are enabled.
	events *statusEvents

	// mu guards the fields Reload swaps while calls are in flight.
	mu      sync.Mutex
	allow   []string
	deny    []string
	toolSet map[string]struct{}
}

// Options configures a bridge. Only Schema, Client and Version are required.
type Options struct {
	Schema  *herdr.Schema
	Client  Caller
	Version string
	Allow   []string
	Deny    []string
	// Machines, when set, adds a "machine" argument to every routable tool and
	// dispatches those calls to the selected local or remote session.
	Machines MachineRouter
	// Instructions replaces the classic server instructions when set.
	Instructions string
	// Readable can replace a JSON result with text blocks.
	Readable func(string, json.RawMessage) []string
	// ExperimentalEvents adds poll-only MCP Events. Stdio only: callers that
	// serve HTTPHandler must leave it off.
	ExperimentalEvents bool
	Terminals          func() herdr.TerminalFeed
	Terminal           string
}

// New registers one MCP tool for every selected method in the Herdr request schema.
func New(options Options) (*Server, error) {
	mcpServer := mcp.NewServer(&mcp.Implementation{
		Name:    "herdr-mcp",
		Title:   "Herdr socket API",
		Version: options.Version,
	}, serverOptions(options))

	server := &Server{
		MCP:      mcpServer,
		Client:   options.Client,
		Version:  options.Version,
		Machines: options.Machines,
		readable: options.Readable,
		allow:    options.Allow,
		deny:     options.Deny,
		toolSet:  map[string]struct{}{},
	}
	if err := server.register(options.Schema); err != nil {
		return nil, err
	}
	if server.Machines != nil {
		server.registerMachineList()
	}
	if options.ExperimentalEvents {
		if err := server.registerEvents(options); err != nil {
			return nil, err
		}
	}
	return server, nil
}

func serverOptions(options Options) *mcp.ServerOptions {
	result := &mcp.ServerOptions{Instructions: instructions}
	if options.Instructions != "" {
		result.Instructions = options.Instructions
	}
	if options.ExperimentalEvents {
		// Setting Capabilities replaces the SDK default, which is logging.
		result.Capabilities = &mcp.ServerCapabilities{Logging: &mcp.LoggingCapabilities{}}
		result.Capabilities.AddExtension(eventsExtension, map[string]any{})
	}
	return result
}

// register swaps the tool surface to the one this schema describes. It is the
// body of both construction and Reload, so a hot reload cannot drift from a
// cold start.
func (s *Server) register(schema *herdr.Schema) error {
	methods, err := schema.Methods(s.allow, s.deny)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	offered := map[string]bool{}
	for _, method := range methods {
		offered[method.Method] = true
	}
	fresh := make(map[string]struct{}, len(methods))
	for _, method := range methods {
		definition := method
		if definition.Method == "terminal.run" && !(offered["templates.list"] && offered["terminal.wait"] && offered["terminal.send"]) {
			props, _ := definition.InputSchema["properties"].(map[string]any)
			delete(props, "task")
		}
		if s.Machines != nil && routable(definition.Method) {
			definition.InputSchema = withMachineArgument(definition.InputSchema)
		}
		fresh[definition.ToolName] = struct{}{}
		description := toolDescription(definition.Method, definition.InputSchema)
		if own := schema.Descriptions[definition.Method]; own != "" {
			description = own + inputSummary(definition.InputSchema)
		}
		s.MCP.AddTool(&mcp.Tool{
			Name:        definition.ToolName,
			Title:       toolTitle(definition.Method),
			Description: description,
			InputSchema: definition.InputSchema,
			Annotations: annotations(definition.Method),
		}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return s.call(ctx, definition.Method, definition.InputSchema, request.Params.Arguments), nil
		})
	}
	// Anything the previous schema had and this one does not must go, or the
	// bridge keeps advertising a method the running Herdr no longer answers.
	var removed []string
	for name := range s.toolSet {
		if _, kept := fresh[name]; !kept {
			removed = append(removed, name)
		}
	}
	if len(removed) > 0 {
		s.MCP.RemoveTools(removed...)
	}
	s.toolSet = fresh
	s.Schema = schema
	s.Methods = methods
	return nil
}

// Reload re-registers the tool surface from a newly read schema and reports
// what changed.
//
// This exists because a protocol number is not a staleness signal: Herdr added
// a method inside protocol 22, and a bridge that only compares protocols served
// the old tool list indefinitely while reporting itself healthy. Re-reading the
// schema and swapping the tools is the fix; the MCP tools/list_changed
// notification the SDK emits tells connected clients to look again.
func (s *Server) Reload(schema *herdr.Schema) (added, removed []string, err error) {
	s.mu.Lock()
	previous := make(map[string]struct{}, len(s.toolSet))
	for name := range s.toolSet {
		previous[name] = struct{}{}
	}
	s.mu.Unlock()

	if err := s.register(schema); err != nil {
		return nil, nil, err
	}
	if s.events != nil {
		s.events.reset()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for name := range s.toolSet {
		if _, existed := previous[name]; !existed {
			added = append(added, name)
		}
	}
	for name := range previous {
		if _, kept := s.toolSet[name]; !kept {
			removed = append(removed, name)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	return added, removed, nil
}

// ToolCount reports how many tools are registered right now.
func (s *Server) ToolCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.toolSet)
}

// statelessProtocol is the first MCP revision served without sessions.
const statelessProtocol = "2026-07-28"

// HTTPHandler returns the Streamable HTTP transport suitable for /mcp.
//
// The SDK serves one of two modes per handler, so requests are split by their
// protocol version header. MCP 2026-07-28 needs stateless mode. Older clients
// keep sessions, which carry their GET stream (tools/list_changed) and let
// notifications/cancelled reach a call in flight.
func (s *Server) HTTPHandler() http.Handler {
	handler := func(options mcp.StreamableHTTPOptions) http.Handler {
		// The outer httptransport guard authenticates every request and checks
		// Host/Origin, including an explicitly allowed Cloudflare hostname.
		options.DisableLocalhostProtection = true
		return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s.MCP }, &options)
	}
	sessions := handler(mcp.StreamableHTTPOptions{})
	stateless := handler(mcp.StreamableHTTPOptions{
		Stateless: true,
		// Closing the request is how these clients cancel a call. Without
		// this an abandoned wait holds its long-poll slot until it times out.
		PropagateRequestCancellation: true,
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Revisions are ISO dates, so string order is release order.
		if r.Header.Get("Mcp-Protocol-Version") >= statelessProtocol {
			// The Go SDK client also sends this after closing a request,
			// without the _meta its own server demands, and drops the
			// connection on the 400. The close already cancelled the call.
			if r.Method == http.MethodPost && r.Header.Get("Mcp-Method") == "notifications/cancelled" {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			stateless.ServeHTTP(w, r)
			return
		}
		sessions.ServeHTTP(w, r)
	})
}

func (s *Server) call(ctx context.Context, method string, input map[string]any, arguments json.RawMessage) *mcp.CallToolResult {
	started := time.Now()
	result := s.dispatch(ctx, method, input, arguments)
	s.observe(method, time.Since(started), result)
	return result
}

// observe records the outcomes an operator cannot otherwise see. Successful,
// prompt calls stay silent so the log remains readable under load.
func (s *Server) observe(method string, elapsed time.Duration, result *mcp.CallToolResult) {
	logf := s.Logf
	if logf == nil {
		logf = log.Printf
	}
	threshold := s.SlowCallThreshold
	if threshold <= 0 {
		threshold = defaultSlowCallThreshold
	}
	switch {
	case result.IsError:
		logf("tool %s failed after %s: %s", method, elapsed.Round(time.Microsecond), resultText(result))
	case elapsed >= threshold:
		logf("tool %s succeeded after %s, past the %s mark where a client or proxy may already have abandoned the request",
			method, elapsed.Round(time.Microsecond), threshold)
	}
}

func resultText(result *mcp.CallToolResult) string {
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			return text.Text
		}
	}
	return "(no content)"
}

func (s *Server) dispatch(ctx context.Context, method string, input map[string]any, arguments json.RawMessage) *mcp.CallToolResult {
	normalized, notes, err := normalizeArguments(method, input, arguments)
	if err != nil {
		return errorResult(method, err)
	}
	// Without routing, "machine" is the method's own argument (hc's
	// machine.connect), if it has one at all.
	var selector string
	if s.Machines != nil {
		if selector, normalized, err = splitMachine(normalized); err != nil {
			return errorResult(method, err, notes...)
		}
	}
	caller, err := s.callerFor(ctx, method, selector)
	if err != nil {
		return errorResult(method, err, notes...)
	}
	if method == "agent.wait" {
		if err := s.waitThroughLaunch(ctx, caller, normalized); err != nil {
			return errorResult(method, err, notes...)
		}
	}
	result, err := caller.Call(ctx, method, normalized)
	if err != nil {
		if strings.HasPrefix(method, "agent.") {
			err = s.enrichAgentError(ctx, caller, method, normalized, err)
		}
		return errorResult(method, err, notes...)
	}
	if method == "agent.start" {
		var readinessNote string
		result, readinessNote, err = s.waitForStartedAgent(ctx, caller, result, normalized)
		if err != nil {
			return errorResult(method, err, notes...)
		}
		if readinessNote != "" {
			notes = append(notes, readinessNote)
		}
	}

	// Only checks for an object: decoding the values would round large numbers.
	var object map[string]json.RawMessage
	if err := json.Unmarshal(result, &object); err != nil {
		return errorResult(method, fmt.Errorf("Herdr returned a non-object result: %w", err))
	}
	reply := &mcp.CallToolResult{}
	var blocks []string
	if s.readable != nil {
		blocks = s.readable(method, result)
	}
	if len(blocks) == 0 {
		blocks = []string{string(result)}
		reply.StructuredContent = result
	}
	for _, block := range append(blocks, notes...) {
		reply.Content = append(reply.Content, &mcp.TextContent{Text: block})
	}
	return reply
}

func errorResult(method string, err error, notes ...string) *mcp.CallToolResult {
	fields := map[string]any{
		"method": method,
		"error":  err.Error(),
	}
	var refused *herdr.APIError
	if errors.As(err, &refused) {
		if refused.Kind != "" {
			fields["kind"] = refused.Kind
		}
		if refused.Hint != "" {
			fields["hint"] = refused.Hint
		}
		// The hint may name --force, and not every client shows its model the
		// server instructions.
		if refused.Kind == "blocked" {
			notes = append(notes, "A person decides this. Use force or terminal_keys only when your user tells you the answer.")
		}
	}
	payload, _ := json.Marshal(fields)
	content := []mcp.Content{&mcp.TextContent{Text: string(payload)}}
	for _, note := range notes {
		content = append(content, &mcp.TextContent{Text: note})
	}
	return &mcp.CallToolResult{
		Content: content,
		IsError: true,
	}
}

func toolTitle(method string) string {
	parts := strings.FieldsFunc(method, func(r rune) bool { return r == '.' || r == '_' })
	for index, part := range parts {
		parts[index] = strings.ToUpper(part[:1]) + part[1:]
	}
	return strings.Join(parts, " ")
}

func annotations(method string) *mcp.ToolAnnotations {
	closedWorld := false
	readOnly := isReadOnly(method)
	annotation := &mcp.ToolAnnotations{
		ReadOnlyHint:   readOnly,
		IdempotentHint: readOnly,
		OpenWorldHint:  &closedWorld,
	}
	if !readOnly {
		destructive := isDestructive(method)
		annotation.DestructiveHint = &destructive
	}
	return annotation
}

func isReadOnly(method string) bool {
	if method == "ping" || method == "session.snapshot" || method == "server.status" {
		return true
	}
	// hc's wait can remove a finished terminal started with rm.
	if method == "terminal.wait" {
		return false
	}
	for _, suffix := range []string{
		".list", ".get", ".read", ".explain", ".info", ".current", ".snapshot",
		".export", ".wait", ".wait_for_output", ".neighbor", ".edges", ".process_info",
		".agent_manifests", ".action.list", ".log.list",
	} {
		if strings.HasSuffix(method, suffix) {
			return true
		}
	}
	return false
}

func isDestructive(method string) bool {
	switch method {
	case "server.stop", "server.live_handoff",
		// hc's names, matched exactly so no classic method is caught.
		"server.restart", "file.write", "file.edit", "machine.exec", "machine.rename", "doc.set",
		"terminal.run", "terminal.send", "terminal.keys", "terminal.interrupt", "terminal.label", "terminal.keep":
		return true
	}
	for _, suffix := range []string{
		".close", ".remove", ".unlink", ".uninstall", ".disable",
		".clear_agent_authority", ".release_agent", ".kill", ".rm",
	} {
		if strings.HasSuffix(method, suffix) {
			return true
		}
	}
	return false
}
