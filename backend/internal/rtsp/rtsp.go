package rtsp

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

// Request is one parsed AirPlay control message.
//
// AirPlay speaks RTSP/1.0 for the control channel and HTTP/1.1 for the handful
// of endpoints that belong to its "reverse" web API. Both have the same shape,
// so one parser covers them. Go's net/http cannot be used here: it rejects the
// RTSP/1.0 request line outright, which is why an iOS sender's very first
// request never reached the handler.
type Request struct {
	Method   string // GET, POST, SETUP, OPTIONS, SET_PARAMETER, ...
	Target   string // raw request target, e.g. "/info?txtAirPlay"
	Protocol string // "RTSP/1.0" or "HTTP/1.1"
	Headers  map[string]string
	Body     []byte
	Origins  []string

	// Close is set when the sender asked to end the connection.
	Close bool
}

// Path is the request target without its query string.
func (r *Request) Path() string {
	if i := strings.IndexByte(r.Target, '?'); i >= 0 {
		return r.Target[:i]
	}
	return r.Target
}

// Query is the request target's query string, without the '?'.
func (r *Request) Query() string {
	if i := strings.IndexByte(r.Target, '?'); i >= 0 {
		return r.Target[i+1:]
	}
	return ""
}

// Header looks a header up case-insensitively.
func (r *Request) Header(name string) string {
	if v, ok := r.Headers[strings.ToLower(name)]; ok {
		return v
	}
	return ""
}

const (
	// maxHeaderBytes bounds one control message header block.
	maxHeaderBytes = 32 << 10
	// maxBodyBytes bounds one SET_PARAMETER body, the one endpoint that
	// legitimately carries a DMAP tree with cover art.
	maxBodyBytes = 4 << 20
	// maxSetupBodyBytes bounds /setup plists (keys and stream descriptions).
	maxSetupBodyBytes = 64 << 10
	// maxFeedbackBodyBytes bounds the periodic streaming report.
	maxFeedbackBodyBytes = 256 << 10
	// maxSmallBodyBytes bounds every other control endpoint (pairing, FairPlay,
	// /info and the reverse HTTP API). Real messages are a few hundred bytes.
	maxSmallBodyBytes = 16 << 10
	// firstRequestTimeout bounds how long a fresh connection may stay silent.
	firstRequestTimeout = 5 * time.Second
	// requestReadTimeout bounds reading one complete request once its first
	// byte arrived, so a trickling sender cannot hold a slot open.
	requestReadTimeout = 10 * time.Second
	// probeIdleTimeout closes an unauthenticated connection that goes quiet
	// between requests, so a probe cannot hold a slot for the long idle window.
	probeIdleTimeout = 30 * time.Second
	// idleTimeout closes authenticated connections that have gone quiet.
	idleTimeout = 5 * time.Minute
	// writeTimeout bounds writing one reply.
	writeTimeout = 10 * time.Second
)

// errBadRequest reports a syntactically invalid control message.
var errBadRequest = errors.New("rtsp: malformed request")

// errBodyTooLarge reports a Content-Length beyond the endpoint's cap. It wraps
// errBadRequest so existing callers still classify it as a rejected message,
// and gets its own 413 reply on the wire.
var errBodyTooLarge = fmt.Errorf("%w: body too large", errBadRequest)

// endpointBodyLimit is the largest body one request may declare. The request
// line and headers are parsed before the body is allocated, so an oversized
// declaration is refused before reserving any memory.
func endpointBodyLimit(req *Request) int {
	if req.Method == "SET_PARAMETER" {
		return maxBodyBytes
	}
	switch req.Method {
	case "SETUP":
		return maxSetupBodyBytes
	case "POST":
		switch req.Path() {
		case "/setup":
			return maxSetupBodyBytes
		case "/feedback":
			return maxFeedbackBodyBytes
		}
	}
	return maxSmallBodyBytes
}

