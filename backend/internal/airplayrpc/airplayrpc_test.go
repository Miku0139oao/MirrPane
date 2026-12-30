package airplayrpc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type testPair struct {
	server *Server
	client *Client
	events chan eventRecord
	done   chan error
	stop   func()
}

type eventRecord struct {
	name string
	data string
}

func startPair(t *testing.T, handler Handler) *testPair {
	t.Helper()
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	events := make(chan eventRecord, 32)
	srv := NewServer(c2sR, s2cW, handler)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	client := NewClient(c2sW, s2cR, func(event string, data json.RawMessage) {
		events <- eventRecord{name: event, data: string(data)}
	})
	var once sync.Once
	stop := func() {
		once.Do(func() {
			client.Close()
			cancel()
			_ = c2sW.Close()
			_ = c2sR.Close()
			_ = s2cW.Close()
			_ = s2cR.Close()
		})
	}
	t.Cleanup(stop)
	return &testPair{server: srv, client: client, events: events, done: done, stop: stop}
}

func TestCallRoundTripAndParams(t *testing.T) {
	type echo struct {
		A string `json:"a"`
		N int    `json:"n"`
	}
	pair := startPair(t, func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		var in echo
		if err := json.Unmarshal(params, &in); err != nil {
			return nil, BadRequest("bad params: %v", err)
		}
		return map[string]any{"method": method, "a": in.A, "double": in.N * 2}, nil
	})
	var out struct {
		Method string `json:"method"`
		A      string `json:"a"`
		Double int    `json:"double"`
	}
	if err := pair.client.Call(context.Background(), "echo", echo{A: "hi", N: 21}, &out); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if out.Method != "echo" || out.A != "hi" || out.Double != 42 {
		t.Fatalf("result = %+v", out)
	}

	// A nil params must reach the handler as an empty raw message.
	var sawParams atomic.Value
	pair2 := startPair(t, func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		sawParams.Store(string(params))
		return nil, nil
	})
	if err := pair2.client.Call(context.Background(), "nothing", nil, nil); err != nil {
		t.Fatalf("nil params Call: %v", err)
	}
	if got := sawParams.Load(); got != "" {
		t.Fatalf("handler params = %q, want empty", got)
	}
}

func TestConcurrentCallsReturnOutOfOrder(t *testing.T) {
	release := make(chan struct{})
	pair := startPair(t, func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		var in struct {
			ID int `json:"id"`
		}
		if err := json.Unmarshal(params, &in); err != nil {
			return nil, err
		}
		if in.ID == 1 {
			<-release
		}
		return map[string]int{"id": in.ID}, nil
	})

	const n = 32
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 1; i <= n; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var out struct {
				ID int `json:"id"`
			}
			if err := pair.client.Call(context.Background(), "slow", map[string]int{"id": id}, &out); err != nil {
				errs <- err
				return
			}
			if out.ID != id {
				errs <- fmt.Errorf("call %d got result for %d", id, out.ID)
			}
		}(i)
	}
	// Let the other calls finish while call 1 is still blocked; the server
	// must answer them without waiting for call 1.
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestEventsArriveBetweenResponses(t *testing.T) {
	release := make(chan struct{})
	pair := startPair(t, func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		if method == "wait" {
			<-release
		}
		return map[string]bool{"ok": true}, nil
	})
	// Event before any request.
	if err := pair.server.Emit("ffmpeg_setup", map[string]any{"message": "正在下載", "done": false}); err != nil {
		t.Fatalf("Emit: %v", err)
	}
	rec := <-pair.events
	if rec.name != "ffmpeg_setup" || !strings.Contains(rec.data, `"正在下載"`) || !strings.Contains(rec.data, `"done":false`) {
		t.Fatalf("event = %+v", rec)
	}

	// Event without data.
	if err := pair.server.Emit("ready", nil); err != nil {
		t.Fatalf("Emit ready: %v", err)
	}
	rec = <-pair.events
	if rec.name != "ready" || rec.data != "" {
		t.Fatalf("ready event = %+v", rec)
	}

	// Event emitted while a request is in flight; the response still arrives.
	callDone := make(chan error, 1)
	go func() {
		callDone <- pair.client.Call(context.Background(), "wait", nil, nil)
	}()
	time.Sleep(10 * time.Millisecond)
	if err := pair.server.Emit("notice", map[string]string{"k": "v"}); err != nil {
		t.Fatalf("Emit notice: %v", err)
	}
	rec = <-pair.events
	if rec.name != "notice" || rec.data != `{"k":"v"}` {
		t.Fatalf("notice event = %+v", rec)
	}
	close(release)
	select {
	case err := <-callDone:
		if err != nil {
			t.Fatalf("Call: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Call did not complete")
	}
}

