package mpegts

import (
	"bytes"
	"encoding/binary"
	"testing"
)

type tsPacket struct {
	pid     uint16
	pusi    bool
	afc     byte
	cc      byte
	pcr     uint64
	hasPCR  bool
	payload []byte
}

// splitTS validates the transport stream framing and returns every packet.
func splitTS(t *testing.T, data []byte) []tsPacket {
	t.Helper()
	if len(data) == 0 || len(data)%tsPacketSize != 0 {
		t.Fatalf("stream length %d is not a positive multiple of %d", len(data), tsPacketSize)
	}
	var out []tsPacket
	for off := 0; off < len(data); off += tsPacketSize {
		pkt := data[off : off+tsPacketSize]
		if pkt[0] != 0x47 {
			t.Fatalf("packet at %d has sync byte %#x", off, pkt[0])
		}
		p := tsPacket{
			pusi: pkt[1]&0x40 != 0,
			pid:  uint16(pkt[1]&0x1F)<<8 | uint16(pkt[2]),
			afc:  (pkt[3] >> 4) & 0x03,
			cc:   pkt[3] & 0x0F,
		}
		pos := 4
		if p.afc == 0 || p.afc == 2 {
			t.Fatalf("packet PID %#x has no payload (afc=%d)", p.pid, p.afc)
		}
		if p.afc == 3 {
			alen := int(pkt[4])
			if 5+alen > tsPacketSize {
				t.Fatalf("adaptation field length %d overflows packet", alen)
			}
			if alen > 0 && pkt[5]&0x10 != 0 {
				if alen < 7 {
					t.Fatalf("PCR flagged in a %d-byte adaptation field", alen)
				}
				p.hasPCR = true
				for i := 0; i < 6; i++ {
					p.pcr = p.pcr<<8 | uint64(pkt[6+i])
				}
			}
			pos = 5 + alen
		}
		p.payload = pkt[pos:]
		out = append(out, p)
	}
	return out
}

// section extracts the PSI section from a PAT/PMT packet and checks its CRC.
func section(t *testing.T, p tsPacket) []byte {
	t.Helper()
	if !p.pusi {
		t.Fatal("PSI packet without payload_unit_start_indicator")
	}
	if len(p.payload) < 4 || p.payload[0] != 0 {
		t.Fatalf("unexpected PSI pointer field %v", p.payload[:1])
	}
	s := p.payload[1:]
	length := int(s[1]&0x0F)<<8 | int(s[2])
	if 3+length > len(s) {
		t.Fatalf("PSI section length %d exceeds payload %d", length, len(s))
	}
	s = s[:3+length]
	want := binary.BigEndian.Uint32(s[len(s)-4:])
	if got := crc32MPEG2(s[:len(s)-4]); got != want {
		t.Fatalf("PSI CRC = %#08x, want %#08x", want, got)
	}
	return s
}

