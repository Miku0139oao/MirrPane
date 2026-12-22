package record

import (
	"encoding/binary"
	"math"
)

// FLV container primitives for the live stream the receiver serves to local
// consumers such as OBS. A live FLV stream is a 9-byte file header, the
// initial PreviousTagSize0, and then a sequence of audio, video and script
// tags; the H.264 samples are the same length-prefixed AVC samples the
// Matroska and MP4 writers store, and the AAC frames are raw access units with
// the AudioSpecificConfig in a separate sequence header.

// FLV tag types.
const (
	flvTagAudio  = 8
	flvTagVideo  = 9
	flvTagScript = 18
)

// FLV codec ids written into the onMetaData script tag.
const (
	flvCodecAVC = 7
	flvCodecAAC = 10
)

// FLVFileHeader returns the FLV file header followed by the initial
// PreviousTagSize0: 13 bytes that start every FLV stream. hasAudio and
// hasVideo set the header flags (the FLV header byte is 0x01 for video and
// 0x04 for audio); the data itself decides which tracks exist.
func FLVFileHeader(hasAudio, hasVideo bool) []byte {
	flags := byte(0)
	if hasVideo {
		flags |= 0x01
	}
	if hasAudio {
		flags |= 0x04
	}
	header := make([]byte, 13)
	copy(header, "FLV")
	header[3] = 1 // version
	header[4] = flags
	binary.BigEndian.PutUint32(header[5:9], 9) // header size
	// header[9:13] is PreviousTagSize0, always zero.
	return header
}

// flvMaxTagData is the largest tag body the 24-bit FLV data size can carry.
const flvMaxTagData = 0xffffff

// flvTag appends one complete FLV tag to dst: the 11-byte tag header (type,
// 24-bit data size, 24-bit timestamp plus 8-bit extension, stream id 0), the
// data, and the trailing 32-bit PreviousTagSize. A payload that does not fit
// the 24-bit size field yields nil so callers can skip the tag instead of
// writing a wrapped size.
func flvTag(dst []byte, tagType byte, tsMs uint32, data []byte) []byte {
	if len(data) > flvMaxTagData {
		return nil
	}
	dst = append(dst, tagType,
		byte(len(data)>>16), byte(len(data)>>8), byte(len(data)),
		byte(tsMs>>16), byte(tsMs>>8), byte(tsMs), byte(tsMs>>24),
		0, 0, 0)
	dst = append(dst, data...)
	return binary.BigEndian.AppendUint32(dst, uint32(11+len(data)))
}

// FLVVideoConfigTag returns an AVC sequence header tag carrying the
// AVCDecoderConfigurationRecord (the same avcC Matroska and MP4 store). A
// subscriber must receive it before the first video tag and again whenever
// the configuration changes.
func FLVVideoConfigTag(tsMs uint32, avcC []byte) []byte {
	payload := make([]byte, 0, 5+len(avcC))
	// FrameType 1 (keyframe) | CodecID 7 (AVC); AVCPacketType 0 (sequence
	// header); CompositionTime 0.
	payload = append(payload, 0x17, 0x00, 0x00, 0x00, 0x00)
	payload = append(payload, avcC...)
	return flvTag(nil, flvTagVideo, tsMs, payload)
}

// FLVVideoTag returns one AVC access unit tag from an AVCC sample (NAL units
// prefixed with four-byte big-endian lengths, as AVCCSample produces).
// compositionMs is the presentation offset from the decoding timestamp in
// milliseconds; the low-delay streams MirrPane carries use zero.
func FLVVideoTag(tsMs uint32, keyframe bool, sample []byte, compositionMs int32) []byte {
	if len(sample) > flvMaxTagData-5 {
		return nil
	}
	frameType := byte(2)
	if keyframe {
		frameType = 1
	}
	// One allocation holds the tag header, the 5-byte AVC payload header, the
	// sample and PreviousTagSize; a large opening keyframe is copied once.
	dataLen := 5 + len(sample)
	tag := make([]byte, 11+dataLen+4)
	tag[0] = flvTagVideo
	tag[1], tag[2], tag[3] = byte(dataLen>>16), byte(dataLen>>8), byte(dataLen)
	tag[4], tag[5], tag[6], tag[7] = byte(tsMs>>16), byte(tsMs>>8), byte(tsMs), byte(tsMs>>24)
	// tag[8:11] is the stream id, always zero.
	tag[11] = frameType<<4 | flvCodecAVC
	tag[12] = 0x01 // AVCPacketType: NALU
	c := uint32(compositionMs) & 0xffffff
	tag[13], tag[14], tag[15] = byte(c>>16), byte(c>>8), byte(c)
	copy(tag[16:], sample)
	binary.BigEndian.PutUint32(tag[16+len(sample):], uint32(11+dataLen))
	return tag
}

