package airplayd

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"

	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

func avccSample(nals ...[]byte) []byte {
	var out []byte
	for _, n := range nals {
		out = binary.BigEndian.AppendUint32(out, uint32(len(n)))
		out = append(out, n...)
	}
	return out
}

// cannedLiveFLV builds the tag sequence the live output sends a new
// subscriber: metadata, AVC sequence header, a keyframe, an inter frame,
// AAC sequence header and audio frames.
func cannedLiveFLV() []byte {
	avcC := []byte{1, 0x42, 0x00, 0x1E, 0xFF, 0xE1, 0, 4, 0x67, 0x42, 0x00, 0x1E, 1, 0, 2, 0x68, 0xCE}
	asc := []byte{0x11, 0x90}
	var b []byte
	b = append(b, record.FLVFileHeader(true, true)...)
	b = append(b, record.FLVMetadataTag(record.FLVMetadata{Width: 1280, Height: 720, HasVideo: true, HasAudio: true, AudioSampleRate: 48000, AudioChannels: 2})...)
	b = append(b, record.FLVVideoConfigTag(0, avcC)...)
	b = append(b, record.FLVVideoTag(0, true, avccSample([]byte{0x65, 0x88, 0x84, 0x21}), 0)...)
	b = append(b, record.FLVAudioConfigTag(0, asc)...)
	b = append(b, record.FLVVideoTag(33, false, avccSample([]byte{0x41, 0x9A, 0x22}), 0)...)
	b = append(b, record.FLVAudioTag(23, []byte{0x21, 0x10, 0x04, 0x60})...)
	b = append(b, record.FLVVideoTag(66, false, avccSample([]byte{0x41, 0x9B, 0x23}), 0)...)
	b = append(b, record.FLVVideoTag(99, false, avccSample([]byte{0x41, 0x9C, 0x24}), 0)...)
	b = append(b, record.FLVAudioTag(69, []byte{0x21, 0x10, 0x04, 0x61})...)
	return b
}

// tsPID walks a transport stream and reports each packet's PID and payload
// start, verifying framing on the way.
func tsPackets(t *testing.T, data []byte) []struct {
	pid     uint16
	pusi    bool
	payload []byte
} {
	t.Helper()
	if len(data) == 0 || len(data)%188 != 0 {
		t.Fatalf("transport stream length %d is not a positive multiple of 188", len(data))
	}
	var out []struct {
		pid     uint16
		pusi    bool
		payload []byte
	}
	for off := 0; off < len(data); off += 188 {
		pkt := data[off : off+188]
		if pkt[0] != 0x47 {
			t.Fatalf("TS packet at %d has sync byte %#x", off, pkt[0])
		}
		afc := (pkt[3] >> 4) & 0x03
		pos := 4
		if afc == 3 {
			pos = 5 + int(pkt[4])
		}
		out = append(out, struct {
			pid     uint16
			pusi    bool
			payload []byte
		}{
			pid:     uint16(pkt[1]&0x1F)<<8 | uint16(pkt[2]),
			pusi:    pkt[1]&0x40 != 0,
			payload: pkt[pos:],
		})
	}
	return out
}

