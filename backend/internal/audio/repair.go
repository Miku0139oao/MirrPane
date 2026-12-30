package audio

import (
	"crypto/aes"
	"encoding/binary"
	"errors"
	"net/netip"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
)

const maxRepairGap = 8

// candidateConfirmHits is how many forward-numbered RTP packets from one
// foreign source must decode with the session key before that source owns the
// stream. The datagrams must carry distinct encrypted payloads, so a single
// captured payload replayed under forged RTP headers cannot win the stream, and
// the hits must form one burst within maxHeldFrameAge, because a live sender's
// first datagrams arrive back to back — a source harvesting rare accidental
// decodes of random ciphertext spreads them over minutes. Frames produced during
// confirmation are held and released together, so the check costs no audio. An
// attacker who captures several distinct keyed datagrams and replays them in
// real time can still compete for the stream; possession of live
// session-key-valid ciphertext is the only source authentication AirPlay RTP
// offers.
const candidateConfirmHits = 4

// maxCandidateRuns bounds the per-source confirmation table, together with the
// frames each run holds, so datagrams from unbounded addresses cannot grow
// receiver memory.
const maxCandidateRuns = 8

// maxCandidateStep is how far a candidate run's RTP sequence may advance in one
// datagram and still count as stream progress. The sender numbers every access
// unit consecutively (triple sends repeat the number), so a jump beyond this
// window is a replay carrying a forged sequence number or a stream that resumed
// after an implausible loss; it must not move the run's baseline.
const maxCandidateStep = 256

// maxCandidateResync is how many consecutive decodable datagrams beyond
// maxCandidateStep re-anchor a run at the new position. This keeps adoption
// alive after a genuine outage longer than the step window: the stream itself
// has clearly moved, so confirmation continues from the new sequence numbers
// instead of waiting for the old baseline to catch up.
const maxCandidateResync = 8

// maxHeldFrameAge bounds how long a frame may wait for its source's
// confirmation. Frames decode on arrival; one that is released minutes later
// would write stale PCM to the speaker lane as if it were current audio. The
// same window bounds confirmation evidence itself: hits farther apart than this
// describe no live stream, so both concerns share one clock.
const maxHeldFrameAge = time.Second

// seqTrack is one RTP sequence baseline for de-duplicating the sender's triple
// sends. The stream keeps one, and every confirmation run keeps its own, so
// datagrams from other addresses can never move a source's baseline or make
// its repeats look new. Both kinds of baseline record only datagrams entitled
// to claim a sequence number — a decoded frame, a priming packet, or a late
// arrival from the source — and a datagram that fails the key check leaves its
// sequence behind (see decodePacketLocked), so a spoofed sequence number
// cannot black-hole the stream as a duplicate. A run's baseline additionally
// accepts a beyond-window datagram as an anchor after enough distinct
// payloads, keeping adoption alive across real outages.
type seqTrack struct {
	last uint16
	have bool
}

// candidateRun is one foreign source's confirmation progress. Runs are
// independent: a source that proves the key owns its own hits, payload hashes,
// sequence baseline and held frames, so a replay from a second address can
// neither advance nor erase another source's run.
type candidateRun struct {
	seq     seqTrack
	key     int
	hits    int
	far     int
	farSeen [maxCandidateResync]uint64
	hashes  [candidateConfirmHits]uint64
	frames  []*decode.AudioFrame
	frameAt []time.Time
	updated time.Time
}

func (run *candidateRun) sawHash(h uint64) bool {
	for i := 0; i < run.hits; i++ {
		if run.hashes[i] == h {
			return true
		}
	}
	return false
}

// sawFarHash reports whether h is one of the payloads in the current run of
// far-jump datagrams. Repeated payloads never advance that run.
func (run *candidateRun) sawFarHash(h uint64) bool {
	for i := 0; i < run.far; i++ {
		if run.farSeen[i] == h {
			return true
		}
	}
	return false
}

// candidateRunFor returns the confirmation state for one source, creating it on
// first use. When the table is full the run with the fewest confirmed hits —
// oldest first among equals — is evicted, so a flood of one-datagram sources
// cannot displace a source that is actually accumulating progress.
func (r *Receiver) candidateRunFor(from netip.AddrPort) *candidateRun {
	if r.candidates == nil {
		r.candidates = make(map[netip.AddrPort]*candidateRun, maxCandidateRuns)
	}
	if run, ok := r.candidates[from]; ok {
		return run
	}
	if len(r.candidates) >= maxCandidateRuns {
		var victim netip.AddrPort
		var worst *candidateRun
		for addr, run := range r.candidates {
			if worst == nil || run.hits < worst.hits ||
				(run.hits == worst.hits && run.updated.Before(worst.updated)) {
				victim, worst = addr, run
			}
		}
		delete(r.candidates, victim)
	}
	run := &candidateRun{}
	r.candidates[from] = run
	return run
}