// readRequest parses one control message off conn.
func readRequest(r *bufio.Reader) (*Request, error) {
	line, err := readLine(r, maxHeaderBytes)
	if err != nil {
		return nil, err
	}
	if line == "" {
		return nil, errBadRequest
	}
	parts := strings.SplitN(line, " ", 3)
	if len(parts) != 3 {
		return nil, fmt.Errorf("%w: request line %q", errBadRequest, line)
	}
	if !isAllowedProtocol(parts[2]) {
		return nil, fmt.Errorf("%w: unsupported protocol %q", errBadRequest, parts[2])
	}
	req := &Request{
		Method:   parts[0],
		Target:   parts[1],
		Protocol: parts[2],
		Headers:  make(map[string]string, 16),
	}

	var total int
	for {
		hdr, err := readLine(r, maxHeaderBytes-total)
		if err != nil {
			return nil, err
		}
		if hdr == "" {
			break
		}
		if strings.IndexByte(hdr, '\r') >= 0 {
			return nil, fmt.Errorf("%w: bare CR in header", errBadRequest)
		}
		total += len(hdr)
		name, value, ok := strings.Cut(hdr, ":")
		if !ok {
			return nil, fmt.Errorf("%w: header %q", errBadRequest, hdr)
		}
		lower := strings.ToLower(strings.TrimSpace(name))
		trimmed := strings.TrimSpace(value)
		req.Headers[lower] = trimmed
		if lower == "origin" {
			req.Origins = append(req.Origins, trimmed)
		}
	}

	if strings.EqualFold(req.Header("Connection"), "close") {
		req.Close = true
	}

	if cl := req.Header("Content-Length"); cl != "" {
		n, err := strconv.Atoi(cl)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("%w: Content-Length %q", errBadRequest, cl)
		}
		if limit := endpointBodyLimit(req); n > limit {
			return nil, fmt.Errorf("%w: Content-Length %q exceeds %d for %s", errBodyTooLarge, cl, limit, logTarget(req.Path()))
		}
		if n > 0 {
			req.Body = make([]byte, n)
			if _, err := io.ReadFull(r, req.Body); err != nil {
				return nil, err
			}
		}
	}

	// A body that was not announced by Content-Length would desynchronise the
	// stream, so a sender that streams plists always declares it.
	return req, nil
}

// readLine reads one CRLF-terminated line, tolerating a bare LF.
func readLine(r *bufio.Reader, limit int) (string, error) {
	var buf []byte
	for {
		b, err := r.ReadByte()
		if err != nil {
			return "", err
		}
		if b == '\n' {
			return strings.TrimSuffix(string(buf), "\r"), nil
		}
		buf = append(buf, b)
		if len(buf) > limit {
			return "", fmt.Errorf("%w: header line too long", errBadRequest)
		}
	}
}

// Response is a control message reply.
type Response struct {
	Status      int
	ContentType string
	Headers     []header
	Body        []byte
	// Disconnect ends the connection after this reply.
	Disconnect bool
}

type header struct{ name, value string }

// status resolves the reply's status code. A handler that leaves Status at zero
// means 200, which is the AirPlay default; the value is filled in on write.
func (r *Response) status() int {
	if r.Status == 0 {
		return 200
	}
	return r.Status
}

// AddHeader appends a header.
func (r *Response) AddHeader(name, value string) {
	r.Headers = append(r.Headers, header{name, value})
}

// logTarget bounds the request target echoed to the log so a crafted long
// target cannot inflate the log file.
func logTarget(target string) string {
	const max = 120
	if len(target) <= max {
		return target
	}
	return target[:max] + "…"
}

// statusText renders the reason phrase AirPlay senders expect to see.
func statusText(code int) string {
	switch code {
	case 200:
		return "OK"
	case 101:
		return "Switching Protocols"
	case 400:
		return "Bad Request"
	case 401:
		return "Unauthorized"
	case 403:
		return "Forbidden"
	case 404:
		return "Not Found"
	case 413:
		return "Payload Too Large"
	case 429:
		return "Too Many Requests"
	case 431:
		return "Request Header Fields Too Large"
	case 451:
		return "Parameter not understood"
	case 453:
		return "Not Enough Bandwidth"
	case 470:
		return "Connection Authorization Required"
	case 500:
		return "Internal Server Error"
	case 501:
		return "Not Implemented"
	case 503:
		return "Service Unavailable"
	default:
		return "OK"
	}
}