func TestSRTRelayRemuxesFLVToMPEGTS(t *testing.T) {
	o := newSRTOutput(nil, nil)
	var buf bytes.Buffer
	err := o.relay(&buf, bytes.NewReader(cannedLiveFLV()))
	if !errors.Is(err, io.EOF) {
		t.Fatalf("relay error = %v, want io.EOF at the end of the canned stream", err)
	}
	pkts := tsPackets(t, buf.Bytes())

	var pat, pmt int
	var videoPES, audioPES []byte
	for _, p := range pkts {
		switch p.pid {
		case 0x0000:
			pat++
		case 0x1000:
			pmt++
		case 0x0100:
			if p.pusi && videoPES == nil {
				videoPES = append([]byte(nil), p.payload...)
			}
		case 0x0101:
			if p.pusi && audioPES == nil {
				audioPES = append([]byte(nil), p.payload...)
			}
		}
	}
	if pat == 0 || pmt == 0 {
		t.Fatalf("stream carries PAT %d times and PMT %d times, want both", pat, pmt)
	}
	if !bytes.HasPrefix(videoPES, []byte{0, 0, 1, 0xE0}) {
		t.Fatalf("first video PES starts with % x, want a video PES header", videoPES[:min(len(videoPES), 6)])
	}
	// The first video access unit carries the AUD, SPS (0x67), PPS (0x68) and
	// IDR (0x65) NAL units as Annex-B with four-byte start codes.
	for _, nal := range [][]byte{{0, 0, 0, 1, 0x09, 0xF0}, {0, 0, 0, 1, 0x67, 0x42}, {0, 0, 0, 1, 0x68, 0xCE}, {0, 0, 0, 1, 0x65, 0x88}} {
		if !bytes.Contains(videoPES, nal) {
			t.Fatalf("video PES lacks NAL % x: % x", nal, videoPES)
		}
	}
	if !bytes.HasPrefix(audioPES, []byte{0, 0, 1, 0xC0}) {
		t.Fatalf("first audio PES starts with % x, want an audio PES header", audioPES[:min(len(audioPES), 6)])
	}
	if !bytes.Contains(audioPES, []byte{0xFF, 0xF1}) {
		t.Fatalf("audio PES lacks an ADTS header: % x", audioPES)
	}
}

func TestSRTListenerStreamsToCaller(t *testing.T) {
	flv := cannedLiveFLV()
	queries := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case queries <- r.URL.RawQuery:
		default:
		}
		w.Header().Set("Content-Type", "video/x-flv")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write(flv[:13])
		if flusher != nil {
			flusher.Flush()
		}
		rest := flv[13:]
		for len(rest) > 0 {
			n := min(len(rest), 96)
			if _, err := w.Write(rest[:n]); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
			rest = rest[n:]
			time.Sleep(2 * time.Millisecond)
		}
		// Keep the source open past the SRT latency so the caller receives
		// the packets before the stream ends, as a real live session does.
		select {
		case <-r.Context().Done():
		case <-time.After(800 * time.Millisecond):
		}
	}))
	defer srv.Close()

	o := newSRTOutput(nil, func() string { return srv.URL })
	port, err := o.Start(0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer o.Close()
	if port <= 0 {
		t.Fatalf("bound port = %d", port)
	}

	conn, err := srt.Dial("srt", fmt.Sprintf("127.0.0.1:%d", port), srt.DefaultConfig())
	if err != nil {
		t.Fatalf("srt.Dial: %v", err)
	}
	defer conn.Close()

	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		var got []byte
		buf := make([]byte, 2048)
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				got = append(got, buf[:n]...)
			}
			if err != nil {
				done <- result{got, err}
				return
			}
		}
	}()
	select {
	case res := <-done:
		if len(res.data) == 0 {
			t.Fatalf("SRT caller received no data (err %v)", res.err)
		}
		if len(res.data)%188 != 0 || res.data[0] != 0x47 {
			t.Fatalf("SRT payload is not transport stream packets: %d bytes, first %#x", len(res.data), res.data[0])
		}
		// Every 1316-byte chunk is seven TS packets; the whole stream must
		// parse as TS.
		tsPackets(t, res.data)
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for the SRT stream")
	}
	// The relay tags its connection to the live stream as the SRT consumer so
	// the live output does not count it as an OBS client.
	select {
	case q := <-queries:
		if q != "consumer=srt" {
			t.Fatalf("relay request query = %q, want consumer=srt", q)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the SRT relay never opened the live stream")
	}

	// The output reports the caller while connected and none after Stop.
	o.Stop()
	if p, clients, _ := o.Status(); p != 0 || clients != 0 {
		t.Fatalf("after Stop: port=%d clients=%d, want 0/0", p, clients)
	}
}

