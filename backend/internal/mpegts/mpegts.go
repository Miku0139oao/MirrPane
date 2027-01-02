// Package mpegts muxes H.264 (AVC) video and AAC audio into an MPEG-2
// transport stream: the payload SRT and other broadcast-style receivers
// expect. It carries the same elementary streams as the FLV live output —
// AVCC samples and raw AAC access units — and converts them to Annex-B
// access units with an access unit delimiter and ADTS frames, the forms
// transport stream decoders require.
package mpegts

import (
	"bytes"
	"encoding/binary"
)

const (
	tsPacketSize = 188
	tsPayload    = 184

	pidPAT   = 0x0000
	pidPMT   = 0x1000
	pidVideo = 0x0100
	pidAudio = 0x0101

	programNumber = 1

	streamTypeH264 = 0x1B
	streamTypeAAC  = 0x0F

	streamIDVideo = 0xE0
	streamIDAudio = 0xC0

	// pcrPeriodMs is the longest gap between program clock references carried
	// on the video (or, for an audio-only stream, audio) packets.
	pcrPeriodMs = 40
	// tablesPeriodMs is how often PAT and PMT repeat while the stream runs, so
	// a receiver that joins mid-stream finds the program map quickly. They are
	// also sent before every keyframe.
	tablesPeriodMs = 500
	// pcrLeadMs places the program clock slightly behind the presentation
	// timestamp it rides with, as encoders do: a decoder should see the clock
	// before the picture it times.
	pcrLeadMs = 20
)

// Muxer turns H.264 access units and AAC frames into transport stream packets.
// It is not safe for concurrent use; a stream has one writer.
//
// The muxer reuses its internal buffers: the slice WriteAVCC or WriteAAC
// returns stays valid only until the next call, and the caller writes or
// copies it before then. A steady stream allocates nothing per frame.
type Muxer struct {
	patCC, pmtCC byte
	videoCC      byte
	audioCC      byte
	tablesSent   bool
	lastTablesMs int64
	lastPCRMs    int64
	havePCR      bool
	haveVideo    bool
	audioOnly    bool // first elementary stream was audio and no video arrived

	// pes assembles the PES packet of the current frame (header then
	// payload) and out the transport stream packets returned by the call.
	pes []byte
	out []byte
	// psi caches the PAT and PMT packets for psiShape (-1 unknown, 0 both
	// streams, 1 audio only); their continuity counters are patched per send.
	psi      []byte
	psiShape int8
	// pmtVersion counts changes of the PMT's content, so a receiver that only
	// rereads new versions picks up a stream joining the program.
	pmtVersion byte
	// avcC caches the last parsed AVCDecoderConfigurationRecord: its bytes,
	// the NAL length size and the parameter sets found in it.
	avcC    []byte
	avcCOk  bool
	naluLen int
	sps     [][]byte
	pps     [][]byte
}

// pesHeaderLen is the PES header every packet starts with: the 6-byte start
// code, stream id and length, the 3 flag bytes and the 5 PTS bytes.
const pesHeaderLen = 14

// pesHeaderZero reserves pesHeaderLen zero bytes that fillPESHeader fills in
// once the payload length is known.
var pesHeaderZero [pesHeaderLen]byte

// New returns a muxer positioned at the start of a stream.
func New() *Muxer { return &Muxer{psiShape: -1} }

