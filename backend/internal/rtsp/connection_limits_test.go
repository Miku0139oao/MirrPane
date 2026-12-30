package rtsp

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"howett.net/plist"
)

func TestAdmissionReleasesSlotsAndClosesIdleHandlers(t *testing.T) {
	s := newTestServer()
	var held []net.Conn
	for range maxControlConnections {
		a, b := net.Pipe()
		defer b.Close()
		if !s.admit(a) {
			t.Fatal("refused an available slot")
		}
		held = append(held, a)
	}
	next, peer := net.Pipe()
	defer peer.Close()
	if s.admit(next) {
		t.Fatal("accepted beyond the connection limit")
	}
	for _, c := range held {
		c.Close()
		s.finish(c)
	}
	if !s.admit(next) {
		t.Fatal("released slot stayed unavailable")
	}
	go func() {
		defer s.finish(next)
		s.serveConn(next)
	}()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s.admit(next) {
		t.Fatal("admission reopened after shutdown")
	}
}

type deadlineConn struct {
	net.Conn
	deadlines chan time.Duration
}

func (c deadlineConn) SetReadDeadline(t time.Time) error {
	c.deadlines <- time.Until(t)
	return c.Conn.SetReadDeadline(t)
}

// readResponse consumes one RTSP reply and returns its status line.
func readResponse(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatalf("read reply: %v", err)
	}
	for {
		h, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("read reply header: %v", err)
		}
		if h == "\r\n" || h == "\n" {
			return strings.TrimSpace(line)
		}
	}
}