func TestSRTStartTwiceAndStop(t *testing.T) {
	o := newSRTOutput(nil, func() string { return "" })
	p1, err := o.Start(0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	p2, err := o.Start(0)
	if err != nil || p2 != p1 {
		t.Fatalf("second Start = %d, %v; want the running port %d", p2, err, p1)
	}
	if port, clients, errMsg := o.Status(); port != p1 || clients != 0 || errMsg != "" {
		t.Fatalf("Status = %d, %d, %q", port, clients, errMsg)
	}
	o.Stop()
	if port, _, _ := o.Status(); port != 0 {
		t.Fatalf("port after Stop = %d, want 0", port)
	}
	o.Close()
	if _, err := o.Start(0); err == nil {
		t.Fatal("Start after Close succeeded")
	}
}

func TestSRTStartReportsTakenExplicitPort(t *testing.T) {
	first := newSRTOutput(nil, func() string { return "" })
	port, err := first.Start(0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer first.Close()
	second := newSRTOutput(nil, func() string { return "" })
	if _, err := second.Start(port); err == nil {
		second.Close()
		t.Fatalf("a second listener bound the explicit port %d that is in use", port)
	}
	if _, _, errMsg := second.Status(); errMsg == "" {
		t.Fatal("a failed Start left no error in Status")
	}
}

// fakeConnRequest is a ConnRequest whose encryption and passphrase checks are
// driven by the test, so admitSRTCaller's policy can be verified without a
// real handshake.
type fakeConnRequest struct {
	encrypted  bool
	wantPass   string
	gotPass    string
	rejected   bool
	rejectCode srt.RejectionReason
}

func (f *fakeConnRequest) RemoteAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9}
}
func (f *fakeConnRequest) Version() uint32      { return 5 }
func (f *fakeConnRequest) StreamId() string     { return "" }
func (f *fakeConnRequest) SocketId() uint32     { return 1 }
func (f *fakeConnRequest) PeerSocketId() uint32 { return 2 }
func (f *fakeConnRequest) IsEncrypted() bool    { return f.encrypted }
func (f *fakeConnRequest) SetPassphrase(p string) error {
	f.gotPass = p
	if p != f.wantPass {
		return errors.New("km: wrong passphrase")
	}
	return nil
}
func (f *fakeConnRequest) SetRejectionReason(code srt.RejectionReason) {
	f.rejected = true
	f.rejectCode = code
}
func (f *fakeConnRequest) Accept() (srt.Conn, error) { return nil, errors.New("not used") }
func (f *fakeConnRequest) Reject(code srt.RejectionReason) {
	f.rejected = true
	f.rejectCode = code
}

// admitSRTCaller enforces the SRT passphrase and caller-limit policy with the
// SRT rejection codes: REJ_UNSECURE for missing/unexpected encryption,
// REJ_BADSECRET for a wrong passphrase and REJ_PEER over the caller limit.
func TestAdmitSRTCaller(t *testing.T) {
	const pass = "correct horse battery staple"
	cases := []struct {
		name       string
		opts       srtOptions
		clients    int
		req        fakeConnRequest
		accepted   bool
		rejectCode srt.RejectionReason
		wantPass   string
	}{
		{name: "unencrypted listener accepts unencrypted caller", req: fakeConnRequest{}, accepted: true},
		{
			name:       "unencrypted listener rejects encrypted caller",
			req:        fakeConnRequest{encrypted: true, wantPass: pass},
			rejectCode: srt.REJ_UNSECURE,
		},
		{
			name:       "encrypted listener rejects unencrypted caller",
			opts:       srtOptions{Passphrase: pass},
			req:        fakeConnRequest{},
			rejectCode: srt.REJ_UNSECURE,
		},
		{
			name:     "encrypted listener accepts the right passphrase",
			opts:     srtOptions{Passphrase: pass},
			req:      fakeConnRequest{encrypted: true, wantPass: pass},
			accepted: true, wantPass: pass,
		},
		{
			name:       "encrypted listener rejects a wrong passphrase",
			opts:       srtOptions{Passphrase: pass},
			req:        fakeConnRequest{encrypted: true, wantPass: "another passphrase"},
			rejectCode: srt.REJ_BADSECRET,
			wantPass:   pass,
		},
		{
			name:       "caller limit rejects the next caller",
			opts:       srtOptions{MaxClients: 2},
			clients:    2,
			req:        fakeConnRequest{},
			rejectCode: srt.REJ_PEER,
		},
		{
			name:     "caller limit allows a caller below the limit",
			opts:     srtOptions{MaxClients: 2},
			clients:  1,
			req:      fakeConnRequest{},
			accepted: true,
		},
		{
			name:     "zero caller limit means unlimited",
			opts:     srtOptions{MaxClients: 0},
			clients:  1000,
			req:      fakeConnRequest{},
			accepted: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.req
			err := admitSRTCaller(&req, tc.opts, tc.clients)
			if tc.accepted {
				if err != nil || req.rejected {
					t.Fatalf("admit = %v (rejected %v), want accepted", err, req.rejected)
				}
			} else {
				if err == nil || !req.rejected || req.rejectCode != tc.rejectCode {
					t.Fatalf("admit = %v, rejected=%v code=%v; want rejection %v", err, req.rejected, req.rejectCode, tc.rejectCode)
				}
			}
			if req.gotPass != tc.wantPass {
				t.Fatalf("SetPassphrase called with %q, want %q", req.gotPass, tc.wantPass)
			}
		})
	}
}

