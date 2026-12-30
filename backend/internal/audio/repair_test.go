package audio

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
)

func wireAudio(seq uint16) []byte {
	pkt := append(testAudioPacket(seq), byte(seq))
	pkt[0], pkt[1] = 0x80, 0x60
	return pkt
}

func bindFixture(t *testing.T, f *jitterFixture, from netip.AddrPort) {
	t.Helper()
	f.r.ConfigurePeer(from.Addr(), int(from.Port()), f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
}

func TestDiagnosticsCountRejectedDatagrams(t *testing.T) {
	f := newJitterFixture(t)
	peer := netip.MustParseAddr("127.0.0.1")
	f.r.ConfigurePeer(peer, 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)

	// A datagram from an address other than the authenticated peer that cannot
	// prove the session key is counted as a peer drop; a runt from the right
	// peer as a short drop.
	f.r.receiveDatagram(netip.MustParseAddrPort("192.0.2.9:9000"), undecryptableAudio(1), false)
	f.r.receiveDatagram(netip.AddrPortFrom(peer, 5555), []byte{0x80}, false)

	d := f.r.Diagnostics()
	if d.PeerDrops != 1 || d.ShortDrops != 1 || d.DataRx != 0 {
		t.Fatalf("diagnostics = %+v, want one peer drop and one short drop", d)
	}
}

func TestPeerBindingAndOrderedResend(t *testing.T) {
	control, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	local, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	f := newJitterFixture(t)
	f.r.control = local
	remote := control.LocalAddr().(*net.UDPAddr).AddrPort()
	from := netip.AddrPortFrom(remote.Addr(), 12345)
	bindFixture(t, f, remote)
	other := netip.MustParseAddrPort("192.0.2.8:9000")
	f.r.receiveDatagram(other, undecryptableAudio(1), false)
	f.r.receiveDatagram(other, jitterSyncPacket(1, 2, 3), true)
	f.r.receiveDatagram(from, jitterSyncPacket(1, 2, 3), true)
	if f.r.seq.have || f.r.syncClock.valid || f.r.dataSource.IsValid() {
		t.Fatal("input outside the negotiated endpoints changed stream state")
	}
	var order []byte
	f.r.dec.(*testAudioDecoder).onDecode = func(data []byte) (*decode.AudioFrame, error) {
		order = append(order, data[1])
		return &decode.AudioFrame{Samples: []int16{1, 1}, Channels: 2}, nil
	}
	f.r.receiveDatagram(from, wireAudio(65535), false)
	f.r.receiveDatagram(from, wireAudio(1), false)
	resent := append([]byte{0x80, 0x80 | typeResend, 0, 0}, wireAudio(0)...)
	f.r.receiveDatagram(remote, resent, true)
	if !slices.Equal(order, []byte{255, 0, 1}) {
		t.Fatalf("decoder order across wrap: %v", order)
	}
	var req [8]byte
	control.SetReadDeadline(time.Now().Add(time.Second))
	n, _, err := control.ReadFromUDP(req[:])
	if err != nil || n != len(req) || req[1] != 0x80|typeResendReq || binary.BigEndian.Uint16(req[4:6]) != 0 || binary.BigEndian.Uint16(req[6:]) != 1 {
		t.Fatalf("resend request: %x, %v", req, err)
	}
	f.r.ResetStream()
	f.r.receiveDatagram(remote, jitterSyncPacket(111, 2, 3), true)
	f.r.receiveDatagram(from, wireAudio(2), false)
	if f.r.seq.have || f.r.syncClock.valid || len(order) != 3 {
		t.Fatal("ended stream accepted media")
	}
}

func TestMissingResendExpiresAndResetCancelsPendingFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newJitterFixture(t)
		var delivered atomic.Int64
		f.r.handlers.OnFrame = func(*decode.AudioFrame) { delivered.Add(1) }
		from := netip.MustParseAddrPort("192.0.2.1:8000")
		bindFixture(t, f, from)
		f.r.receiveDatagram(from, wireAudio(10), false)
		f.r.receiveDatagram(from, wireAudio(12), false)
		if delivered.Load() != 1 {
			t.Fatal("a packet crossed an open gap")
		}
		time.Sleep(latePacketMargin)
		synctest.Wait()
		if delivered.Load() != 2 {
			t.Fatal("packet still queued after repair deadline")
		}
		f.r.receiveDatagram(from, wireAudio(14), false)
		f.r.ResetKey()
		time.Sleep(latePacketMargin)
		synctest.Wait()
		if delivered.Load() != 2 || len(f.r.repair.packets) != 0 {
			t.Fatal("a queued packet outlived its session")
		}
	})
}

func TestUnconfirmedDataPortCannotSetSequenceOrClock(t *testing.T) {
	f := newJitterFixture(t)
	data := netip.MustParseAddrPort("192.0.2.1:5000")
	sync := netip.AddrPortFrom(data.Addr(), 5020)
	r := f.r
	r.ConfigurePeer(data.Addr(), 0, r.keys, r.iv)
	r.receiveDatagram(sync, jitterSyncPacket(42, 0, 0), true)
	incomplete := undecryptableAudio(30000)
	r.receiveDatagram(sync, incomplete, false)
	if r.seq.have || r.syncClock.valid || r.dataSource.IsValid() {
		t.Fatal("unconfirmed port selected a sequence baseline or clock")
	}
	r.receiveDatagram(data, wireAudio(1), false)
	r.receiveDatagram(sync, jitterSyncPacket(1, 0, 0), true)
	r.receiveDatagram(data, jitterSyncPacket(2, 0, 0), true)
	if r.seq.last != 1 || r.dataSource != data || !r.syncClock.valid || r.syncClock.rtp != 1 {
		t.Fatal("confirmed data and sync endpoints did not retain ownership")
	}
}

func TestKeySelectionUsesDecodedPCMAndSamplesErrors(t *testing.T) {
	f := newJitterFixture(t)
	r := f.r
	// Find a second key under which the same first ciphertext block also
	// decrypts to a plausible AAC prefix, creating genuine candidate ambiguity.
	packet := wireAudio(1)
	c0 := packet[HeaderLen : HeaderLen+aes.BlockSize]
	want := byte(0x8d) ^ testIV[0]
	compat := bytes.Repeat([]byte{0x44}, 16)
	found := false
	for i := 0; i < 1<<16 && !found; i++ {
		compat[14], compat[15] = byte(i>>8), byte(i)
		block, err := aes.NewCipher(compat)
		if err != nil {
			t.Fatal(err)
		}
		first := make([]byte, aes.BlockSize)
		block.Decrypt(first, c0)
		found = first[0] == want
	}
	if !found {
		t.Fatal("no ambiguous second key found")
	}
	r.keys = append(r.keys, Key{"compat", compat})
	calls, flushes := 0, 0
	d := r.dec.(*testAudioDecoder)
	d.onFlush = func() { flushes++ }
	d.onDecode = func([]byte) (*decode.AudioFrame, error) {
		calls++
		if calls == 2 {
			return &decode.AudioFrame{Samples: []int16{4, 4}, Channels: 2}, nil
		}
		return nil, errors.New("invalid AAC")
	}
	r.handlePacket(packet)
	if r.chosen != 1 || calls != 2 || flushes != 1 || f.delivered != 1 {
		t.Fatalf("chosen %d, calls %d, flushes %d, delivered %d", r.chosen, calls, flushes, f.delivered)
	}
	for i := 2; i < 70; i++ {
		r.handlePacket(wireAudio(uint16(i)))
	}
	if r.chosen != -1 || calls > 12 || strings.Count(f.logs.String(), "audio: decode:") != 1 {
		t.Fatalf("probe or logging budget exceeded: calls %d, chosen %d, log %s", calls, r.chosen, f.logs.String())
	}
}

