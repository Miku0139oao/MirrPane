package main

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
)

// rawResult lets a fake receiver handler return a JSON literal result without
// constructing a Go value.
func rawResult(s string) json.RawMessage { return json.RawMessage(s) }

// fakeHandler is a fake receiver's control method handler: it receives the
// method name and raw JSON params and returns the result or an error. The
// adapter below adds the context.Context parameter of airplayrpc.Handler.
type fakeHandler func(method string, params json.RawMessage) (any, error)

func adaptFakeHandler(handler fakeHandler) airplayrpc.Handler {
	return func(_ context.Context, method string, params json.RawMessage) (any, error) {
		if handler == nil {
			return nil, airplayrpc.Errorf(airplayrpc.CodeMethodNotFound, "unknown method %q", method)
		}
		return handler(method, params)
	}
}

// startFakeRPC runs an in-process airplayrpc server standing in for the
// receiver child and returns a client connected to it. onEvent may be nil.
// The client is closed and the pipes torn down when the test ends.
func startFakeRPC(t *testing.T, handler fakeHandler, onEvent airplayrpc.EventHandler) (*airplayrpc.Client, *airplayrpc.Server) {
	t.Helper()
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	srv := airplayrpc.NewServer(c2sR, s2cW, adaptFakeHandler(handler))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ctx)
	}()
	client := airplayrpc.NewClient(c2sW, s2cR, onEvent)
	t.Cleanup(func() {
		client.Close()
		cancel()
		_ = c2sW.Close()
		_ = c2sR.Close()
		_ = s2cW.Close()
		_ = s2cR.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	})
	return client, srv
}

// newFakeReceiver starts an in-process receiver handler and returns a client
// connected to it.
func newFakeReceiver(t *testing.T, handler fakeHandler) *airplayrpc.Client {
	t.Helper()
	client, _ := startFakeRPC(t, handler, nil)
	return client
}

// useFakeReceiver installs client on s as the current launch's ready control
// channel, so s.tickFor and s's call methods talk to it.
func useFakeReceiver(s *Sidecar, client *airplayrpc.Client) {
	s.mu.Lock()
	s.rpc = client
	s.ready = true
	s.mu.Unlock()
}

// attachFakeReceiver is newFakeReceiver + useFakeReceiver.
func attachFakeReceiver(t *testing.T, s *Sidecar, handler fakeHandler) *airplayrpc.Client {
	t.Helper()
	client := newFakeReceiver(t, handler)
	useFakeReceiver(s, client)
	return client
}

// newFakeEventReceiver starts an in-process receiver whose events are routed
// to s.handleEvent for the current generation, as the production client does.
func newFakeEventReceiver(t *testing.T, s *Sidecar, handler fakeHandler) (*airplayrpc.Client, *airplayrpc.Server) {
	t.Helper()
	s.mu.Lock()
	gen := s.gen
	s.mu.Unlock()
	return startFakeRPC(t, handler, func(event string, data json.RawMessage) {
		s.handleEvent(gen, event, data)
	})
}
