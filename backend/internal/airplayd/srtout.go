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
	"strings"
	"sync"
	"time"
	"unicode/utf8"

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
	// srtWriteTimeout bounds writing one chunk to a stalled SRT caller.
	srtWriteTimeout = 10 * time.Second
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
//
// A configured passphrase turns the listener into an encrypted (AES) SRT
// endpoint: callers must present the same passphrase, an unencrypted caller is
// rejected with REJ_UNSECURE and a wrong passphrase with REJ_BADSECRET. The
// listener can also be pinned to one bind address and capped at a number of
// simultaneous callers.
type srtOutput struct {
	log     *log.Logger
	liveURL func() string

	// Test seams; nil uses gosrt and the real HTTP client.
	listen func(network, address string, config srt.Config) (srt.Listener, error)
	client *http.Client

	mu     sync.Mutex
	opts   srtOptions
	ln     srt.Listener
	port   int
	errMsg string
	conns  map[srt.Conn]context.CancelFunc
	closed bool
}

// srtOptions are the listener settings besides the UDP port.
type srtOptions struct {
	// Passphrase enables AES encryption when non-empty. gosrt accepts 10-80
	// bytes; empty keeps the stream unencrypted.
	Passphrase string
	// MaxClients caps simultaneous callers; 0 means unlimited.
	MaxClients int
	// BindAddress is the local IP to listen on; empty listens on every
	// interface.
	BindAddress string
}

// normalizeSRTOptions validates opts and canonicalizes the bind address.
func normalizeSRTOptions(opts srtOptions) (srtOptions, error) {
	if opts.Passphrase != "" {
		if len(opts.Passphrase) < srt.MIN_PASSPHRASE_SIZE || len(opts.Passphrase) > srt.MAX_PASSPHRASE_SIZE {
			return opts, fmt.Errorf("srt: passphrase must be %d-%d bytes", srt.MIN_PASSPHRASE_SIZE, srt.MAX_PASSPHRASE_SIZE)
		}
		if !utf8.ValidString(opts.Passphrase) || strings.ContainsRune(opts.Passphrase, 0) {
			return opts, errors.New("srt: passphrase contains invalid characters")
		}
	}
	if opts.MaxClients < 0 {
		return opts, errors.New("srt: max clients must not be negative")
	}
	if opts.BindAddress != "" {
		ip := net.ParseIP(opts.BindAddress)
		if ip == nil || strings.ContainsAny(opts.BindAddress, "% \t\r\n\x00") {
			return opts, fmt.Errorf("srt: invalid bind address %q", opts.BindAddress)
		}
		opts.BindAddress = ip.String()
	}
	return opts, nil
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

// Configure stores the listener's passphrase, caller limit and bind address.
// The passphrase and limit apply to the next callers at once; changing the
// bind address restarts a running listener on the same port (which drops
// connected callers). It returns an error for invalid options without
// changing the running output.
func (o *srtOutput) Configure(opts srtOptions) error {
	opts, err := normalizeSRTOptions(opts)
	if err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return errors.New("srt: output is closed")
	}
	if o.ln != nil && o.opts.BindAddress != opts.BindAddress {
		prevOpts := o.opts
		port := o.port
		ln, conns := o.detachLocked()
		o.opts = opts
		closeSRTListener(ln, conns)
		if _, err := o.startLocked(port); err != nil {
			o.opts = prevOpts
			if _, rbErr := o.startLocked(port); rbErr != nil {
				o.log.Printf("srt: rollback listener on %s:%d failed: %v", prevOpts.BindAddress, port, rbErr)
			}
			return err
		}
		return nil
	}
	o.opts = opts
	return nil
}