// A sender may reach the receiver on one address and stream its audio from
// another: iOS hands each connection its own IPv6 privacy address, and the two
// sockets of one device can even pick different families. A foreign source is
// adopted only by the session key, proven over consecutive packets.
func TestForeignDataSourceIsAdoptedByKey(t *testing.T) {
	f := newJitterFixture(t)
	peer := netip.MustParseAddr("2001:db8::1")
	f.r.ConfigurePeer(peer, 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)

	same := netip.MustParseAddrPort("[2001:db8::9]:9000")

	// A short clear payload never exercises AES-CBC, so it cannot confirm a
	// key or adopt a source no matter what it claims to contain.
	clear := []byte{0x80, 0x60, 0, 9, 0, 0, 0, 0, 0, 0, 0, 0, 0x8c, 0x00, 0xaa}
	f.r.receiveDatagram(same, clear, false)
	if f.r.dataSource.IsValid() || f.r.chosen != -1 || f.delivered != 0 {
		t.Fatalf("a short clear payload was trusted: dataSource=%v chosen=%d delivered=%d",
			f.r.dataSource, f.r.chosen, f.delivered)
	}

	// A datagram that cannot decrypt is accounted as a foreign drop.
	f.r.receiveDatagram(same, undecryptableAudio(1), false)
	if f.r.dataSource.IsValid() || f.r.diag.peerDrops.Load() != 1 {
		t.Fatalf("undecryptable candidate state: dataSource=%v drops=%d",
			f.r.dataSource, f.r.diag.peerDrops.Load())
	}

	// One decodable payload replayed under forged forward sequence numbers is
	// not consecutive progress.
	replay := wireAudio(10)
	forged := append([]byte(nil), replay...)
	replaySrc := netip.MustParseAddrPort("[2001:db8::7]:9000")
	for i := 0; i < candidateConfirmHits+1; i++ {
		binary.BigEndian.PutUint16(forged[2:4], uint16(10+i))
		f.r.receiveDatagram(replaySrc, forged, false)
	}
	if f.r.dataSource.IsValid() {
		t.Fatalf("a replayed payload adopted a source: %v", f.r.dataSource)
	}

	// Fewer than candidateConfirmHits consecutive, forward-numbered packets
	// with distinct payloads do not adopt, and their frames stay held.
	for seq := uint16(1); seq < candidateConfirmHits; seq++ {
		f.r.receiveDatagram(same, wireAudio(seq), false)
	}
	if f.r.dataSource.IsValid() || f.delivered != 0 {
		t.Fatalf("adopted before confirmation: dataSource=%v delivered=%d", f.r.dataSource, f.delivered)
	}

	// The completing packet adopts the source and releases every held frame.
	f.r.receiveDatagram(same, wireAudio(candidateConfirmHits), false)
	if f.r.dataSource != same || f.delivered != candidateConfirmHits {
		t.Fatalf("same-family data not adopted: dataSource=%v delivered=%d", f.r.dataSource, f.delivered)
	}

	// Control datagrams from a foreign address change nothing.
	f.r.receiveDatagram(netip.MustParseAddrPort("[2001:db8::b]:9000"), jitterSyncPacket(1, 2, 3), true)
	if f.r.syncClock.valid {
		t.Fatal("a foreign control datagram set the sync clock")
	}

	// Once pinned, neither another same-family address nor a cross-family one
	// can take over.
	f.r.receiveDatagram(netip.MustParseAddrPort("[2001:db8::a]:9000"), wireAudio(candidateConfirmHits+1), false)
	f.r.receiveDatagram(netip.MustParseAddrPort("192.0.2.20:9000"), wireAudio(candidateConfirmHits+2), false)
	// Drops: the undecryptable candidate, the foreign control datagram, and
	// the two takeover attempts.
	if f.delivered != candidateConfirmHits || f.r.diag.peerDrops.Load() != 4 {
		t.Fatalf("foreign address took over: delivered=%d drops=%d", f.delivered, f.r.diag.peerDrops.Load())
	}
}

// Priming (ErrNoFrame) from a candidate is not a key failure: it neither
// counts as a foreign drop nor voids the confirmation run, before or after the
// run has accumulated hits and held frames.
func TestCandidatePrimingIsNotAForeignDrop(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")

	dec := f.r.dec.(*testAudioDecoder)
	original := dec.onDecode
	dec.onDecode = func([]byte) (*decode.AudioFrame, error) { return nil, decode.ErrNoFrame }
	f.r.receiveDatagram(src, wireAudio(1), false)
	f.r.receiveDatagram(src, wireAudio(2), false)
	if f.r.diag.peerDrops.Load() != 0 || f.r.dataSource.IsValid() {
		t.Fatalf("priming counted as a key failure: drops=%d dataSource=%v",
			f.r.diag.peerDrops.Load(), f.r.dataSource)
	}
	dec.onDecode = original
	f.r.receiveDatagram(src, wireAudio(3), false)
	f.r.receiveDatagram(src, wireAudio(4), false)
	if run := f.r.candidates[src]; run == nil || run.hits != 2 || len(run.frames) != 2 {
		t.Fatalf("priming setup: %+v", run)
	}
	// Priming again after progress: the run, its held frames and its baseline
	// must survive untouched.
	dec.onDecode = func([]byte) (*decode.AudioFrame, error) { return nil, decode.ErrNoFrame }
	f.r.receiveDatagram(src, wireAudio(5), false)
	f.r.receiveDatagram(src, wireAudio(6), false)
	if run := f.r.candidates[src]; run == nil || run.hits != 2 || len(run.frames) != 2 || run.seq.last != 4 {
		t.Fatalf("priming voided the accumulated run: %+v", run)
	}
	if f.r.diag.peerDrops.Load() != 0 {
		t.Fatalf("mid-run priming counted as a key failure: drops=%d", f.r.diag.peerDrops.Load())
	}
	dec.onDecode = original
	f.r.receiveDatagram(src, wireAudio(7), false)
	f.r.receiveDatagram(src, wireAudio(8), false)
	if f.r.dataSource != src || f.delivered != candidateConfirmHits {
		t.Fatalf("adoption after mid-run priming: dataSource=%v delivered=%d", f.r.dataSource, f.delivered)
	}
}

// A cross-family source (an IPv6 peer whose audio arrives over IPv4) follows
// the same key-confirmation rule.
func TestCrossFamilyDataSourceIsAdoptedByKey(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)

	v4 := netip.MustParseAddrPort("192.0.2.20:9000")
	for seq := uint16(1); seq <= candidateConfirmHits; seq++ {
		f.r.receiveDatagram(v4, wireAudio(seq), false)
	}
	if f.r.dataSource != v4 || f.delivered != candidateConfirmHits {
		t.Fatalf("cross-family data not adopted: dataSource=%v delivered=%d", f.r.dataSource, f.delivered)
	}
	f.r.receiveDatagram(netip.MustParseAddrPort("192.0.2.21:9000"), wireAudio(candidateConfirmHits+1), false)
	if f.delivered != candidateConfirmHits || f.r.diag.peerDrops.Load() != 1 {
		t.Fatalf("second address took over: delivered=%d drops=%d", f.delivered, f.r.diag.peerDrops.Load())
	}
}

