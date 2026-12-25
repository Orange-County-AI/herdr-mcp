package hc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/execution-associates/herdr-mcp/internal/herdr"
)

// core is a fake hc socket. reply returns the "result" or "error" member of an
// answer; an empty string hangs up without one.
type core struct {
	socket string
	mu     sync.Mutex
	params json.RawMessage // last request
	seen   []string        // one "connection:method" per request
}

func fakeCore(t *testing.T, reply func(method string) string) *core {
	t.Helper()
	// Not t.TempDir: a socket path must stay under 104 bytes on macOS.
	directory, err := os.MkdirTemp("", "hc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	fake := &core{socket: filepath.Join(directory, "hc.sock")}
	listener, err := net.Listen("unix", fake.socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for connection := 1; ; connection++ {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				for {
					line, err := reader.ReadBytes('\n')
					if err != nil {
						return
					}
					var request herdr.Request
					_ = json.Unmarshal(line, &request)
					fake.mu.Lock()
					fake.params = request.Params
					fake.seen = append(fake.seen, fmt.Sprintf("%d:%s", connection, request.Method))
					fake.mu.Unlock()
					answer := reply(request.Method)
					if answer == "" {
						return
					}
					_, _ = fmt.Fprintf(conn, "{\"jsonrpc\":\"2.0\",\"id\":%q,%s}\n", request.ID, answer)
				}
			}()
		}
	}()
	return fake
}

func (c *core) requests() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.seen)
}

const (
	greeting = `"result":{"generation":1,"version":"0.1.23"}`
	done     = `"result":{}`
)

// client keeps the config reread on each call away from the real one.
func client(t *testing.T, socket string) *Client {
	t.Helper()
	isolate(t)
	return &Client{Config: Config{Socket: socket, WaitTimeout: time.Minute, MachineTimeout: time.Second}}
}

func greetThen(answer func(method string) string) func(string) string {
	return func(method string) string {
		if method == "hello" {
			return greeting
		}
		return answer(method)
	}
}

func TestEachCallSaysHelloOnItsOwnConnection(t *testing.T) {
	fake := fakeCore(t, greetThen(func(method string) string {
		if method == "terminal.get" {
			return `"error":{"code":-32000,"message":"no terminal t9","data":{"kind":"not_found","hint":"see hc ls"}}`
		}
		return done
	}))
	c := client(t, fake.socket)
	if _, err := c.Call(context.Background(), "terminal.list", nil); err != nil {
		t.Fatal(err)
	}
	// The core's own error is an answer: nothing about it is unknown.
	_, err := c.Call(context.Background(), "terminal.get", nil)
	var refused *herdr.APIError
	if !errors.As(err, &refused) || err.Error() != "no terminal t9" {
		t.Fatalf("error = %v", err)
	}
	if refused.Kind != "not_found" || refused.Hint != "see hc ls" {
		t.Fatalf("kind = %q, hint = %q", refused.Kind, refused.Hint)
	}
	if version, protocol, err := c.Ping(context.Background()); err != nil || version != "0.1.23" || protocol != 1 {
		t.Fatalf("ping = %q %d %v", version, protocol, err)
	}
	want := []string{"1:hello", "1:terminal.list", "2:hello", "2:terminal.get", "3:hello"}
	if got := fake.requests(); !slices.Equal(got, want) {
		t.Fatalf("requests = %v", got)
	}
}

func TestRefusedGenerationSendsNoRequest(t *testing.T) {
	for reply, want := range map[string]string{
		`"error":{"code":-32000,"message":"protocol generation 1 not supported"}`: "protocol generation 1 not supported",
		`"result":{"generation":2}`: "generation 2",
	} {
		fake := fakeCore(t, func(string) string { return reply })
		queue := herdr.NewQueue(context.Background(), client(t, fake.socket), 1)
		_, err := queue.Call(context.Background(), "terminal.kill", nil)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "unknown") {
			t.Fatalf("error = %v", err)
		}
		if got := fake.requests(); !slices.Equal(got, []string{"1:hello"}) {
			t.Fatalf("requests = %v", got)
		}
	}
	// No answer to hello, or no core at all: nothing was sent either, and the
	// queue may retry.
	silent := fakeCore(t, func(string) string { return "" })
	for _, socket := range []string{silent.socket, silent.socket + ".missing"} {
		_, err := client(t, socket).Call(context.Background(), "terminal.kill", nil)
		var unavailable *herdr.UnavailableError
		if !errors.As(err, &unavailable) {
			t.Fatalf("error = %v", err)
		}
	}
}