// Options reports the listener's current options.
func (o *srtOutput) Options() srtOptions {
	if o == nil {
		return srtOptions{}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.opts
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
	return o.startLocked(port)
}

// startLocked opens the listener on port with the current options. The caller
// holds o.mu.
func (o *srtOutput) startLocked(port int) (int, error) {
	o.errMsg = ""
	opts := o.opts
	candidates := []int{port}
	if port == defaultSRTPort {
		candidates = append(candidates, 0)
	}
	cfg := srt.DefaultConfig()
	cfg.Latency = srtLatency
	cfg.Passphrase = opts.Passphrase
	var lastErr error
	for _, p := range candidates {
		addr := net.JoinHostPort(opts.BindAddress, strconv.Itoa(p))
		if p != 0 {
			// gosrt sets SO_REUSEADDR, which on Windows lets a second listener
			// bind a UDP port already in use. Probe the port first with a plain
			// socket so a taken port is detected and the fallback runs.
			if err := probeUDPPort(addr); err != nil {
				lastErr = err
				continue
			}
		}
		ln, err := o.listen("srt", addr, cfg)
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
	if lastErr == nil {
		lastErr = errors.New("srt: no listen address")
	}
	o.errMsg = lastErr.Error()
	return 0, lastErr
}

// Stop closes the listener and every caller's connection.
func (o *srtOutput) Stop() {
	o.mu.Lock()
	ln, conns := o.detachLocked()
	o.mu.Unlock()
	closeSRTListener(ln, conns)
}

// detachLocked takes the listener and caller table off the output so a later
// start can reuse the port. The caller holds o.mu.
func (o *srtOutput) detachLocked() (srt.Listener, map[srt.Conn]context.CancelFunc) {
	ln := o.ln
	o.ln = nil
	o.port = 0
	conns := o.conns
	o.conns = nil
	return ln, conns
}

func closeSRTListener(ln srt.Listener, conns map[srt.Conn]context.CancelFunc) {
	if ln != nil {
		ln.Close()
	}
	for conn, cancel := range conns {
		cancel()
		if conn != nil {
			_ = conn.Close()
		}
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
// socket (no SO_REUSEADDR) and releasing it again. address is a host:port
// listen address (":port" or "ip:port").
func probeUDPPort(address string) error {
	pc, err := net.ListenPacket("udp", address)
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
		o.mu.Lock()
		current := o.ln == ln && !o.closed
		opts := o.opts
		clients := len(o.conns)
		o.mu.Unlock()
		if !current {
			req.Reject(srt.REJ_PEER)
			return
		}
		if err := admitSRTCaller(req, opts, clients); err != nil {
			o.log.Printf("srt: rejected caller from %s: %v", req.RemoteAddr(), err)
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

// admitSRTCaller applies the listener's passphrase and caller-limit policy to
// one incoming request before it is accepted. Rejections follow the SRT
// convention:
//   - a listener without a passphrase rejects an encrypted caller with
//     REJ_UNSECURE (password unexpected);
//   - a passphrase-protected listener rejects an unencrypted caller with
//     REJ_UNSECURE (password required);
//   - a wrong passphrase is rejected with REJ_BADSECRET;
//   - a caller over MaxClients is rejected with REJ_PEER.
//
// It returns nil when the request may be accepted.
func admitSRTCaller(req srt.ConnRequest, opts srtOptions, clients int) error {
	if opts.Passphrase == "" {
		if req.IsEncrypted() {
			req.Reject(srt.REJ_UNSECURE)
			return errors.New("encryption requested but no passphrase is configured")
		}
	} else {
		if !req.IsEncrypted() {
			req.Reject(srt.REJ_UNSECURE)
			return errors.New("unencrypted caller but a passphrase is configured")
		}
		if err := req.SetPassphrase(opts.Passphrase); err != nil {
			req.Reject(srt.REJ_BADSECRET)
			return fmt.Errorf("wrong passphrase: %w", err)
		}
	}
	if opts.MaxClients > 0 && clients >= opts.MaxClients {
		req.Reject(srt.REJ_PEER)
		return fmt.Errorf("caller limit of %d reached", opts.MaxClients)
	}
	return nil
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
	// Callers only receive, but a read is what reports that one has gone: an
	// idle live stream writes nothing, and the caller would keep its place
	// under the caller limit. Closing conn above ends this goroutine.
	go func() {
		defer cancel()
		buf := make([]byte, 2048)
		for {
			if _, err := conn.Read(buf); err != nil {
				return
			}
		}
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
		deadliner, hasDeadline := w.(interface{ SetWriteDeadline(time.Time) error })
		for off := 0; off < len(ts); off += srtChunkSize {
			end := min(off+srtChunkSize, len(ts))
			if hasDeadline {
				_ = deadliner.SetWriteDeadline(time.Now().Add(srtWriteTimeout))
			}
			if _, err := w.Write(ts[off:end]); err != nil {
				return fmt.Errorf("srt: write: %w", err)
			}
		}
	}
}