// WriteAVCC muxes one AVC access unit, given as an AVCC sample (NAL units
// prefixed with big-endian lengths) and the stream's AVCDecoderConfigurationRecord
// (the FLV AVC sequence header payload, also the avcC box). A keyframe access
// unit carries the parameter sets from the configuration record ahead of its
// slices; every access unit opens with an access unit delimiter. ptsMs is the
// presentation time in milliseconds from the start of the stream.
func (m *Muxer) WriteAVCC(ptsMs int64, sample, avcC []byte, keyframe bool) []byte {
	if ptsMs < 0 {
		ptsMs = 0
	}
	naluLen, sps, pps, ok := m.parseConfig(avcC)
	if !ok {
		return nil
	}
	// The PES header is reserved first and filled in once the access unit's
	// length is known, so the Annex-B access unit is built in place with no
	// intermediate copy.
	pes := append(m.pes[:0], pesHeaderZero[:]...)
	// Access unit delimiter: primary_pic_type 7 (any slice type).
	pes = append(pes, 0, 0, 0, 1, 0x09, 0xF0)
	if keyframe {
		for _, nal := range sps {
			pes = appendAnnexB(pes, nal)
		}
		for _, nal := range pps {
			pes = appendAnnexB(pes, nal)
		}
	}
	nals := 0
	for off := 0; off+naluLen <= len(sample); {
		n := 0
		for i := 0; i < naluLen; i++ {
			n = n<<8 | int(sample[off+i])
		}
		off += naluLen
		if n == 0 || off+n > len(sample) {
			break
		}
		pes = appendAnnexB(pes, sample[off:off+n])
		off += n
		nals++
	}
	if nals == 0 {
		m.pes = pes[:0]
		return nil
	}
	fillPESHeader(pes[:pesHeaderLen], streamIDVideo, ptsMs, len(pes)-pesHeaderLen, true)
	m.pes = pes

	wasAudioOnly := m.audioOnly && m.tablesSent
	m.haveVideo = true
	m.audioOnly = false

	out := m.out[:0]
	if !m.tablesSent || wasAudioOnly || keyframe || ptsMs < m.lastTablesMs || ptsMs-m.lastTablesMs >= tablesPeriodMs {
		out = m.appendTables(out, ptsMs)
	}
	withPCR := !m.havePCR || ptsMs-m.lastPCRMs >= pcrPeriodMs || keyframe
	pcrMs := ptsMs - pcrLeadMs
	if pcrMs < 0 {
		pcrMs = 0
	}
	if m.havePCR && pcrMs < m.lastPCRMs {
		pcrMs = m.lastPCRMs
	}
	out = appendPESPackets(out, pidVideo, &m.videoCC, pes, pcrMs, withPCR)
	m.out = out
	if withPCR {
		m.havePCR = true
		m.lastPCRMs = pcrMs
	}
	return out
}

// parseConfig returns the NAL length size and parameter sets of avcC, reusing
// the last parse while the configuration record is unchanged (it almost
// never is). The cached slices alias the muxer's own copy of avcC.
func (m *Muxer) parseConfig(avcC []byte) (naluLen int, sps, pps [][]byte, ok bool) {
	if m.avcCOk && bytes.Equal(m.avcC, avcC) {
		return m.naluLen, m.sps, m.pps, true
	}
	m.avcCOk = false
	if _, _, _, ok := parseAVCC(avcC); !ok {
		return 0, nil, nil, false
	}
	m.avcC = append(m.avcC[:0], avcC...)
	m.naluLen, m.sps, m.pps, m.avcCOk = parseAVCC(m.avcC)
	if !m.avcCOk {
		return 0, nil, nil, false
	}
	return m.naluLen, m.sps, m.pps, true
}

