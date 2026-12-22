// Package mpegts muxes H.264 (AVC) video and AAC audio into an MPEG-2
// transport stream: the payload SRT and other broadcast-style receivers
// expect. It carries the same elementary streams as the FLV live output —
// AVCC samples and raw AAC access units — and converts them to Annex-B
// access units with an access unit delimiter and ADTS frames, the forms
// transport stream decoders require.
package mpegts

import (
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
}

// New returns a muxer positioned at the start of a stream.
func New() *Muxer { return &Muxer{} }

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
	naluLen, sps, pps, ok := parseAVCC(avcC)
	if !ok {
		return nil
	}
	au := make([]byte, 0, len(sample)+len(sps)+len(pps)+32)
	// Access unit delimiter: primary_pic_type 7 (any slice type).
	au = append(au, 0, 0, 0, 1, 0x09, 0xF0)
	if keyframe {
		for _, nal := range sps {
			au = appendAnnexB(au, nal)
		}
		for _, nal := range pps {
			au = appendAnnexB(au, nal)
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
		au = appendAnnexB(au, sample[off:off+n])
		off += n
		nals++
	}
	if nals == 0 {
		return nil
	}

	wasAudioOnly := m.audioOnly && m.tablesSent
	m.haveVideo = true
	m.audioOnly = false

	var out []byte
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
	pes := appendPES(nil, streamIDVideo, ptsMs, au, true)
	out = appendPESPackets(out, pidVideo, &m.videoCC, pes, pcrMs, withPCR)
	if withPCR {
		m.havePCR = true
		m.lastPCRMs = pcrMs
	}
	return out
}

// WriteAAC muxes one raw AAC access unit, wrapped in an ADTS header built
// from the AudioSpecificConfig the encoder announced (the FLV AAC sequence
// header payload). ptsMs is the presentation time in milliseconds.
func (m *Muxer) WriteAAC(ptsMs int64, raw, asc []byte) []byte {
	if ptsMs < 0 {
		ptsMs = 0
	}
	adts, ok := adtsHeader(asc, len(raw))
	if !ok {
		return nil
	}
	frame := make([]byte, 0, len(adts)+len(raw))
	frame = append(frame, adts...)
	frame = append(frame, raw...)

	if !m.haveVideo && !m.tablesSent {
		// Nothing has been muxed yet: this is an audio-only stream (an AirPlay
		// audio session) until a picture arrives.
		m.audioOnly = true
	}
	var out []byte
	if !m.tablesSent || ptsMs < m.lastTablesMs || ptsMs-m.lastTablesMs >= tablesPeriodMs {
		out = m.appendTables(out, ptsMs)
	}
	pes := appendPES(nil, streamIDAudio, ptsMs, frame, false)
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
		if withPCR {
			m.havePCR = true
			m.lastPCRMs = pcrMs
		}
		return out
	}
	return appendPESPackets(out, pidAudio, &m.audioCC, pes, 0, false)
}

// appendTables appends PAT and PMT sections for the current stream shape.
func (m *Muxer) appendTables(out []byte, ptsMs int64) []byte {
	pcrPID := pidVideo
	var streams []byte
	if m.audioOnly && !m.haveVideo {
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
		byte(programNumber>>8), byte(programNumber), 0xC1, 0x00, 0x00,
		byte(0xE0|pcrPID>>8), byte(pcrPID&0xFF), 0xF0, 0x00)
	pmt = append(pmt, streams...)
	pmt = appendCRC(pmt)

	out = appendPSIPacket(out, pidPAT, &m.patCC, pat)
	out = appendPSIPacket(out, pidPMT, &m.pmtCC, pmt)
	m.tablesSent = true
	m.lastTablesMs = ptsMs
	return out
}

// appendPSIPacket packetizes one PSI section into a single TS packet.
func appendPSIPacket(out []byte, pid uint16, cc *byte, section []byte) []byte {
	pkt := make([]byte, tsPacketSize)
	pkt[0] = 0x47
	pkt[1] = 0x40 | byte(pid>>8) // payload_unit_start_indicator
	pkt[2] = byte(pid)
	pkt[3] = 0x10 | (*cc & 0x0F) // payload only
	*cc++
	pkt[4] = 0x00 // pointer_field
	n := copy(pkt[5:], section)
	for i := 5 + n; i < tsPacketSize; i++ {
		pkt[i] = 0xFF
	}
	return append(out, pkt...)
}

