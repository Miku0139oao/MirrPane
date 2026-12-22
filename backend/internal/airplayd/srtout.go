package airplayd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	neturl "net/url"
	"strconv"
	"sync"
	"time"

	srt "github.com/datarhei/gosrt"

	"github.com/Miku0139oao/MirrPane/backend/internal/mpegts"
	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

const (
	// defaultSRTPort is the preferred UDP port of the SRT output, next to the
	// loopback FLV port. When it is taken another free port is used and the
	// UI shows the one that was bound.
	defaultSRTPort = 47822
	// srtChunkSize is seven 188-byte transport stream packets per SRT data
	// packet: a common live-streaming payload size that fits one UDP
	// datagram at the default 1500-byte MTU.
	srtChunkSize = 7 * 188
	// srtLatency is the TSBPD latency asked of the SRT connection.
	srtLatency = 120 * time.Millisecond
	// srtLiveTimeout bounds connecting to the loopback FLV source.
	srtLiveTimeout = 5 * time.Second
)

// srtOutput publishes the live stream as an MPEG-TS over SRT listener on the
// LAN, so OBS, VLC, ffplay or a hardware decoder can pull it with srt://.
//
// It does not tap the decoder pipeline a second time: every accepted SRT
// caller opens its own connection to the loopback FLV live output (the same
// stream OBS uses), remuxes its tags to MPEG-TS — AVCC to Annex-B with
// parameter sets on keyframes, raw AAC to ADTS — and sends the packets over
// SRT. Keyframe requests, audio silence fill and re-encoding are therefore
// exactly the live output's.
type srtOutput struct {
	log     *log.Logger
	liveURL func() string

	// Test seams; nil uses gosrt and the real HTTP client.
	listen func(network, address string, config srt.Config) (srt.Listener, error)
	client *http.Client

	mu     sync.Mutex
	ln     srt.Listener
	port   int
	errMsg string
	conns  map[srt.Conn]context.CancelFunc
	closed bool
}

func newSRTOutput(logger *log.Logger, liveURL func() string) *srtOutput {
	if logger == nil {
		logger = log.Default()
	}
	return &srtOutput{
		log:     logger,
		liveURL: liveURL,
		listen:  srt.Listen,
		client: &http.Client{Transport: &http.Transport{
			Proxy:                 nil,
			ResponseHeaderTimeout: srtLiveTimeout,
			MaxIdleConnsPerHost:   16,
		}},
	}
}

// Start opens the SRT listener on port (0 picks a free port). A taken
// defaultSRTPort falls back to any free port so the feature still starts;
// an explicitly configured port that is taken is an error. It returns the
// bound port and is a no-op returning the current port when already running.
func (o *srtOutput) Start(port int) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return 0, errors.New("srt: output is closed")
	}
	if o.ln != nil {
		return o.port, nil
	}
	o.errMsg = ""
	candidates := []int{port}
	if port == defaultSRTPort {
		candidates = append(candidates, 0)
	}
	cfg := srt.DefaultConfig()
	cfg.Latency = srtLatency
	var lastErr error
	for _, p := range candidates {
		if p != 0 {
			// gosrt sets SO_REUSEADDR, which on Windows lets a second listener
			// bind a UDP port already in use. Probe the port first with a plain
			// socket so a taken port is detected and the fallback runs.
			if err := probeUDPPort(p); err != nil {
				lastErr = err
				continue
			}
		}
		ln, err := o.listen("srt", ":"+strconv.Itoa(p), cfg)
		if err != nil {
			lastErr = err
			continue
		}
		bound, err := listenerPort(ln)
		if err != nil {
			ln.Close()
			lastErr = err
			continue
		}
		o.ln = ln
		o.port = bound
		o.conns = make(map[srt.Conn]context.CancelFunc)
		go o.acceptLoop(ln)
		return bound, nil
	}
	o.errMsg = lastErr.Error()
	return 0, lastErr
}

// Stop closes the listener and every caller's connection.
func (o *srtOutput) Stop() {
	o.mu.Lock()
	ln := o.ln
	o.ln = nil
	o.port = 0
	conns := o.conns
	o.conns = nil
	o.mu.Unlock()
	if ln != nil {
		ln.Close()
	}
	for _, cancel := range conns {
		cancel()
	}
}

// Close stops the output for good; Start fails afterwards.
func (o *srtOutput) Close() {
	o.mu.Lock()
	o.closed = true
	o.mu.Unlock()
	o.Stop()
}

// Status reports the bound port (0 when stopped), the connected callers and
// the last start error.
func (o *srtOutput) Status() (port, clients int, errMsg string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.port, len(o.conns), o.errMsg
}

// probeUDPPort reports whether a UDP port is free by binding it with a plain
// socket (no SO_REUSEADDR) and releasing it again.
func probeUDPPort(port int) error {
	pc, err := net.ListenPacket("udp", ":"+strconv.Itoa(port))
	if err != nil {
		return err
	}
	return pc.Close()
}

