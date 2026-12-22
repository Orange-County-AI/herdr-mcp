package herdr

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"
)

const (
	subscribeTimeout  = 10 * time.Second
	maxStatusLineSize = 1 << 20
)

// SocketOf returns the local socket a transport delivers to. For a saved
// machine that is the forwarded socket.
func SocketOf(transport any) (string, bool) {
	switch t := transport.(type) {
	case *Client:
		return t.SocketPath, true
	case *Queue:
		return t.Client.SocketPath, true
	case verifiedQueue:
		return t.queue.Client.SocketPath, true
	case *Remote:
		return t.localSock, true
	}
	return "", false
}

// StatusStream is a held-open events.subscribe connection for one pane. Herdr
// fixes the subscription list when the connection opens, so each pane needs its
// own.
type StatusStream struct {
	conn  net.Conn
	lines *bufio.Scanner
}

type streamLine struct {
	Error *APIError `json:"error"`
	Event string    `json:"event"`
	Data  struct {
		PaneID      string `json:"pane_id"`
		AgentStatus string `json:"agent_status"`
	} `json:"data"`
}

// SubscribePaneStatus returns once Herdr has acknowledged the subscription.
func SubscribePaneStatus(ctx context.Context, socketPath, paneID string) (*StatusStream, error) {
	dialer := net.Dialer{Timeout: 2 * time.Second}
	conn, err := dialer.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return nil, &UnavailableError{SocketPath: socketPath, Err: err}
	}
	stream := &StatusStream{conn: conn, lines: bufio.NewScanner(conn)}
	stream.lines.Buffer(make([]byte, 4096), maxStatusLineSize)
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	err = stream.start(paneID)
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("events.subscribe: %w", err)
	}
	return stream, nil
}

func (s *StatusStream) start(paneID string) error {
	request, err := json.Marshal(map[string]any{
		"id":     "herdr-mcp:events",
		"method": "events.subscribe",
		"params": map[string]any{"subscriptions": []map[string]string{
			{"type": "pane.agent_status_changed", "pane_id": paneID},
		}},
	})
	if err != nil {
		return err
	}
	if err := s.conn.SetDeadline(time.Now().Add(subscribeTimeout)); err != nil {
		return err
	}
	if _, err := s.conn.Write(append(request, '\n')); err != nil {
		return err
	}
	if _, err := s.read(); err != nil {
		return err
	}
	return s.conn.SetDeadline(time.Time{})
}

func (s *StatusStream) read() (streamLine, error) {
	var line streamLine
	if !s.lines.Scan() {
		if err := s.lines.Err(); err != nil {
			return line, err
		}
		return line, errors.New("Herdr closed the event stream")
	}
	if err := json.Unmarshal(s.lines.Bytes(), &line); err != nil {
		return line, fmt.Errorf("decode event: %w", err)
	}
	if line.Error != nil {
		return line, line.Error
	}
	return line, nil
}

// Next blocks until the pane reports a status. Any error ends the stream.
func (s *StatusStream) Next() (paneID, status string, err error) {
	for {
		line, err := s.read()
		if err != nil {
			return "", "", err
		}
		if line.Event == "pane.agent_status_changed" && line.Data.AgentStatus != "" {
			return line.Data.PaneID, line.Data.AgentStatus, nil
		}
	}
}

func (s *StatusStream) Close() error { return s.conn.Close() }