func crc32MPEG2(data []byte) uint32 {
	crc := uint32(0xFFFFFFFF)
	for _, b := range data {
		crc ^= uint32(b) << 24
		for i := 0; i < 8; i++ {
			if crc&0x80000000 != 0 {
				crc = crc<<1 ^ 0x04C11DB7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

func testAVCC(sps, pps []byte) []byte {
	avcC := []byte{1, 0x42, 0x00, 0x1E, 0xFF, 0xE1, 0, 0}
	avcC = binary.BigEndian.AppendUint16(avcC[:6], uint16(len(sps)))
	avcC = append(avcC, sps...)
	avcC = append(avcC, 1, 0, 0)
	avcC = binary.BigEndian.AppendUint16(avcC[:len(avcC)-2], uint16(len(pps)))
	avcC = append(avcC, pps...)
	return avcC
}

func avccSample(nals ...[]byte) []byte {
	var out []byte
	for _, n := range nals {
		out = binary.BigEndian.AppendUint32(out, uint32(len(n)))
		out = append(out, n...)
	}
	return out
}

// decodePTS reads a five-byte PTS field back to its 33-bit value.
func decodePTS(b []byte) uint64 {
	return uint64(b[0]>>1&0x07)<<30 | uint64(b[1])<<22 | uint64(b[2]>>1)<<15 | uint64(b[3])<<7 | uint64(b[4]>>1)
}

// pesPayload reassembles the PES packets of one PID and returns each PES
// packet's elementary payload together with its PTS.
type pesUnit struct {
	pts     uint64
	payload []byte
}

func pesUnits(t *testing.T, pkts []tsPacket, pid uint16) []pesUnit {
	t.Helper()
	var units []pesUnit
	var cur []byte
	flush := func() {
		if len(cur) == 0 {
			return
		}
		if len(cur) < 9 || !bytes.Equal(cur[:3], []byte{0, 0, 1}) {
			t.Fatalf("PES at PID %#x has a bad start code: % x", pid, cur[:min(len(cur), 6)])
		}
		if cur[7]&0x80 == 0 {
			t.Fatalf("PES at PID %#x does not carry a PTS (flags %#x)", pid, cur[7])
		}
		units = append(units, pesUnit{pts: decodePTS(cur[9:14]), payload: cur[9+int(cur[8]):]})
		cur = nil
	}
	for _, p := range pkts {
		if p.pid != pid {
			continue
		}
		if p.pusi {
			flush()
			cur = append(cur, p.payload...)
		} else {
			cur = append(cur, p.payload...)
		}
	}
	flush()
	return units
}

func TestPATAndPMTDescribeBothStreams(t *testing.T) {
	m := New()
	avcC := testAVCC([]byte{0x67, 0x42, 0x00, 0x1E}, []byte{0x68, 0xCE})
	out := m.WriteAVCC(0, avccSample([]byte{0x65, 0x88, 0x84, 0x21}), avcC, true)
	pkts := splitTS(t, out)

	var pat, pmt *tsPacket
	for i := range pkts {
		switch pkts[i].pid {
		case pidPAT:
			if pat == nil {
				pat = &pkts[i]
			}
		case pidPMT:
			if pmt == nil {
				pmt = &pkts[i]
			}
		}
	}
	if pat == nil || pmt == nil {
		t.Fatalf("first keyframe did not start with PAT and PMT (pids present: %v)", pkts)
	}
	ps := section(t, *pat)
	if ps[0] != 0x00 || binary.BigEndian.Uint16(ps[3:5]) != 1 || binary.BigEndian.Uint16(ps[8:10]) != programNumber {
		t.Fatalf("unexpected PAT section: % x", ps)
	}
	if pid := uint16(ps[10]&0x1F)<<8 | uint16(ps[11]); pid != pidPMT {
		t.Fatalf("PAT maps program 1 to PID %#x, want %#x", pid, pidPMT)
	}
	ms := section(t, *pmt)
	if ms[0] != 0x02 || binary.BigEndian.Uint16(ms[3:5]) != programNumber {
		t.Fatalf("unexpected PMT section: % x", ms)
	}
	if pcrPID := uint16(ms[8]&0x1F)<<8 | uint16(ms[9]); pcrPID != pidVideo {
		t.Fatalf("PCR PID = %#x, want video PID %#x", pcrPID, pidVideo)
	}
	infoLen := int(ms[10]&0x0F)<<8 | int(ms[11])
	streams := ms[12+infoLen : len(ms)-4]
	want := []struct {
		typ byte
		pid uint16
	}{{streamTypeH264, pidVideo}, {streamTypeAAC, pidAudio}}
	if len(streams) != 5*len(want) {
		t.Fatalf("PMT carries %d stream bytes, want %d", len(streams), 5*len(want))
	}
	for i, w := range want {
		e := streams[i*5 : i*5+5]
		pid := uint16(e[1]&0x1F)<<8 | uint16(e[2])
		if e[0] != w.typ || pid != w.pid {
			t.Fatalf("PMT stream %d = type %#x PID %#x, want type %#x PID %#x", i, e[0], pid, w.typ, w.pid)
		}
	}
}

func TestAVCCBecomesAnnexBWithParameterSetsOnKeyframes(t *testing.T) {
	m := New()
	sps := []byte{0x67, 0x42, 0x00, 0x1E}
	pps := []byte{0x68, 0xCE}
	avcC := testAVCC(sps, pps)

	key := m.WriteAVCC(0, avccSample([]byte{0x65, 0x88, 0x84}, []byte{0x06, 0x05, 0x01}), avcC, true)
	units := pesUnits(t, splitTS(t, key), pidVideo)
	if len(units) != 1 {
		t.Fatalf("keyframe produced %d video PES units, want 1", len(units))
	}
	want := []byte{
		0, 0, 0, 1, 0x09, 0xF0, // AUD
		0, 0, 0, 1, 0x67, 0x42, 0x00, 0x1E, // SPS
		0, 0, 0, 1, 0x68, 0xCE, // PPS
		0, 0, 0, 1, 0x65, 0x88, 0x84, // IDR slice
		0, 0, 0, 1, 0x06, 0x05, 0x01, // SEI
	}
	if !bytes.Equal(units[0].payload, want) {
		t.Fatalf("keyframe Annex-B = % x\nwant % x", units[0].payload, want)
	}

	// A P-frame carries neither parameter sets nor the IDR, but still opens
	// with the access unit delimiter.
	p := m.WriteAVCC(33, avccSample([]byte{0x41, 0x9A, 0x11}), avcC, false)
	units = pesUnits(t, splitTS(t, p), pidVideo)
	if len(units) != 1 {
		t.Fatalf("P-frame produced %d video PES units, want 1", len(units))
	}
	wantP := []byte{0, 0, 0, 1, 0x09, 0xF0, 0, 0, 0, 1, 0x41, 0x9A, 0x11}
	if !bytes.Equal(units[0].payload, wantP) {
		t.Fatalf("P-frame Annex-B = % x, want % x", units[0].payload, wantP)
	}
}

func TestPESTimestampsAndLengths(t *testing.T) {
	m := New()
	avcC := testAVCC([]byte{0x67, 0x42}, []byte{0x68, 0xCE})
	// 1000 ms → 90000 ticks; a second unit at 33333 ms.
	if out := m.WriteAVCC(1000, avccSample([]byte{0x65, 1, 2, 3}), avcC, true); len(out) == 0 {
		t.Fatal("keyframe produced no packets")
	}
	units := pesUnits(t, splitTS(t, m.WriteAVCC(33333, avccSample([]byte{0x41, 1}), avcC, false)), pidVideo)
	if len(units) != 1 || units[0].pts != 33333*90 {
		t.Fatalf("second PES PTS = %d, want %d", units[0].pts, 33333*90)
	}

	// A video PES longer than 65535 bytes encodes its length as 0 (unbounded).
	big := make([]byte, 70000)
	for i := range big {
		big[i] = byte(i)
	}
	big[0] = 0x65
	out := m.WriteAVCC(34000, avccSample(big), avcC, false)
	first := splitTS(t, out)
	var pes []byte
	for _, p := range first {
		if p.pid == pidVideo && p.pusi {
			pes = p.payload
			break
		}
	}
	if len(pes) < 6 || pes[4] != 0 || pes[5] != 0 {
		t.Fatalf("oversized video PES length field = %v, want 0", pes[4:6])
	}

	// Audio PES carries its exact length.
	asc := []byte{0x11, 0x90}
	apkt := m.WriteAAC(1040, []byte{0x21, 0x10, 0x04, 0x60}, asc)
	au := pesUnits(t, splitTS(t, apkt), pidAudio)
	if len(au) != 1 || au[0].pts != 1040*90 {
		t.Fatalf("audio PES = %+v, want one unit at PTS %d", au, 1040*90)
	}
}

func TestADTSHeaderAndAudioPayload(t *testing.T) {
	m := New()
	asc := []byte{0x11, 0x90} // AAC-LC, 48 kHz, stereo
	raw := []byte{0x21, 0x10, 0x04, 0x60, 0x8C}
	// An audio-only stream opens with PAT/PMT describing only the audio PID.
	out := m.WriteAAC(0, raw, asc)
	pkts := splitTS(t, out)
	var pmt *tsPacket
	for i := range pkts {
		if pkts[i].pid == pidPMT {
			pmt = &pkts[i]
			break
		}
	}
	if pmt == nil {
		t.Fatal("audio-only stream has no PMT")
	}
	ms := section(t, *pmt)
	infoLen := int(ms[10]&0x0F)<<8 | int(ms[11])
	streams := ms[12+infoLen : len(ms)-4]
	if len(streams) != 5 || streams[0] != streamTypeAAC {
		t.Fatalf("audio-only PMT streams = % x, want one AAC entry", streams)
	}
	if pcrPID := uint16(ms[8]&0x1F)<<8 | uint16(ms[9]); pcrPID != pidAudio {
		t.Fatalf("audio-only PCR PID = %#x, want audio PID %#x", pcrPID, pidAudio)
	}

	units := pesUnits(t, pkts, pidAudio)
	if len(units) != 1 {
		t.Fatalf("audio PES units = %d, want 1", len(units))
	}
	frame := units[0].payload
	if len(frame) != 7+len(raw) {
		t.Fatalf("ADTS frame length = %d, want %d", len(frame), 7+len(raw))
	}
	frameLen := len(raw) + 7
	want := []byte{
		0xFF, 0xF1,
		(2-1)<<6 | 3<<2 | 2>>2,            // AAC-LC (profile 1), 48 kHz index 3, stereo
		(2&3)<<6 | byte((frameLen>>11)&3), // channel config low bits, frame length high bits
		byte((frameLen >> 3) & 0xFF),
		byte((frameLen&7)<<5 | 0x1F),
		0xFC,
	}
	if !bytes.Equal(frame[:7], want) {
		t.Fatalf("ADTS header = % x, want % x", frame[:7], want)
	}
	if !bytes.Equal(frame[7:], raw) {
		t.Fatalf("ADTS payload = % x, want % x", frame[7:], raw)
	}
}

func TestContinuityCountersAndPCR(t *testing.T) {
	m := New()
	avcC := testAVCC([]byte{0x67, 0x42}, []byte{0x68, 0xCE})
	payload := make([]byte, 1000)
	payload[0] = 0x41
	var pkts []tsPacket
	// Frames every 16 ms across a second: PCR appears at the first frame and
	// then at most pcrPeriodMs apart.
	for i := 0; i < 60; i++ {
		pkts = append(pkts, splitTS(t, m.WriteAVCC(int64(i*16), avccSample(payload), avcC, i == 0))...)
	}
	lastCC := map[uint16]byte{}
	seen := map[uint16]bool{}
	var lastPCRMs int64 = -1
	pcrCount := 0
	for _, p := range pkts {
		if seen[p.pid] {
			if p.cc != (lastCC[p.pid]+1)&0x0F {
				t.Fatalf("PID %#x continuity counter jumped from %d to %d", p.pid, lastCC[p.pid], p.cc)
			}
		}
		seen[p.pid] = true
		lastCC[p.pid] = p.cc
		if p.hasPCR {
			if p.pid != pidVideo {
				t.Fatalf("PCR on PID %#x, want the video PID", p.pid)
			}
			base := int64(p.pcr>>15) / 90
			ext := p.pcr & 0x1FF
			reserved := (p.pcr >> 9) & 0x3F
			if ext != 0 || reserved != 0x3F {
				t.Fatalf("PCR extension %d / reserved %#x, want 0 / 0x3F", ext, reserved)
			}
			if base <= lastPCRMs && pcrCount > 0 {
				t.Fatalf("PCR went backwards: %d after %d", base, lastPCRMs)
			}
			lastPCRMs = base
			pcrCount++
		}
	}
	if pcrCount < 20 {
		t.Fatalf("only %d PCRs across a second of 16 ms frames", pcrCount)
	}
	// PAT and PMT repeat during a long stream without a keyframe.
	pats, pmts := 0, 0
	for _, p := range pkts {
		switch p.pid {
		case pidPAT:
			pats++
		case pidPMT:
			pmts++
		}
	}
	if pats < 2 || pmts < 2 {
		t.Fatalf("PSI tables repeated %d/%d times in a second, want at least twice", pats, pmts)
	}
}

func TestPTSWrapsAt33Bits(t *testing.T) {
	m := New()
	avcC := testAVCC([]byte{0x67, 0x42}, []byte{0x68, 0xCE})
	// 26.5 hours in ms crosses the 33-bit 90 kHz wrap (95443.717 s).
	ptsMs := int64(95443717 + 100)
	units := pesUnits(t, splitTS(t, m.WriteAVCC(ptsMs, avccSample([]byte{0x65, 1}), avcC, true)), pidVideo)
	if len(units) != 1 {
		t.Fatalf("got %d units", len(units))
	}
	want := (uint64(ptsMs) * 90) & (1<<33 - 1)
	if units[0].pts != want {
		t.Fatalf("PTS = %d after wrap, want %d", units[0].pts, want)
	}
}

func TestInvalidInputsAreSkipped(t *testing.T) {
	m := New()
	if out := m.WriteAVCC(0, avccSample([]byte{0x65, 1}), nil, true); out != nil {
		t.Fatal("missing avcC produced packets")
	}
	if out := m.WriteAVCC(0, avccSample([]byte{0x65, 1}), []byte{1, 0x42, 0, 0x1E, 0xFF, 0}, true); out != nil {
		t.Fatal("truncated avcC produced packets")
	}
	avcC := testAVCC([]byte{0x67, 0x42}, []byte{0x68, 0xCE})
	if out := m.WriteAVCC(0, []byte{0, 0, 0, 10, 0x65}, avcC, true); out != nil {
		t.Fatal("sample whose NAL length exceeds the buffer produced packets")
	}
	if out := m.WriteAAC(0, []byte{1, 2}, []byte{0x11}); out != nil {
		t.Fatal("missing AudioSpecificConfig produced packets")
	}
	if out := m.WriteAAC(0, make([]byte, 0x2000), []byte{0x11, 0x90}); out != nil {
		t.Fatal("oversized ADTS frame produced packets")
	}
}

func BenchmarkMuxerVideo(b *testing.B) {
	for _, tc := range []struct {
		name string
		size int
		key  bool
	}{
		{"P60KB", 60 << 10, false},
		{"IDR1MB", 1 << 20, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			m := New()
			avcC := testAVCC([]byte{0x67, 0x42, 0x00, 0x1E}, []byte{0x68, 0xCE})
			nal := make([]byte, tc.size)
			nal[0] = 0x41
			if tc.key {
				nal[0] = 0x65
			}
			sample := avccSample(nal)
			b.SetBytes(int64(len(sample)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if out := m.WriteAVCC(int64(i*16), sample, avcC, tc.key); len(out) == 0 {
					b.Fatal("no output")
				}
			}
		})
	}
}

func BenchmarkMuxerAudio(b *testing.B) {
	m := New()
	asc := []byte{0x11, 0x90}
	raw := make([]byte, 4096)
	// Prime the video path so the audio packets carry no PCR or tables.
	m.WriteAVCC(0, avccSample([]byte{0x65, 1}), testAVCC([]byte{0x67, 0x42}, []byte{0x68, 0xCE}), true)
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if out := m.WriteAAC(int64(i*21), raw, asc); len(out) == 0 {
			b.Fatal("no output")
		}
	}
}

// TestPMTVersionChangesWithItsStreams checks that a receiver tracking the
// table version notices the video stream joining an audio-only program.
func TestPMTVersionChangesWithItsStreams(t *testing.T) {
	m := New()
	version := func(out []byte, pid uint16) int {
		t.Helper()
		for _, p := range splitTS(t, out) {
			if p.pid == pid {
				s := section(t, p)
				if s[5]&0xC1 != 0xC1 {
					t.Fatalf("PID %#x version byte = %#x, want the reserved and current_next bits set", pid, s[5])
				}
				return int(s[5]>>1) & 0x1F
			}
		}
		t.Fatalf("no table on PID %#x", pid)
		return 0
	}
	asc := []byte{0x11, 0x90}
	avcC := testAVCC([]byte{0x67, 0x42, 0x00, 0x1E}, []byte{0x68, 0xCE})
	key := avccSample([]byte{0x65, 0x88, 0x84, 0x21})

	if v := version(m.WriteAAC(0, []byte{1, 2, 3}, asc), pidPMT); v != 0 {
		t.Fatalf("first PMT version = %d, want 0", v)
	}
	if v := version(m.WriteAAC(tablesPeriodMs, []byte{1, 2, 3}, asc), pidPMT); v != 0 {
		t.Fatalf("repeated PMT version = %d, want 0", v)
	}
	out := m.WriteAVCC(tablesPeriodMs+10, key, avcC, true)
	if v := version(out, pidPMT); v != 1 {
		t.Fatalf("PMT version after video joined = %d, want 1", v)
	}
	if v := version(out, pidPAT); v != 0 {
		t.Fatalf("PAT version = %d, want 0: its content did not change", v)
	}
	if v := version(m.WriteAVCC(tablesPeriodMs+50, key, avcC, true), pidPMT); v != 1 {
		t.Fatalf("repeated PMT version = %d, want 1", v)
	}
}