// Junk from a third address interleaved with a candidate's datagrams must not
// erase the candidate's confirmation progress: a failed key voids only the
// failing source's own run.
func TestInterleavedJunkDoesNotVoidConfirmation(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")
	junk := netip.MustParseAddrPort("[2001:db8::7]:9000")

	f.r.receiveDatagram(src, wireAudio(1), false)
	f.r.receiveDatagram(src, wireAudio(2), false)
	if run := f.r.candidates[src]; run == nil || run.hits != 2 {
		t.Fatalf("confirmation progress = %+v, want 2 hits", run)
	}
	f.r.receiveDatagram(junk, undecryptableAudio(1), false)
	if run := f.r.candidates[src]; run == nil || run.hits != 2 {
		t.Fatalf("junk erased the confirmation run: %+v", run)
	}
	f.r.receiveDatagram(src, wireAudio(3), false)
	f.r.receiveDatagram(junk, undecryptableAudio(2), false)
	f.r.receiveDatagram(src, wireAudio(4), false)
	if f.r.dataSource != src || f.delivered != candidateConfirmHits {
		t.Fatalf("candidate not adopted across junk: dataSource=%v delivered=%d", f.r.dataSource, f.delivered)
	}
}

// The sender emits every packet three times. Through the candidate path each
// packet must decode once: the repeats are dropped by sequence, not decoded
// again, and they never count as confirmation progress.
func TestSenderTripleRepeatsDecodeOnce(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")

	for seq := uint16(1); seq <= candidateConfirmHits; seq++ {
		for range 3 {
			f.r.receiveDatagram(src, wireAudio(seq), false)
		}
	}
	if f.r.dataSource != src || f.delivered != candidateConfirmHits {
		t.Fatalf("adoption with repeats: dataSource=%v delivered=%d", f.r.dataSource, f.delivered)
	}
	got, dropped, decoded := f.r.Stats()
	if got != 3*candidateConfirmHits || decoded != candidateConfirmHits || dropped != 2*candidateConfirmHits {
		t.Fatalf("repeat accounting: stats=(%d,%d,%d)", got, dropped, decoded)
	}
}

// One decodable datagram replayed with mutated clear-tail bytes and a forged
// forward header is still one payload: the tail is not keyed material, so it
// must not advance the confirmation.
func TestClearTailMutationCannotConfirm(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")

	base := wireAudio(8)
	for i := uint16(0); i < candidateConfirmHits; i++ {
		pkt := append([]byte(nil), base...)
		binary.BigEndian.PutUint16(pkt[2:4], 8+i)
		pkt[len(pkt)-1] ^= byte(i + 1)
		f.r.receiveDatagram(src, pkt, false)
	}
	if f.r.dataSource.IsValid() {
		t.Fatalf("mutated clear tails adopted a source: %v", f.r.dataSource)
	}
	if run := f.r.candidates[src]; run == nil || run.hits != 1 {
		t.Fatalf("mutated clear tails counted as progress: %+v", run)
	}

	// Genuine new payloads still complete the run from its accumulated hit.
	for seq := uint16(20); seq < 20+candidateConfirmHits-1; seq++ {
		f.r.receiveDatagram(src, wireAudio(seq), false)
	}
	if f.r.dataSource != src || f.delivered != candidateConfirmHits {
		t.Fatalf("adoption after mutation test: dataSource=%v delivered=%d", f.r.dataSource, f.delivered)
	}
}

// A long stretch of byte-identical frames (silence) is never evidence, so it
// never moves the baseline — not even through the 16-bit sequence wrap. The
// wrap only has to keep the arithmetic of the evidence that follows correct.
func TestCandidateSequenceCrossesRepeatWrap(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")

	silence := wireAudio(0)
	start := uint16(65500)
	for i := uint16(0); i <= 40; i++ {
		pkt := append([]byte(nil), silence...)
		binary.BigEndian.PutUint16(pkt[2:4], start+i)
		f.r.receiveDatagram(src, pkt, false)
	}
	if run := f.r.candidates[src]; run == nil || run.hits != 1 || run.seq.last != start {
		t.Fatalf("silence across wrap: %+v", run)
	}
	for i := uint16(1); i < candidateConfirmHits; i++ {
		f.r.receiveDatagram(src, wireAudio(start+40+i), false)
	}
	if f.r.dataSource != src || f.delivered != candidateConfirmHits {
		t.Fatalf("adoption after wrap: dataSource=%v delivered=%d", f.r.dataSource, f.delivered)
	}
}

// Confirmation counts only distinct payloads. A repeat under an already-used
// sequence is not progress, while a distinct payload at or behind the run's
// baseline is ambiguous with a genuine packet shadowed by a forged claim, so it
// counts as evidence and claims the baseline.
func TestCandidateRequiresForwardSequence(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")

	f.r.receiveDatagram(src, wireAudio(10), false)
	f.r.receiveDatagram(src, wireAudio(10), false) // exact copy, same sequence
	if run := f.r.candidates[src]; run == nil || run.hits != 1 {
		t.Fatalf("a repeated payload counted as progress: %+v", run)
	}
	if f.r.dataSource.IsValid() {
		t.Fatalf("a repeated payload adopted a source: %v", f.r.dataSource)
	}
	// A distinct payload at the used sequence: counted, because it may be the
	// genuine stream shadowed by a forged claim at the same number.
	f.r.receiveDatagram(src, buildAudioPacket(10, testKey, testIV, 0x8d), false)
	if run := f.r.candidates[src]; run == nil || run.hits != 2 {
		t.Fatalf("shadowed distinct payload not counted: %+v", run)
	}
	for seq := uint16(11); seq < 11+candidateConfirmHits-2; seq++ {
		f.r.receiveDatagram(src, wireAudio(seq), false)
	}
	if f.r.dataSource != src || f.delivered != candidateConfirmHits {
		t.Fatalf("adoption after same-sequence evidence: dataSource=%v delivered=%d",
			f.r.dataSource, f.delivered)
	}
}

// A junk flood throttles only its own address: on a frozen clock the junk's
// throttle window never expires, so any receiver-wide blackout would silence
// the legitimate stream entirely and adoption would fail.
func TestJunkCannotThrottleTheLegitimateStream(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")
	junk := netip.MustParseAddrPort("[2001:db8::7]:9000")

	for i := uint16(0); i < 6; i++ {
		f.r.receiveDatagram(junk, undecryptableAudio(100+i), false)
	}
	if g := f.r.probes[junk]; g == nil || g.next.IsZero() {
		t.Fatalf("junk source was not throttled: %+v", g)
	}
	for seq := uint16(1); seq <= candidateConfirmHits; seq++ {
		f.r.receiveDatagram(src, wireAudio(seq), false)
	}
	if f.r.dataSource != src || f.delivered != candidateConfirmHits {
		t.Fatalf("junk throttled the legitimate stream: dataSource=%v delivered=%d",
			f.r.dataSource, f.delivered)
	}
}

