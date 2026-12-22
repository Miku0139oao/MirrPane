// Package audio receives the AirPlay mirrored-audio UDP streams, decrypts them
// and decodes AAC-ELD.
//
// The wire format follows UxPlay (GPLv3), lib/raop_rtp.c and lib/raop_buffer.c.
// Two sockets are involved:
//
//	data    RTP audio packets, 12-byte header + AES-128-CBC encrypted payload
//	control sync packets (type 0x54) and retransmissions (type 0x56)
//
// A sender repeats every AAC-ELD packet three times, so duplicate sequence
// numbers are normal and must be dropped, not decoded.
package audio

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
)

// HeaderLen is the RTP header every audio packet starts with.
const HeaderLen = 12

// Payload types seen on the control channel.
const (
	typeSync      = 0x54
	typeResend    = 0x56
	typeResendReq = 0x55
)

// Key is one candidate AES key. When a sender paired, the setup key is
// hashed with the ECDH secret. The decoder confirms the candidate by producing PCM.
type Key struct {
	Name string
	Key  []byte
}

// Handlers receive what the audio path produces.
type Handlers struct {
	// Output writes PCM to the playback queue in session order. It is serialized
	// with reset and must not call back into the receiver.
	Output func(*decode.AudioFrame)
	// OnFrame is called for each decoded access unit, in stream order.
	OnFrame func(*decode.AudioFrame)
	// OnSync is called when the sender reports its RTP/NTP mapping.
	OnSync func(rtpTimestamp uint32, ntp uint64, nextRTP uint32)
	// OnStats collects packet counts for the UI.
	OnStats func(received, dropped, decoded uint64)
}

type audioDecoder interface {
	Decode([]byte) (*decode.AudioFrame, error)
	Configure([]byte) error
	Flush()
	Close()
}

// diagCounters are the socket-level audio counters. They are read without the
// receiver lock (atomics), so /api/state never waits behind decoding.
type diagCounters struct {
	dataRx          atomic.Uint64
	controlRx       atomic.Uint64
	peerDrops       atomic.Uint64 // source is not the authenticated peer and did not prove the session key
	shortDrops      atomic.Uint64 // runt or non-RTP packet
	sourceDrops     atomic.Uint64 // data from a port other than the chosen source
	controlRTPDrops atomic.Uint64 // RTP audio sent to the control socket
}

// Diagnostics is one snapshot of the socket counters.
type Diagnostics struct {
	DataRx          uint64
	ControlRx       uint64
	PeerDrops       uint64
	ShortDrops      uint64
	SourceDrops     uint64
	ControlRTPDrops uint64
}

// Diagnostics reports the audio UDP socket counters.
func (r *Receiver) Diagnostics() Diagnostics {
	return Diagnostics{
		DataRx:          r.diag.dataRx.Load(),
		ControlRx:       r.diag.controlRx.Load(),
		PeerDrops:       r.diag.peerDrops.Load(),
		ShortDrops:      r.diag.shortDrops.Load(),
		SourceDrops:     r.diag.sourceDrops.Load(),
		ControlRTPDrops: r.diag.controlRTPDrops.Load(),
	}
}

// packetType reports an RTP/control payload type for logging, 0 for runts.
func packetType(pkt []byte) byte {
	if len(pkt) < 2 {
		return 0
	}
	return pkt[1] & 0x7f
}

