package hc

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/execution-associates/herdr-mcp/internal/herdr"
)

// The fake writes the reply and every notification together. A second reader
// after the reply would lose the events already buffered by the first.
func TestTerminalFeed(t *testing.T) {
	const remote = `{"address":"box/t3","state":"live","pid":8,"parent":"t1","status":{"state":"idle"}}`
	const snapshot = `"result":{"seq":10,"terminals":[` + remote + `]}`
	lines := []string{snapshot + "}", `{"method":"heartbeat","params":{"seq":90}}`}
	seq := 10
	event := func(kind, data string) {
		seq++
		lines = append(lines, fmt.Sprintf(`{"method":"event","params":{"seq":%d,"type":%q,"terminal":"box/t3","data":%s}}`, seq, kind, data))
	}
	event("created", strings.TrimSuffix(remote, "}")+`,"records":{}}`)
	event("title", `{"title":"hello"}`)
	event("status", `{"status":{"state":"working"}}`)
	for _, kind := range []string{"permission", "permission", "question"} {
		event("status", fmt.Sprintf(`{"status":{"state":"blocked","kind":%q}}`, kind))
	}
	event("status", `{"status":{"state":"done"},"status_ms":1}`)
	event("status", `{"status":{"state":"done"},"status_ms":2}`)
	event("status", `{"status":{"state":"done"}}`)
	event("lost", `{"reason":"holder_lost","signal":9}`)
	event("restarted", remote)
	event("created", strings.Replace(remote, "idle", "blocked", 1))
	event("doc", `{}`)
	lines = append(lines, fmt.Sprintf(`{"method":"missed","params":{"seq":%d,"terminals":[]}}`, seq))
	event("removed", `{}`)
	event("restarted", remote)
	lines = append(lines, `{"method":"missed","params":{"seq":49,"terminals":[]}}`)
	lines = append(lines, `{"method":"missed","params":{"seq":50,"terminals":[`+remote+`]}}`)
	eventEnd := `{"method":"event","params":{"seq":51,"terminal":"box/t3","type":"finished","data":{"reason":"exited","exit_code":0}}`
	lines = append(lines, eventEnd)
	fake := fakeCore(t, greetThen(func(string) string { return strings.Join(lines, "\n") }))
	feed := client(t, fake.socket).TerminalFeed()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var changes []string
	all := 0
	err := feed(ctx, func(u herdr.TerminalUpdate) {
		if u.Gap {
			all++
			if u.Members["box/t3"].Gone != (all == 1) {
				t.Errorf("unexpected membership: %+v", u)
			}
		}
		for _, c := range u.Changes {
			if c.Parent == nil || *c.Parent != "t1" || c.Machine == nil || *c.Machine != "box" {
				t.Fatal(c)
			}
			change := c.Change
			if change == "status" {
				change = *c.Status + c.Kind
			}
			changes = append(changes, change)
			if change == "lost" && *c.Exit.Signal != 9 {
				t.Fatal(c)
			}
			if change == "finished" {
				if *c.Exit.Code != 0 || c.Exit.Reason != "exited" {
					t.Fatal(c)
				}
				cancel()
			}
		}
	})
	want := []string{"blockedpermission", "blockedquestion", "done", "done", "lost", "restarted", "gap", "blocked", "gap", "restarted", "finished"}
	if !slices.Equal(changes, want) || all != 2 {
		t.Fatalf("changes=%v all=%d err=%v", changes, all, err)
	}
}

func TestTerminalFeedReconnect(t *testing.T) {
	var calls atomic.Int32
	fake := fakeCore(t, greetThen(func(string) string {
		switch calls.Add(1) {
		case 1:
			return `"result":{"seq":100,"terminals":[{"address":"box/t3","pid":7},{"address":"t2","pid":4}]}`
		case 2:
			return `"result":{"seq":0,"terminals":[{"address":"t2","pid":5}]}`
		default:
			return `"result":{"seq":1,"terminals":[{"address":"box/t3","pid":7,"status":{"state":"error"}}]}`
		}
	}))
	feed := client(t, fake.socket).TerminalFeed()
	for i, want := range []string{"", "restarted", "status"} {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		var got herdr.TerminalUpdate
		err := feed(ctx, func(u herdr.TerminalUpdate) { got = u; cancel() })
		cancel()
		if got.Gap != (i > 0) || i == 0 && got.Members == nil || i > 0 && (len(got.Changes) != 1 || got.Changes[0].Change != want) {
			t.Fatalf("snapshot %d: %+v %v", i, got, err)
		}
		if i == 1 && !got.Members["box/t3"].Gone {
			t.Fatal("missing remote still indistinguishable from a live terminal")
		}
	}
}

func TestTerminalFeedSilence(t *testing.T) {
	fake := fakeCore(t, greetThen(func(string) string { return `"result":{"seq":0,"terminals":[]}` }))
	feed := client(t, fake.socket).terminalFeed(250 * time.Millisecond)
	started := false
	err := feed(t.Context(), func(herdr.TerminalUpdate) { started = true })
	if !started || !os.IsTimeout(err) {
		t.Fatalf("started=%v err=%v", started, err)
	}
}

func TestTerminalFeedDifferentCore(t *testing.T) {
	fake := fakeCore(t, func(string) string { return `"result":{"generation":1,"core":{"id":"new"}}` })
	c := client(t, fake.socket)
	c.coreOnce.Do(func() { c.coreID = "old" })
	err := c.TerminalFeed()(t.Context(), func(herdr.TerminalUpdate) { t.Fatal("unexpected snapshot") })
	if err == nil || !strings.Contains(err.Error(), "different hc core") || !slices.Equal(fake.requests(), []string{"1:hello"}) {
		t.Fatalf("%v: %v", fake.requests(), err)
	}
}

func TestLateFinish(t *testing.T) {
	r := terminalRecord{Address: "box/t3", Parent: "t1", State: "finished"}
	for _, f := range []facts{{Type: "created", Terminal: r.Address, Data: r}, {Terminals: []terminalRecord{r}}} {
		u := f.reduce(make(map[string]terminalRecord), false)
		if len(u.Changes) != 1 || u.Changes[0].Change != "gap" || !u.Members[r.Address].Finished {
			t.Errorf("late finish: %+v", u)
		}
	}
}

func TestStartCompletes(t *testing.T) {
	for _, reason := range []string{"", "spawn_pending"} {
		records := map[string]terminalRecord{"t2": {Address: "t2", State: "live", Reason: reason}}
		f := facts{Type: "created", Terminal: "t2", Data: terminalRecord{State: "live", PID: 7}}
		if u := f.reduce(records, false); len(u.Changes) != 0 || u.Gap {
			t.Fatal(u)
		}
	}
}
