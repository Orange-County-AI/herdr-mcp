package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/execution-associates/herdr-mcp/internal/herdr"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// legacyOnly makes the SDK client act like one that predates server/discover,
// so it falls back to the initialize handshake.
type legacyOnly struct{}

func (legacyOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Mcp-Method") == "server/discover" {
		return &http.Response{StatusCode: http.StatusBadRequest, Status: "400 Bad Request",
			Header: http.Header{}, Body: io.NopCloser(strings.NewReader("unknown method")), Request: r}, nil
	}
	return http.DefaultTransport.RoundTrip(r)
}

type blockingTransport struct{ started, cancelled, release chan struct{} }

func (b *blockingTransport) Call(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
	b.started <- struct{}{}
	select {
	case <-ctx.Done():
		b.cancelled <- struct{}{}
	case <-b.release:
	}
	return nil, ctx.Err()
}

// Both protocol generations share /mcp, and each must keep the two things a
// bridge with long waits and a reloadable tool list depends on.
func TestHTTPCancelAndToolListChanged(t *testing.T) {
	for _, mode := range []struct {
		name, version string
		client        *http.Client
	}{
		{"sessions", "2025-11-25", &http.Client{Transport: legacyOnly{}}},
		{"stateless", statelessProtocol, http.DefaultClient},
	} {
		t.Run(mode.name, func(t *testing.T) {
			version := mode.version
			schema, err := herdr.ParseSchema([]byte(bridgeSchema))
			if err != nil {
				t.Fatal(err)
			}
			transport := &blockingTransport{started: make(chan struct{}, 1), cancelled: make(chan struct{}, 1), release: make(chan struct{})}
			server, err := New(Options{Schema: schema, Client: transport, Version: "test"})
			if err != nil {
				t.Fatal(err)
			}
			httpServer := httptest.NewServer(server.HTTPHandler())
			defer httpServer.Close()
			defer httpServer.CloseClientConnections()
			defer close(transport.release) // a lost cancel must fail, not hang

			ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			changed := make(chan struct{}, 8)
			client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, &mcp.ClientOptions{
				ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) { changed <- struct{}{} },
			})
			session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: httpServer.URL, HTTPClient: mode.client}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			if got := session.InitializeResult().ProtocolVersion; got != version {
				t.Fatalf("negotiated %s, want %s", got, version)
			}
			time.Sleep(200 * time.Millisecond)
			server.MCP.AddTool(&mcp.Tool{Name: "added_later", InputSchema: map[string]any{"type": "object"}},
				func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return &mcp.CallToolResult{}, nil
				})
			select {
			case <-changed:
			case <-time.After(3 * time.Second):
				t.Error("no tools/list_changed")
			}

			callCtx, cancelCall := context.WithCancel(ctx)
			go session.CallTool(callCtx, &mcp.CallToolParams{Name: "pane_read", Arguments: map[string]any{"pane_id": "w1:p1"}})
			select {
			case <-transport.started:
			case <-ctx.Done():
				t.Fatal("call never reached the transport")
			}
			cancelCall()
			select {
			case <-transport.cancelled:
			case <-time.After(3 * time.Second):
				t.Error("cancelling the call did not reach the handler")
			}
			time.Sleep(200 * time.Millisecond)
			if _, err := session.ListTools(ctx, nil); err != nil {
				t.Errorf("connection unusable after a cancel: %v", err)
			}
		})
	}
}
