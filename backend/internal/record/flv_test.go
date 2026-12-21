package record

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

type flvTagView struct {
	typ      byte
	ts       uint32
	data     []byte
	prevSize uint32
}

// splitFLVTags parses a complete FLV byte stream (file header included) into
// its tags, checking the framing invariants every tag must satisfy.
func splitFLVTags(t *testing.T, stream []byte) []flvTagView {
	t.Helper()
	if len(stream) < 13 {
		t.Fatalf("FLV stream too short: %d bytes", len(stream))
	}
	if string(stream[:3]) != "FLV" || stream[3] != 1 {
		t.Fatalf("bad FLV header: % x", stream[:4])
	}
	if got := binary.BigEndian.Uint32(stream[5:9]); got != 9 {
		t.Fatalf("header size = %d, want 9", got)
	}
	if got := binary.BigEndian.Uint32(stream[9:13]); got != 0 {
		t.Fatalf("PreviousTagSize0 = %d, want 0", got)
	}
	pos := 13
	var tags []flvTagView
	for pos < len(stream) {
		if len(stream)-pos < 11 {
			t.Fatalf("truncated tag header at %d", pos)
		}
		typ := stream[pos]
		size := int(stream[pos+1])<<16 | int(stream[pos+2])<<8 | int(stream[pos+3])
		ts := uint32(stream[pos+4])<<16 | uint32(stream[pos+5])<<8 | uint32(stream[pos+6]) | uint32(stream[pos+7])<<24
		if stream[pos+8] != 0 || stream[pos+9] != 0 || stream[pos+10] != 0 {
			t.Fatalf("tag at %d has a stream id", pos)
		}
		end := pos + 11 + size
		if end+4 > len(stream) {
			t.Fatalf("tag at %d runs past the stream", pos)
		}
		prev := binary.BigEndian.Uint32(stream[end : end+4])
		if prev != uint32(11+size) {
			t.Fatalf("tag at %d PreviousTagSize = %d, want %d", pos, prev, 11+size)
		}
		tags = append(tags, flvTagView{typ: typ, ts: ts, data: stream[pos+11 : end], prevSize: prev})
		pos = end + 4
	}
	return tags
}

func TestFLVFileHeader(t *testing.T) {
	header := FLVFileHeader(true, true)
	if len(header) != 13 {
		t.Fatalf("header length = %d, want 13", len(header))
	}
	if string(header[:3]) != "FLV" || header[3] != 1 || header[4] != 0x05 {
		t.Fatalf("header = % x, want FLV 01 05", header[:5])
	}
	if got := binary.BigEndian.Uint32(header[5:9]); got != 9 {
		t.Fatalf("data offset = %d, want 9", got)
	}
	if got := binary.BigEndian.Uint32(header[9:13]); got != 0 {
		t.Fatalf("PreviousTagSize0 = %d, want 0", got)
	}
	// The FLV header byte is 0x01 for video and 0x04 for audio.
	if FLVFileHeader(true, false)[4] != 0x04 || FLVFileHeader(false, true)[4] != 0x01 {
		t.Fatal("audio/video flags wrong")
	}
	if FLVFileHeader(false, false)[4] != 0x00 {
		t.Fatal("empty header flags should be 0")
	}
}

func TestFLVTimestampExtension(t *testing.T) {
	const ts = uint32(0x01020304) // above the 24-bit range, so the extension byte is non-zero
	tag := FLVVideoTag(ts, true, []byte{0, 0, 0, 1, 0x65}, 0)
	if len(tag) < 11 {
		t.Fatalf("tag too short: %d bytes", len(tag))
	}
	// Timestamp: low 24 bits big-endian, then the 8-bit extension.
	if got := tag[4:8]; !bytes.Equal(got, []byte{0x02, 0x03, 0x04, 0x01}) {
		t.Fatalf("timestamp bytes = % x, want 02 03 04 01", got)
	}
	tags := splitFLVTags(t, append(FLVFileHeader(true, true), tag...))
	if len(tags) != 1 || tags[0].ts != ts {
		t.Fatalf("parsed timestamp = %+v, want %#x", tags, ts)
	}
}

