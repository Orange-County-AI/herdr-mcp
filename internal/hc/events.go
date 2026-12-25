package hc

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"strings"
	"time"

	"github.com/execution-associates/herdr-mcp/internal/herdr"
)

type terminalRecord struct {
	gone                           bool
	Address, Parent, State, Reason string
	PID                            int
	Code                           *int `json:"exit_code"`
	Signal                         *int
	Status                         struct{ State, Kind string }
	StatusMS                       int64 `json:"status_ms"`
}

func (r terminalRecord) info() herdr.TerminalInfo {
	return herdr.TerminalInfo{Parent: r.Parent, Gone: r.gone, Finished: r.State == "finished"}
}

func (r terminalRecord) lost() bool {
	return r.State == "live" && r.PID == 0 && r.Reason != "" && r.Reason != "spawn_pending"
}

func (r terminalRecord) change(old terminalRecord) (c herdr.TerminalChange) {
	switch {
	case r.State == "finished" && old.State != "finished":
		c.Change = "finished"
	case r.lost() && !old.lost():
		c.Change = "lost"
	case old.lost() && !r.lost() || old.PID != 0 && r.PID != 0 && r.PID != old.PID:
		c.Change = "restarted"
	case r.Status != old.Status || r.StatusMS != old.StatusMS:
		switch r.Status.State {
		case "idle", "done", "blocked", "error":
			c.Change = "status"
		}
	}
	if c.Change == "finished" || c.Change == "lost" {
		c.Exit = &herdr.TerminalExit{Code: r.Code, Signal: r.Signal, Reason: r.Reason}
	}
	c.Terminal = r.Address
	if machine, _, remote := strings.Cut(r.Address, "/"); remote {
		c.Machine = &machine
	}
	if r.Parent != "" {
		c.Parent = &r.Parent
	}
	if r.Status.State != "" {
		c.Status = &r.Status.State
	}
	c.Kind = r.Status.Kind
	return c
}

type facts struct {
	Seq            uint64
	Terminals      []terminalRecord
	Type, Terminal string
	Data           terminalRecord
}

// TerminalFeed keeps the last records across connections, even when a
// restarting core has not yet populated its remote mirrors.
func (c *Client) TerminalFeed() herdr.TerminalFeed {
	return c.terminalFeed(45 * time.Second)
}

func (c *Client) terminalFeed(timeout time.Duration) herdr.TerminalFeed {
	var records map[string]terminalRecord
	return func(ctx context.Context, report func(herdr.TerminalUpdate)) error {
		conn, _, changed, err := c.connect(ctx, time.Now().Add(timeout))
		if err != nil {
			return err
		}
		defer conn.Close()
		if changed {
			return c.differentCore()
		}
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		defer stop()
		req := herdr.Request{JSONRPC: "2.0", ID: "feed", Method: "events.subscribe", Params: json.RawMessage(`{}`)}
		if err := json.NewEncoder(conn).Encode(req); err != nil {
			return err
		}
		scanner := bufio.NewScanner(conn)
		scanner.Buffer(nil, 64<<20)
		var heard uint64
		first := true
		for {
			if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
				return err
			}
			if !scanner.Scan() {
				if err := scanner.Err(); err != nil {
					return err
				}
				return io.EOF
			}
			var msg struct {
				Result *facts
				Error  json.RawMessage
				Method string
				Params facts
			}
			if err := json.Unmarshal(scanner.Bytes(), &msg); err != nil {
				return err
			}
			f := msg.Params
			switch {
			case first:
				if msg.Result == nil || msg.Result.Terminals == nil {
					return fmt.Errorf("hc answered events.subscribe without a terminal list (error: %s)", msg.Error)
				}
				f = *msg.Result
				first = false
			case msg.Method == "missed":
				// A remote resync also sends missed at the sequence already heard.
				if f.Seq <= heard {
					continue
				}
			case msg.Method != "event" || f.Seq <= heard:
				// Heartbeats can overtake events still in the subscriber queue.
				continue
			}
			heard = f.Seq
			initial := records == nil
			if initial {
				records = make(map[string]terminalRecord)
			}
			report(f.reduce(records, initial))
		}
	}
}

// Snapshots and incremental changes go through the same comparison. Only
// fields affecting terminal.status count when hc re-sends a remote record.
func (f facts) reduce(records map[string]terminalRecord, initial bool) herdr.TerminalUpdate {
	update := herdr.TerminalUpdate{Gap: f.Terminals != nil && !initial}
	apply := func(address string, r terminalRecord, kind string) {
		old, known := records[address]
		old.gone = false
		r.Address = address
		starting := old.State == "live" && old.PID == 0 && !old.lost()
		if known && (kind == "removed" && !old.info().Finished || kind == "created" && !starting && !reflect.DeepEqual(old, r)) {
			gap := old.change(old)
			gap.Change = "gap"
			update.Changes = append(update.Changes, gap)
		}
		if kind == "removed" {
			delete(records, address)
			return
		}
		records[address] = r
		if !initial {
			change := r.change(old)
			if kind == "restarted" {
				change.Change = "restarted"
			} else if !known && (kind == "created" || kind == "snapshot") && change.Change != "" {
				change.Change = "gap"
			}
			if change.Change != "" {
				update.Changes = append(update.Changes, change)
			}
		}
	}
	if f.Terminals != nil {
		seen := make(map[string]bool)
		for _, r := range f.Terminals {
			seen[r.Address] = true
			apply(r.Address, r, "snapshot")
		}
		for id, r := range records {
			if !seen[id] {
				r.gone = true
				records[id] = r
			}
		}
	} else {
		r := records[f.Terminal]
		r.gone = false
		switch f.Type {
		case "created", "restarted":
			r = f.Data
		case "removed":
		case "status":
			r.Status = f.Data.Status
			if f.Data.StatusMS != 0 {
				r.StatusMS = f.Data.StatusMS
			}
		case "finished", "lost":
			r.State = "finished"
			if f.Type == "lost" {
				r.State = "live"
				r.PID = 0
			}
			r.Reason, r.Code, r.Signal = f.Data.Reason, f.Data.Code, f.Data.Signal
		default:
			return update
		}
		apply(f.Terminal, r, f.Type)
	}

	update.Members = make(map[string]herdr.TerminalInfo, len(records))
	for id, r := range records {
		update.Members[id] = r.info()
	}
	return update
}