// WriteAAC muxes one raw AAC access unit, wrapped in an ADTS header built
// from the AudioSpecificConfig the encoder announced (the FLV AAC sequence
// header payload). ptsMs is the presentation time in milliseconds.
func (m *Muxer) WriteAAC(ptsMs int64, raw, asc []byte) []byte {
	if ptsMs < 0 {
		ptsMs = 0
	}
	pes := append(m.pes[:0], pesHeaderZero[:]...)
	var adts [7]byte
	if !adtsHeader(&adts, asc, len(raw)) {
		m.pes = pes[:0]
		return nil
	}
	pes = append(pes, adts[:]...)
	pes = append(pes, raw...)
	fillPESHeader(pes[:pesHeaderLen], streamIDAudio, ptsMs, len(pes)-pesHeaderLen, false)
	m.pes = pes

	if !m.haveVideo && !m.tablesSent {
		// Nothing has been muxed yet: this is an audio-only stream (an AirPlay
		// audio session) until a picture arrives.
		m.audioOnly = true
	}
	out := m.out[:0]
	if !m.tablesSent || ptsMs < m.lastTablesMs || ptsMs-m.lastTablesMs >= tablesPeriodMs {
		out = m.appendTables(out, ptsMs)
	}
	if m.audioOnly {
		withPCR := !m.havePCR || ptsMs-m.lastPCRMs >= pcrPeriodMs
		pcrMs := ptsMs - pcrLeadMs
		if pcrMs < 0 {
			pcrMs = 0
		}
		if m.havePCR && pcrMs < m.lastPCRMs {
			pcrMs = m.lastPCRMs
		}
		out = appendPESPackets(out, pidAudio, &m.audioCC, pes, pcrMs, withPCR)
		m.out = out
		if withPCR {
			m.havePCR = true
			m.lastPCRMs = pcrMs
		}
		return out
	}
	out = appendPESPackets(out, pidAudio, &m.audioCC, pes, 0, false)
	m.out = out
	return out
}

// appendTables appends PAT and PMT sections for the current stream shape,
// rebuilding them only when the shape changes and patching the continuity
// counters of the cached packets otherwise.
func (m *Muxer) appendTables(out []byte, ptsMs int64) []byte {
	shape := int8(0)
	if m.audioOnly && !m.haveVideo {
		shape = 1
	}
	if m.psiShape != shape || len(m.psi) != 2*tsPacketSize {
		if m.psiShape >= 0 && m.psiShape != shape {
			m.pmtVersion = (m.pmtVersion + 1) & 0x1F
		}
		m.psi = m.buildTables(shape == 1)
		m.psiShape = shape
	}
	start := len(out)
	out = append(out, m.psi...)
	out[start+3] = 0x10 | (m.patCC & 0x0F)
	m.patCC++
	out[start+tsPacketSize+3] = 0x10 | (m.pmtCC & 0x0F)
	m.pmtCC++
	m.tablesSent = true
	m.lastTablesMs = ptsMs
	return out
}

// buildTables builds the PAT and PMT packets (continuity counter 0) for the
// stream shape.
func (m *Muxer) buildTables(audioOnly bool) []byte {
	pcrPID := pidVideo
	var streams []byte
	if audioOnly {
		pcrPID = pidAudio
		streams = []byte{
			streamTypeAAC, byte(0xE0 | pidAudio>>8), byte(pidAudio & 0xFF), 0xF0, 0x00,
		}
	} else {
		streams = []byte{
			streamTypeH264, byte(0xE0 | pidVideo>>8), byte(pidVideo & 0xFF), 0xF0, 0x00,
			streamTypeAAC, byte(0xE0 | pidAudio>>8), byte(pidAudio & 0xFF), 0xF0, 0x00,
		}
	}

	// PAT: one program, program 1 maps to the PMT PID.
	pat := make([]byte, 0, 16)
	pat = append(pat, 0x00, 0xB0, 0x0D, 0x00, 0x01, 0xC1, 0x00, 0x00)
	pat = append(pat, byte(programNumber>>8), byte(programNumber),
		byte(0xE0|pidPMT>>8), byte(pidPMT&0xFF))
	pat = appendCRC(pat)

	// PMT: program 1, PCR on the first elementary stream, no program
	// descriptors, one descriptor-less entry per stream.
	sectionLen := 9 + len(streams) + 4
	pmt := make([]byte, 0, 3+sectionLen)
	pmt = append(pmt, 0x02, byte(0xB0|sectionLen>>8), byte(sectionLen),
		byte(programNumber>>8), byte(programNumber), 0xC1|m.pmtVersion<<1, 0x00, 0x00,
		byte(0xE0|pcrPID>>8), byte(pcrPID&0xFF), 0xF0, 0x00)
	pmt = append(pmt, streams...)
	pmt = appendCRC(pmt)

	var patCC, pmtCC byte
	out := make([]byte, 0, 2*tsPacketSize)
	out = appendPSIPacket(out, pidPAT, &patCC, pat)
	out = appendPSIPacket(out, pidPMT, &pmtCC, pmt)
	return out
}