// Receiver owns the two UDP sockets the sender streams to.
type Receiver struct {
	log      *log.Logger
	handlers Handlers

	data        *net.UDPConn
	control     *net.UDPConn
	dataPort    int
	controlPort int

	// Peer binding, pending repairs and key probing are protected by decMu.
	peer          netip.Addr
	peerLogged    bool
	remoteControl netip.AddrPort
	controlSource netip.AddrPort
	dataSource    netip.AddrPort
	// candidates is the per-source confirmation table: an address other than
	// the RTSP peer may own the stream only after one of its runs proves the
	// session key. Runs are independent and bounded; held frames are released
	// on adoption.
	candidates     map[netip.AddrPort]*candidateRun
	repair         repairQueue
	chosenFailures int
	trialKey       int
	haveTrial      bool
	// nextProbeFlush is when a tentative decode under a non-chosen key may
	// switch the shared decoder's context again. Each switch flushes codec
	// history the genuine stream needs, so a stranger that keeps making
	// packets look plausible must not schedule the flush; one key switch per
	// probeFlushCooldown is ample for real recovery.
	nextProbeFlush time.Time
	lastDecodeLog  time.Time
	// probes bounds decode work per source address. A source that keeps
	// failing the key is throttled alone; junk from one address can never
	// starve the decode path of the peer or of the legitimate candidate.
	probes map[netip.AddrPort]*probeGate

	mu      sync.Mutex
	keys    []Key
	iv      []byte
	chosen  int // index of the key that decoded a frame, -1 until confirmed
	packets uint64
	decoded uint64
	dropped uint64
	// Only decoded frames refresh liveness; arbitrary UDP packets do not.
	configuredAt time.Time
	lastFrame    time.Time

	seq         seqTrack
	syncClock   rtpSync
	lateDropped uint64 // cumulative subset of dropped, logged at a sampled rate
	lastLateLog time.Time
	now         func() time.Time // nil uses the monotonic local clock; test seam

	// debug enables MIRRPANE_AUDIO_DEBUG datagram and drop logging.
	debug bool
	// diag counts every datagram each socket carried and why the data path
	// rejected it, so "nothing arrived" can be told apart from "arrived and
	// was dropped" from /api/state alone.
	diag diagCounters

	// decMu serializes packet processing and all decoder calls/replacement.
	// Lock order is decMu before mu; never hold mu while calling the decoder.
	// Frame callbacks run after both locks are released.
	decMu  sync.Mutex
	dec    audioDecoder
	cbc    cbcDecrypter // reusable packet decryptor, touched only under decMu
	closed bool
}

// New binds the data and control sockets and starts reading.
func New(logger *log.Logger, handlers Handlers) (*Receiver, error) {
	if logger == nil {
		logger = log.Default()
	}
	// Dual-stack: an iPhone frequently reaches the receiver over IPv6 and sends
	// RTP to this port family, so an IPv4-only socket would never see audio.
	data, err := net.ListenUDP("udp", &net.UDPAddr{Port: 0})
	if err != nil {
		return nil, fmt.Errorf("audio: data socket: %w", err)
	}
	control, err := net.ListenUDP("udp", &net.UDPAddr{Port: 0})
	if err != nil {
		_ = data.Close()
		return nil, fmt.Errorf("audio: control socket: %w", err)
	}

	r := &Receiver{
		log:         logger,
		handlers:    handlers,
		data:        data,
		control:     control,
		dataPort:    data.LocalAddr().(*net.UDPAddr).Port,
		controlPort: control.LocalAddr().(*net.UDPAddr).Port,
		chosen:      -1,
		debug:       os.Getenv("MIRRPANE_AUDIO_DEBUG") == "1",
	}

	dec, err := decode.NewAudioDecoder(nil)
	if err != nil {
		// A missing decoder must not take the receiver down: video mirroring
		// still works, and the log names the reason.
		logger.Printf("audio: decoder unavailable: %v", err)
	} else {
		r.dec = dec
	}

	go r.readData()
	go r.readControl()
	return r, nil
}

// Ports reports the socket the sender must stream to and the control port it
// must advertise, in the order /setup wants them.
func (r *Receiver) Ports() (data, control int) { return r.dataPort, r.controlPort }

// Configure sets decoder key material without admitting any network peer.
// ConfigurePeer is used for authenticated network streams.
func (r *Receiver) Configure(keys []Key, iv []byte, config ...[]byte) {
	r.ConfigurePeer(netip.Addr{}, 0, keys, iv, config...)
}