// Only packets beyond a small gap enter the queue. In-order audio passes
// straight to the decoder. A missing last packet cannot leave the queue stuck.
type repairQueue struct {
	packets    map[uint16][]byte
	timer      *time.Timer
	timerID    uint64
	requestSeq uint16
	furthest   uint16
}

func (r *Receiver) cancelRepair() {
	if r.repair.timer != nil {
		r.repair.timer.Stop()
		r.repair.timer = nil
	}
	r.repair.timerID++
}

func (r *Receiver) clearIngress() {
	r.cancelRepair()
	clear(r.repair.packets)
	r.peer = netip.Addr{}
	r.remoteControl, r.dataSource = netip.AddrPort{}, netip.AddrPort{}
	r.controlSource = netip.AddrPort{}
	r.chosenFailures = 0
	r.haveTrial = false
	r.nextProbeFlush = time.Time{}
	r.lastDecodeLog = time.Time{}
	r.probes = nil
	r.candidates = nil
}

// Validate under the same lock as decode and SETUP. A packet waiting in one
// socket goroutine cannot change the clock or sequence of a subsequent owner.
func (r *Receiver) receiveDatagram(from netip.AddrPort, pkt []byte, control bool) {
	r.decMu.Lock()
	from = netip.AddrPortFrom(from.Addr().Unmap(), from.Port())
	if r.closed {
		r.decMu.Unlock()
		return
	}
	if !r.peer.IsValid() {
		if c := r.diag.peerDrops.Add(1); r.debug && (c <= 5 || c%100 == 0) {
			r.log.Printf("audio: debug drop peer #%d from=%v peer=%v len=%d type=%#x", c, from, r.peer, len(pkt), packetType(pkt))
		}
		r.decMu.Unlock()
		return
	}
	if from.Addr() != r.peer {
		// A sender's audio socket may pick a different source address than its
		// RTSP connection: iOS hands each connection its own IPv6 privacy
		// address, and the two sockets of one device can even pick different
		// families. A data packet from another address is therefore a
		// candidate — only the session key can adopt it, and the first source
		// that decrypts owns the stream. Control datagrams (sync,
		// retransmissions) and every address after adoption still drop.
		if control || (r.dataSource.IsValid() && from != r.dataSource) {
			r.dropForeign(from, pkt)
			r.decMu.Unlock()
			return
		}
	}
	if len(pkt) < 2 {
		r.diag.shortDrops.Add(1)
		r.decMu.Unlock()
		return
	}
	if control {
		if r.remoteControl.IsValid() && from != r.remoteControl {
			r.decMu.Unlock()
			return
		}
		switch pkt[1] & 0x7f {
		case typeSync:
			// When SETUP omits a control port, learn the sync source only
			// after this sender has produced audio with the negotiated key.
			if len(pkt) < 20 || (!r.remoteControl.IsValid() && (!r.dataSource.IsValid() ||
				(r.controlSource.IsValid() && r.controlSource != from))) {
				r.decMu.Unlock()
				return
			}
			r.controlSource = from
			rtp, ntp, next := r.recordSync(pkt)
			r.decMu.Unlock()
			if r.handlers.OnSync != nil {
				r.handlers.OnSync(rtp, ntp, next)
			}
			return
		case typeResend:
			if len(pkt) < 4+HeaderLen {
				r.decMu.Unlock()
				return
			}
			pkt = pkt[4:]
		default:
			if pkt[0]>>6 == 2 {
				if c := r.diag.controlRTPDrops.Add(1); r.debug && (c <= 5 || c%100 == 0) {
					r.log.Printf("audio: debug RTP on control socket #%d from=%v len=%d type=%#x", c, from, len(pkt), packetType(pkt))
				}
			}
			r.decMu.Unlock()
			return
		}
	} else if r.dataSource.IsValid() && from != r.dataSource {
		if c := r.diag.sourceDrops.Add(1); r.debug && (c <= 5 || c%100 == 0) {
			r.log.Printf("audio: debug drop source #%d from=%v chosen=%v", c, from, r.dataSource)
		}
		r.decMu.Unlock()
		return
	}
	if len(pkt) <= HeaderLen || pkt[0]>>6 != 2 {
		if c := r.diag.shortDrops.Add(1); r.debug && (c <= 5 || c%100 == 0) {
			r.log.Printf("audio: debug drop runt #%d from=%v len=%d first=%#x", c, from, len(pkt), pkt[0])
		}
		r.decMu.Unlock()
		return
	}
	if control {
		// Only requested gaps in the current stream can accept a retransmit.
		seq := binary.BigEndian.Uint16(pkt[2:4])
		if len(r.repair.packets) == 0 || int16(seq-r.seq.last) <= 0 || int16(seq-r.repair.furthest) >= 0 {
			r.decMu.Unlock()
			return
		}
	}
	var frames []*decode.AudioFrame
	switch {
	case control || r.dataSource.IsValid():
		frames = r.orderPacket(pkt, from)
	case from.Addr() == r.peer:
		// The authenticated RTSP peer seeds the stream directly. A datagram
		// that fails the key must not leave a sequence baseline behind;
		// repeats and priming frames keep theirs so the sender's triple sends
		// decode once.
		f, err := r.consumePacket(pkt, true, from, nil)
		if f != nil {
			r.dataSource = from
			if r.handlers.OnFrame != nil {
				f = cloneAudioFrame(f)
			}
			frames = append(frames, f)
		} else if err != nil && !errors.Is(err, decode.ErrNoFrame) {
			r.seq.have = false
		}
	default:
		frames = r.candidateDatagram(from, pkt)
	}
	r.decMu.Unlock()
	r.observe(frames)
}