func TestDroppedCallIsUnknownAndNotResent(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	fake := fakeCore(t, greetThen(func(method string) string {
		switch method {
		case "terminal.kill":
			return ""
		case "terminal.send":
			<-release
		}
		return done
	}))
	c := client(t, fake.socket)
	queue := herdr.NewQueue(context.Background(), c, 1)
	_, err := queue.Call(context.Background(), "terminal.kill", nil)
	if err == nil || !strings.HasSuffix(err.Error(), "the outcome is unknown: it may have run, so check before retrying") {
		t.Fatalf("error = %v", err)
	}
	if _, err := queue.Call(context.Background(), "terminal.list", nil); err != nil {
		t.Fatalf("the next call did not reconnect: %v", err)
	}
	want := []string{"1:hello", "1:terminal.kill", "2:hello", "2:terminal.list"}
	if got := fake.requests(); !slices.Equal(got, want) {
		t.Fatalf("requests = %v", got)
	}

	// No answer in time leaves the outcome unknown too.
	c.CallTimeout = func(string, json.RawMessage) time.Duration { return 200 * time.Millisecond }
	_, err = c.Call(context.Background(), "terminal.send", nil)
	if err == nil || !strings.Contains(err.Error(), "did not answer terminal.send") || !strings.Contains(err.Error(), "outcome is unknown") {
		t.Fatalf("error = %v", err)
	}
	// An earlier caller deadline wins, and is named.
	c.CallTimeout = nil
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err = c.Call(ctx, "terminal.send", nil)
	if err == nil || !strings.Contains(err.Error(), "hit the caller's deadline") || !strings.Contains(err.Error(), "outcome is unknown") {
		t.Fatalf("error = %v", err)
	}
}