func TestFLVTagTooLargeIsDropped(t *testing.T) {
	big := make([]byte, flvMaxTagData+1)
	if tag := FLVVideoTag(0, true, big, 0); tag != nil {
		t.Fatalf("oversized video sample produced a %d-byte tag, want nil", len(tag))
	}
	if tag := FLVAudioTag(0, big); tag != nil {
		t.Fatalf("oversized audio frame produced a %d-byte tag, want nil", len(tag))
	}
	// A payload that just fits still encodes with a full 24-bit size field.
	ok := make([]byte, flvMaxTagData-5)
	tag := FLVVideoTag(0, true, ok, 0)
	if len(tag) != 11+flvMaxTagData+4 {
		t.Fatalf("max-size tag = %d bytes, want %d", len(tag), 11+flvMaxTagData+4)
	}
}

func TestFLVVideoTags(t *testing.T) {
	avcC := []byte{1, 0x64, 0x00, 0x1f, 0xff, 0xe1, 0, 2, 0x67, 0x64}
	sample := []byte{0, 0, 0, 3, 0x65, 0x88, 0x84, 0, 0, 0, 2, 0x41, 0x9a}
	stream := FLVFileHeader(true, true)
	stream = append(stream, FLVVideoConfigTag(120, avcC)...)
	stream = append(stream, FLVVideoTag(120, true, sample, 0)...)
	stream = append(stream, FLVVideoTag(140, false, sample, -5)...)

	tags := splitFLVTags(t, stream)
	if len(tags) != 3 {
		t.Fatalf("tags = %d, want 3", len(tags))
	}
	seq := tags[0]
	if seq.typ != flvTagVideo || seq.ts != 120 {
		t.Fatalf("sequence header tag = %+v", seq)
	}
	if !bytes.Equal(seq.data, append([]byte{0x17, 0x00, 0x00, 0x00, 0x00}, avcC...)) {
		t.Fatalf("sequence header payload = % x", seq.data)
	}
	key := tags[1]
	if key.typ != flvTagVideo || key.ts != 120 {
		t.Fatalf("keyframe tag = %+v", key)
	}
	wantKey := append([]byte{0x17, 0x01, 0x00, 0x00, 0x00}, sample...)
	if !bytes.Equal(key.data, wantKey) {
		t.Fatalf("keyframe payload = % x, want % x", key.data, wantKey)
	}
	inter := tags[2]
	wantInter := append([]byte{0x27, 0x01, 0xff, 0xff, 0xfb}, sample...)
	if inter.ts != 140 || !bytes.Equal(inter.data, wantInter) {
		t.Fatalf("inter payload = % x (ts %d), want % x", inter.data, inter.ts, wantInter)
	}
}

func TestFLVAudioTags(t *testing.T) {
	asc := []byte{0x11, 0x90, 0x56, 0xe5, 0x00}
	stream := FLVFileHeader(true, false)
	stream = append(stream, FLVAudioConfigTag(0, asc)...)
	stream = append(stream, FLVAudioTag(21, []byte{0x21, 0x10, 0x04})...)
	tags := splitFLVTags(t, stream)
	if len(tags) != 2 {
		t.Fatalf("tags = %d, want 2", len(tags))
	}
	if tags[0].typ != flvTagAudio || !bytes.Equal(tags[0].data, append([]byte{0xAF, 0x00}, asc...)) {
		t.Fatalf("audio config tag = %+v", tags[0])
	}
	if tags[1].typ != flvTagAudio || tags[1].ts != 21 || !bytes.Equal(tags[1].data, []byte{0xAF, 0x01, 0x21, 0x10, 0x04}) {
		t.Fatalf("audio tag = %+v", tags[1])
	}
}