// candidateDatagram evaluates one data datagram from an address other than the
// authenticated peer. Only the session key can adopt such a source: it must
// decode candidateConfirmHits forward-numbered packets whose encrypted payloads
// are all distinct and arrive as one burst, and the frames held during
// confirmation are released on adoption so the check costs no audio. Every source confirms in its own run,
// with its own sequence baseline and held frames: junk, or a replay of one
// captured payload, from one address can neither advance nor erase another
// source's progress. A datagram that fails the key discards only that source's
// run.
//
// A run's baseline records evidence, it does not gate the stream. A datagram
// that is repeated, late, throttled or forged just beyond the step window never
// moves it; a far-ahead jump only re-anchors it after maxCandidateResync
// distinct payloads in a row; and a datagram that decodes far BEHIND an
// implausible baseline is still counted as evidence, which re-baselines the run
// at the evidence's position. A spoofed datagram therefore cannot black-hole
// the genuine stream behind a forged sequence number: it buys at most the
// replayed payload's own hit, and only while holding live session-key-valid
// ciphertext — the one authentication AirPlay RTP offers.
func (r *Receiver) candidateDatagram(from netip.AddrPort, pkt []byte) []*decode.AudioFrame {
	run := r.candidateRunFor(from)
	prev := run.seq
	seq := binary.BigEndian.Uint16(pkt[2:4])
	ahead := 0
	if prev.have {
		ahead = int(int16(seq - prev.last))
	}
	h := payloadHash(encryptedPrefix(pkt[HeaderLen:]))
	// How this datagram relates to the run's baseline:
	//   ordinary: first datagram, or 1..maxCandidateStep ahead — the normal
	//             confirmation path, with a dedupe claim on the baseline.
	//   far:      more than maxCandidateStep ahead — no claim; distinct
	//             payloads in a row re-anchor the run.
	//   behind:   at or behind the baseline with a payload the run has not
	//             counted — the baseline cannot be trusted to prove this is an
	//             old duplicate (a forged claim may sit ahead of the genuine
	//             stream), so the datagram is probed without the claim and
	//             counted evidence re-baselines the run at its own position.
	behind := prev.have && ahead <= 0 && !run.sawHash(h)
	track := &run.seq
	if behind {
		track = &seqTrack{}
	}
	f, err := r.consumePacket(pkt, false, from, track)
	if f == nil {
		if err != nil && !errors.Is(err, decode.ErrNoFrame) {
			// A datagram that fails the key proves nothing and keeps nothing:
			// account it, but do not let it erase this source's accumulated
			// evidence — with spoofable addresses, a failed datagram is
			// indistinguishable from a corrupted genuine one, and dropping the
			// run would hand any keyless spoofer a way to reset progress.
			r.dropForeign(from, pkt)
			run.seq = prev
			return nil
		}
		// Priming, a repeat, a late or a throttled datagram is not stream
		// progress; keep the baseline where the last accepted unit left it.
		run.seq = prev
		return nil
	}
	// Held frames outlive the decoder call that produced them, so they own
	// their samples instead of aliasing the decoder's reusable PCM buffer.
	f = cloneAudioFrame(f)
	now := r.clockNow()
	run.updated = now
	if prev.have && ahead > maxCandidateStep {
		// A decodable datagram far beyond the run's baseline is a replay with a
		// forged sequence number or a genuine stream resuming after an
		// implausible loss. It is not evidence; distinct payloads in a row mean
		// the stream itself moved, so re-anchor there. A repeated payload — one
		// capture replayed under forged sequence numbers — never re-anchors.
		run.seq = prev
		if run.sawHash(h) || run.sawFarHash(h) {
			return nil
		}
		run.farSeen[run.far] = h
		if run.far++; run.far >= maxCandidateResync {
			run.far = 0
			run.seq = seqTrack{last: seq, have: true}
		}
		return nil
	}
	// Evidence expires: a live sender's first datagrams arrive back to back, so
	// confirmation hits must form one burst. A decrypt that returns frames only
	// rarely — random ciphertext offers one by accident about once in tens of
	// thousands of datagrams — must not accumulate hits over minutes and walk a
	// keyless stranger into adoption; a hit outside the window restarts the
	// burst instead of counting.
	expired := run.hits > 0 && now.Sub(run.frameAt[0]) > maxHeldFrameAge
	switch {
	case run.hits == 0 || run.key != r.chosen || expired:
		run.key = r.chosen
		run.hits = 1
		run.far = 0
		run.hashes[0] = h
		run.frames = append(run.frames[:0], f)
		run.frameAt = append(run.frameAt[:0], now)
	case run.sawHash(h):
		// A payload the run already counted is never new evidence and never
		// claims the baseline — the run's baseline follows evidence only. (The
		// datagram still decodes against the run baseline so the sender's
		// triple sends are deduplicated and counted once.)
		run.seq = prev
		return nil
	default:
		run.hashes[run.hits] = h
		run.hits++
		run.far = 0
		run.frames = append(run.frames, f)
		run.frameAt = append(run.frameAt, now)
	}
	if behind {
		// Counted evidence at or behind an implausible baseline: the baseline
		// never belonged to this stream, so follow the evidence.
		run.seq = seqTrack{last: seq, have: true}
	}
	if run.hits < candidateConfirmHits {
		return nil
	}
	r.log.Printf("audio: data source %v adopted with the session key (RTSP peer %v)", from, r.peer)
	r.dataSource = from
	// Continue the stream from where confirmation left off, so the first
	// post-adoption packet is ordered against the run's last sequence number.
	r.seq = run.seq
	r.candidates = nil
	// Frames decoded long before adoption are stale audio: drop them instead of
	// writing old PCM to the speaker lane as if it were current.
	var stale int
	frames := make([]*decode.AudioFrame, 0, len(run.frames))
	for i, fr := range run.frames {
		if now.Sub(run.frameAt[i]) > maxHeldFrameAge {
			stale++
			continue
		}
		frames = append(frames, fr)
	}
	if stale > 0 {
		r.log.Printf("audio: adoption drops %d held frame(s) older than %v", stale, maxHeldFrameAge)
	}
	if r.handlers.Output != nil {
		for _, fr := range frames {
			r.handlers.Output(fr)
		}
	}
	return frames
}