// appendPSIPacket packetizes one PSI section into a single TS packet.
func appendPSIPacket(out []byte, pid uint16, cc *byte, section []byte) []byte {
	out = append(out, 0x47, 0x40|byte(pid>>8), byte(pid), 0x10|(*cc&0x0F), 0x00)
	*cc++
	// The 4-byte header and the pointer field leave 183 bytes of payload.
	start := len(out)
	n := min(len(section), tsPayload-1)
	out = append(out, section[:n]...)
	for len(out)-start < tsPayload-1 {
		out = append(out, 0xFF)
	}
	return out
}

// fillPESHeader writes the 14-byte PES header into h (len pesHeaderLen) for a
// payload of payloadLen bytes: start code, stream id, length, flags and PTS
// only (the streams carry no B-frames, so DTS equals PTS). Video may exceed
// 65535 bytes, which the length field encodes as 0 (unbounded); audio always
// carries its exact length.
func fillPESHeader(h []byte, streamID byte, ptsMs int64, payloadLen int, video bool) {
	pts := (uint64(ptsMs) * 90) & (1<<33 - 1)
	headerLen := 3 + 5 // flag bytes and PES_header_data_length, then the 5 PTS bytes
	pesLen := headerLen + payloadLen
	length := 0
	if !video || pesLen <= 0xFFFF {
		length = pesLen
	}
	h[0], h[1], h[2], h[3], h[4], h[5] = 0x00, 0x00, 0x01, streamID, byte(length>>8), byte(length)
	flags := byte(0x80) // '10' marker bits
	if video {
		flags |= 0x04 // data_alignment_indicator: the payload starts at an access unit
	}
	h[6] = flags
	h[7] = 0x80 // PTS only
	h[8] = 0x05 // PES_header_data_length
	h[9] = 0x21 | byte((pts>>29)&0x0E)
	h[10] = byte(pts >> 22)
	h[11] = 0x01 | byte((pts>>14)&0xFE)
	h[12] = byte(pts >> 7)
	h[13] = 0x01 | byte((pts<<1)&0xFE)
}

// appendPESPackets splits a PES packet into TS packets. withPCR places a
// program clock reference in the adaptation field of the first packet.
func appendPESPackets(out []byte, pid uint16, cc *byte, pes []byte, pcrMs int64, withPCR bool) []byte {
	first := true
	for len(pes) > 0 {
		pusi := byte(0)
		if first {
			pusi = 0x40
		}
		// Adaptation field bytes after the length byte: flags plus 6 PCR bytes
		// when this packet carries a clock reference.
		hasPCR := first && withPCR

		// Payload the packet can take: 184 bytes with no adaptation field,
		// otherwise 183 minus the adaptation field length (7 with a PCR).
		capacity := tsPayload
		if hasPCR {
			capacity = tsPayload - 1 - 7
		}
		take := min(len(pes), capacity)
		out = append(out, 0x47, pusi|byte(pid>>8), byte(pid))
		if take == tsPayload {
			out = append(out, 0x10|(*cc&0x0F))
			out = append(out, pes[:take]...)
		} else {
			out = append(out, 0x30|(*cc&0x0F))
			adaptLen := tsPayload - 1 - take
			out = append(out, byte(adaptLen))
			if adaptLen > 0 {
				if hasPCR {
					pcr := uint64(pcrMs)*90<<15 | 0x7E00 // reserved 6 bits set, extension 0
					out = append(out, 0x10,
						byte(pcr>>40), byte(pcr>>32), byte(pcr>>24),
						byte(pcr>>16), byte(pcr>>8), byte(pcr))
					for i := 7; i < adaptLen; i++ {
						out = append(out, 0xFF) // stuffing
					}
				} else {
					out = append(out, 0x00) // adaptation flags: none
					for i := 1; i < adaptLen; i++ {
						out = append(out, 0xFF) // stuffing
					}
				}
			}
			out = append(out, pes[:take]...)
		}
		*cc = (*cc + 1) & 0x0F
		pes = pes[take:]
		first = false
	}
	return out
}