// One captured datagram replayed from a second address must not steal the
// legitimate candidate's confirmation progress: every source confirms in its
// own run, and a repeated payload never advances the replayer's.
func TestReplayFromSecondAddressCannotStealConfirmation(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")
	thief := netip.MustParseAddrPort("[2001:db8::7]:9000")

	captured := wireAudio(1) // one valid encrypted datagram of the session
	f.r.receiveDatagram(src, wireAudio(1), false)
	replayed := uint16(0)
	for seq := uint16(2); seq <= candidateConfirmHits; seq++ {
		for range 2 {
			replay := append([]byte(nil), captured...)
			replayed++
			binary.BigEndian.PutUint16(replay[2:4], 1000+replayed)
			f.r.receiveDatagram(thief, replay, false)
		}
		if run := f.r.candidates[thief]; run == nil || run.hits != 1 {
			t.Fatalf("replayed payload advanced the thief's run: %+v", run)
		}
		f.r.receiveDatagram(src, wireAudio(seq), false)
	}
	if f.r.dataSource != src || f.delivered != candidateConfirmHits {
		t.Fatalf("replay stole the confirmation: dataSource=%v delivered=%d",
			f.r.dataSource, f.delivered)
	}
}

// Junk interleaved between the copies of a candidate's triple-sent packet must
// not make the repeats look new: each access unit is decoded exactly once, and
// junk must never move the run's baseline past the stream's next packet.
func TestInterleavedJunkDoesNotRecodeRepeats(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")
	junk := netip.MustParseAddrPort("[2001:db8::7]:9000")

	f.r.receiveDatagram(src, wireAudio(1), false)
	f.r.receiveDatagram(junk, undecryptableAudio(50), false)
	f.r.receiveDatagram(src, wireAudio(1), false) // copy 2
	f.r.receiveDatagram(junk, undecryptableAudio(51), false)
	f.r.receiveDatagram(src, wireAudio(1), false) // copy 3
	if f.decodes != 1 {
		t.Fatalf("triple-sent packet decoded %d times across junk", f.decodes)
	}
	// The next genuine packet must still decode: junk's sequence numbers may
	// not advance the candidate's baseline.
	f.r.receiveDatagram(src, wireAudio(2), false)
	if f.decodes != 2 {
		t.Fatalf("junk moved the candidate baseline: decodes=%d", f.decodes)
	}
	if got, dropped, decoded := f.r.Stats(); got != 6 || dropped != 2 || decoded != 2 {
		t.Fatalf("repeat accounting across junk: stats=(%d,%d,%d)", got, dropped, decoded)
	}
	if run := f.r.candidates[src]; run == nil || run.hits != 2 {
		t.Fatalf("interleaved junk damaged the run: %+v", run)
	}
}

// Once a key is chosen, a stranger's datagrams must still be throttled against
// their own address: the chosen-key fast path is the only decode path left, so
// it must arm the per-source gate too.
func TestChosenKeyPathThrottlesStrangerJunk(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")
	junk := netip.MustParseAddrPort("[2001:db8::7]:9000")

	f.r.receiveDatagram(src, wireAudio(1), false)
	if f.r.chosen < 0 {
		t.Fatal("key not confirmed by the candidate")
	}
	calls := 0
	dec := f.r.dec.(*testAudioDecoder)
	dec.onDecode = func(data []byte) (*decode.AudioFrame, error) {
		calls++
		return nil, errors.New("invalid AAC")
	}
	for i := uint16(0); i < 6; i++ {
		f.r.receiveDatagram(junk, wireAudio(100+i), false)
	}
	if calls != 3 {
		t.Fatalf("stranger decode attempts = %d, want 3 before its throttle", calls)
	}
	if g := f.r.probes[junk]; g == nil || g.next.IsZero() {
		t.Fatalf("stranger source was not throttled: %+v", g)
	}
	// The legitimate stream is not affected by the stranger's throttle.
	dec.onDecode = func([]byte) (*decode.AudioFrame, error) {
		return &decode.AudioFrame{Samples: make([]int16, 522*2), Channels: 2, SampleRate: 48000}, nil
	}
	for seq := uint16(2); seq <= candidateConfirmHits; seq++ {
		f.r.receiveDatagram(src, wireAudio(seq), false)
	}
	if f.r.dataSource != src || f.delivered != candidateConfirmHits {
		t.Fatalf("stranger throttle blocked the legit stream: dataSource=%v delivered=%d",
			f.r.dataSource, f.delivered)
	}
}

// Stranger junk must not retire the confirmed key: only the peer, the adopted
// stream and a proving candidate may count failures against it.
func TestStrangerJunkCannotRetireTheChosenKey(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")
	junk := netip.MustParseAddrPort("[2001:db8::7]:9000")

	f.r.receiveDatagram(src, wireAudio(1), false)
	for i := uint16(0); i < 8; i++ {
		f.r.receiveDatagram(junk, undecryptableAudio(200+i), false)
	}
	if f.r.chosen != 0 {
		t.Fatalf("stranger junk retired the confirmed key: chosen=%d", f.r.chosen)
	}
}

// The confirmation table is bounded, and a flood of one-datagram sources
// cannot evict a source that is accumulating progress. Among equal-hit sources
// the oldest-updated run goes first, so the freshest evidence survives.
func TestCandidateRunsAreBounded(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	progress := netip.MustParseAddrPort("[2001:db8::100]:9000")
	f.r.receiveDatagram(progress, wireAudio(1), false)
	f.r.receiveDatagram(progress, wireAudio(2), false)
	var first, last netip.AddrPort
	for i := 0; i < 2*maxCandidateRuns; i++ {
		// Distinct stamps order the one-hit runs, making the eviction
		// tie-break observable instead of map-order dependent.
		f.now = f.now.Add(time.Millisecond)
		src := netip.AddrPortFrom(netip.MustParseAddr(fmt.Sprintf("2001:db8::%x", 0x200+i)), 9000)
		f.r.receiveDatagram(src, wireAudio(uint16(10+i)), false)
		if i == 0 {
			first = src
		}
		last = src
	}
	if len(f.r.candidates) > maxCandidateRuns {
		t.Fatalf("confirmation table grew to %d", len(f.r.candidates))
	}
	if run := f.r.candidates[progress]; run == nil || run.hits != 2 {
		t.Fatalf("progressing run was evicted: %+v", run)
	}
	if f.r.candidates[last] == nil {
		t.Fatal("the freshest one-hit run was evicted before older ones")
	}
	if f.r.candidates[first] != nil {
		t.Fatal("the oldest one-hit run survived eviction")
	}
	// Tie-break: among equal-hit runs the older one goes first. Map order makes
	// a single round close to a coin flip against a comparator that ignores the
	// stamps, so repeat the scenario to make the regression reliable to catch.
	for round := 0; round < 32; round++ {
		g := newJitterFixture(t)
		g.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, g.r.keys, g.r.iv)
		older := netip.MustParseAddrPort("[2001:db8::a1]:9000")
		newer := netip.MustParseAddrPort("[2001:db8::a2]:9000")
		g.r.receiveDatagram(older, wireAudio(1), false)
		g.now = g.now.Add(time.Millisecond)
		g.r.receiveDatagram(newer, wireAudio(2), false)
		for i := 0; i < maxCandidateRuns-2; i++ {
			g.now = g.now.Add(time.Millisecond)
			src := netip.AddrPortFrom(netip.MustParseAddr(fmt.Sprintf("2001:db8::b%x", i)), 9000)
			g.r.receiveDatagram(src, wireAudio(uint16(10+2*i)), false)
			g.r.receiveDatagram(src, wireAudio(uint16(11+2*i)), false)
		}
		g.now = g.now.Add(time.Millisecond)
		g.r.receiveDatagram(netip.MustParseAddrPort("[2001:db8::ff]:9000"), wireAudio(40), false)
		if g.r.candidates[newer] == nil || g.r.candidates[older] != nil {
			t.Fatalf("round %d: eviction did not prefer the older equal-hit run", round)
		}
	}
}