// encryptedPrefix returns the payload bytes the session key protects: AES-CBC
// covers whole blocks only, so the clear tail is not keyed material and must
// not distinguish payloads during confirmation.
func encryptedPrefix(payload []byte) []byte {
	return payload[:len(payload)/aes.BlockSize*aes.BlockSize]
}

// payloadHash identifies one encrypted payload prefix (FNV-1a), so the same
// payload replayed under a forged RTP header cannot count twice toward
// confirmation.
func payloadHash(payload []byte) uint64 {
	h := uint64(14695981039346656037)
	for _, b := range payload {
		h ^= uint64(b)
		h *= 1099511628211
	}
	return h
}

// dropForeign accounts for a datagram from an address that is neither the
// authenticated peer nor the adopted data source. The first of a session is
// named with both addresses, so a silent stream stays diagnosable without the
// debug environment variable.
func (r *Receiver) dropForeign(from netip.AddrPort, pkt []byte) {
	c := r.diag.peerDrops.Add(1)
	if !r.peerLogged {
		r.peerLogged = true
		r.log.Printf("audio: ignoring datagrams from %v (RTSP peer %v; %d received)", from.Addr(), r.peer, c)
	} else if r.debug && (c <= 5 || c%100 == 0) {
		r.log.Printf("audio: debug drop peer #%d from=%v peer=%v len=%d type=%#x", c, from, r.peer, len(pkt), packetType(pkt))
	}
}

