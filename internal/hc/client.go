package hc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/execution-associates/herdr-mcp/internal/herdr"
)

// generation is the hc protocol this client speaks.
const generation = 1

// personBudget covers a call hc puts no total limit on: one that types is held
// while a person is typing, and a terminal.put to another machine goes in
// pieces, each bounded (remote/put.rs).
const personBudget = 15 * time.Minute

// Client makes one JSON-RPC call per connection: hc answers a plain connection
// one call at a time, so sharing one would queue a send behind a wait.
type Client struct {
	Config Config
	// Caller is sent with methods in TakesCaller. Empty sends none.
	Caller      string
	TakesCaller map[string]bool
	// CallTimeout overrides the per-method budget, for tests.
	CallTimeout func(method string, params json.RawMessage) time.Duration
	sequence    atomic.Uint64
	coreOnce    sync.Once
	coreID      string
}

// Socket is the path this client dials.
func (c *Client) Socket() string { return c.Config.Socket }

// Call runs one hc method. A *herdr.UnavailableError means the request was not
// sent; any failure after sending leaves its outcome unknown.
func (c *Client) Call(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
	if method == "terminal.run" {
		var args map[string]json.RawMessage
		if json.Unmarshal(params, &args) == nil && args["task"] != nil {
			return c.runTask(ctx, args)
		}
	}
	return c.call(ctx, method, params)
}

func (c *Client) call(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
	params, err := textParams(method, params)
	if err != nil {
		return nil, err
	}
	if c.Caller != "" && c.TakesCaller[method] {
		if params, err = withCaller(params, c.Caller); err != nil {
			return nil, fmt.Errorf("add caller to %s: %w", method, err)
		}
	}

	budget := c.budget(method, params)
	started := time.Now()
	conn, _, changed, err := c.connect(ctx, started.Add(budget))
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if changed && strings.HasPrefix(method, "terminal.") {
		return nil, c.differentCore()
	}
	stopCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopCancel()

	result, err := c.exchange(conn, method, params, func(err error) error {
		return herdr.CallFailure(ctx, method, time.Since(started), budget, err)
	})
	var refused *herdr.APIError
	if err != nil && !errors.As(err, &refused) {
		return nil, fmt.Errorf("%w; the outcome is unknown: it may have run, so check before retrying", err)
	}
	if err == nil && method == "machine.exec" {
		return execResult(result)
	}
	return result, err
}

// Ping is a hello: it reports the core's version and protocol generation.
func (c *Client) Ping(ctx context.Context) (version string, protocol int, err error) {
	conn, version, _, err := c.connect(ctx, time.Now().Add(c.budget("hello", nil)))
	if err != nil {
		return "", 0, err
	}
	_ = conn.Close()
	return version, generation, nil
}

// connect dials and greets the core, leaving the connection ready for a request.
func (c *Client) connect(ctx context.Context, deadline time.Time) (net.Conn, string, bool, error) {
	conn, err := herdr.Dial(ctx, c.Config.Socket)
	if err != nil {
		return nil, "", false, err
	}
	// The context's deadline stays off the socket: a read can time out before
	// ctx.Err is set and report a budget that never elapsed. hello and Call close
	// the connection when the context ends.
	version, changed, err := c.hello(ctx, conn, deadline)
	if err != nil {
		_ = conn.Close()
		return nil, "", false, err
	}
	return conn, version, changed, nil
}

func (c *Client) hello(ctx context.Context, conn net.Conn, deadline time.Time) (string, bool, error) {
	if err := conn.SetDeadline(deadline); err != nil {
		return "", false, fmt.Errorf("set hc socket deadline: %w", err)
	}
	stopCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopCancel()
	result, err := c.exchange(conn, "hello", json.RawMessage(fmt.Sprintf(`{"generation":%d}`, generation)), func(err error) error {
		return &herdr.UnavailableError{SocketPath: c.Config.Socket, Err: err}
	})
	if err != nil {
		return "", false, err
	}
	var reply struct {
		Generation int    `json:"generation"`
		Version    string `json:"version"`
		Core       struct {
			ID string `json:"id"`
		} `json:"core"`
	}
	if err := json.Unmarshal(result, &reply); err != nil {
		return "", false, fmt.Errorf("decode hello result: %w", err)
	}
	if reply.Generation != generation {
		return "", false, fmt.Errorf("hc speaks protocol generation %d, but this herdr-mcp needs %d; install versions that match", reply.Generation, generation)
	}
	c.coreOnce.Do(func() { c.coreID = reply.Core.ID })
	return reply.Version, reply.Core.ID != c.coreID, nil
}

// exchange returns the core's own error as a *herdr.APIError: hc's numeric code
// is left out, and the call's outcome is known.
func (c *Client) exchange(conn net.Conn, method string, params json.RawMessage, failed func(error) error) (json.RawMessage, error) {
	request := herdr.Request{JSONRPC: "2.0", ID: fmt.Sprintf("herdr-mcp:%d", c.sequence.Add(1)), Method: method, Params: params}
	result, failure, err := herdr.Exchange(conn, request, failed)
	if err != nil || failure == nil {
		return result, err
	}
	var reply struct {
		Message string `json:"message"`
		Data    struct {
			Kind string `json:"kind"`
			Hint string `json:"hint"`
		} `json:"data"`
	}
	if json.Unmarshal(failure, &reply) != nil || reply.Message == "" {
		reply.Message = string(failure)
	}
	return nil, &herdr.APIError{Message: reply.Message, Kind: reply.Data.Kind, Hint: reply.Data.Hint}
}

func withCaller(params json.RawMessage, caller string) (json.RawMessage, error) {
	object := map[string]json.RawMessage{}
	if err := json.Unmarshal(params, &object); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(caller)
	if err != nil {
		return nil, err
	}
	object["caller"] = encoded
	return json.Marshal(object)
}

// budget is how long to wait for an answer: past hc's own bound for the method,
// including dialing another machine.
func (c *Client) budget(method string, params json.RawMessage) time.Duration {
	if c.CallTimeout != nil {
		return c.CallTimeout(method, params)
	}
	var given struct {
		Timeout *float64 `json:"timeout"`
		Wait    bool     `json:"wait"`
	}
	// A wrongly typed argument is for the core to refuse.
	_ = json.Unmarshal(params, &given)
	timeout := func(fallback time.Duration) time.Duration {
		if given.Timeout != nil {
			return seconds(*given.Timeout)
		}
		return fallback
	}

	// hc rereads its timeouts on each call. The socket stays the startup one.
	config, err := LoadConfig()
	if err != nil {
		config = c.Config
	}
	budget := 2*config.MachineTimeout + 15*time.Second
	switch method {
	case "terminal.send", "terminal.keys", "terminal.put", "terminal.run":
		budget += personBudget
	}
	switch {
	case method == "terminal.wait", given.Wait && (method == "terminal.run" || method == "terminal.send"):
		budget += timeout(config.WaitTimeout)
	case method == "machine.exec":
		budget += timeout(60 * time.Second)
	case method == "terminal.interrupt":
		budget += timeout(10 * time.Second)
	}
	return budget
}

func (c *Client) differentCore() error {
	return &herdr.APIError{Message: fmt.Sprintf("nothing was sent: a different hc core now answers at %s, so IDs like t7 may mean other terminals. Ask your user to restart herdr-mcp, and don't reuse terminal IDs from before", c.Socket()), Hint: "nothing was typed"}
}