// A captured datagram replayed under forged far-ahead sequence numbers must
// not move the candidate's baseline: the baseline advances only with accepted
// evidence, and one payload — however often replayed, and in however many far
// positions — never re-anchors the run.
func TestReplayedCaptureCannotPinTheBaseline(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")

	f.r.receiveDatagram(src, wireAudio(1), false)
	replay := append([]byte(nil), wireAudio(1)...)
	binary.BigEndian.PutUint16(replay[2:4], 30000)
	f.r.receiveDatagram(src, replay, false)
	if run := f.r.candidates[src]; run == nil || run.hits != 1 || run.seq.last != 1 || !run.seq.have {
		t.Fatalf("replay moved the confirmation baseline: %+v", run)
	}
	// The same capture replayed maxCandidateResync times must not accumulate
	// far-jump evidence either: repeated payloads never re-anchor.
	for i := uint16(0); i < maxCandidateResync; i++ {
		binary.BigEndian.PutUint16(replay[2:4], 20000+i)
		f.r.receiveDatagram(src, replay, false)
	}
	if run := f.r.candidates[src]; run == nil || run.seq.last != 1 || run.far != 0 {
		t.Fatalf("repeated replays re-anchored the run: %+v", run)
	}
	// A captured payload that the run has not counted (say a silence packet)
	// must not re-anchor either: the consecutive-far ring rejects repeats that
	// the hit ring cannot.
	unseen := append([]byte(nil), wireAudio(7)...)
	for i := uint16(0); i < maxCandidateResync; i++ {
		binary.BigEndian.PutUint16(unseen[2:4], 22000+i)
		f.r.receiveDatagram(src, unseen, false)
	}
	if run := f.r.candidates[src]; run == nil || run.seq.last != 1 || run.far != 1 {
		t.Fatalf("an uncounted repeated payload re-anchored the run: %+v", run)
	}
	for seq := uint16(2); seq <= candidateConfirmHits; seq++ {
		f.r.receiveDatagram(src, wireAudio(seq), false)
	}
	if f.r.dataSource != src || f.delivered != candidateConfirmHits {
		t.Fatalf("replay blacked out the genuine stream: dataSource=%v delivered=%d",
			f.r.dataSource, f.delivered)
	}
}

// A repeated payload cannot ratchet the baseline with forged forward steps
// either: a capture replayed just inside the step window must not walk the
// baseline away from the genuine stream one big hop at a time.
func TestRepeatedPayloadCannotRatchetTheBaseline(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")

	f.r.receiveDatagram(src, wireAudio(1), false)
	replay := append([]byte(nil), wireAudio(1)...)
	at := uint16(1)
	for i := 0; i < 8; i++ {
		at += maxCandidateStep // a forged step just inside the far threshold
		binary.BigEndian.PutUint16(replay[2:4], at)
		f.r.receiveDatagram(src, replay, false)
	}
	if run := f.r.candidates[src]; run == nil || run.seq.last != 1 {
		t.Fatalf("repeated payload ratcheted the baseline: %+v", run)
	}
	for seq := uint16(2); seq <= candidateConfirmHits; seq++ {
		f.r.receiveDatagram(src, wireAudio(seq), false)
	}
	if f.r.dataSource != src || f.delivered != candidateConfirmHits {
		t.Fatalf("ratcheted baseline blacked out the genuine stream: dataSource=%v delivered=%d",
			f.r.dataSource, f.delivered)
	}
}

// One forged datagram sent before the genuine source's first datagram cannot
// lock the stream out: the genuine stream lands behind the forged baseline, and
// counted evidence there re-baselines the run instead of being burned as a
// duplicate.
func TestForgedFirstDatagramCannotLockOutTheStream(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")

	forged := append([]byte(nil), wireAudio(1)...)
	binary.BigEndian.PutUint16(forged[2:4], 30000)
	f.r.receiveDatagram(src, forged, false)
	if run := f.r.candidates[src]; run == nil || run.hits != 1 || run.seq.last != 30000 {
		t.Fatalf("forged first datagram setup: %+v", run)
	}
	for seq := uint16(1); seq <= candidateConfirmHits; seq++ {
		f.r.receiveDatagram(src, wireAudio(seq), false)
	}
	if f.r.dataSource != src || f.delivered != candidateConfirmHits {
		t.Fatalf("forged first datagram locked out the stream: dataSource=%v delivered=%d",
			f.r.dataSource, f.delivered)
	}
	// Adoption must hand the stream a baseline the genuine stream continues
	// from, not the forged claim: post-adoption packets have to keep flowing.
	if f.r.seq.last == 30000 || !f.r.seq.have {
		t.Fatalf("adoption inherited the forged baseline: %+v", f.r.seq)
	}
	f.r.receiveDatagram(src, wireAudio(candidateConfirmHits+1), false)
	if f.delivered != candidateConfirmHits+1 {
		t.Fatalf("post-adoption packet was dropped: delivered=%d", f.delivered)
	}
}

// A datagram inside its source's throttle window never decrypts, so it must not
// leave a sequence baseline behind either — that would let keyless junk pin a
// run and black-hole the stream behind a forged sequence number.
func TestThrottledJunkCannotPinTheBaseline(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")

	for i := uint16(0); i < 3; i++ {
		f.r.receiveDatagram(src, undecryptableAudio(1+i), false)
	}
	pinned := undecryptableAudio(9)
	binary.BigEndian.PutUint16(pinned[2:4], 30000)
	f.r.receiveDatagram(src, pinned, false)
	if run := f.r.candidates[src]; run != nil && run.seq.have {
		t.Fatalf("throttled junk left a sequence baseline behind: %+v", run)
	}
	f.now = f.now.Add(200 * time.Millisecond)
	for seq := uint16(1); seq <= candidateConfirmHits; seq++ {
		f.r.receiveDatagram(src, wireAudio(seq), false)
	}
	if f.r.dataSource != src || f.delivered != candidateConfirmHits {
		t.Fatalf("throttled junk blacked out the genuine stream: dataSource=%v delivered=%d",
			f.r.dataSource, f.delivered)
	}
}