func TestSRTConfigureValidatesOptions(t *testing.T) {
	o := newSRTOutput(nil, func() string { return "" })
	t.Cleanup(o.Close)
	bad := []srtOptions{
		{Passphrase: "short"},                 // under 10 bytes
		{Passphrase: strings.Repeat("x", 81)}, // over 80 bytes
		{Passphrase: "has\x00nul-passphrase"}, // NUL byte
		{MaxClients: -1},                      // negative
		{BindAddress: "not-an-ip"},            // invalid address
		{BindAddress: "fe80::1%eth0"},         // zone-scoped address
	}
	for _, opts := range bad {
		if err := o.Configure(opts); err == nil {
			t.Fatalf("Configure(%+v) accepted invalid options", opts)
		}
	}
	if got := o.Options(); got != (srtOptions{}) {
		t.Fatalf("invalid Configure changed options to %+v", got)
	}

	good := srtOptions{Passphrase: "correct horse battery staple", MaxClients: 5, BindAddress: "2001:0db8::0001"}
	if err := o.Configure(good); err != nil {
		t.Fatalf("Configure valid: %v", err)
	}
	want := srtOptions{Passphrase: "correct horse battery staple", MaxClients: 5, BindAddress: "2001:db8::1"}
	if got := o.Options(); got != want {
		t.Fatalf("Options = %+v, want %+v", got, want)
	}
}

// A passphrase-protected listener streams to a caller that presents the right
// passphrase; callers with a wrong passphrase or none are rejected during the
// SRT handshake (REJ_BADSECRET / REJ_UNSECURE).
func TestSRTEncryptedListenerStreamsToCaller(t *testing.T) {
	flv := cannedLiveFLV()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/x-flv")
		_, _ = w.Write(flv)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(800 * time.Millisecond):
		}
	}))
	defer srv.Close()

	o := newSRTOutput(nil, func() string { return srv.URL })
	defer o.Close()
	const pass = "srt-test-passphrase"
	if err := o.Configure(srtOptions{Passphrase: pass, BindAddress: "127.0.0.1"}); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	port, err := o.Start(0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)

	// A wrong passphrase and an unencrypted caller must both fail to connect.
	for name, dialPass := range map[string]string{"wrong": "definitely-not-the-passphrase", "none": ""} {
		t.Run(name, func(t *testing.T) {
			cfg := srt.DefaultConfig()
			cfg.Passphrase = dialPass
			cfg.ConnectionTimeout = 1500 * time.Millisecond
			conn, err := srt.Dial("srt", addr, cfg)
			if err == nil {
				conn.Close()
				t.Fatalf("caller with %s passphrase connected to an encrypted listener", name)
			}
		})
	}

	cfg := srt.DefaultConfig()
	cfg.Passphrase = pass
	conn, err := srt.Dial("srt", addr, cfg)
	if err != nil {
		t.Fatalf("srt.Dial with the right passphrase: %v", err)
	}
	defer conn.Close()
	got := make([]byte, 0, 8192)
	buf := make([]byte, 2048)
	deadline := time.Now().Add(10 * time.Second)
	for len(got) < srtChunkSize && time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, err := conn.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil && len(got) < srtChunkSize {
			t.Fatalf("encrypted SRT read: %v after %d bytes", err, len(got))
		}
	}
	if len(got)%188 != 0 || got[0] != 0x47 {
		t.Fatalf("encrypted SRT payload is not transport stream packets: %d bytes, first %#x", len(got), got[0])
	}
	tsPackets(t, got[:len(got)/188*188])
	if port, clients, _ := o.Status(); port == 0 || clients != 1 {
		t.Fatalf("Status = port %d clients %d, want the listener and one caller", port, clients)
	}
}