// write serialises the reply on conn.
//
// UxPlay echoes the sender's CSeq on every RTSP reply and identifies itself as
// iTunes/AirTunes; iOS treats a reply without the echoed CSeq as a protocol
// error and abandons the connection.
func isAllowedProtocol(proto string) bool {
	return proto == "RTSP/1.0" || proto == "HTTP/1.1"
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func (r *Response) write(w *bufio.Writer, req *Request) error {
	protocol := req.Protocol
	if !isAllowedProtocol(protocol) {
		protocol = "RTSP/1.0"
	}
	if r.Status == 0 {
		r.Status = 200
	}
	if _, err := fmt.Fprintf(w, "%s %d %s\r\n", protocol, r.Status, statusText(r.Status)); err != nil {
		return err
	}
	for _, h := range r.Headers {
		if _, err := fmt.Fprintf(w, "%s: %s\r\n", h.name, h.value); err != nil {
			return err
		}
	}
	if r.ContentType != "" {
		if _, err := fmt.Fprintf(w, "Content-Type: %s\r\n", r.ContentType); err != nil {
			return err
		}
	}
	if cseq := req.Header("CSeq"); isDigits(cseq) {
		if _, err := fmt.Fprintf(w, "CSeq: %s\r\n", cseq); err != nil {
			return err
		}
		// UxPlay reports a connected digital audio jack on every CSeq-bearing
		// reply except RECORD, which sets its own. Senders use it to decide
		// whether audio will be played through a real output.
		if req.Method != "RECORD" {
			if _, err := io.WriteString(w, "Audio-Jack-Status: connected; type=digital\r\n"); err != nil {
				return err
			}
		}
	}
	if _, err := fmt.Fprintf(w, "Server: AirTunes/%s\r\n", serverVersion); err != nil {
		return err
	}
	// An HTTP/1.1 client on a kept-alive connection waits for the connection to
	// close when a reply has no length, so an empty one says so. RTSP replies
	// keep their bare form, and a 101 must not carry a length.
	emptyHTTP := strings.HasPrefix(protocol, "HTTP/") && r.Status >= 200
	if len(r.Body) > 0 || r.ContentType != "" || emptyHTTP {
		if _, err := fmt.Fprintf(w, "Content-Length: %d\r\n", len(r.Body)); err != nil {
			return err
		}
	}
	if r.Disconnect {
		if _, err := io.WriteString(w, "Connection: close\r\n"); err != nil {
			return err
		}
	}
	if _, err := io.WriteString(w, "\r\n"); err != nil {
		return err
	}
	if len(r.Body) > 0 {
		if _, err := w.Write(r.Body); err != nil {
			return err
		}
	}
	return w.Flush()
}

// allocConnKey assigns a distinct key for one control connection and returns
// both the connection key and the stripped peer IP. TCP connections retain
// their "ip:port" / "[ipv6]:port" address unless an identical address is still
// active; portless transports such as net.Pipe receive a monotonic "#N" suffix.
func (s *Server) allocConnKey(raw string) (connKey, remoteIP string) {
	remoteIP = ipOf(raw)
	if host, port, err := net.SplitHostPort(raw); err == nil && port != "" && port != "0" {
		remoteIP = host
		s.connMu.Lock()
		if s.activeConns == nil {
			s.activeConns = make(map[string]struct{})
		}
		if _, exists := s.activeConns[raw]; !exists {
			s.activeConns[raw] = struct{}{}
			s.connMu.Unlock()
			return raw, remoteIP
		}
		s.connMu.Unlock()
	}

	s.connMu.Lock()
	defer s.connMu.Unlock()
	if s.activeConns == nil {
		s.activeConns = make(map[string]struct{})
	}
	for {
		s.connSeq++
		candidate := fmt.Sprintf("%s#%d", raw, s.connSeq)
		if _, exists := s.activeConns[candidate]; !exists {
			s.activeConns[candidate] = struct{}{}
			return candidate, remoteIP
		}
	}
}

func (s *Server) releaseConnKey(connKey string) {
	s.connMu.Lock()
	delete(s.activeConns, connKey)
	s.connMu.Unlock()
}

// serveConn answers every request on one connection until the sender closes it.
func (s *Server) serveConn(conn net.Conn) {
	var rawAddr string
	if addr := conn.RemoteAddr(); addr != nil {
		rawAddr = addr.String()
	}
	connKey, remoteIP := s.allocConnKey(rawAddr)
	addr, err := netip.ParseAddr(remoteIP)
	// LAN and link-local senders are valid; loopback, unspecified and in-memory
	// local connections do not own a remote receiver session.
	notifyDisconnect := err == nil && !addr.Unmap().IsLoopback() && !addr.Unmap().IsUnspecified()
	defer func() {
		_ = conn.Close()
		if notifyDisconnect && s.OnDisconnect != nil {
			s.OnDisconnect(connKey)
		}
		s.releaseConnKey(connKey)
	}()

	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
		_ = tc.SetKeepAlive(true)
	}

	r := bufio.NewReaderSize(conn, 32<<10)
	w := bufio.NewWriterSize(conn, 32<<10)
	// A fresh connection gets a short window to send its first request. A
	// connection that has not proved pairing or a stream setup keeps a short
	// idle window too, so probes cannot pin control slots for minutes.
	readTimeout := firstRequestTimeout
	authenticated := false
	for {
		_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
		// Wait for the next request's first byte under the idle window, then
		// bound the rest of the message with a short, fixed read window so a
		// sender that trickles a request cannot hold the slot open.
		if _, err := r.Peek(1); err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(requestReadTimeout))
		req, err := readRequest(r)
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				// A sender that speaks something we cannot parse gets one clear
				// rejection instead of a silent hang.
				if errors.Is(err, errBadRequest) {
					status := 400
					if errors.Is(err, errBodyTooLarge) {
						status = 413
					}
					_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
					resp := &Response{Status: status}
					_ = resp.write(w, &Request{Protocol: "RTSP/1.0"})
				}
			}
			return
		}
		// One complete request proves this is not a silent pending socket.
		s.markEstablished(conn)
		_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
		start := time.Now()

		resp := s.dispatch(req, connKey)
		if !authenticated && authenticatesConnection(req, resp) {
			authenticated = true
		}
		if authenticated {
			readTimeout = idleTimeout
		} else {
			readTimeout = probeIdleTimeout
		}
		if err := resp.write(w, req); err != nil {
			return
		}
		log.Printf("rtsp: %q %q from %s -> %d (%d ms, %d in, %d out)",
			logTarget(req.Method), logTarget(req.Target), conn.RemoteAddr(), resp.Status,
			time.Since(start).Milliseconds(), len(req.Body), len(resp.Body))
		if resp.Disconnect || req.Close {
			return
		}
	}
}

// authenticatesConnection reports whether a successful reply proves the peer
// committed a stream setup. Everything before that — including /pair-verify
// step 1 (which replies with 96 bytes before verifying the peer's signature)
// and step 2 (whose empty 200 reply does not distinguish success from failure
// on the wire) — keeps the short unauthenticated idle timeout.
func authenticatesConnection(req *Request, resp *Response) bool {
	if resp == nil || resp.status() != 200 {
		return false
	}
	return req.Method == "SETUP"
}

// ipOf strips any synthetic "#N" connection suffix and port from an address.
func ipOf(addr string) string {
	addr = stripConnSuffix(addr)
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

func stripConnSuffix(addr string) string {
	i := strings.LastIndexByte(addr, '#')
	if i < 0 || i == len(addr)-1 {
		return addr
	}
	for j := i + 1; j < len(addr); j++ {
		if addr[j] < '0' || addr[j] > '9' {
			return addr
		}
	}
	return addr[:i]
}