// appendPES builds a PES packet: start code, stream id, length, PTS only
// (the streams carry no B-frames, so DTS equals PTS) and the elementary
// payload. Video may exceed 65535 bytes, which the length field encodes as 0
// (unbounded); audio always carries its exact length.
func appendPES(dst []byte, streamID byte, ptsMs int64, payload []byte, video bool) []byte {
	pts := (uint64(ptsMs) * 90) & (1<<33 - 1)
	headerLen := 3 + 5 // flag bytes and PES_header_data_length, then the 5 PTS bytes
	pesLen := headerLen + len(payload)
	length := 0
	if !video || pesLen <= 0xFFFF {
		length = pesLen
	}
	dst = append(dst, 0x00, 0x00, 0x01, streamID, byte(length>>8), byte(length))
	flags := byte(0x80) // '10' marker bits
	if video {
		flags |= 0x04 // data_alignment_indicator: the payload starts at an access unit
	}
	dst = append(dst, flags,
		0x80, // PTS only
		0x05, // PES_header_data_length
		0x21|byte((pts>>29)&0x0E),
		byte(pts>>22),
		0x01|byte((pts>>14)&0xFE),
		byte(pts>>7),
		0x01|byte((pts<<1)&0xFE),
	)
	return append(dst, payload...)
}

// appendPESPackets splits a PES packet into TS packets. withPCR places a
// program clock reference in the adaptation field of the first packet.
func appendPESPackets(out []byte, pid uint16, cc *byte, pes []byte, pcrMs int64, withPCR bool) []byte {
	first := true
	for len(pes) > 0 {
		pkt := make([]byte, tsPacketSize)
		pkt[0] = 0x47
		pusi := byte(0)
		if first {
			pusi = 0x40
		}
		pkt[1] = pusi | byte(pid>>8)
		pkt[2] = byte(pid)

		// Adaptation field bytes after the length byte: flags plus 6 PCR bytes
		// when this packet carries a clock reference.
		adapt := []byte(nil)
		if first && withPCR {
			pcr := uint64(pcrMs)*90<<15 | 0x7E00 // reserved 6 bits set, extension 0
			adapt = []byte{0x10,
				byte(pcr >> 40), byte(pcr >> 32), byte(pcr >> 24),
				byte(pcr >> 16), byte(pcr >> 8), byte(pcr),
			}
		}

		// Payload the packet can take: 184 bytes with no adaptation field,
		// otherwise 183 minus the adaptation field length.
		capacity := tsPayload
		if len(adapt) > 0 {
			capacity = tsPayload - 1 - len(adapt)
		}
		take := min(len(pes), capacity)
		if take == tsPayload {
			pkt[3] = 0x10 | (*cc & 0x0F)
			copy(pkt[4:], pes[:take])
		} else {
			pkt[3] = 0x30 | (*cc & 0x0F)
			adaptLen := tsPayload - 1 - take
			pkt[4] = byte(adaptLen)
			n := 0
			if adaptLen > 0 {
				if len(adapt) > 0 {
					n = copy(pkt[5:], adapt)
				} else {
					pkt[5] = 0x00 // adaptation flags: none
					n = 1
				}
				for i := 5 + n; i < 5+adaptLen; i++ {
					pkt[i] = 0xFF // stuffing
				}
			}
			copy(pkt[5+adaptLen:], pes[:take])
		}
		*cc = (*cc + 1) & 0x0F
		out = append(out, pkt...)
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

// adtsHeader builds the seven-byte ADTS header for a raw AAC access unit of
// rawLen bytes from the AudioSpecificConfig. Only AAC-LC and the other
// two-bit profile values are representable; a config that is not returns
// false.
func adtsHeader(asc []byte, rawLen int) ([]byte, bool) {
	if len(asc) < 2 {
		return nil, false
	}
	aot := int(asc[0] >> 3)
	if aot < 1 || aot > 4 {
		return nil, false
	}
	sfIdx := int(asc[0]&0x07)<<1 | int(asc[1]>>7)
	chCfg := int(asc[1]>>3) & 0x0F
	frameLen := 7 + rawLen
	if frameLen > 0x1FFF {
		return nil, false
	}
	h := make([]byte, 7)
	h[0] = 0xFF
	h[1] = 0xF1 // MPEG-4, layer 0, no CRC
	h[2] = byte((aot-1)<<6 | sfIdx<<2 | chCfg>>2)
	h[3] = byte((chCfg&0x03)<<6 | (frameLen>>11)&0x03)
	h[4] = byte((frameLen >> 3) & 0xFF)
	h[5] = byte((frameLen&0x07)<<5 | 0x1F) // buffer fullness high bits: 0x7FF (VBR)
	h[6] = 0xFC                            // buffer fullness low bits and one raw data block
	return h, true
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