// ConfigurePeer binds the incoming UDP stream to the peer authenticated by
// SETUP. The sender's negotiated control port is also the resend destination.
func (r *Receiver) ConfigurePeer(peer netip.Addr, controlPort int, keys []Key, iv []byte, config ...[]byte) {
	r.decMu.Lock()
	if r.closed {
		r.decMu.Unlock()
		return
	}
	r.clearIngress()
	r.peer = peer.Unmap()
	r.peerLogged = false
	if r.peer.IsValid() && controlPort > 0 && controlPort <= 65535 {
		r.remoteControl = netip.AddrPortFrom(r.peer, uint16(controlPort))
	}
	r.mu.Lock()
	r.keys = append([]Key(nil), keys...)
	r.iv = append([]byte(nil), iv...)
	r.chosen = -1
	r.seq = seqTrack{}
	r.syncClock = rtpSync{}
	r.configuredAt, r.lastFrame = time.Now(), time.Time{}
	r.mu.Unlock()
	var asc []byte
	if len(config) > 0 {
		asc = config[0]
	}
	var err error
	if r.dec != nil {
		err = r.dec.Configure(asc)
	} else {
		var d *decode.AudioDecoder
		d, err = decode.NewAudioDecoder(asc)
		if err == nil {
			r.dec = d
		}
	}
	r.decMu.Unlock()
	if err != nil {
		r.log.Printf("audio: configure decoder: %v", err)
	}
	names := make([]string, len(keys))
	for i, k := range keys {
		names[i] = k.Name
	}
	r.log.Printf("audio: %d key candidate(s): %v", len(keys), names)
}

// ResetStream clears sequence-number tracking for a new audio stream (for
// example after TEARDOWN + SETUP without new keys) so a fresh RTP sequence
// base is not mistaken for old duplicate packets.
func (r *Receiver) ResetStream() {
	r.resetStream(false)
}

// ResetKey releases the sender's audio keys as well as its decoder buffers.
func (r *Receiver) ResetKey() {
	r.resetStream(true)
}

func (r *Receiver) resetStream(clearKeys bool) {
	r.decMu.Lock()
	defer r.decMu.Unlock()
	if r.closed {
		return
	}
	r.clearIngress()
	r.mu.Lock()
	r.seq = seqTrack{}
	r.syncClock = rtpSync{}
	r.configuredAt, r.lastFrame = time.Time{}, time.Time{}
	if clearKeys {
		r.keys, r.iv = nil, nil
		r.chosen = -1
	}
	r.mu.Unlock()
	if r.dec != nil {
		r.dec.Flush()
	}
}

// Busy protects a live audio-only sender too. A setup gets a short start-up
// window, after which only successfully decoded audio keeps the reservation.
func (r *Receiver) Busy() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	last := r.lastFrame
	if last.IsZero() {
		last = r.configuredAt
	}
	return len(r.keys) > 0 && len(r.iv) == aes.BlockSize && time.Since(last) < 4*time.Second
}

// Stats reports packet and frame counts. Dropped includes duplicates,
// out-of-order packets and packets past their RTP playout deadline.
func (r *Receiver) Stats() (received, dropped, decoded uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.packets, r.dropped, r.decoded
}

// LateDropped reports how many of the dropped packets arrived after their RTP
// playout deadline, which is what a sender's catch-up burst looks like.
func (r *Receiver) LateDropped() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lateDropped
}

// Close releases the sockets and the decoder.
func (r *Receiver) Close() {
	_ = r.data.Close()
	_ = r.control.Close()
	r.decMu.Lock()
	r.clearIngress()
	r.closed = true
	if r.dec != nil {
		r.dec.Close()
		r.dec = nil
	}
	r.decMu.Unlock()
}

func (r *Receiver) readData() {
	buf := make([]byte, 2048)
	for {
		n, from, err := r.data.ReadFromUDPAddrPort(buf)
		if err != nil {
			return
		}
		if c := r.diag.dataRx.Add(1); r.debug && (c <= 5 || c%100 == 0) {
			r.log.Printf("audio: debug data rx #%d from=%v len=%d type=%#x", c, from, n, packetType(buf[:n]))
		}
		r.receiveDatagram(from, buf[:n], false)
	}
}

func (r *Receiver) readControl() {
	buf := make([]byte, 2048)
	for {
		n, from, err := r.control.ReadFromUDPAddrPort(buf)
		if err != nil {
			return
		}
		if c := r.diag.controlRx.Add(1); r.debug && (c <= 5 || c%100 == 0) {
			r.log.Printf("audio: debug control rx #%d from=%v len=%d type=%#x", c, from, n, packetType(buf[:n]))
		}
		r.receiveDatagram(from, buf[:n], true)
	}
}