// appendAnnexB appends one NAL unit with a four-byte start code.
func appendAnnexB(dst, nal []byte) []byte {
	dst = append(dst, 0, 0, 0, 1)
	return append(dst, nal...)
}

// parseAVCC extracts the NAL length size and the parameter sets from an
// AVCDecoderConfigurationRecord (ISO/IEC 14496-15 avcC).
func parseAVCC(avcC []byte) (naluLen int, sps, pps [][]byte, ok bool) {
	if len(avcC) < 7 || avcC[0] != 1 {
		return 0, nil, nil, false
	}
	naluLen = int(avcC[4]&0x03) + 1
	if naluLen == 3 {
		return 0, nil, nil, false
	}
	numSPS := int(avcC[5] & 0x1F)
	off := 6
	read := func(count int) ([][]byte, bool) {
		list := make([][]byte, 0, count)
		for i := 0; i < count; i++ {
			if off+2 > len(avcC) {
				return nil, false
			}
			n := int(binary.BigEndian.Uint16(avcC[off : off+2]))
			off += 2
			if n == 0 || off+n > len(avcC) {
				return nil, false
			}
			list = append(list, avcC[off:off+n])
			off += n
		}
		return list, true
	}
	var good bool
	if sps, good = read(numSPS); !good || len(sps) == 0 {
		return 0, nil, nil, false
	}
	if off >= len(avcC) {
		return 0, nil, nil, false
	}
	numPPS := int(avcC[off])
	off++
	if pps, good = read(numPPS); !good || len(pps) == 0 {
		return 0, nil, nil, false
	}
	return naluLen, sps, pps, true
}

// adtsHeader fills the seven-byte ADTS header in h for a raw AAC access unit
// of rawLen bytes from the AudioSpecificConfig. Only AAC-LC and the other
// two-bit profile values are representable; a config that is not returns
// false.
func adtsHeader(h *[7]byte, asc []byte, rawLen int) bool {
	if len(asc) < 2 {
		return false
	}
	aot := int(asc[0] >> 3)
	if aot < 1 || aot > 4 {
		return false
	}
	sfIdx := int(asc[0]&0x07)<<1 | int(asc[1]>>7)
	chCfg := int(asc[1]>>3) & 0x0F
	frameLen := 7 + rawLen
	if frameLen > 0x1FFF {
		return false
	}
	h[0] = 0xFF
	h[1] = 0xF1 // MPEG-4, layer 0, no CRC
	h[2] = byte((aot-1)<<6 | sfIdx<<2 | chCfg>>2)
	h[3] = byte((chCfg&0x03)<<6 | (frameLen>>11)&0x03)
	h[4] = byte((frameLen >> 3) & 0xFF)
	h[5] = byte((frameLen&0x07)<<5 | 0x1F) // buffer fullness high bits: 0x7FF (VBR)
	h[6] = 0xFC                            // buffer fullness low bits and one raw data block
	return true
}

// appendCRC appends the MPEG-2 CRC-32 (polynomial 0x04C11DB7, no reflection,
// no final xor) that closes a PSI section.
func appendCRC(section []byte) []byte {
	crc := uint32(0xFFFFFFFF)
	for _, b := range section {
		crc ^= uint32(b) << 24
		for i := 0; i < 8; i++ {
			if crc&0x80000000 != 0 {
				crc = crc<<1 ^ 0x04C11DB7
			} else {
				crc <<= 1
			}
		}
	}
	return binary.BigEndian.AppendUint32(section, crc)
}
