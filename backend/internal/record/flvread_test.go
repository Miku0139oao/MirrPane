package record

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func TestFLVReaderRoundTripsTheLiveWriters(t *testing.T) {
	avcC := []byte{1, 0x42, 0x00, 0x1E, 0xFF, 0xE1, 0, 0}
	asc := []byte{0x11, 0x90}
	var stream []byte
	stream = append(stream, FLVFileHeader(true, true)...)
	stream = append(stream, FLVMetadataTag(FLVMetadata{Width: 1280, Height: 720, HasVideo: true, HasAudio: true, AudioSampleRate: 48000, AudioChannels: 2})...)
	stream = append(stream, FLVVideoConfigTag(0, avcC)...)
	stream = append(stream, FLVVideoTag(0, true, []byte{0, 0, 0, 2, 0x65, 0x88}, 0)...)
	stream = append(stream, FLVAudioConfigTag(0, asc)...)
	stream = append(stream, FLVAudioTag(23, []byte{0x21, 0x10})...)
	stream = append(stream, FLVVideoTag(33, false, []byte{0, 0, 0, 2, 0x41, 0x9A}, 0)...)

	r, err := NewFLVReader(bytes.NewReader(stream))
	if err != nil {
		t.Fatalf("NewFLVReader: %v", err)
	}
	var tags []FLVTag
	for {
		tag, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		tags = append(tags, tag)
	}
	if len(tags) != 6 {
		t.Fatalf("read %d tags, want 6", len(tags))
	}
	if tags[0].Type != FLVTagScript || tags[0].Timestamp != 0 {
		t.Fatalf("first tag = %+v, want the metadata script tag", tags[0])
	}
	if tags[1].Type != FLVTagVideo || tags[1].Timestamp != 0 || !bytes.Equal(tags[1].Data, append([]byte{0x17, 0, 0, 0, 0}, avcC...)) {
		t.Fatalf("video config tag = % x", tags[1].Data)
	}
	if tags[2].Type != FLVTagVideo || tags[2].Timestamp != 0 || !bytes.Equal(tags[2].Data, []byte{0x17, 0x01, 0, 0, 0, 0, 0, 0, 2, 0x65, 0x88}) {
		t.Fatalf("keyframe tag = % x", tags[2].Data)
	}
	if tags[3].Type != FLVTagAudio || !bytes.Equal(tags[3].Data, append([]byte{0xAF, 0}, asc...)) {
		t.Fatalf("audio config tag = % x", tags[3].Data)
	}
	if tags[4].Type != FLVTagAudio || tags[4].Timestamp != 23 || !bytes.Equal(tags[4].Data, []byte{0xAF, 0x01, 0x21, 0x10}) {
		t.Fatalf("audio tag = %+v", tags[4])
	}
	if tags[5].Type != FLVTagVideo || tags[5].Timestamp != 33 || !bytes.Equal(tags[5].Data, []byte{0x27, 0x01, 0, 0, 0, 0, 0, 0, 2, 0x41, 0x9A}) {
		t.Fatalf("inter frame tag = %+v", tags[5])
	}
}

func TestFLVReaderRejectsBadHeadersAndTruncation(t *testing.T) {
	if _, err := NewFLVReader(bytes.NewReader([]byte("NOPE"))); err == nil {
		t.Fatal("non-FLV data was accepted")
	}
	bad := FLVFileHeader(true, true)
	bad[5], bad[6], bad[7], bad[8] = 0xFF, 0xFF, 0xFF, 0xFF
	if _, err := NewFLVReader(bytes.NewReader(bad)); err == nil {
		t.Fatal("an absurd header offset was accepted")
	}
	// A header followed by a tag cut short reports an unexpected EOF rather
	// than looping forever.
	stream := append(FLVFileHeader(true, true), 0x09, 0, 0, 100, 0, 0, 0, 0, 0, 0, 0, 1, 2, 3)
	r, err := NewFLVReader(bytes.NewReader(stream))
	if err != nil {
		t.Fatalf("NewFLVReader: %v", err)
	}
	if _, err := r.Next(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated tag error = %v, want io.ErrUnexpectedEOF", err)
	}
	// An unknown tag type is an error, not silently skipped.
	stream = append(FLVFileHeader(true, true), 0x07, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)
	r, err = NewFLVReader(bytes.NewReader(stream))
	if err != nil {
		t.Fatalf("NewFLVReader: %v", err)
	}
	if _, err := r.Next(); err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("unknown tag type error = %v, want a format error", err)
	}
}

// NextInto reuses its data buffer across tags: the second tag overwrites the
// first one's bytes, so the caller must consume each tag before reading the
// next.
func TestFLVReaderNextIntoReusesBuffer(t *testing.T) {
	var stream []byte
	stream = append(stream, FLVFileHeader(true, true)...)
	stream = append(stream, FLVAudioTag(0, []byte{1, 2, 3})...)
	stream = append(stream, FLVAudioTag(23, []byte{4, 5, 6})...)
	r, err := NewFLVReader(bytes.NewReader(stream))
	if err != nil {
		t.Fatalf("NewFLVReader: %v", err)
	}
	var tag FLVTag
	if err := r.NextInto(&tag); err != nil {
		t.Fatalf("NextInto 1: %v", err)
	}
	if tag.Type != FLVTagAudio || tag.Timestamp != 0 || !bytes.Equal(tag.Data, []byte{0xAF, 0x01, 1, 2, 3}) {
		t.Fatalf("tag 1 = %+v", tag)
	}
	first := tag.Data
	if err := r.NextInto(&tag); err != nil {
		t.Fatalf("NextInto 2: %v", err)
	}
	if tag.Timestamp != 23 || !bytes.Equal(tag.Data, []byte{0xAF, 0x01, 4, 5, 6}) {
		t.Fatalf("tag 2 = %+v", tag)
	}
	if &first[0] != &tag.Data[0] {
		t.Fatal("NextInto allocated a new buffer for a same-sized tag")
	}
	if err := r.NextInto(&tag); !errors.Is(err, io.EOF) {
		t.Fatalf("NextInto at end: err = %v, want io.EOF", err)
	}
}

func BenchmarkFLVReaderNextInto(b *testing.B) {
	var stream []byte
	stream = append(stream, FLVFileHeader(true, true)...)
	payload := make([]byte, 64<<10)
	for i := 0; i < 30; i++ {
		payload[0] = byte(i)
		stream = append(stream, FLVAudioTag(uint32(i), payload)...)
	}
	r, err := NewFLVReader(bytes.NewReader(stream))
	if err != nil {
		b.Fatal(err)
	}
	var tag FLVTag
	b.SetBytes(int64(len(stream)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i > 0 {
			r, _ = NewFLVReader(bytes.NewReader(stream))
		}
		for {
			if err := r.NextInto(&tag); err != nil {
				break
			}
		}
	}
}