// handleSync records the sender's RTP-to-NTP mapping, which is what A/V sync
// is built on. Layout from raop_rtp.c:508-515.
func (r *Receiver) handleSync(pkt []byte) {
	if len(pkt) < 20 {
		return
	}
	rtp, ntp, next := r.recordSync(pkt)
	if r.handlers.OnSync != nil {
		r.handlers.OnSync(rtp, ntp, next)
	}
}

func (r *Receiver) recordSync(pkt []byte) (uint32, uint64, uint32) {
	rtp := binary.BigEndian.Uint32(pkt[4:8])
	ntp := binary.BigEndian.Uint64(pkt[8:16])
	next := binary.BigEndian.Uint32(pkt[16:20])
	receivedAt := r.clockNow()
	r.mu.Lock()
	r.syncClock = rtpSync{rtp: rtp, ntp: ntp, localTime: receivedAt, valid: true}
	r.mu.Unlock()
	return rtp, ntp, next
}

// handlePacket decrypts and decodes one RTP audio packet. It is a test seam;
// production datagrams travel receiveDatagram.
func (r *Receiver) handlePacket(pkt []byte) {
	r.decMu.Lock()
	frame, _ := r.consumePacket(pkt, true, netip.AddrPort{}, nil)
	r.decMu.Unlock()
	if frame != nil && r.handlers.OnFrame != nil {
		r.handlers.OnFrame(cloneAudioFrame(frame))
	}
}

// consumePacket decrypts and decodes one RTP audio packet. The error is the
// decoder's verdict: ErrNoFrame during priming or a reset, a key failure when
// the payload does not decrypt with any candidate. Callers that are only
// evaluating a candidate pass emit=false and release the frame themselves;
// from is the datagram's source, which scopes the per-source probe throttle,
// and track is the sequence baseline the duplicate filter runs against (nil
// for the stream's own baseline).
func (r *Receiver) consumePacket(pkt []byte, emit bool, from netip.AddrPort, track *seqTrack) (*decode.AudioFrame, error) {
	if len(pkt) < HeaderLen || r.closed {
		return nil, nil
	}
	r.mu.Lock()
	r.packets++
	first := r.packets == 1
	r.mu.Unlock()
	if first {
		// The decisive line for "is there no sound because nothing arrived, or
		// because it could not be decrypted".
		r.log.Printf("audio: first RTP packet (%d bytes)", len(pkt))
	}

	payload := pkt[HeaderLen:]

	// At stream start the sender sends a 4-byte no-data marker; it is not audio.
	if len(payload) == 4 && payload[0] == 0x00 && payload[1] == 0x68 && payload[2] == 0x34 && payload[3] == 0x00 {
		return nil, nil
	}
	// AES-CBC decrypts whole blocks only, so a payload shorter than one block
	// never exercises the session key: it cannot be audio, and it must never
	// confirm a key or adopt a source on its own. Real AAC-ELD frames are far
	// longer; the marker above is the only legitimate short payload.
	if len(payload) < aes.BlockSize {
		return nil, nil
	}

	seq := binary.BigEndian.Uint16(pkt[2:4])
	rtp := binary.BigEndian.Uint32(pkt[4:8])
	frame, err := r.decodePacketLocked(seq, rtp, payload, from, track)
	if err != nil {
		now := r.clockNow()
		if !errors.Is(err, decode.ErrNoFrame) && (r.lastDecodeLog.IsZero() || now.Sub(r.lastDecodeLog) >= lateDropLogInterval) {
			r.lastDecodeLog = now
			r.log.Printf("audio: decode: %v", err)
		}
		return nil, err
	}
	if frame != nil && emit && r.handlers.Output != nil {
		r.handlers.Output(frame)
	}
	return frame, nil
}

// decodePacket keeps stream state, decryption and decoding together so a reset
// cannot move a packet decrypted with the old keys into the new decoder state.
func (r *Receiver) decodePacket(seq uint16, rtp uint32, payload []byte) (*decode.AudioFrame, error) {
	r.decMu.Lock()
	defer r.decMu.Unlock()
	return r.decodePacketLocked(seq, rtp, payload, netip.AddrPort{}, nil)
}

