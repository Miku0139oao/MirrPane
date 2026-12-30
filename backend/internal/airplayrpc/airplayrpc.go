// Package airplayrpc implements the newline-delimited JSON protocol spoken
// between the MirrPane UI process and its receiver child process over the
// child's stdin/stdout pipes.
//
// The UI starts the receiver as a child process and owns both ends of two
// unidirectional pipes: requests travel UI → child on the child's stdin, and
// responses plus asynchronous events travel child → UI on the child's stdout.
// No network socket is involved, so only the parent process that holds the
// pipe handles can control the receiver.
//
// Wire format (one JSON object per line, UTF-8, '\n' terminated):
//
//	request:  {"id":1,"method":"state","params":{...}}
//	response: {"id":1,"result":{...}}
//	          {"id":1,"error":{"code":"conflict","message":"..."}}
//	event:    {"event":"ffmpeg_setup","data":{"message":"...","done":false,"failed":false}}
//
// Requests carry a positive id unique per connection; the server handles
// them concurrently and may answer in any order. Events carry no id and are
// not correlated with requests; they may arrive between responses.
//
// Messages are bounded by MaxLineBytes. A request larger than that (or a
// malformed frame) is rejected without affecting other in-flight requests.
package airplayrpc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

// MaxLineBytes bounds one wire frame. The largest legitimate payload is an
// album cover returned by the artwork method: the receiver caps artwork at
// 4 MiB, which base64 inflates to about 5.4 MiB.
const MaxLineBytes = 8 << 20

// Error codes carried by response errors. The UI mostly surfaces Message; the
// code lets tests and callers distinguish failure classes without matching on
// text, mirroring the HTTP status classes the protocol replaced.
const (
	CodeBadRequest     = "bad_request" // malformed params or rejected input
	CodeNotFound       = "not_found"   // unknown method or unknown entity
	CodeConflict       = "conflict"    // state does not allow the request
	CodeUnavailable    = "unavailable" // receiver subsystem is not running
	CodeInternal       = "internal"    // unexpected failure
	CodeMethodNotFound = "method_not_found"
	CodeInvalidRequest = "invalid_request"
)

// Error is a structured failure returned by a method handler.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// Errorf builds an Error with the given code. A nil format is used verbatim.
func Errorf(code, format string, args ...any) *Error {
	msg := format
	if len(args) > 0 {
		msg = fmt.Sprintf(format, args...)
	}
	return &Error{Code: code, Message: msg}
}

// BadRequest reports malformed or rejected request parameters.
func BadRequest(format string, args ...any) *Error {
	return Errorf(CodeBadRequest, format, args...)
}

// NotFound reports a missing entity.
func NotFound(format string, args ...any) *Error {
	return Errorf(CodeNotFound, format, args...)
}

// Conflict reports a request the receiver's current state does not allow.
func Conflict(format string, args ...any) *Error {
	return Errorf(CodeConflict, format, args...)
}

// Unavailable reports a receiver subsystem that is not running.
func Unavailable(format string, args ...any) *Error {
	return Errorf(CodeUnavailable, format, args...)
}

// Internal reports an unexpected failure.
func Internal(format string, args ...any) *Error {
	return Errorf(CodeInternal, format, args...)
}

// Handler serves one request. params is the raw JSON of the request's params
// field (nil when the client omitted it). Returning an *Error preserves its
// code; any other non-nil error is reported as CodeInternal with its message.
type Handler func(ctx context.Context, method string, params json.RawMessage) (any, error)