// A genuine stream that resumes far beyond the run's baseline (a loss longer
// than maxCandidateStep) must re-anchor after maxCandidateResync datagrams so
// adoption can still complete instead of waiting for the old baseline.
func TestFarJumpReanchorsAfterLoss(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")

	f.r.receiveDatagram(src, wireAudio(1), false)
	for i := uint16(0); i < maxCandidateResync; i++ {
		f.r.receiveDatagram(src, wireAudio(20000+i), false)
	}
	if run := f.r.candidates[src]; run == nil || run.seq.last != 20000+maxCandidateResync-1 || run.hits != 1 {
		t.Fatalf("far jump did not re-anchor: %+v", run)
	}
	for i := uint16(1); i < candidateConfirmHits; i++ {
		f.r.receiveDatagram(src, wireAudio(20000+maxCandidateResync-1+i), false)
	}
	if f.r.dataSource != src || f.delivered != candidateConfirmHits {
		t.Fatalf("adoption after far-jump re-anchor: dataSource=%v delivered=%d",
			f.r.dataSource, f.delivered)
	}
}

// A repeat from one capture must not erase genuine far-jump progress: the
// re-anchor counter advances on distinct far payloads, and repeats between
// them are not evidence either way, so one captured packet cannot deny
// recovery after a long loss.
func TestInterleavedRepeatDoesNotResetFarProgress(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")

	f.r.receiveDatagram(src, wireAudio(1), false)
	replay := append([]byte(nil), wireAudio(1)...)
	binary.BigEndian.PutUint16(replay[2:4], 2)
	for i := uint16(0); i < maxCandidateResync; i++ {
		f.r.receiveDatagram(src, wireAudio(20000+i), false)
		if i == 3 {
			f.r.receiveDatagram(src, replay, false)
		}
	}
	if run := f.r.candidates[src]; run == nil || run.seq.last != 20000+maxCandidateResync-1 {
		t.Fatalf("a repeat mid-sequence denied the far re-anchor: %+v", run)
	}
	for i := uint16(1); i < candidateConfirmHits; i++ {
		f.r.receiveDatagram(src, wireAudio(20000+maxCandidateResync-1+i), false)
	}
	if f.r.dataSource != src || f.delivered != candidateConfirmHits {
		t.Fatalf("adoption after interleaved repeat: dataSource=%v delivered=%d",
			f.r.dataSource, f.delivered)
	}
}

// A captured payload replayed at ordinary steps must not move the baseline
// either: repeats are never evidence and never claim it, so the genuine stream
// between the replays is decoded and confirmed untouched.
func TestSmallStepReplayCannotMoveTheBaseline(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")

	f.r.receiveDatagram(src, wireAudio(1), false)
	replay := append([]byte(nil), wireAudio(1)...)
	for _, at := range []uint16{9, 17, 25} {
		binary.BigEndian.PutUint16(replay[2:4], at)
		f.r.receiveDatagram(src, replay, false)
	}
	if run := f.r.candidates[src]; run == nil || run.seq.last != 1 {
		t.Fatalf("a small-step replay moved the baseline: %+v", run)
	}
	for seq := uint16(2); seq <= candidateConfirmHits; seq++ {
		f.r.receiveDatagram(src, wireAudio(seq), false)
	}
	if f.r.dataSource != src || f.delivered != candidateConfirmHits {
		t.Fatalf("small-step replays blacked out the genuine stream: dataSource=%v delivered=%d",
			f.r.dataSource, f.delivered)
	}
}

// A failed datagram must not erase a source's accumulated evidence: with
// spoofable addresses, junk from the source's own address is indistinguishable
// from mild corruption, and deleting the run would hand any keyless spoofer a
// way to reset progress one datagram at a time.
func TestKeylessJunkCannotEraseProgress(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")

	f.r.receiveDatagram(src, wireAudio(1), false)
	f.r.receiveDatagram(src, wireAudio(2), false)
	f.r.receiveDatagram(src, wireAudio(3), false)
	if run := f.r.candidates[src]; run == nil || run.hits != 3 {
		t.Fatalf("confirmation progress = %+v, want 3 hits", run)
	}
	f.r.receiveDatagram(src, undecryptableAudio(50), false)
	if run := f.r.candidates[src]; run == nil || run.hits != 3 {
		t.Fatalf("a keyless datagram erased the run: %+v", run)
	}
	f.r.receiveDatagram(src, wireAudio(candidateConfirmHits), false)
	if f.r.dataSource != src || f.delivered != candidateConfirmHits {
		t.Fatalf("adoption after keyless junk: dataSource=%v delivered=%d",
			f.r.dataSource, f.delivered)
	}
}

// Confirmation evidence must form one burst: a live sender's first datagrams
// arrive back to back, so hits spread over minutes describe no live stream — a
// keyless stranger harvesting rare accidental decodes of random ciphertext
// would otherwise walk into adoption given hours. Evidence older than
// maxHeldFrameAge restarts the confirmation instead of counting, and the run
// that adopts never releases a frame older than the window.
func TestConfirmationEvidenceExpires(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")

	f.r.receiveDatagram(src, wireAudio(1), false)
	f.now = f.now.Add(2 * time.Minute)
	for seq := uint16(2); seq <= candidateConfirmHits; seq++ {
		f.r.receiveDatagram(src, wireAudio(seq), false)
	}
	if f.r.dataSource.IsValid() || f.delivered != 0 {
		t.Fatalf("evidence spread over two minutes adopted an idle session: dataSource=%v delivered=%d",
			f.r.dataSource, f.delivered)
	}
	if run := f.r.candidates[src]; run == nil || run.hits != candidateConfirmHits-1 || len(run.frames) != candidateConfirmHits-1 {
		t.Fatalf("stale evidence did not restart confirmation: %+v", run)
	}
	// One more burst hit completes a fresh window and adopts with every held
	// frame young.
	f.r.receiveDatagram(src, wireAudio(candidateConfirmHits+1), false)
	if f.r.dataSource != src || f.delivered != candidateConfirmHits {
		t.Fatalf("burst after expiry did not adopt: dataSource=%v delivered=%d", f.r.dataSource, f.delivered)
	}
}

// The burst window is anchored at the first hit: hits spaced under a second
// apart still expire once their SPAN exceeds maxHeldFrameAge, so evidence
// cannot be chained indefinitely one short gap at a time.
func TestConfirmationSpanIsOneBurst(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")

	f.r.receiveDatagram(src, wireAudio(1), false)
	f.now = f.now.Add(600 * time.Millisecond)
	f.r.receiveDatagram(src, wireAudio(2), false)
	f.now = f.now.Add(600 * time.Millisecond) // span from the first hit now 1.2s
	f.r.receiveDatagram(src, wireAudio(3), false)
	if run := f.r.candidates[src]; run == nil || run.hits != 1 {
		t.Fatalf("a sub-second gap chained stale evidence: %+v", run)
	}
	for seq := uint16(4); seq <= candidateConfirmHits+2; seq++ {
		f.r.receiveDatagram(src, wireAudio(seq), false)
	}
	if f.r.dataSource != src || f.delivered != candidateConfirmHits {
		t.Fatalf("fresh burst did not adopt: dataSource=%v delivered=%d", f.r.dataSource, f.delivered)
	}
}