func TestChangedCoreRefusesTerminalCalls(t *testing.T) {
	var changed atomic.Bool
	fake := fakeCore(t, func(method string) string {
		if method != "hello" {
			return done
		}
		if changed.Load() {
			return `"result":{"generation":1,"core":{"id":"B"}}`
		}
		return `"result":{"generation":1,"core":{"id":"A"}}`
	})
	ctx := t.Context()
	c := client(t, fake.socket)
	queue := herdr.NewQueue(ctx, c, 1)
	if _, _, err := c.Ping(ctx); err != nil {
		t.Fatal(err)
	}

	changed.Store(true)
	send := json.RawMessage(`{"terminal":"t7","text":"hello"}`)
	want := fmt.Sprintf("nothing was sent: a different hc core now answers at %s, so t7 and other terminal IDs may name other terminals. Ask your user to restart herdr-mcp, then find terminals again with terminal_list", fake.socket)
	if _, err := queue.Call(ctx, "terminal.send", send); err == nil || err.Error() != want {
		t.Fatalf("error = %v, requests = %v", err, fake.requests())
	}
	if got := fake.requests(); !slices.Equal(got, []string{"1:hello", "2:hello"}) {
		t.Fatalf("requests = %v", got)
	}
	if !queue.Availability().Available {
		t.Fatal("changed core marked unavailable")
	}
	for _, method := range []string{"terminal.list", "terminal.run"} {
		if _, err := queue.Call(ctx, method, nil); err == nil || err.Error() != want {
			t.Fatalf("%s: %v", method, err)
		}
	}
	if _, err := queue.Call(ctx, "server.status", nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Ping(ctx); err != nil {
		t.Fatal(err)
	}

	changed.Store(false)
	for range 2 {
		if _, err := queue.Call(ctx, "terminal.send", send); err != nil {
			t.Fatal(err)
		}
	}
	requests := []string{"1:hello", "2:hello", "3:hello", "4:hello", "5:hello", "5:server.status", "6:hello", "7:hello", "7:terminal.send", "8:hello", "8:terminal.send"}
	if got := fake.requests(); !slices.Equal(got, requests) {
		t.Fatalf("requests = %v", got)
	}
}

func TestBlockedWaitDoesNotDelayOtherCalls(t *testing.T) {
	release := make(chan struct{})
	waiting := make(chan struct{})
	fake := fakeCore(t, greetThen(func(method string) string {
		if method == "terminal.wait" {
			close(waiting)
			<-release
		}
		return done
	}))
	queue := herdr.NewQueue(context.Background(), client(t, fake.socket), 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		_, err := queue.Call(ctx, "terminal.wait", nil)
		finished <- err
	}()
	<-waiting
	if _, err := queue.Call(ctx, "terminal.send", nil); err != nil {
		t.Fatalf("terminal.send behind terminal.wait: %v", err)
	}
	close(release)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}

func TestBudgetOutlastsHCsOwnBound(t *testing.T) {
	root := isolate(t)
	configure := func(content string) { writeConfig(t, filepath.Join(root, ".config"), content) }
	configure("wait_timeout = 240\nmachine_timeout = 30\n")
	c := &Client{Config: load(t)}
	const base = 75 * time.Second
	for _, test := range []struct {
		method, params string
		want           time.Duration
	}{
		{"terminal.list", `{}`, base},
		{"machine.connect", `{"timeout":500}`, base},
		{"terminal.send", `{"timeout":5}`, base + 15*time.Minute},
		{"terminal.keys", `{}`, base + 15*time.Minute},
		{"terminal.put", `{}`, base + 15*time.Minute},
		{"terminal.run", `{}`, base + 15*time.Minute},
		{"terminal.wait", `{}`, base + 4*time.Minute},
		{"terminal.wait", `{"timeout":2.5}`, base + 2500*time.Millisecond},
		{"terminal.send", `{"wait":true}`, base + 19*time.Minute},
		{"terminal.run", `{"wait":true,"timeout":600}`, base + 25*time.Minute},
		{"machine.exec", `{}`, base + time.Minute},
		{"machine.exec", `{"timeout":600}`, base + 10*time.Minute},
		{"terminal.interrupt", `{}`, base + 10*time.Second},
		{"terminal.interrupt", `{"timeout":-1}`, base},
		{"terminal.wait", `{"timeout":1e300}`, base + 24*time.Hour},
	} {
		if got := c.budget(test.method, json.RawMessage(test.params)); got != test.want {
			t.Fatalf("%s %s = %s, want %s", test.method, test.params, got, test.want)
		}
	}
	// hc rereads both timeouts on each call, so an edit applies without a restart.
	configure("wait_timeout = 900\nmachine_timeout = 60\n")
	if got, want := c.budget("terminal.wait", nil), 135*time.Second+15*time.Minute; got != want {
		t.Fatalf("after a config change = %s, want %s", got, want)
	}
	// hc drops the whole file for a bad value in any other key and then waits
	// its default, so a low value must not shorten the budget.
	configure("wait_timeout = 10\nmachine_timeout = 1\nshell = \"sh\"\n")
	if got, want := c.budget("terminal.wait", nil), base+3*time.Minute; got != want {
		t.Fatalf("with low configured timeouts = %s, want %s", got, want)
	}
}

func TestTextParams(t *testing.T) {
	fake := fakeCore(t, greetThen(func(string) string { return `"result":{"stdout":"","stderr":""}` }))
	c := client(t, fake.socket)
	for _, test := range []struct{ method, args, want string }{
		{"machine.exec", `{}`, `{}`},
		{"machine.exec", `{"input":null}`, `{"input":null}`},
		{"machine.exec", `{"input":""}`, `{"input":""}`},
		{"machine.exec", `{"input":123}`, ""},
		{"file.write", `{"text":""}`, `{"data":""}`},
		{"file.write", `{"text":null}`, ""},
		{"terminal.put", `{"text":null,"base64":"/w=="}`, `{"data":"/w=="}`},
		{"terminal.put", `{"text":"é","base64":null}`, `{"data":"w6k="}`},
		{"terminal.put", `{"text":""}`, `{"data":""}`},
		{"terminal.put", `{"base64":2}`, ""},
		{"terminal.put", `{"text":"","base64":""}`, ""},
		{"terminal.put", `{}`, ""},
	} {
		t.Run(test.method+test.args, func(t *testing.T) {
			before := len(fake.requests())
			_, err := c.Call(context.Background(), test.method, json.RawMessage(test.args))
			if test.want == "" {
				if err == nil || len(fake.requests()) != before {
					t.Errorf("expected rejection before sending, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			fake.mu.Lock()
			defer fake.mu.Unlock()
			if string(fake.params) != test.want {
				t.Errorf("params = %s, want %s", fake.params, test.want)
			}
		})
	}
}

func TestExecStreams(t *testing.T) {
	for _, test := range []struct{ reply, want string }{
		{`{"code":2,"stdout":"w6k=","stderr":"bm8K"}`, `{"code":2,"stderr":"no\n","stdout":"é"}`},
		{`{"stdout":"/w==","stderr":""}`, `{"stderr":"","stdout_base64":"/w=="}`},
		{`{"stdout":"YTw+Jgo=","stderr":"wA==","timed_out":true}`, `{"stderr_base64":"wA==","stdout":"a<>&\n","timed_out":true}`},
		{`{"stdout":"","stderr":"YcM=","truncated":true}`, `{"stderr_base64":"YcM=","stdout":"","truncated":true}`},
	} {
		fake := fakeCore(t, greetThen(func(string) string { return `"result":` + test.reply }))
		got, err := client(t, fake.socket).Call(context.Background(), "machine.exec", nil)
		if err != nil || string(got) != test.want {
			t.Errorf("exec = %s, %v, want %s", got, err, test.want)
		}
	}
}

func TestReadable(t *testing.T) {
	for _, test := range []struct {
		method, result string
		want           []string
	}{
		{"terminal.read", `{"text":"done\n","complete":true}`, []string{"done\n"}},
		{"terminal.read", `{"text":"wait","complete":false,"why":"blocked"}`, []string{"wait", "[incomplete: only the screen, no history, because its status is blocked; read again once that changes]"}},
		{"terminal.read", `{"text":"wait","complete":false,"why":"gap"}`, []string{"wait", "[incomplete: output may be missing (gap)]"}},
		{"terminal.read", `{"text":"","complete":false}`, []string{"", "[incomplete: output may be missing]"}},
		{"file.read", `{"first":1,"last":2,"lines":200,"text":"one\ntwo\n"}`, []string{"[lines 1-2 of 200]\none\ntwo\n"}},
		{"file.read", `{"text":"","first":1,"last":0,"lines":0}`, []string{"[lines 1-0 of 0]\n"}},
	} {
		if got := Readable(test.method, json.RawMessage(test.result)); !slices.Equal(got, test.want) {
			t.Errorf("%s: %q, want %q", test.method, got, test.want)
		}
	}
}