// Configuring the passphrase of a running listener applies to new callers
// without interrupting the listener; changing the bind address rebinds the
// same port.
func TestSRTConfigureLiveRebind(t *testing.T) {
	o := newSRTOutput(nil, func() string { return "" })
	t.Cleanup(o.Close)
	if err := o.Configure(srtOptions{BindAddress: "127.0.0.1"}); err != nil {
		t.Fatalf("Configure: %v", err)
	}
	port, err := o.Start(0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := o.Configure(srtOptions{BindAddress: "127.0.0.1", MaxClients: 2, Passphrase: "live-updated-passphrase"}); err != nil {
		t.Fatalf("Configure live options: %v", err)
	}
	if p, _, _ := o.Status(); p != port {
		t.Fatalf("port after live option change = %d, want %d", p, port)
	}
	if got := o.Options(); got.Passphrase != "live-updated-passphrase" || got.MaxClients != 2 {
		t.Fatalf("live options = %+v", got)
	}
	if err := o.Configure(srtOptions{MaxClients: 2}); err != nil {
		t.Fatalf("Configure rebind: %v", err)
	}
	if p, _, _ := o.Status(); p != port {
		t.Fatalf("port after rebind = %d, want %d", p, port)
	}
	if got := o.Options(); got.BindAddress != "" {
		t.Fatalf("bind address after rebind = %q, want any interface", got.BindAddress)
	}
}

func TestSRTConfigureRollsBackOnBindFailure(t *testing.T) {
	o := newSRTOutput(nil, func() string { return "" })
	t.Cleanup(o.Close)
	calls := 0
	o.listen = func(network, address string, cfg srt.Config) (srt.Listener, error) {
		calls++
		if strings.HasPrefix(address, "203.0.113.1:") {
			return nil, errors.New("cannot assign requested address")
		}
		return srt.Listen(network, address, cfg)
	}
	initial := srtOptions{BindAddress: "127.0.0.1", Passphrase: "keep-this-passphrase", MaxClients: 3}
	if err := o.Configure(initial); err != nil {
		t.Fatalf("initial Configure: %v", err)
	}
	port, err := o.Start(0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	bad := srtOptions{BindAddress: "203.0.113.1", Passphrase: "new-failed-passphrase", MaxClients: 7}
	if err := o.Configure(bad); err == nil {
		t.Fatal("Configure with unbindable address succeeded")
	}
	if got := o.Options(); got != initial {
		t.Fatalf("failed Configure mutated options to %+v, want %+v", got, initial)
	}
	if p, _, _ := o.Status(); p != port {
		t.Fatalf("failed rebind did not restore listener on port %d (got %d)", port, p)
	}
}

// TestSRTIdleCallerDisconnectIsNoticed covers a live stream with nothing to
// send: the relay writes nothing then, so only reading the connection shows
// that the caller left and frees its place under the caller limit.
func TestSRTIdleCallerDisconnectIsNoticed(t *testing.T) {
	header := cannedLiveFLV()[:13]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(header)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()

	o := newSRTOutput(nil, func() string { return srv.URL })
	port, err := o.Start(0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer o.Close()
	waitClients := func(want int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			_, clients, _ := o.Status()
			if clients == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("clients = %d, want %d", clients, want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	conn, err := srt.Dial("srt", fmt.Sprintf("127.0.0.1:%d", port), srt.DefaultConfig())
	if err != nil {
		t.Fatalf("srt.Dial: %v", err)
	}
	waitClients(1)
	conn.Close()
	waitClients(0)
}