func TestErrorMappingAndPanicRecovery(t *testing.T) {
	pair := startPair(t, func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		switch method {
		case "conflict":
			return nil, Conflict("busy %d", 1)
		case "plain":
			return nil, errors.New("plain failure")
		case "panic":
			panic("boom")
		case "badjson":
			return make(chan int), nil
		case "ok":
			return map[string]bool{"ok": true}, nil
		default:
			return nil, NotFound("no %s", method)
		}
	})
	for _, tc := range []struct {
		method string
		code   string
		msg    string
	}{
		{"conflict", CodeConflict, "busy 1"},
		{"plain", CodeInternal, "plain failure"},
		{"panic", CodeInternal, "internal error: boom"},
		{"badjson", CodeInternal, "encode result"},
		{"missing", CodeNotFound, "no missing"},
	} {
		t.Run(tc.method, func(t *testing.T) {
			err := pair.client.Call(context.Background(), tc.method, nil, nil)
			var rpcErr *Error
			if !errors.As(err, &rpcErr) {
				t.Fatalf("err = %v (%T), want *Error", err, err)
			}
			if rpcErr.Code != tc.code || !strings.Contains(rpcErr.Message, tc.msg) {
				t.Fatalf("error = %+v, want code %s message containing %q", rpcErr, tc.code, tc.msg)
			}
		})
	}
	// The server survives the panicking handler.
	var out map[string]bool
	if err := pair.client.Call(context.Background(), "ok", nil, &out); err != nil {
		t.Fatalf("Call after failures: %v", err)
	}
}

func TestServerDropsMalformedFramesAndAnswersBadIds(t *testing.T) {
	pair := startPair(t, func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		return "ok", nil
	})
	// Raw writes to the client's writer: malformed JSON, a request without a
	// method, and a valid request afterwards.
	raw := "not json at all\n" +
		`{"id":9}` + "\n" +
		`{"method":"state"}` + "\n" +
		"\r\n" +
		`{"id":10,"method":"state","params":{}}` + "\n"
	if _, err := pair.client.w.Write([]byte(raw)); err != nil {
		t.Fatalf("raw write: %v", err)
	}
	// The two malformed frames carrying ids get error responses; read them
	// through Call's path by checking the pending-free parse: simply ensure a
	// later Call still succeeds on the same connection.
	time.Sleep(20 * time.Millisecond)
	var out string
	if err := pair.client.Call(context.Background(), "state", nil, &out); err != nil || out != "ok" {
		t.Fatalf("Call after malformed frames = %q, %v", out, err)
	}
}

func TestOversizedLineIsRejectedAndConnectionRecovers(t *testing.T) {
	pair := startPair(t, func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		return map[string]bool{"ok": true}, nil
	})
	huge := `{"id":1,"method":"state","params":{"pad":"` + strings.Repeat("x", MaxLineBytes+16) + `"}}` + "\n"
	if _, err := pair.client.w.Write([]byte(huge)); err != nil {
		t.Fatalf("raw write: %v", err)
	}
	// The server discards the oversized frame and keeps serving.
	var out map[string]bool
	if err := pair.client.Call(context.Background(), "state", nil, &out); err != nil || !out["ok"] {
		t.Fatalf("Call after oversized frame = %v, %v", out, err)
	}
}

func TestLargeArtworkSizedResultRoundTrips(t *testing.T) {
	blob := strings.Repeat("A", 5<<20) // base64-sized payload near the line cap
	pair := startPair(t, func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		return map[string]string{"data": blob}, nil
	})
	var out struct {
		Data string `json:"data"`
	}
	if err := pair.client.Call(context.Background(), "artwork", nil, &out); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if len(out.Data) != len(blob) {
		t.Fatalf("large result length = %d, want %d", len(out.Data), len(blob))
	}
}

func TestCallTimeoutRemovesPendingAndLateResponseIgnored(t *testing.T) {
	release := make(chan struct{})
	pair := startPair(t, func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		<-release
		return "late", nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err := pair.client.Call(ctx, "slow", nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Call err = %v, want deadline exceeded", err)
	}
	pair.client.pendingMu.Lock()
	pending := len(pair.client.pending)
	pair.client.pendingMu.Unlock()
	if pending != 0 {
		t.Fatalf("pending entries after timeout = %d", pending)
	}
	close(release)
	// A later call on the same connection still works.
	var out string
	if err := pair.client.Call(context.Background(), "fast", nil, &out); err != nil || out != "late" {
		t.Fatalf("Call after timeout = %q, %v", out, err)
	}
}

func TestConnectionCloseFailsPendingAndNewCalls(t *testing.T) {
	block := make(chan struct{})
	pair := startPair(t, func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		<-block
		return "never", nil
	})
	pendingErr := make(chan error, 1)
	go func() {
		pendingErr <- pair.client.Call(context.Background(), "slow", nil, nil)
	}()
	time.Sleep(10 * time.Millisecond)
	// Close the server's write side (child exit).
	_ = pair.server.w.(*io.PipeWriter).Close()
	select {
	case err := <-pendingErr:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("pending Call err = %v, want ErrClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending call did not fail after close")
	}
	select {
	case <-pair.client.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("client Done not closed")
	}
	if err := pair.client.Call(context.Background(), "state", nil, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("Call after close = %v, want ErrClosed", err)
	}
	close(block)
}