func listenerPort(ln srt.Listener) (int, error) {
	addr := ln.Addr()
	if addr == nil {
		return 0, errors.New("srt: listener has no address")
	}
	if u, ok := addr.(*net.UDPAddr); ok {
		return u.Port, nil
	}
	_, portText, err := net.SplitHostPort(addr.String())
	if err != nil {
		return 0, fmt.Errorf("srt: listener address %q: %w", addr, err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port <= 0 || port > 65535 {
		return 0, fmt.Errorf("srt: listener address %q", addr)
	}
	return port, nil
}

func (o *srtOutput) acceptLoop(ln srt.Listener) {
	for {
		req, err := ln.Accept2()
		if err != nil {
			if errors.Is(err, srt.ErrListenerClosed) {
				return
			}
			o.mu.Lock()
			current := o.ln == ln
			o.mu.Unlock()
			if !current {
				return
			}
			o.log.Printf("srt: accept: %v", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if req.IsEncrypted() {
			// No passphrase is configured: a caller asking for encryption is
			// told the secret is unexpected instead of silently failing.
			req.Reject(srt.REJ_UNSECURE)
			continue
		}
		conn, err := req.Accept()
		if err != nil {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		o.mu.Lock()
		if o.closed || o.ln != ln || o.conns == nil {
			o.mu.Unlock()
			cancel()
			conn.Close()
			return
		}
		o.conns[conn] = cancel
		n := len(o.conns)
		o.mu.Unlock()
		o.log.Printf("srt: caller connected from %s (%d total)", req.RemoteAddr(), n)
		go o.serve(ctx, cancel, conn)
	}
}

// serve streams the live output to one SRT caller until either end closes.
func (o *srtOutput) serve(ctx context.Context, cancel context.CancelFunc, conn srt.Conn) {
	defer func() {
		conn.Close()
		cancel()
		o.mu.Lock()
		if o.conns != nil {
			delete(o.conns, conn)
		}
		n := len(o.conns)
		o.mu.Unlock()
		o.log.Printf("srt: caller disconnected (%d left)", n)
	}()
	url := o.liveURL()
	if url == "" {
		o.log.Printf("srt: live output is not available")
		return
	}
	// Tag the request as the SRT relay's own connection to the live stream: it
	// keeps the tap and encoders running like any subscriber, but the live
	// output must not report it as an OBS client.
	if u, err := neturl.Parse(url); err == nil {
		q := u.Query()
		q.Set("consumer", "srt")
		u.RawQuery = q.Encode()
		url = u.String()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		o.log.Printf("srt: %v", err)
		return
	}
	resp, err := o.client.Do(req)
	if err != nil {
		if ctx.Err() == nil {
			o.log.Printf("srt: open live output: %v", err)
		}
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		o.log.Printf("srt: live output answered %s", resp.Status)
		return
	}
	if err := o.relay(conn, resp.Body); err != nil && ctx.Err() == nil && !errors.Is(err, io.EOF) {
		o.log.Printf("srt: stream ended: %v", err)
	}
}

// relay remuxes an FLV live stream into MPEG-TS and writes it to w.
func (o *srtOutput) relay(w io.Writer, body io.Reader) error {
	r, err := record.NewFLVReader(body)
	if err != nil {
		return err
	}
	mux := mpegts.New()
	var avcC, asc []byte
	var tag record.FLVTag
	for {
		// NextInto reuses the reader's tag buffer; the tag is consumed before
		// the next call (the muxer copies what it needs into its own output).
		if err := r.NextInto(&tag); err != nil {
			return err
		}
		var ts []byte
		switch tag.Type {
		case record.FLVTagVideo:
			// [frameType<<4 | codecID][AVCPacketType][composition time: 3]
			if len(tag.Data) < 5 || tag.Data[0]&0x0F != 7 {
				continue
			}
			switch tag.Data[1] {
			case 0: // AVC sequence header: AVCDecoderConfigurationRecord
				avcC = append(avcC[:0], tag.Data[5:]...)
			case 1: // NALU
				if len(avcC) == 0 {
					continue
				}
				ts = mux.WriteAVCC(int64(tag.Timestamp), tag.Data[5:], avcC, tag.Data[0]>>4 == 1)
			}
		case record.FLVTagAudio:
			// [soundFormat<<4 | ...][AACPacketType][payload]
			if len(tag.Data) < 2 || tag.Data[0]>>4 != 10 {
				continue
			}
			switch tag.Data[1] {
			case 0: // AAC sequence header: AudioSpecificConfig
				asc = append(asc[:0], tag.Data[2:]...)
			case 1: // raw AAC access unit
				if len(asc) == 0 {
					continue
				}
				ts = mux.WriteAAC(int64(tag.Timestamp), tag.Data[2:], asc)
			}
		}
		for off := 0; off < len(ts); off += srtChunkSize {
			end := min(off+srtChunkSize, len(ts))
			if _, err := w.Write(ts[off:end]); err != nil {
				return fmt.Errorf("srt: write: %w", err)
			}
		}
	}
}