func (r *Receiver) decodePacketLocked(seq uint16, rtp uint32, payload []byte, from netip.AddrPort, track *seqTrack) (*decode.AudioFrame, error) {
	if r.closed {
		return nil, nil
	}
	if track == nil {
		track = &r.seq
	}
	r.mu.Lock()
	// Each packet is sent three times. Sequence numbers only move forward, so a
	// repeat or a late arrival is dropped.
	if track.have && int16(seq-track.last) <= 0 {
		r.dropped++
		r.mu.Unlock()
		return nil, nil
	}
	prev := *track
	track.last = seq
	track.have = true
	now := r.clockNow()
	if expected, fresh := r.syncClock.expected(now); fresh {
		delta := int32(rtp - expected)
		if delta < -latePacketMarginTicks {
			r.dropped++
			r.lateDropped++
			count := r.lateDropped
			logDrop := count == 1 || now.Sub(r.lastLateLog) >= lateDropLogInterval
			if logDrop {
				r.lastLateLog = now
			}
			syncAge := now.Sub(r.syncClock.localTime)
			r.mu.Unlock()
			if logDrop {
				r.log.Printf("audio: late RTP dropped (lateDropped=%d, behind=%.1f ms, syncAge=%v)",
					count, float64(-int64(delta))*1000/rtpClockRate, syncAge)
			}
			return nil, nil
		}
	}
	r.mu.Unlock()

	frame, err := r.decodeWithKey(payload, now, from)
	if err != nil || frame == nil {
		if frame == nil && !errors.Is(err, decode.ErrNoFrame) {
			// The sequence baseline records datagrams that proved something. A
			// datagram whose key check failed — or that never reached the key at
			// all, throttled or with no decoder — leaves no trace: an attacker
			// who can spoof the peer's or the adopted source's address must not
			// be able to black-hole the genuine stream behind a forged sequence
			// number, and a spoofed baseline would do exactly that once the
			// genuine datagrams read as duplicates. Priming (ErrNoFrame) and
			// late drops keep their claim so the sender's triple sends are
			// deduplicated.
			*track = prev
		}
		return nil, err
	}
	// Decode's PCM buffer is reused, so a frame that outlives decMu must be
	// cloned by the caller (see cloneAudioFrame). The production output handler
	// runs under decMu and needs no copy.
	r.mu.Lock()
	r.decoded++
	r.lastFrame = time.Now()
	r.mu.Unlock()
	return frame, nil
}

// cloneAudioFrame returns a frame whose samples do not alias the decoder's
// reusable PCM buffer, for frames that outlive the decode lock.
func cloneAudioFrame(f *decode.AudioFrame) *decode.AudioFrame {
	if f == nil {
		return nil
	}
	owned := *f
	owned.Samples = append([]int16(nil), f.Samples...)
	return &owned
}

var errNoAudioKey = errors.New("no configured key decoded this audio frame")