func (r *Receiver) observe(frames []*decode.AudioFrame) {
	if r.handlers.OnFrame != nil {
		for _, f := range frames {
			// Callers clone each frame while decMu is held so OnFrame receives
			// owned samples that cannot alias or race the decoder buffer.
			r.handlers.OnFrame(f)
		}
	}
}

func (r *Receiver) orderPacket(pkt []byte, from netip.AddrPort) []*decode.AudioFrame {
	seq := binary.BigEndian.Uint16(pkt[2:4])
	ahead := int16(seq - r.seq.last)
	if r.seq.have && ahead > 1 && ahead <= maxRepairGap && r.remoteControl.IsValid() {
		if r.repair.packets == nil {
			r.repair.packets = make(map[uint16][]byte, maxRepairGap)
		}
		if _, duplicate := r.repair.packets[seq]; duplicate {
			r.mu.Lock()
			r.packets++
			r.dropped++
			r.mu.Unlock()
			return nil
		}
		r.repair.packets[seq] = append([]byte(nil), pkt...)
		if r.repair.timer == nil {
			r.requestRepair(r.seq.last+1, uint16(ahead-1))
			r.repair.furthest = seq
			id := r.repair.timerID
			r.repair.timer = time.AfterFunc(latePacketMargin/2, func() { r.expireRepair(id) })
		} else if extra := int16(seq - r.repair.furthest); extra > 0 {
			if extra > 1 {
				r.requestRepair(r.repair.furthest+1, uint16(extra-1))
			}
			r.repair.furthest = seq
		}
		return nil
	}
	var frames []*decode.AudioFrame
	if r.seq.have && ahead > maxRepairGap {
		frames = r.drainRepair(frames, true, from)
	}
	if f, _ := r.consumePacket(pkt, true, from, nil); f != nil {
		if r.handlers.OnFrame != nil {
			f = cloneAudioFrame(f)
		}
		frames = append(frames, f)
	}
	return r.drainRepair(frames, false, from)
}

func (r *Receiver) drainRepair(frames []*decode.AudioFrame, skipGaps bool, from netip.AddrPort) []*decode.AudioFrame {
	for len(r.repair.packets) > 0 {
		next := r.seq.last + 1
		if _, found := r.repair.packets[next]; !found {
			if !skipGaps {
				break
			}
			var distance uint16
			for seq := range r.repair.packets {
				if d := seq - r.seq.last; distance == 0 || d < distance {
					next, distance = seq, d
				}
			}
		}
		pkt := r.repair.packets[next]
		delete(r.repair.packets, next)
		if f, _ := r.consumePacket(pkt, true, from, nil); f != nil {
			if r.handlers.OnFrame != nil {
				f = cloneAudioFrame(f)
			}
			frames = append(frames, f)
		}
	}
	if len(r.repair.packets) == 0 && r.repair.timer != nil {
		r.cancelRepair()
	}
	return frames
}

// repairSource names the stream that owns the repair queue for throttle
// accounting: the adopted data source, else the authenticated peer.
func (r *Receiver) repairSource() netip.AddrPort {
	if r.dataSource.IsValid() {
		return r.dataSource
	}
	return netip.AddrPortFrom(r.peer, 0)
}

func (r *Receiver) expireRepair(id uint64) {
	r.decMu.Lock()
	if id != r.repair.timerID || r.closed {
		r.decMu.Unlock()
		return
	}
	frames := r.drainRepair(nil, true, r.repairSource())
	r.decMu.Unlock()
	r.observe(frames)
}

func (r *Receiver) requestRepair(first, count uint16) {
	if r.control == nil {
		return
	}
	var req [8]byte
	req[0], req[1] = 0x80, 0x80|typeResendReq
	r.repair.requestSeq++
	binary.BigEndian.PutUint16(req[2:4], r.repair.requestSeq)
	binary.BigEndian.PutUint16(req[4:6], first)
	binary.BigEndian.PutUint16(req[6:8], count)
	_, _ = r.control.WriteToUDPAddrPort(req[:], r.remoteControl)
}