// FLVVideoTagNALS returns one AVC access unit tag built directly from the
// Annex-B NAL units of an access unit in a single allocation. Parameter sets,
// access unit delimiters and filler are dropped exactly as AVCCSample drops
// them, so the bytes equal FLVVideoTag(tsMs, keyframe, sample, compositionMs)
// with sample from AVCCSample(nals). A unit with no picture data left, or a
// payload too large for the 24-bit tag size, yields nil.
func FLVVideoTagNALS(tsMs uint32, keyframe bool, nals [][]byte, compositionMs int32) []byte {
	size := 0
	for _, nal := range nals {
		if len(nal) == 0 || skipAVCCNAL(nal[0]&0x1f) {
			continue
		}
		size += 4 + len(nal)
	}
	if size == 0 || 5+size > flvMaxTagData {
		return nil
	}
	frameType := byte(2)
	if keyframe {
		frameType = 1
	}
	dataLen := 5 + size
	tag := make([]byte, 0, 11+dataLen+4)
	tag = append(tag, flvTagVideo,
		byte(dataLen>>16), byte(dataLen>>8), byte(dataLen),
		byte(tsMs>>16), byte(tsMs>>8), byte(tsMs), byte(tsMs>>24),
		0, 0, 0,
		frameType<<4|flvCodecAVC, 0x01) // AVCPacketType: NALU
	c := uint32(compositionMs) & 0xffffff
	tag = append(tag, byte(c>>16), byte(c>>8), byte(c))
	for _, nal := range nals {
		if len(nal) == 0 || skipAVCCNAL(nal[0]&0x1f) {
			continue
		}
		tag = binary.BigEndian.AppendUint32(tag, uint32(len(nal)))
		tag = append(tag, nal...)
	}
	return binary.BigEndian.AppendUint32(tag, uint32(11+dataLen))
}

// FLVAudioConfigTag returns an AAC sequence header tag carrying the
// AudioSpecificConfig (the decoder configuration the AAC encoder announces).
func FLVAudioConfigTag(tsMs uint32, audioSpecificConfig []byte) []byte {
	payload := make([]byte, 0, 2+len(audioSpecificConfig))
	// SoundFormat 10 (AAC) | SoundRate 3 | SoundSize 1 | SoundType 1; the
	// spec fixes these bits for AAC; AACPacketType 0 (sequence header).
	payload = append(payload, 0xAF, 0x00)
	payload = append(payload, audioSpecificConfig...)
	return flvTag(nil, flvTagAudio, tsMs, payload)
}

// FLVAudioTag returns one raw AAC access unit tag.
func FLVAudioTag(tsMs uint32, aac []byte) []byte {
	payload := make([]byte, 0, 2+len(aac))
	payload = append(payload, 0xAF, 0x01) // AAC, AACPacketType 1 (raw)
	payload = append(payload, aac...)
	return flvTag(nil, flvTagAudio, tsMs, payload)
}

// FLVMetadata describes the stream for the onMetaData script tag. Zero values
// are omitted from the tag.
type FLVMetadata struct {
	Width, Height   int
	FrameRate       float64
	HasVideo        bool
	HasAudio        bool
	AudioSampleRate int
	AudioChannels   int
}

// FLVMetadataTag returns the onMetaData script tag with the stream's codec,
// size and audio properties. Live streams write duration 0, as the duration
// is unknown while streaming.
func FLVMetadataTag(meta FLVMetadata) []byte {
	body := appendAMF0String(nil, "onMetaData")
	body = append(body, 0x08) // ECMA array
	countPos := len(body)
	body = append(body, 0, 0, 0, 0)
	count := uint32(0)
	num := func(key string, v float64) {
		body = appendAMF0Key(body, key)
		body = append(body, 0x00) // AMF0 number
		body = binary.BigEndian.AppendUint64(body, math.Float64bits(v))
		count++
	}
	boolean := func(key string, v bool) {
		body = appendAMF0Key(body, key)
		body = append(body, 0x01) // AMF0 boolean
		if v {
			body = append(body, 1)
		} else {
			body = append(body, 0)
		}
		count++
	}
	if meta.HasVideo {
		if meta.Width > 0 && meta.Height > 0 {
			num("width", float64(meta.Width))
			num("height", float64(meta.Height))
		}
		if meta.FrameRate > 0 {
			num("framerate", meta.FrameRate)
		}
		num("videocodecid", flvCodecAVC)
	}
	if meta.HasAudio {
		num("audiocodecid", flvCodecAAC)
		if meta.AudioSampleRate > 0 {
			num("audiosamplerate", float64(meta.AudioSampleRate))
		}
		num("audiosamplesize", 16)
		boolean("stereo", meta.AudioChannels != 1)
	}
	num("duration", 0)
	body = append(body, 0, 0, 9) // object end marker
	binary.BigEndian.PutUint32(body[countPos:], count)
	return flvTag(nil, flvTagScript, 0, body)
}

// appendAMF0String appends an AMF0 string value (type 2, 16-bit length, UTF-8
// bytes).
func appendAMF0String(dst []byte, s string) []byte {
	dst = append(dst, 0x02)
	return appendAMF0Key(dst, s)
}

// appendAMF0Key appends an AMF0 object property name: a 16-bit length and the
// UTF-8 bytes, without a type marker (only values carry one).
func appendAMF0Key(dst []byte, s string) []byte {
	dst = binary.BigEndian.AppendUint16(dst, uint16(len(s)))
	return append(dst, s...)
}