// Only decoded PCM confirms a candidate. A guessed prefix is a cheap filter,
// and ambiguous packets must not permanently choose the wrong compatibility key.
func (r *Receiver) decodeWithKey(payload []byte, now time.Time, from netip.AddrPort) (*decode.AudioFrame, error) {
	if r.dec == nil || len(r.keys) == 0 || len(r.iv) != aes.BlockSize {
		return nil, nil
	}
	// Decode work is throttled per source address: a stream that keeps failing
	// the key only cools down its own address, so junk cannot black out the
	// peer path or a legitimate foreign source sharing the session.
	gate := r.probeGateFor(from)
	if now.Before(gate.next) {
		return nil, nil
	}
	// Only a source the session is entitled to hear — the peer, the adopted
	// stream or a candidate whose confirmation evidence is still fresh — may
	// count failures against the working key choice; a stranger's garbage must
	// not retire that key. The freshness test matters: a source that harvested
	// a rare accidental decode of random ciphertext (or that merely got one
	// lucky frame in) must not keep that standing after its evidence has aged
	// out, or a few junk datagrams per second could retire the working key
	// forever. The throttle below, by contrast, counts every source: that is
	// what keeps junk from burning decode work.
	run := r.candidates[from]
	own := !from.IsValid() || from.Addr() == r.peer || from == r.dataSource ||
		(run != nil && len(run.frameAt) > 0 && now.Sub(run.frameAt[0]) <= maxHeldFrameAge)
	try := func(i int) (*decode.AudioFrame, error) {
		plain := r.cbc.decrypt(r.keys[i].Key, r.iv, payload)
		if !plausibleAAC(plain) {
			return nil, errNoAudioKey
		}
		if r.haveTrial && r.trialKey != i {
			if i != r.chosen {
				// A tentative decode under a key other than the chosen one
				// switches the shared decoder's context and flushes codec
				// history the genuine stream needs; the next genuine frame then
				// decodes from lost state. Let looters schedule that at most once
				// per cooldown — a real key recovery still gets its grant, it
				// just waits for it — and skip the attempt entirely otherwise,
				// touching neither the decoder nor the trial key.
				if now.Before(r.nextProbeFlush) {
					return nil, errNoAudioKey
				}
				r.nextProbeFlush = now.Add(probeFlushCooldown)
			}
			r.dec.Flush()
		}
		r.trialKey, r.haveTrial = i, true
		f, err := r.dec.Decode(plain)
		if err == nil && (f == nil || f.Frames() == 0) {
			err = decode.ErrNoFrame
		}
		return f, err
	}
	if r.chosen >= 0 {
		frame, err := try(r.chosen)
		if err == nil {
			r.chosenFailures = 0
			gate.failures, gate.next = 0, time.Time{}
			return frame, nil
		}
		if own {
			// The peer, the adopted stream and a proving candidate count
			// failures against the working key choice: after a few, the choice
			// is retired and the next datagram probes every key again.
			r.chosenFailures++
			limit := 3
			if errors.Is(err, decode.ErrNoFrame) {
				limit = 8 // tolerate codec priming before reconsidering this choice
			}
			if r.chosenFailures >= limit {
				r.chosen, r.chosenFailures = -1, 0
				r.haveTrial = false
				r.dec.Flush()
			}
			return nil, err
		}
		// A foreign source the stream has not adopted yet counts as a stranger
		// here, so a wrongly confirmed key must not be the end of the road: the
		// chosen key is only the one that worked last. Probe the remaining
		// candidates for this datagram — the throttle below bounds the work —
		// so one bad confirmation can never strand a live stream.
		primed := errors.Is(err, decode.ErrNoFrame)
		lastErr := err
		for i := range r.keys {
			if i == r.chosen {
				continue
			}
			frame, err := try(i)
			if err == nil {
				r.chosen, r.chosenFailures = i, 0
				gate.failures, gate.next = 0, time.Time{}
				r.log.Printf("audio: decoder switched key candidate to %q", r.keys[i].Name)
				return frame, nil
			}
			if errors.Is(err, decode.ErrNoFrame) {
				primed = true
			}
			lastErr = err
		}
		if primed {
			// Some candidate key plausibly decrypted this frame and the
			// decoder is priming: another key's hard failure is not evidence
			// against the source, so report priming rather than a key failure.
			return nil, decode.ErrNoFrame
		}
		// A stranger failing every candidate key only throttles its own
		// address.
		gate.failures++
		if gate.failures >= 3 {
			gate.next = now.Add(100 * time.Millisecond)
			gate.failures = 0
		}
		return nil, lastErr
	}
	primed := false
	var lastErr error
	for i := range r.keys {
		frame, err := try(i)
		if err == nil {
			r.chosen, r.chosenFailures = i, 0
			gate.failures, gate.next = 0, time.Time{}
			r.log.Printf("audio: decoder confirmed key candidate %q", r.keys[i].Name)
			return frame, nil
		}
		if errors.Is(err, decode.ErrNoFrame) {
			primed = true
		}
		lastErr = err
	}
	if primed {
		return nil, decode.ErrNoFrame
	}
	if !errors.Is(lastErr, decode.ErrNoFrame) {
		gate.failures++
		if gate.failures >= 3 {
			gate.next = now.Add(100 * time.Millisecond)
			gate.failures = 0
		}
	}
	return nil, lastErr
}