// frame is one wire message. The same struct is used in every direction; the
// direction decides which fields are read.
type frame struct {
	ID     uint64          `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
	Event  string          `json:"event,omitempty"`
	Data   json.RawMessage `json:"data,omitempty"`
}

// ErrLineTooLarge is returned by readFrameLine when a single line exceeds the
// configured maximum.
var ErrLineTooLarge = errors.New("airplayrpc: message exceeds maximum size")

// readFrameLine reads one newline-terminated line from br. The returned slice
// excludes the trailing "\n" (and optional "\r"). When the line exceeds max,
// the remainder of the line is discarded and ErrLineTooLarge is returned so
// the caller can resynchronise on the next newline.
func readFrameLine(br *bufio.Reader, max int) ([]byte, error) {
	var acc []byte
	overflow := false
	for {
		frag, err := br.ReadSlice('\n')
		if !overflow {
			if len(acc)+len(frag) > max {
				overflow = true
				acc = nil
			} else if len(frag) > 0 {
				acc = append(acc, frag...)
			}
		}
		switch err {
		case nil:
			if overflow {
				return nil, ErrLineTooLarge
			}
			return trimLineEnd(acc), nil
		case bufio.ErrBufferFull:
			continue
		case io.EOF:
			if overflow {
				return nil, ErrLineTooLarge
			}
			line := trimLineEnd(acc)
			if len(line) == 0 {
				return nil, io.EOF
			}
			return line, nil
		default:
			if err == io.ErrUnexpectedEOF {
				line := trimLineEnd(acc)
				if overflow {
					return nil, ErrLineTooLarge
				}
				if len(line) == 0 {
					return nil, io.ErrUnexpectedEOF
				}
				return line, nil
			}
			return nil, err
		}
	}
}

func trimLineEnd(b []byte) []byte {
	if n := len(b); n > 0 && b[n-1] == '\n' {
		b = b[:n-1]
	}
	if n := len(b); n > 0 && b[n-1] == '\r' {
		b = b[:n-1]
	}
	return b
}

// Server reads requests from r and writes responses and events to w. Writes
// are serialized, so Emit may be called from any goroutine while requests are
// being answered.
type Server struct {
	r       io.Reader
	w       io.Writer
	maxLine int
	handler Handler

	writeMu  sync.Mutex
	activeMu sync.Mutex
	closed   bool
	wg       sync.WaitGroup
}

// NewServer creates a server answering requests with handler. handler must
// not be nil.
func NewServer(r io.Reader, w io.Writer, handler Handler) *Server {
	return &Server{r: r, w: w, maxLine: MaxLineBytes, handler: handler}
}

// Serve reads and dispatches requests until r fails or returns EOF, or ctx is
// cancelled between frames. Each request runs in its own goroutine; Serve does
// not wait for in-flight handlers to finish before returning, but cancels
// their context so long-running work stops once the UI goes away.
func (s *Server) Serve(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	br := bufio.NewReaderSize(s.r, 64<<10)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		line, err := readFrameLine(br, s.maxLine)
		if err != nil {
			switch {
			case errors.Is(err, ErrLineTooLarge):
				continue
			case errors.Is(err, io.EOF):
				return nil
			default:
				return err
			}
		}
		if len(line) == 0 {
			continue
		}
		var req frame
		if err := json.Unmarshal(line, &req); err != nil {
			// A malformed frame has no trustworthy id to answer; drop it and
			// keep serving the remaining frames.
			continue
		}
		if req.Event != "" || req.Method == "" {
			if req.ID != 0 {
				_ = s.writeFrame(frame{ID: req.ID, Error: Errorf(CodeInvalidRequest, "missing method")})
			}
			continue
		}
		if req.ID == 0 {
			_ = s.writeFrame(frame{Error: Errorf(CodeInvalidRequest, "missing request id")})
			continue
		}
		s.activeMu.Lock()
		if s.closed || ctx.Err() != nil {
			s.activeMu.Unlock()
			return ctx.Err()
		}
		s.wg.Add(1)
		s.activeMu.Unlock()
		go func(req frame) {
			defer s.wg.Done()
			s.handle(ctx, req)
		}(req)
	}
}

// Wait prevents new request handlers from starting and waits for in-flight
// handlers to return, stopping early if ctx expires.
func (s *Server) Wait(ctx context.Context) error {
	s.activeMu.Lock()
	s.closed = true
	s.activeMu.Unlock()
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) handle(ctx context.Context, req frame) {
	defer func() {
		if rec := recover(); rec != nil {
			_ = s.writeFrame(frame{ID: req.ID, Error: Internal("internal error: %v", rec)})
		}
	}()
	result, err := s.handler(ctx, req.Method, req.Params)
	if err != nil {
		_ = s.writeFrame(frame{ID: req.ID, Error: errorPayload(err)})
		return
	}
	raw, err := json.Marshal(result)
	if err != nil {
		_ = s.writeFrame(frame{ID: req.ID, Error: Internal("encode result: %v", err)})
		return
	}
	_ = s.writeFrame(frame{ID: req.ID, Result: raw})
}

func errorPayload(err error) *Error {
	var rpcErr *Error
	if errors.As(err, &rpcErr) && rpcErr != nil {
		if rpcErr.Code == "" {
			return &Error{Code: CodeInternal, Message: rpcErr.Message}
		}
		return rpcErr
	}
	return &Error{Code: CodeInternal, Message: err.Error()}
}

// Emit writes one asynchronous event to the client. data is JSON-encoded into
// the event's data field; nil omits the field.
func (s *Server) Emit(event string, data any) error {
	var raw json.RawMessage
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			return err
		}
		raw = b
	}
	return s.writeFrame(frame{Event: event, Data: raw})
}

func (s *Server) writeFrame(f frame) error {
	line, err := json.Marshal(f)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = s.w.Write(line)
	return err
}

// ErrClosed is the terminal error reported by Client calls once the pipe to
// the receiver has ended (the child exited or its stdout closed).
var ErrClosed = errors.New("airplayrpc: connection closed")

// EventHandler receives asynchronous server events on the reader goroutine. It
// must not block: long work belongs on another goroutine.
type EventHandler func(event string, data json.RawMessage)

// writeQueueSize bounds the requests waiting for the writer goroutine. It is
// far above any legitimate burst; a full queue means the receiver stopped
// reading its stdin, and calls time out through their context instead of
// piling up goroutines.
const writeQueueSize = 64

// writeRequest is one encoded request handed to the client's single writer.
type writeRequest struct {
	line []byte
	done chan error
}

// Client sends requests to a Server over w (the child's stdin) and reads
// responses and events from r (the child's stdout).
type Client struct {
	w       io.Writer
	maxLine int
	onEvent EventHandler

	writes chan writeRequest
	nextID atomic.Uint64

	pendingMu sync.Mutex
	pending   map[uint64]chan frame

	done      chan struct{}
	closeOnce sync.Once
	errMu     sync.Mutex
	err       error
}

// NewClient starts a client and its reader and writer goroutines. onEvent may
// be nil.
func NewClient(w io.Writer, r io.Reader, onEvent EventHandler) *Client {
	c := &Client{
		w:       w,
		maxLine: MaxLineBytes,
		onEvent: onEvent,
		writes:  make(chan writeRequest, writeQueueSize),
		pending: make(map[uint64]chan frame),
		done:    make(chan struct{}),
	}
	go c.writeLoop()
	go c.readLoop(r)
	return c
}

// writeLoop is the only goroutine that writes to the child's stdin. A pipe
// write cannot be cancelled, so a write that blocks on a receiver no longer
// reading its stdin stalls this goroutine alone: Call enqueues into the
// bounded queue and gives up through its context, instead of starting a
// goroutine per call that would stay blocked on a lock until the child exits.
func (c *Client) writeLoop() {
	for {
		select {
		case <-c.done:
			return
		default:
		}
		select {
		case <-c.done:
			return
		case req := <-c.writes:
			_, err := c.w.Write(req.line)
			if err != nil {
				// A failed write leaves the pipe unusable: fail the whole client
				// the way a closed read side does, so this caller and every
				// pending and later call end with the write error.
				c.fail(fmt.Errorf("airplayrpc: write: %w", err))
				req.done <- err
				return
			}
			req.done <- nil
		}
	}
}

func (c *Client) readLoop(r io.Reader) {
	br := bufio.NewReaderSize(r, 64<<10)
	terminal := ErrClosed
	for {
		line, err := readFrameLine(br, c.maxLine)
		if err != nil {
			switch {
			case errors.Is(err, ErrLineTooLarge):
				continue
			case errors.Is(err, io.EOF):
				terminal = ErrClosed
			default:
				terminal = fmt.Errorf("airplayrpc: read: %w", err)
			}
			break
		}
		if len(line) == 0 {
			continue
		}
		var f frame
		if err := json.Unmarshal(line, &f); err != nil {
			continue
		}
		if f.Event != "" {
			if c.onEvent != nil {
				c.onEvent(f.Event, f.Data)
			}
			continue
		}
		if f.ID == 0 {
			continue
		}
		c.pendingMu.Lock()
		ch := c.pending[f.ID]
		delete(c.pending, f.ID)
		c.pendingMu.Unlock()
		if ch != nil {
			ch <- f
		}
	}
	c.fail(terminal)
}

func (c *Client) fail(err error) {
	c.closeOnce.Do(func() {
		c.errMu.Lock()
		c.err = err
		c.errMu.Unlock()
		close(c.done)
	})
}

// Close marks the client closed and fails any in-flight calls. The reader
// goroutine ends when the underlying pipe closes.
func (c *Client) Close() { c.fail(ErrClosed) }

// Done is closed when the client can no longer deliver responses: the reader
// ended (child exited) or Close was called.
func (c *Client) Done() <-chan struct{} { return c.done }

func (c *Client) terminalErr() error {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	if c.err != nil {
		return c.err
	}
	return ErrClosed
}

func (c *Client) removePending(id uint64) {
	c.pendingMu.Lock()
	delete(c.pending, id)
	c.pendingMu.Unlock()
}

// Call sends one request and waits for its response. params and out may be
// nil. A receiver-side failure is returned as *Error; a closed connection
// returns ErrClosed (or the read error); a cancelled ctx returns ctx.Err().
func (c *Client) Call(ctx context.Context, method string, params any, out any) error {
	select {
	case <-c.done:
		return c.terminalErr()
	default:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		raw = b
	}
	id := c.nextID.Add(1)
	line, err := json.Marshal(frame{ID: id, Method: method, Params: raw})
	if err != nil {
		return err
	}
	line = append(line, '\n')

	ch := make(chan frame, 1)
	c.pendingMu.Lock()
	select {
	case <-c.done:
		c.pendingMu.Unlock()
		return c.terminalErr()
	default:
	}
	c.pending[id] = ch
	c.pendingMu.Unlock()

	written := make(chan error, 1)
	select {
	case c.writes <- writeRequest{line: line, done: written}:
	case <-c.done:
		c.removePending(id)
		return c.terminalErr()
	case <-ctx.Done():
		c.removePending(id)
		return ctx.Err()
	}

	// writeCh is nil once the write succeeded, leaving only the response,
	// connection and context cases active.
	writeCh := written
	for {
		select {
		case f := <-ch:
			return decodeResponse(f, out)
		case err := <-writeCh:
			writeCh = nil
			if err != nil {
				c.removePending(id)
				return fmt.Errorf("airplayrpc: write: %w", err)
			}
		case <-c.done:
			c.removePending(id)
			return c.terminalErr()
		case <-ctx.Done():
			c.removePending(id)
			return ctx.Err()
		}
	}
}

func decodeResponse(f frame, out any) error {
	if f.Error != nil {
		return f.Error
	}
	if out == nil || len(f.Result) == 0 || string(f.Result) == "null" {
		return nil
	}
	return json.Unmarshal(f.Result, out)
}