// amf0Value is the small subset of AMF0 the metadata tag uses.
type amf0Value struct {
	kind  byte
	num   float64
	boolv bool
	str   string
}

func parseAMF0Metadata(t *testing.T, data []byte) map[string]amf0Value {
	t.Helper()
	readString := func(pos *int) string {
		if *pos+2 > len(data) || data[*pos] != 0x02 {
			t.Fatalf("expected AMF0 string at %d", *pos)
		}
		n := int(binary.BigEndian.Uint16(data[*pos+1 : *pos+3]))
		*pos += 3
		if *pos+n > len(data) {
			t.Fatalf("AMF0 string runs past tag")
		}
		s := string(data[*pos : *pos+n])
		*pos += n
		return s
	}
	pos := 0
	name := readString(&pos)
	if name != "onMetaData" {
		t.Fatalf("script name = %q, want onMetaData", name)
	}
	if data[pos] != 0x08 {
		t.Fatalf("ECMA array marker = %#x, want 8", data[pos])
	}
	count := int(binary.BigEndian.Uint32(data[pos+1 : pos+5]))
	pos += 5
	out := map[string]amf0Value{}
	for i := 0; i < count; i++ {
		// Property names in an AMF0 object carry no type marker.
		if pos+2 > len(data) {
			t.Fatalf("truncated property name at %d", pos)
		}
		n := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		pos += 2
		if pos+n > len(data) {
			t.Fatalf("property name runs past tag")
		}
		key := string(data[pos : pos+n])
		pos += n
		switch data[pos] {
		case 0x00:
			v := math.Float64frombits(binary.BigEndian.Uint64(data[pos+1 : pos+9]))
			pos += 9
			out[key] = amf0Value{kind: 0x00, num: v}
		case 0x01:
			out[key] = amf0Value{kind: 0x01, boolv: data[pos+1] != 0}
			pos += 2
		default:
			t.Fatalf("unexpected AMF0 type %#x for %q", data[pos], key)
		}
	}
	if data[pos] != 0 || data[pos+1] != 0 || data[pos+2] != 9 || pos+3 != len(data) {
		t.Fatalf("metadata does not end with the object end marker: % x", data[pos:])
	}
	return out
}

func TestFLVMetadataTag(t *testing.T) {
	tag := FLVMetadataTag(FLVMetadata{
		Width: 498, Height: 1080, FrameRate: 60,
		HasVideo: true, HasAudio: true, AudioSampleRate: 48000, AudioChannels: 2,
	})
	tags := splitFLVTags(t, append(FLVFileHeader(true, true), tag...))
	if len(tags) != 1 || tags[0].typ != flvTagScript || tags[0].ts != 0 {
		t.Fatalf("metadata tag = %+v", tags)
	}
	meta := parseAMF0Metadata(t, tags[0].data)
	checks := map[string]float64{
		"width": 498, "height": 1080, "framerate": 60, "videocodecid": 7,
		"audiocodecid": 10, "audiosamplerate": 48000, "audiosamplesize": 16, "duration": 0,
	}
	for key, want := range checks {
		v, ok := meta[key]
		if !ok || v.kind != 0x00 || v.num != want {
			t.Fatalf("metadata %q = %+v (present %v), want %v", key, v, ok, want)
		}
	}
	if v := meta["stereo"]; v.kind != 0x01 || !v.boolv {
		t.Fatalf("metadata stereo = %+v, want true", v)
	}
	// A video-only stream omits the audio properties.
	videoOnly := parseAMF0Metadata(t, splitFLVTags(t, append(FLVFileHeader(false, true), FLVMetadataTag(FLVMetadata{Width: 160, Height: 90, HasVideo: true})...))[0].data)
	if _, ok := videoOnly["audiocodecid"]; ok {
		t.Fatalf("video-only metadata has audio properties: %v", videoOnly)
	}
}