// A datagram from the adopted source that fails the key check proves nothing
// and must not leave its sequence behind: an address-spoofing attacker could
// otherwise push the stream baseline far ahead with one keyless datagram and
// every genuine packet would read as a duplicate until the sender's 16-bit
// sequence climbed back to the forgery. The same holds while the source is
// throttle-gated after a key retirement — a throttled datagram never reached
// the key, so it is not progress either.
func TestKeylessJunkCannotMoveTheStreamBaseline(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")

	for seq := uint16(1); seq <= candidateConfirmHits+1; seq++ {
		f.r.receiveDatagram(src, wireAudio(seq), false)
	}
	const adopted = candidateConfirmHits + 1
	if f.r.dataSource != src || f.r.seq.last != adopted || f.delivered != adopted {
		t.Fatalf("adoption baseline: dataSource=%v seq=%+v delivered=%d",
			f.r.dataSource, f.r.seq, f.delivered)
	}

	f.r.receiveDatagram(src, undecryptableAudio(9000), false)
	if f.r.seq.last != adopted || !f.r.seq.have {
		t.Fatalf("keyless junk moved the stream baseline: %+v", f.r.seq)
	}
	// More failures retire the working key and then arm the source's probe
	// gate; the next datagram is throttled without ever reaching the key.
	for i := range 5 {
		f.r.receiveDatagram(src, undecryptableAudio(uint16(1000+i)), false)
	}
	if f.r.chosen != -1 {
		t.Fatalf("junk did not retire the key as expected by this fixture: chosen=%d", f.r.chosen)
	}
	f.r.receiveDatagram(src, undecryptableAudio(20000), false)
	if f.r.seq.last != adopted {
		t.Fatalf("throttled junk moved the stream baseline: %+v", f.r.seq)
	}

	f.now = f.now.Add(200 * time.Millisecond)
	for seq := uint16(adopted + 1); seq <= adopted+5; seq++ {
		f.r.receiveDatagram(src, wireAudio(seq), false)
	}
	if f.r.dataSource != src || f.delivered != adopted+5 {
		t.Fatalf("genuine stream did not resume after junk: dataSource=%v delivered=%d want %d",
			f.r.dataSource, f.delivered, adopted+5)
	}
}

// Priming datagrams keep their sequence claim: the stream baseline follows the
// sender's triple sends, and a decoder that answers ErrNoFrame while it primes
// must not cause the same access unit to be decoded again when it is repeated.
func TestPrimingKeepsItsSequenceClaim(t *testing.T) {
	f := newJitterFixture(t)
	peer := netip.MustParseAddr("2001:db8::1")
	f.r.ConfigurePeer(peer, 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	from := netip.AddrPortFrom(peer, 7000)

	dec := f.r.dec.(*testAudioDecoder)
	calls := 0
	dec.onDecode = func([]byte) (*decode.AudioFrame, error) {
		calls++
		return nil, decode.ErrNoFrame
	}
	for seq := uint16(1); seq <= 3; seq++ {
		f.r.receiveDatagram(from, wireAudio(seq), false)
	}
	if calls != 3 || f.r.seq.last != 3 || !f.r.seq.have {
		t.Fatalf("priming: calls=%d seq=%+v", calls, f.r.seq)
	}
	f.r.receiveDatagram(from, wireAudio(3), false)
	if calls != 3 {
		t.Fatalf("a priming repeat was decoded again: calls=%d", calls)
	}
}

// A tentative decode under a non-chosen key flushes the shared decoder's codec
// history, and the next genuine frame then decodes from lost state. Strangers
// can cycle source ports around the per-address probe gate, so the flush itself
// must be budgeted: at most one key switch per cooldown. A real key recovery
// waits for its grant; the genuine stream recovers on the chosen key at once.
func TestProbeFlushIsRateLimited(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)

	dec := f.r.dec.(*testAudioDecoder)
	flushes, calls := 0, 0
	dec.onFlush = func() { flushes++ }
	dec.onDecode = func(data []byte) (*decode.AudioFrame, error) {
		calls++
		if data[1] == 0xEE {
			return nil, errors.New("invalid AAC")
		}
		return &decode.AudioFrame{Samples: []int16{1, 1}, Channels: 2}, nil
	}

	// A genuine datagram confirms the working key and warms the decoder.
	f.r.handlePacket(wireAudio(1))
	if f.r.chosen != 0 || calls != 1 || flushes != 0 || f.delivered != 1 {
		t.Fatalf("warm-up: chosen=%d calls=%d flushes=%d delivered=%d",
			f.r.chosen, calls, flushes, f.delivered)
	}

	// Only the second key decrypts this payload to a plausible prefix; the
	// chosen key rejects it at the cheap filter, so the alternate-key probe is
	// what forces the trial switch, and it then fails to decode.
	crafted, compat := alternateKeyProbe(t, f.r.iv)
	f.r.keys = append(f.r.keys, Key{Name: "compat", Key: compat})

	f.r.receiveDatagram(netip.MustParseAddrPort("[2001:db8::9]:9000"), crafted, false)
	if flushes != 1 || calls != 2 || f.r.chosen != 0 {
		t.Fatalf("first probe: flushes=%d calls=%d chosen=%d", flushes, calls, f.r.chosen)
	}

	// The genuine stream is not stranded: the chosen key's next frame decodes,
	// with only the context-restoring flush the earlier switch requires.
	f.r.handlePacket(wireAudio(2))
	if flushes != 2 || calls != 3 || f.delivered != 2 {
		t.Fatalf("genuine recovery: flushes=%d calls=%d delivered=%d", flushes, calls, f.delivered)
	}

	// A second probe inside the cooldown needs another context switch, and the
	// budget refuses it outright: no flush, no decode, no foreign drop needed
	// to stop it.
	f.r.receiveDatagram(netip.MustParseAddrPort("[2001:db8::a]:9000"), crafted, false)
	if flushes != 2 || calls != 3 || f.r.chosen != 0 || f.r.dataSource.IsValid() {
		t.Fatalf("probe inside the cooldown flushed or decoded: flushes=%d calls=%d chosen=%d",
			flushes, calls, f.r.chosen)
	}

	// After the cooldown a real key recovery gets its grant again.
	f.now = f.now.Add(2 * time.Second)
	f.r.receiveDatagram(netip.MustParseAddrPort("[2001:db8::b]:9000"), crafted, false)
	if flushes != 3 || calls != 4 {
		t.Fatalf("probe after cooldown: flushes=%d calls=%d", flushes, calls)
	}
}

// A candidate run keeps its "own source" standing only while its confirmation
// evidence is fresh: a source that got one lucky frame in must not keep
// counting key failures against the working choice — and retiring it — after
// its evidence has aged out.
func TestHitEvidenceOwnnessExpires(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")

	f.r.receiveDatagram(src, wireAudio(1), false)
	if run := f.r.candidates[src]; run == nil || run.hits != 1 {
		t.Fatalf("fixture did not score a hit: %+v", run)
	}
	f.now = f.now.Add(2 * time.Minute)
	for i := range 4 {
		f.r.receiveDatagram(src, undecryptableAudio(uint16(100+i)), false)
	}
	if f.r.chosen != 0 || f.r.chosenFailures != 0 {
		t.Fatalf("stale evidence retired the working key: chosen=%d failures=%d",
			f.r.chosen, f.r.chosenFailures)
	}
}