func TestFirstRequestAndProbeHaveShortDeadlines(t *testing.T) {
	server, peer := net.Pipe()
	defer peer.Close()
	c := deadlineConn{Conn: server, deadlines: make(chan time.Duration, 8)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		newTestServer().serveConn(c)
	}()
	_ = peer.SetDeadline(time.Now().Add(5 * time.Second))
	first := <-c.deadlines
	if first <= 0 || first > firstRequestTimeout+time.Second {
		t.Fatalf("first request timeout = %s, want <= %s", first, firstRequestTimeout)
	}
	// One byte starts the request; the rest of the message gets the short
	// fixed read window even though the connection is still unauthenticated.
	if _, err := io.WriteString(peer, "O"); err != nil {
		t.Fatal(err)
	}
	readWindow := <-c.deadlines
	if readWindow <= 0 || readWindow > requestReadTimeout+time.Second {
		t.Fatalf("request read window = %s, want <= %s", readWindow, requestReadTimeout)
	}
	if _, err := io.WriteString(peer, "PTIONS * RTSP/1.0\r\nCSeq: 1\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(peer)
	if status := readResponse(t, reader); !strings.Contains(status, "200") {
		t.Fatalf("OPTIONS reply = %q", status)
	}
	probe := <-c.deadlines
	if probe < probeIdleTimeout-2*time.Second || probe > probeIdleTimeout+2*time.Second {
		t.Fatalf("after unauthenticated probe idle = %s, want ~%s", probe, probeIdleTimeout)
	}
	if probeIdleTimeout >= idleTimeout {
		t.Fatalf("unauthenticated idle %s is not shorter than %s", probeIdleTimeout, idleTimeout)
	}
	peer.Close()
	<-done
}

func TestSetupUpgradesConnectionToLongIdleTimeout(t *testing.T) {
	server, peer := net.Pipe()
	defer peer.Close()
	c := deadlineConn{Conn: server, deadlines: make(chan time.Duration, 8)}
	s := newTestServer()
	s.OnSetup = func(string, map[string]any) (map[string]any, error) {
		return map[string]any{}, nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.serveConn(c)
	}()
	_ = peer.SetDeadline(time.Now().Add(5 * time.Second))
	<-c.deadlines // first request window
	// SETUP with an empty plist body is answered with 200.
	body, err := plist.Marshal(map[string]any{}, plist.BinaryFormat)
	if err != nil {
		t.Fatal(err)
	}
	req := fmt.Sprintf("SETUP /1 RTSP/1.0\r\nCSeq: 1\r\nContent-Type: application/x-apple-binary-plist\r\nContent-Length: %d\r\n\r\n", len(body)) + string(body)
	if _, err := io.WriteString(peer, req); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(peer)
	if status := readResponse(t, reader); !strings.Contains(status, "200") {
		t.Fatalf("SETUP reply = %q", status)
	}
	readWindow := <-c.deadlines
	if readWindow <= 0 || readWindow > requestReadTimeout+time.Second {
		t.Fatalf("SETUP read window = %s, want <= %s", readWindow, requestReadTimeout)
	}
	established := <-c.deadlines
	if established < idleTimeout-2*time.Second {
		t.Fatalf("after SETUP idle = %s, want ~%s", established, idleTimeout)
	}
	peer.Close()
	<-done
}

func TestPairVerifyStep1DoesNotUpgradeIdleTimeout(t *testing.T) {
	server, peer := net.Pipe()
	defer peer.Close()
	c := deadlineConn{Conn: server, deadlines: make(chan time.Duration, 8)}
	s := newTestServer()
	// Simulate /pair-verify step 1 returning a 96-byte reply before step 2 verifies.
	s.OnPairVerify = func(string, []byte) ([]byte, error) {
		return make([]byte, 96), nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.serveConn(c)
	}()
	_ = peer.SetDeadline(time.Now().Add(5 * time.Second))
	<-c.deadlines // first request window
	body := strings.Repeat("A", 68)
	req := fmt.Sprintf("POST /pair-verify RTSP/1.0\r\nCSeq: 1\r\nContent-Type: application/octet-stream\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	if _, err := io.WriteString(peer, req); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(peer)
	if status := readResponse(t, reader); !strings.Contains(status, "200") {
		t.Fatalf("pair-verify step 1 reply = %q", status)
	}
	<-c.deadlines // read window
	after := <-c.deadlines
	if after > probeIdleTimeout+2*time.Second {
		t.Fatalf("pair-verify step 1 escalated idle timeout to %s, want <= %s", after, probeIdleTimeout)
	}
	peer.Close()
	<-done
}

func mockRemoteConn(conn net.Conn, remote string) net.Conn {
	return remoteAddressedConn{Conn: conn, remote: remote}
}

type remoteAddressedConn struct {
	net.Conn
	remote string
}

func (c remoteAddressedConn) RemoteAddr() net.Addr { return memoryAddr(c.remote) }

type memoryAddr string

func (a memoryAddr) Network() string { return "tcp" }
func (a memoryAddr) String() string  { return string(a) }

type admittedPair struct {
	server net.Conn
	peer   net.Conn
}

func (p admittedPair) close() {
	_ = p.server.Close()
	_ = p.peer.Close()
}

func admitFake(t *testing.T, s *Server, remote string) admittedPair {
	t.Helper()
	a, b := net.Pipe()
	pair := admittedPair{server: mockRemoteConn(a, remote), peer: b}
	if !s.admit(pair.server) {
		pair.close()
		t.Fatalf("admission refused for %s", remote)
	}
	return pair
}

func TestPerIPConnectionQuotaGroupsIPv4AndIPv6(t *testing.T) {
	s := newTestServer()
	var held []admittedPair
	defer func() {
		for _, p := range held {
			s.finish(p.server)
			p.close()
		}
	}()
	for i := range maxConnectionsPerIP {
		pair := admitFake(t, s, fmt.Sprintf("192.168.1.20:%d", 5000+i))
		s.markEstablished(pair.server)
		held = append(held, pair)
	}
	// A different port on the same IPv4, or its IPv4-mapped form, shares the quota.
	for _, remote := range []string{"192.168.1.20:6000", "[::ffff:192.168.1.20]:6001"} {
		a, b := net.Pipe()
		c := mockRemoteConn(a, remote)
		if s.admit(c) {
			t.Fatalf("IPv4 quota bypassed via %s", remote)
		}
		c.Close()
		b.Close()
	}
	// Another IPv4 is independent.
	other := admitFake(t, s, "192.168.1.21:5000")
	s.markEstablished(other.server)
	held = append(held, other)

	// IPv6 peers are grouped by /64: privacy addresses share one quota, a
	// different /64 is independent.
	s2 := newTestServer()
	var held6 []admittedPair
	defer func() {
		for _, p := range held6 {
			s2.finish(p.server)
			p.close()
		}
	}()
	for i := range maxConnectionsPerIP {
		pair := admitFake(t, s2, fmt.Sprintf("[2001:db8:1:2::%x]:5000", i+1))
		s2.markEstablished(pair.server)
		held6 = append(held6, pair)
	}
	a, b := net.Pipe()
	if s2.admit(mockRemoteConn(a, "[2001:db8:1:2::ff]:5001")) {
		t.Fatal("IPv6 /64 quota bypassed by another address in the prefix")
	}
	a.Close()
	b.Close()
	other6 := admitFake(t, s2, "[2001:db8:1:3::1]:5000")
	s2.markEstablished(other6.server)
	held6 = append(held6, other6)

	// Releasing one connection frees its slot.
	first := held[0]
	s.finish(first.server)
	first.close()
	held = held[1:]
	again := admitFake(t, s, "192.168.1.20:7000")
	s.markEstablished(again.server)
	held = append(held, again)
}

func TestPendingConnectionsHaveASmallerQuota(t *testing.T) {
	s := newTestServer()
	if maxPendingPerIP >= maxConnectionsPerIP {
		t.Fatalf("pending quota %d must be below total quota %d", maxPendingPerIP, maxConnectionsPerIP)
	}
	var held []admittedPair
	defer func() {
		for _, p := range held {
			s.finish(p.server)
			p.close()
		}
	}()
	for i := range maxPendingPerIP {
		held = append(held, admitFake(t, s, fmt.Sprintf("192.168.1.20:%d", 5000+i)))
	}
	a, b := net.Pipe()
	if s.admit(mockRemoteConn(a, "192.168.1.20:6000")) {
		t.Fatal("pending quota did not bound silent connections")
	}
	a.Close()
	b.Close()
	// Completing one request moves that socket out of the pending bucket.
	s.markEstablished(held[0].server)
	held = append(held, admitFake(t, s, "192.168.1.20:6000"))
	// The total per-IP cap still applies once everything has a request.
	for _, p := range held {
		s.markEstablished(p.server)
	}
	for len(held) < maxConnectionsPerIP {
		pair := admitFake(t, s, fmt.Sprintf("192.168.1.20:%d", 7000+len(held)))
		s.markEstablished(pair.server)
		held = append(held, pair)
	}
	a, b = net.Pipe()
	if s.admit(mockRemoteConn(a, "192.168.1.20:8000")) {
		t.Fatal("total per-IP quota did not bound established connections")
	}
	a.Close()
	b.Close()
}

func TestOversizedEndpointBodyIsRejectedAs413(t *testing.T) {
	server, peer := net.Pipe()
	defer peer.Close()
	c := deadlineConn{Conn: server, deadlines: make(chan time.Duration, 4)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		newTestServer().serveConn(c)
	}()
	_ = peer.SetDeadline(time.Now().Add(5 * time.Second))
	<-c.deadlines
	if _, err := io.WriteString(peer, "POST /pair-setup RTSP/1.0\r\nCSeq: 1\r\nContent-Length: 20000\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(peer).ReadString('\n')
	if err != nil || !strings.Contains(line, "413") {
		t.Fatalf("oversized reply = %q, %v", line, err)
	}
	peer.Close()
	<-done
}