// maxProbeSources bounds the per-source throttle table so datagrams from
// unbounded addresses cannot grow receiver memory.
const maxProbeSources = 16

// probeFlushCooldown bounds how often a tentative decode under a key other than
// the chosen one may flush the shared decoder. Each flush discards the genuine
// stream's codec history, so its next frame decodes wrong; strangers that cycle
// source ports evade the per-address probe gate, and without this budget they
// could corrupt the stream continuously at the cheap-prefix hit rate. A real
// key recovery is not harmed: it triggers on the next datagram after a grant.
const probeFlushCooldown = time.Second

// probeGate throttles decode work for one source address: after repeated key
// failures the source may not try again until next.
type probeGate struct {
	failures int
	next     time.Time
}

// probeGateFor returns the throttle state for one source, creating it on first
// use. When the table is full, the entry whose throttle ends earliest is
// evicted — the least active source — and losing its state only grants that one
// source a fresh attempt window.
func (r *Receiver) probeGateFor(from netip.AddrPort) *probeGate {
	if r.probes == nil {
		r.probes = make(map[netip.AddrPort]*probeGate, maxProbeSources)
	}
	if g, ok := r.probes[from]; ok {
		return g
	}
	if len(r.probes) >= maxProbeSources {
		var victim netip.AddrPort
		var earliest time.Time
		first := true
		for addr, g := range r.probes {
			if first || g.next.Before(earliest) {
				victim, earliest, first = addr, g.next, false
			}
		}
		delete(r.probes, victim)
	}
	g := &probeGate{}
	r.probes[from] = g
	return g
}

func cbcDecrypt(key, iv, payload []byte) []byte {
	encLen := len(payload) / aes.BlockSize * aes.BlockSize
	out := make([]byte, len(payload))
	if encLen > 0 {
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil
		}
		// A fresh decrypter per packet: the CBC state must not carry across
		// packets, matching aes_cbc_reset in UxPlay.
		cipher.NewCBCDecrypter(block, iv).CryptBlocks(out[:encLen], payload[:encLen])
	}
	copy(out[encLen:], payload[encLen:])
	return out
}

// cbcDecrypter is the receiver's reusable AES-128-CBC packet decryptor: the
// block cipher is rebuilt only when the key or IV changes, and the output
// buffer is reused across packets. Each call starts from the same IV, so the
// CBC state never carries across packets (aes_cbc_reset in UxPlay). The caller
// holds decMu and must copy the result if it outlives the next call.
type cbcDecrypter struct {
	block cipher.Block
	key   []byte
	iv    []byte
	out   []byte
}

func (d *cbcDecrypter) decrypt(key, iv, payload []byte) []byte {
	encLen := len(payload) / aes.BlockSize * aes.BlockSize
	if encLen > 0 && (d.block == nil || !bytes.Equal(d.key, key) || !bytes.Equal(d.iv, iv)) {
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil
		}
		d.block = block
		d.key = append(d.key[:0], key...)
		d.iv = append(d.iv[:0], iv...)
	}
	if cap(d.out) < len(payload) {
		d.out = make([]byte, len(payload))
	}
	out := d.out[:len(payload)]
	prev := d.iv
	for i := 0; i < encLen; i += aes.BlockSize {
		block := payload[i : i+aes.BlockSize]
		dst := out[i : i+aes.BlockSize]
		d.block.Decrypt(dst, block)
		for j := range dst {
			dst[j] ^= prev[j]
		}
		prev = block
	}
	copy(out[encLen:], payload[encLen:])
	return out
}

// plausibleAAC reports whether b could begin an AAC-ELD or AAC-LC frame.
// UxPlay checks the same first bytes (renderers/audio_renderer.c:345-366).
func plausibleAAC(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	switch b[0] {
	case 0x8c, 0x8d, 0x8e, // AAC-ELD, modern iOS
		0x80, 0x81, 0x82, // AAC-ELD, iOS 9/10
		0x20, 0x21, 0x22: // ALAC
		return true
	}
	return false
}