// alternateKeyProbe builds a datagram whose payload only the returned second
// key decrypts to a plausible AAC prefix, with a plaintext the fixture decoder
// rejects (plain[1] = 0xEE): probing it forces one trial-key switch followed
// by a hard decode failure, and the fixture's real key rejects it at the cheap
// filter so the chosen key never consumes it.
func alternateKeyProbe(t *testing.T, iv []byte) ([]byte, []byte) {
	t.Helper()
	plain := make([]byte, 37)
	plain[0] = 0x8c
	plain[1] = 0xEE
	for i := 2; i < len(plain); i++ {
		plain[i] = byte(i * 11)
	}
	key := bytes.Repeat([]byte{0x55}, aes.BlockSize)
	real, err := aes.NewCipher(testKey)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1<<16; i++ {
		key[14], key[15] = byte(i>>8), byte(i)
		block, err := aes.NewCipher(key)
		if err != nil {
			t.Fatal(err)
		}
		pkt := make([]byte, HeaderLen+len(plain))
		pkt[0], pkt[1] = 0x80, 0x60
		pkt[2], pkt[3] = 0, 90
		cipher.NewCBCEncrypter(block, iv).CryptBlocks(pkt[HeaderLen:HeaderLen+32], plain[:32])
		copy(pkt[HeaderLen+32:], plain[32:])
		first := make([]byte, aes.BlockSize)
		real.Decrypt(first, pkt[HeaderLen:HeaderLen+aes.BlockSize])
		if !plausibleAAC([]byte{first[0] ^ iv[0]}) {
			return pkt, key
		}
	}
	t.Fatal("no alternate-key probe found")
	return nil, nil
}

// implausibleSecondKey returns a key under which wireAudio(1)'s first
// ciphertext block cannot pass the AAC plausibility check, so a probe with it
// fails deterministically.
func implausibleSecondKey(t *testing.T, iv []byte) []byte {
	t.Helper()
	c0 := wireAudio(1)[HeaderLen : HeaderLen+aes.BlockSize]
	key := bytes.Repeat([]byte{0x77}, aes.BlockSize)
	for i := 0; i < 1<<16; i++ {
		key[14], key[15] = byte(i>>8), byte(i)
		block, err := aes.NewCipher(key)
		if err != nil {
			t.Fatal(err)
		}
		first := make([]byte, aes.BlockSize)
		block.Decrypt(first, c0[:aes.BlockSize])
		// CBC: the first plaintext byte is the decrypted block XOR the IV.
		if !plausibleAAC([]byte{first[0] ^ iv[0]}) {
			return key
		}
	}
	t.Fatal("no implausible second key found")
	return nil
}

// A foreign source is not "own" before adoption, so a wrongly confirmed key
// must self-heal on the next datagram instead of stranding the stream until a
// new SETUP.
func TestWrongChosenKeySelfHealsForForeignSource(t *testing.T) {
	f := newJitterFixture(t)
	wrong := implausibleSecondKey(t, f.r.iv)
	keys := append(append([]Key(nil), f.r.keys...), Key{Name: "wrong", Key: wrong})
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")

	f.r.chosen = 1
	for seq := uint16(1); seq <= candidateConfirmHits; seq++ {
		f.r.receiveDatagram(src, wireAudio(seq), false)
	}
	if f.r.chosen != 0 || f.r.dataSource != src || f.delivered != candidateConfirmHits {
		t.Fatalf("a wrong chosen key stranded the foreign stream: chosen=%d dataSource=%v delivered=%d",
			f.r.chosen, f.r.dataSource, f.delivered)
	}
}

// With production's two candidate keys, priming under one key must not be
// masked by a hard failure under the other: the source keeps its run and its
// drops stay at zero.
func TestPrimingAggregatesAcrossKeys(t *testing.T) {
	f := newJitterFixture(t)
	wrong := implausibleSecondKey(t, f.r.iv)
	keys := append(append([]Key(nil), f.r.keys...), Key{Name: "wrong", Key: wrong})
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")

	dec := f.r.dec.(*testAudioDecoder)
	original := dec.onDecode
	dec.onDecode = func([]byte) (*decode.AudioFrame, error) { return nil, decode.ErrNoFrame }
	f.r.receiveDatagram(src, wireAudio(1), false)
	if run := f.r.candidates[src]; run == nil {
		t.Fatal("priming under one key did not survive the other key's hard failure")
	}
	if f.r.diag.peerDrops.Load() != 0 {
		t.Fatalf("priming was counted as a foreign drop: drops=%d", f.r.diag.peerDrops.Load())
	}
	dec.onDecode = original
	for seq := uint16(2); seq < 2+candidateConfirmHits; seq++ {
		f.r.receiveDatagram(src, wireAudio(seq), false)
	}
	if f.r.dataSource != src || f.delivered != candidateConfirmHits {
		t.Fatalf("adoption after aggregated priming: dataSource=%v delivered=%d",
			f.r.dataSource, f.delivered)
	}
}

// A candidate that has already decoded a frame under the chosen key is "own":
// its later chosen-key failures count toward retiring a wrong key choice.
func TestProvingCandidateCountsChosenFailures(t *testing.T) {
	f := newJitterFixture(t)
	f.r.ConfigurePeer(netip.MustParseAddr("2001:db8::1"), 1234, f.r.keys, f.r.iv)
	t.Cleanup(f.r.ResetKey)
	src := netip.MustParseAddrPort("[2001:db8::9]:9000")

	f.r.receiveDatagram(src, wireAudio(1), false)
	if f.r.chosen != 0 {
		t.Fatalf("key not confirmed by the candidate: chosen=%d", f.r.chosen)
	}
	f.r.receiveDatagram(src, undecryptableAudio(2), false)
	if f.r.chosenFailures != 1 || f.r.chosen != 0 {
		t.Fatalf("a proving candidate's key failure did not count: failures=%d chosen=%d",
			f.r.chosenFailures, f.r.chosen)
	}
}

// When the decoder reuses a single AudioFrame struct and backing PCM slice,
// draining multiple queued packets must still deliver distinct, owned samples
// to OnFrame (cloned while decMu is held).
func TestOnFrameClonedUnderLockWithoutAliasing(t *testing.T) {
	f := newJitterFixture(t)
	from := netip.MustParseAddrPort("192.0.2.1:8000")
	bindFixture(t, f, from)

	shared := decode.AudioFrame{Samples: make([]int16, 2), Channels: 2, SampleRate: decode.OutputRate}
	dec := f.r.dec.(*testAudioDecoder)
	dec.onDecode = func(data []byte) (*decode.AudioFrame, error) {
		v := int16(data[1])
		shared.Samples[0] = v
		shared.Samples[1] = v
		return &shared, nil
	}

	var seen []int16
	f.r.handlers.OnFrame = func(fr *decode.AudioFrame) {
		seen = append(seen, fr.Samples[0])
	}

	f.r.receiveDatagram(from, wireAudio(1), false)
	f.r.receiveDatagram(from, wireAudio(3), false)
	f.r.receiveDatagram(from, wireAudio(4), false)
	// Filling gap 2 drains 2, 3, and 4 together inside one decMu critical section.
	f.r.receiveDatagram(from, wireAudio(2), false)

	want := []int16{1, 2, 3, 4}
	if !slices.Equal(seen, want) {
		t.Fatalf("OnFrame samples = %v, want %v (reused decoder buffer aliased)", seen, want)
	}
}