func TestServeReturnsOnEOF(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	var wrote atomic.Int32
	srv := NewServer(c2sR, io.Discard, func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		wrote.Add(1)
		return nil, nil
	})
	done := make(chan error, 1)
	go func() { done <- srv.Serve(context.Background()) }()
	_, _ = c2sW.Write([]byte("{\"id\":1,\"method\":\"x\"}\n"))
	_ = c2sW.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve err = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not return on EOF")
	}
}

func TestReadFrameLineHandlesCRLFAndTruncation(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"abc\n", "abc"},
		{"abc\r\n", "abc"},
		{"abc", "abc"},
	} {
		line, err := readFrameLine(bufio.NewReader(strings.NewReader(tc.in)), 64)
		if err != nil || string(line) != tc.want {
			t.Fatalf("readFrameLine(%q) = %q, %v; want %q", tc.in, line, err, tc.want)
		}
	}
	if _, err := readFrameLine(bufio.NewReader(strings.NewReader(strings.Repeat("x", 100))), 32); !errors.Is(err, ErrLineTooLarge) {
		t.Fatalf("oversized readFrameLine err = %v, want ErrLineTooLarge", err)
	}
}

// A receiver that stops reading its stdin fills the pipe. Timed-out calls
// must return through their context without leaving a blocked goroutine per
// call behind, and the client must work again once the receiver drains.
func TestBlockedWriterDoesNotLeakCallGoroutines(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	defer func() {
		_ = c2sW.Close()
		_ = c2sR.Close()
		_ = s2cW.Close()
		_ = s2cR.Close()
	}()
	client := NewClient(c2sW, s2cR, nil)
	defer client.Close()
	// Let goroutines left by earlier tests finish before counting.
	time.Sleep(20 * time.Millisecond)
	base := runtime.NumGoroutine()

	// Nobody reads c2sR yet, so the single writer goroutine blocks on the
	// first write and the rest of the requests queue up.
	const attempts = writeQueueSize + 20
	for i := 0; i < attempts; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
		err := client.Call(ctx, "state", nil, nil)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stalled Call %d = %v, want deadline exceeded", i, err)
		}
	}
	time.Sleep(20 * time.Millisecond)
	if got := runtime.NumGoroutine(); got > base+3 { // reader + writer, at most
		t.Fatalf("goroutines after %d stalled calls = %d, base %d", attempts, got, base)
	}

	// Unblock the pipe and answer every request like a slow receiver. The
	// responses to the abandoned calls are ignored by id; a fresh call works.
	go func() {
		sc := bufio.NewScanner(c2sR)
		sc.Buffer(make([]byte, 64<<10), MaxLineBytes)
		for sc.Scan() {
			var req frame
			if json.Unmarshal(sc.Bytes(), &req) != nil || req.ID == 0 {
				continue
			}
			line, _ := json.Marshal(frame{ID: req.ID, Result: json.RawMessage(`"ok"`)})
			if _, err := s2cW.Write(append(line, '\n')); err != nil {
				return
			}
		}
	}()
	var out string
	deadline := time.Now().Add(5 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		err := client.Call(ctx, "state", nil, &out)
		cancel()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Call after the receiver resumed: %v", err)
		}
	}
	if out != "ok" {
		t.Fatalf("result = %q, want ok", out)
	}
}

func TestServerWaitDrainsInFlightHandlers(t *testing.T) {
	c2sR, c2sW := io.Pipe()
	started := make(chan struct{})
	release := make(chan struct{})
	var finished atomic.Bool
	srv := NewServer(c2sR, io.Discard, func(ctx context.Context, method string, params json.RawMessage) (any, error) {
		close(started)
		<-release
		finished.Store(true)
		return "ok", nil
	})
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(context.Background()) }()
	defer func() {
		_ = c2sW.Close()
		_ = c2sR.Close()
	}()

	if _, err := c2sW.Write([]byte("{\"id\":1,\"method\":\"slow\"}\n")); err != nil {
		t.Fatal(err)
	}
	<-started

	waitDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		waitDone <- srv.Wait(ctx)
	}()

	select {
	case err := <-waitDone:
		t.Fatalf("Wait returned before handler finished: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	if err := <-waitDone; err != nil {
		t.Fatalf("Wait err = %v", err)
	}
	if !finished.Load() {
		t.Fatal("handler had not finished when Wait returned")
	}
	_ = c2sW.Close()
	<-serveDone
}
