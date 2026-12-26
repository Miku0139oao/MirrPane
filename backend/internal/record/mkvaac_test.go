package record

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Matroska element IDs the AAC track assertions look for.
const (
	tidCodecDelay      = 0x56aa
	tidDefaultDuration = 0x23e383
	tidBlockGroup      = 0xa0
	tidBlock           = 0xa1
	tidBlockDuration   = 0x9b
	tidDiscardPadding  = 0x75a2
)

// testAACSpec is the AAC-LC track an MP4 recording's work file carries.
func testAACSpec() *AudioSpec {
	return &AudioSpec{
		Codec:               AudioAAC,
		SampleRate:          48000,
		Channels:            2,
		AudioSpecificConfig: []byte{0x11, 0x90},
		EncoderDelay:        1024,
		FrameSamples:        1024,
	}
}

func elemSint(t *testing.T, e tElem) int64 {
	t.Helper()
	if len(e.data) == 0 || len(e.data) > 8 {
		t.Fatalf("element 0x%x has %d-byte sint", e.id, len(e.data))
	}
	v := int64(int8(e.data[0]))
	for _, b := range e.data[1:] {
		v = v<<8 | int64(b)
	}
	return v
}

// aacBlocks collects SimpleBlocks and the Block of every BlockGroup in file
// order, returning the DiscardPadding of grouped blocks too.
type aacGotBlock struct {
	track     int
	ts        int64
	data      []byte
	discardNs int64
	grouped   bool
}

func collectAllBlocks(t *testing.T, clusters []tElem) []aacGotBlock {
	t.Helper()
	var blocks []aacGotBlock
	for _, c := range clusters {
		kids := children(t, c)
		base := int64(childUint(t, kids, tidTimestamp))
		for _, kid := range kids {
			switch kid.id {
			case tidSimpleBlock:
				if len(kid.data) < 4 {
					t.Fatalf("short SimpleBlock: %x", kid.data)
				}
				blocks = append(blocks, aacGotBlock{
					track: int(kid.data[0] & 0x7f),
					ts:    base + int64(int16(binary.BigEndian.Uint16(kid.data[1:3]))),
					data:  kid.data[4:],
				})
			case tidBlockGroup:
				gk := children(t, kid)
				be := findByID(gk, tidBlock)
				if be == nil || len(be.data) < 4 {
					t.Fatalf("BlockGroup without a usable Block: %+v", gk)
				}
				gb := aacGotBlock{
					track:   int(be.data[0] & 0x7f),
					ts:      base + int64(int16(binary.BigEndian.Uint16(be.data[1:3]))),
					data:    be.data[4:],
					grouped: true,
				}
				if dp := findByID(gk, tidDiscardPadding); dp != nil {
					gb.discardNs = elemSint(t, *dp)
				}
				blocks = append(blocks, gb)
			}
		}
	}
	return blocks
}

// TestWriterAACTrackStructure writes an A_AAC track and checks the Matroska
// header fields (CodecPrivate, CodecDelay, DefaultDuration, Audio settings)
// and the blocks: full frames are SimpleBlocks, the short final frame is a
// BlockGroup whose DiscardPadding trims its trailing encoder padding.
func TestWriterAACTrackStructure(t *testing.T) {
	spec := testAACSpec()
	path := filepath.Join(t.TempDir(), "aac.mkv")
	w, err := NewWriterWithAudio(path, nil, spec)
	if err != nil {
		t.Fatalf("NewWriterWithAudio: %v", err)
	}
	frames := [][]byte{
		bytes.Repeat([]byte{0xa1}, 40),
		bytes.Repeat([]byte{0xa2}, 41),
		bytes.Repeat([]byte{0xa3}, 42),
		bytes.Repeat([]byte{0xa4}, 43),
	}
	// Three full frames plus a 256-sample final frame (768 samples trimmed).
	durations := []int{1024, 1024, 1024, 256}
	pts := []int64{0, 1024, 2048, 3072}
	for i, f := range frames {
		if err := w.AddAACFrame(pts[i], durations[i], f); err != nil {
			t.Fatalf("AddAACFrame %d: %v", i, err)
		}
	}
	stats, err := w.Close()
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Presented audio: 3*1024 + 256 - 1024 priming = 2304 samples = 48 ms.
	if stats.DurationMs != 48 {
		t.Fatalf("stats.DurationMs = %d, want 48", stats.DurationMs)
	}
	if stats.Blocks != 4 {
		t.Fatalf("stats.Blocks = %d, want 4", stats.Blocks)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Bytes != uint64(len(raw)) {
		t.Fatalf("stats.Bytes = %d, file = %d", stats.Bytes, len(raw))
	}
	_, segment := topLevel(t, raw)
	top := children(t, segment)

	tracks := findByID(top, tidTracks)
	if tracks == nil {
		t.Fatal("missing Tracks")
	}
	entries := allByID(children(t, *tracks), tidTrackEntry)
	if len(entries) != 1 {
		t.Fatalf("TrackEntry count = %d, want 1", len(entries))
	}
	a := children(t, entries[0])
	if childUint(t, a, tidTrackNumber) != 2 || childUint(t, a, tidTrackType) != 2 {
		t.Fatalf("audio track entry fields wrong: %+v", a)
	}
	if cid := findByID(a, tidCodecID); cid == nil || string(cid.data) != "A_AAC" {
		t.Fatalf("audio CodecID = %+v, want A_AAC", cid)
	}
	if cp := findByID(a, tidCodecPrivate); cp == nil || !bytes.Equal(cp.data, spec.AudioSpecificConfig) {
		t.Fatalf("audio CodecPrivate = %x, want %x", cp, spec.AudioSpecificConfig)
	}
	// 1024 samples at 48 kHz = 21333333 ns.
	if got := childUint(t, a, tidCodecDelay); got != 21333333 {
		t.Fatalf("CodecDelay = %d ns, want 21333333", got)
	}
	if got := childUint(t, a, tidDefaultDuration); got != 21333333 {
		t.Fatalf("DefaultDuration = %d ns, want 21333333", got)
	}
	aud := findByID(a, tidAudio)
	if aud == nil {
		t.Fatal("missing Audio element")
	}
	audKids := children(t, *aud)
	if sr := findByID(audKids, tidSampleRate); sr == nil || elemFloat(t, *sr) != 48000 {
		t.Fatalf("SamplingFrequency = %+v, want 48000", sr)
	}
	if childUint(t, audKids, tidChannels) != 2 {
		t.Fatalf("Channels = %d, want 2", childUint(t, audKids, tidChannels))
	}
	if bd := findByID(audKids, tidBitDepth); bd != nil {
		t.Fatalf("AAC track carries a BitDepth element: %+v", bd)
	}

	var got []aacGotBlock
	for _, c := range allByID(top, tidCluster) {
		got = append(got, collectAllBlocks(t, []tElem{c})...)
	}
	if len(got) != len(frames) {
		t.Fatalf("blocks = %d, want %d", len(got), len(frames))
	}
	wantTS := []int64{0, 21, 42, 64} // floor(samples*1000/48000)
	for i, b := range got {
		if b.track != 2 || b.ts != wantTS[i] || !bytes.Equal(b.data, frames[i]) {
			t.Fatalf("block %d = track %d ts %d (%d bytes), want track 2 ts %d", i, b.track, b.ts, len(b.data), wantTS[i])
		}
		if i < len(got)-1 {
			if b.grouped || b.discardNs != 0 {
				t.Fatalf("full frame %d was written as a BlockGroup (discard %d ns)", i, b.discardNs)
			}
			continue
		}
		if !b.grouped {
			t.Fatal("the short final AAC frame was not written as a BlockGroup")
		}
		// 768 samples trimmed = 16000000 ns exactly.
		if b.discardNs != 16000000 {
			t.Fatalf("DiscardPadding = %d ns, want 16000000", b.discardNs)
		}
	}
}

// TestReadMKVAACRoundTrip reads an AAC work file back: the track descriptor
// and every frame's media sample position, exact duration and payload must
// match what was written, including the short final frame's trimmed length.
func TestReadMKVAACRoundTrip(t *testing.T) {
	spec := testAACSpec()
	path := filepath.Join(t.TempDir(), "aac.mkv")
	w, err := NewWriterWithAudio(path, nil, spec)
	if err != nil {
		t.Fatalf("NewWriterWithAudio: %v", err)
	}
	frames := [][]byte{
		bytes.Repeat([]byte{1}, 30),
		bytes.Repeat([]byte{2}, 31),
		bytes.Repeat([]byte{3}, 32),
		bytes.Repeat([]byte{4}, 33),
	}
	durations := []int{1024, 1024, 1024, 256}
	pts := []int64{0, 1024, 2048, 3072}
	for i, f := range frames {
		// AddAACFrame must copy the frame: corrupt the caller's slice after
		// the call and require the original bytes back on read.
		pass := append([]byte(nil), f...)
		if err := w.AddAACFrame(pts[i], durations[i], pass); err != nil {
			t.Fatalf("AddAACFrame %d: %v", i, err)
		}
		for j := range pass {
			pass[j] ^= 0xff
		}
	}
	if _, err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	r, err := OpenMKV(path)
	if err != nil {
		t.Fatalf("OpenMKV: %v", err)
	}
	defer r.Close()
	info := r.Info()
	if info.Video != nil {
		t.Fatalf("audio-only file reports a video track: %+v", info.Video)
	}
	a := info.Audio
	if a == nil {
		t.Fatal("missing audio track")
	}
	if a.Codec != AudioAAC || a.SampleRate != 48000 || a.Channels != 2 || a.BitDepth != 0 {
		t.Fatalf("audio info = %+v, want AAC 48000 Hz stereo without a bit depth", a)
	}
	if !bytes.Equal(a.AudioSpecificConfig, spec.AudioSpecificConfig) {
		t.Fatalf("AudioSpecificConfig = %x, want %x", a.AudioSpecificConfig, spec.AudioSpecificConfig)
	}
	if a.EncoderDelay != 1024 || a.FrameSamples != 1024 {
		t.Fatalf("EncoderDelay/FrameSamples = %d/%d, want 1024/1024", a.EncoderDelay, a.FrameSamples)
	}
	// Presented end: 3328 media samples - 1024 priming = 2304 samples = 48 ms.
	if info.DurationMs != 48 {
		t.Fatalf("duration = %d ms, want 48", info.DurationMs)
	}

	wantTS := []int64{0, 21, 42, 64}
	for i := range frames {
		b, err := r.Next()
		if err != nil {
			t.Fatalf("Next %d: %v", i, err)
		}
		if b.Track != 2 || b.TimeMs != wantTS[i] {
			t.Fatalf("block %d = track %d ts %d, want track 2 ts %d", i, b.Track, b.TimeMs, wantTS[i])
		}
		if b.AudioPTS != pts[i] || b.AudioDuration != durations[i] {
			t.Fatalf("block %d audio timeline = pts %d dur %d, want %d/%d", i, b.AudioPTS, b.AudioDuration, pts[i], durations[i])
		}
		if !bytes.Equal(b.Data, frames[i]) {
			t.Fatalf("block %d payload differs from the frame passed to AddAACFrame", i)
		}
	}
	if _, err := r.Next(); err != io.EOF {
		t.Fatalf("Next after the last block = %v, want io.EOF", err)
	}
}

// TestReadMKVAACWithVideo checks the AAC track interleaved with video: video
// blocks carry no sample-timeline fields and the audio frames stay contiguous.
func TestReadMKVAACWithVideo(t *testing.T) {
	cfg, samples, keys := tinyFixture(t)
	path := filepath.Join(t.TempDir(), "aac-video.mkv")
	w, err := NewWriterWithAudio(path, &VideoSpec{Width: cfg.Width, Height: cfg.Height, AvcC: cfg.AvcC}, testAACSpec())
	if err != nil {
		t.Fatalf("NewWriterWithAudio: %v", err)
	}
	for i, s := range samples {
		if err := w.AddVideo(int64(i*33), keys[i], s); err != nil {
			t.Fatal(err)
		}
	}
	var frames [][]byte
	for i := 0; i < 5; i++ {
		f := bytes.Repeat([]byte{byte(0x50 + i)}, 20)
		frames = append(frames, f)
		dur := 1024
		if i == 4 {
			dur = 512
		}
		if err := w.AddAACFrame(int64(i*1024), dur, f); err != nil {
			t.Fatal(err)
		}
	}
	w.MarkEnd(200)
	if _, err := w.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := OpenMKV(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	info := r.Info()
	if info.Video == nil || info.Audio == nil || info.Audio.Codec != AudioAAC {
		t.Fatalf("info = %+v, want video and AAC audio", info)
	}
	if info.DurationMs != 200 {
		t.Fatalf("duration = %d ms, want 200 (end hint)", info.DurationMs)
	}
	var vid, aud int
	nextAAC := int64(0)
	for {
		b, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		switch b.Track {
		case 1:
			if videoBlock := b; videoBlock.AudioPTS != 0 || videoBlock.AudioDuration != 0 {
				t.Fatalf("video block carries AAC timeline fields: %+v", b)
			}
			if !bytes.Equal(b.Data, samples[vid]) {
				t.Fatalf("video block %d differs", vid)
			}
			vid++
		case 2:
			if aud >= len(frames) {
				t.Fatalf("too many audio blocks: %d", aud+1)
			}
			wantDur := 1024
			if aud == 4 {
				wantDur = 512
			}
			if b.AudioPTS != nextAAC || b.AudioDuration != wantDur {
				t.Fatalf("audio block %d = pts %d dur %d, want %d/%d", aud, b.AudioPTS, b.AudioDuration, nextAAC, wantDur)
			}
			if !bytes.Equal(b.Data, frames[aud]) {
				t.Fatalf("audio block %d differs", aud)
			}
			nextAAC += int64(wantDur)
			aud++
		default:
			t.Fatalf("unexpected track %d", b.Track)
		}
	}
	if vid != len(samples) || aud != len(frames) {
		t.Fatalf("read %d video / %d audio blocks, want %d / %d", vid, aud, len(samples), len(frames))
	}
	// Presented end: 4*1024 + 512 - 1024 = 3584 samples = 74.67 ms, but the end
	// hint (200 ms) is later and wins.
}

// An AAC track declared in the header that never received a frame yields no
// audio blocks: a video-only MP4 work file converts with the picture track
// alone.
func TestReadMKVAACNoFrames(t *testing.T) {
	cfg, samples, keys := tinyFixture(t)
	path := filepath.Join(t.TempDir(), "aac-empty.mkv")
	w, err := NewWriterWithAudio(path, &VideoSpec{Width: cfg.Width, Height: cfg.Height, AvcC: cfg.AvcC}, testAACSpec())
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range samples {
		if err := w.AddVideo(int64(i*33), keys[i], s); err != nil {
			t.Fatal(err)
		}
	}
	w.MarkEnd(134)
	stats, err := w.Close()
	if err != nil {
		t.Fatal(err)
	}
	if stats.Blocks != len(samples) || stats.DurationMs != 134 {
		t.Fatalf("stats = %+v, want %d video blocks and 134 ms", stats, len(samples))
	}
	r, err := OpenMKV(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if a := r.Info().Audio; a == nil || a.Codec != AudioAAC {
		t.Fatalf("audio track = %+v, want a declared AAC track", a)
	}
	audio := 0
	for {
		b, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if b.Track == 2 {
			audio++
		}
	}
	if audio != 0 {
		t.Fatalf("read %d audio blocks from an empty AAC track", audio)
	}
}

// TestReadMKVAACLenientTruncatedTail cuts an unclosed AAC work file inside its
// last frame (a BlockGroup): the strict reader rejects the file, the lenient
// reader recovers every complete frame before the cut with a contiguous
// sample timeline.
func TestReadMKVAACLenientTruncatedTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "open.mkv")
	w, err := NewWriterWithAudio(path, nil, testAACSpec())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	var frames [][]byte
	for i := 0; i < 8; i++ {
		f := bytes.Repeat([]byte{byte(0x60 + i)}, 24)
		frames = append(frames, f)
		dur := 1024
		if i == 7 {
			dur = 256
		}
		if err := w.AddAACFrame(int64(i*1024), dur, f); err != nil {
			t.Fatal(err)
		}
	}
	// Tick flushes the queued blocks and the open cluster to the file; the
	// cluster reaches the disk from the writer goroutine.
	if err := w.Tick(1 << 30); err != nil {
		t.Fatal(err)
	}
	waitWriterOnDisk(t, w, path)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Cut the last BlockGroup short: its complete predecessors must survive.
	cutPath := filepath.Join(t.TempDir(), "cut.mkv")
	if err := os.WriteFile(cutPath, raw[:len(raw)-5], 0o644); err != nil {
		t.Fatal(err)
	}

	strict, err := OpenMKV(cutPath)
	if err != nil {
		t.Fatalf("OpenMKV(cut): %v", err)
	}
	var strictErr error
	strictBlocks := 0
	for {
		if _, strictErr = strict.Next(); strictErr != nil {
			break
		}
		strictBlocks++
	}
	strict.Close()
	if strictErr == io.EOF {
		t.Fatalf("strict reader accepted the truncated tail after %d blocks", strictBlocks)
	}

	lenient, err := OpenMKVLenient(cutPath)
	if err != nil {
		t.Fatalf("OpenMKVLenient(cut): %v", err)
	}
	defer lenient.Close()
	info := lenient.Info()
	if info.Audio == nil || info.Audio.Codec != AudioAAC || info.Audio.FrameSamples != 1024 || info.Audio.EncoderDelay != 1024 {
		t.Fatalf("lenient audio info = %+v, want the AAC track header", info.Audio)
	}
	var got []MKVBlock
	for {
		b, err := lenient.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("lenient Next: %v", err)
		}
		got = append(got, b)
	}
	if len(got) != len(frames)-1 {
		t.Fatalf("lenient read %d blocks, want the %d complete frames before the cut", len(got), len(frames)-1)
	}
	for i, b := range got {
		if b.Track != 2 || !bytes.Equal(b.Data, frames[i]) {
			t.Fatalf("block %d payload differs", i)
		}
		if b.AudioPTS != int64(i)*1024 || b.AudioDuration != 1024 {
			t.Fatalf("block %d = pts %d dur %d, want %d/1024", i, b.AudioPTS, b.AudioDuration, i*1024)
		}
	}
}

// TestWriterAACErrors guards the AAC work-file validation and track/codec
// mismatches.
func TestWriterAACErrors(t *testing.T) {
	dir := t.TempDir()
	if _, err := NewWriterWithAudio(filepath.Join(dir, "none.mkv"), nil, nil); err == nil {
		t.Fatal("writer with nothing to write succeeded")
	}
	badSpecs := map[string]*AudioSpec{
		"missing ASC":        {Codec: AudioAAC, SampleRate: 48000, Channels: 2, FrameSamples: 1024},
		"zero frame size":    {Codec: AudioAAC, SampleRate: 48000, Channels: 2, AudioSpecificConfig: []byte{1}, FrameSamples: 0},
		"negative delay":     {Codec: AudioAAC, SampleRate: 48000, Channels: 2, AudioSpecificConfig: []byte{1}, FrameSamples: 1024, EncoderDelay: -1},
		"zero sample rate":   {Codec: AudioAAC, SampleRate: 0, Channels: 2, AudioSpecificConfig: []byte{1}, FrameSamples: 1024},
		"pcm wrong format":   {Codec: AudioPCM, SampleRate: 44100, Channels: 2, BitDepth: 16},
		"pcm wrong channels": {Codec: AudioPCM, SampleRate: 48000, Channels: 1, BitDepth: 16},
		"unknown codec":      {Codec: AudioCodec(9), SampleRate: 48000, Channels: 2},
	}
	for name, spec := range badSpecs {
		if _, err := NewWriterWithAudio(filepath.Join(dir, "bad.mkv"), nil, spec); err == nil {
			t.Fatalf("NewWriterWithAudio(%s) succeeded, want an error", name)
		}
	}

	aacPath := filepath.Join(dir, "aac.mkv")
	w, err := NewWriterWithAudio(aacPath, nil, testAACSpec())
	if err != nil {
		t.Fatal(err)
	}
	if err := w.AddAudio(0, make([]byte, 3840)); err == nil {
		t.Fatal("AddAudio succeeded on an AAC writer")
	}
	if err := w.AddAACFrame(-1, 1024, []byte{1}); err == nil {
		t.Fatal("AddAACFrame accepted a negative sample position")
	}
	if err := w.AddAACFrame(0, 1025, []byte{1}); err == nil {
		t.Fatal("AddAACFrame accepted a duration longer than a frame")
	}
	if err := w.AddAACFrame(0, 1024, nil); err != nil {
		t.Fatalf("AddAACFrame with an empty frame: %v", err)
	}
	if _, err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.AddAACFrame(0, 1024, []byte{1}); err == nil {
		t.Fatal("AddAACFrame succeeded after Close")
	}

	pcmPath := filepath.Join(dir, "pcm.mkv")
	pw, err := NewWriter(pcmPath, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := pw.AddAACFrame(0, 1024, []byte{1}); err == nil {
		t.Fatal("AddAACFrame succeeded on a PCM writer")
	}
	if _, err := pw.Close(); err != nil {
		t.Fatal(err)
	}

	videoOnly := filepath.Join(dir, "video.mkv")
	vw, err := NewWriter(videoOnly, nil, false)
	if err == nil {
		// nil video + no audio is rejected; keep a reachable no-audio writer
		// through a video track instead.
		vw.Close()
		t.Fatal("NewWriter with neither video nor audio succeeded")
	}
	cfg, _, _ := tinyFixture(t)
	voPath := filepath.Join(dir, "video2.mkv")
	vo, err := NewWriterWithAudio(voPath, &VideoSpec{Width: cfg.Width, Height: cfg.Height, AvcC: cfg.AvcC}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := vo.AddAACFrame(0, 1024, []byte{1}); err == nil {
		t.Fatal("AddAACFrame succeeded without an audio track")
	}
	if err := vo.AddAudio(0, make([]byte, 4)); err == nil {
		t.Fatal("AddAudio succeeded without an audio track")
	}
	if _, err := vo.Close(); err != nil {
		t.Fatal(err)
	}
}

// syntheticMKV builds a minimal Matroska file from raw Tracks payload and
// optional cluster payload for reader error-path tests.
func syntheticMKV(tracksPayload, clusterPayload []byte) []byte {
	var b []byte
	b = append(b, buildEBMLHeader()...)
	b = append(b, idSegment...)
	b = append(b, 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff)
	b = appendElem(b, idTracks, tracksPayload)
	b = appendElem(b, idCluster, clusterPayload)
	return b
}

func syntheticAudioTrack(t *testing.T, codec string, priv []byte, rate float64, channels uint64) []byte {
	t.Helper()
	var entry []byte
	entry = appendUint(entry, idTrackNumber, 2)
	entry = appendUint(entry, idTrackType, 2)
	entry = appendString(entry, idCodecID, codec)
	if priv != nil {
		entry = appendElem(entry, idCodecPriv, priv)
	}
	var a []byte
	a = appendFloat(a, idSampleRate, rate)
	a = appendUint(a, idChannels, channels)
	entry = appendElem(entry, idAudio, a)
	return appendElem(nil, idTrackEntry, entry)
}

// A malformed AAC track header is rejected instead of yielding unusable audio
// configuration.
func TestReadMKVRejectsBadAACTrack(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cases := map[string][]byte{
		"missing ASC": syntheticMKV(syntheticAudioTrack(t, "A_AAC", nil, 48000, 2), nil),
		"zero rate":   syntheticMKV(syntheticAudioTrack(t, "A_AAC", []byte{0x11, 0x90}, 0, 2), nil),
		"unsupported": syntheticMKV(syntheticAudioTrack(t, "A_OPUS", nil, 48000, 2), nil),
	}
	for name, data := range cases {
		r, err := OpenMKV(write(strings.ReplaceAll(name, " ", "-")+".mkv", data))
		if err == nil {
			_, err = r.Next()
			r.Close()
		}
		if err == nil {
			t.Fatalf("%s: OpenMKV succeeded, want an error", name)
		}
	}

	// A BlockGroup without a Block is malformed.
	var cluster []byte
	cluster = appendUint(cluster, idTimestamp, 0)
	cluster = appendElem(cluster, idBlockGroup, appendElem(nil, idDiscardPadding, sintBytes(1000)))
	p := write("empty-group.mkv", syntheticMKV(syntheticAudioTrack(t, "A_AAC", []byte{0x11, 0x90}, 48000, 2), cluster))
	r, err := OpenMKV(p)
	if err != nil {
		t.Fatalf("OpenMKV: %v", err)
	}
	defer r.Close()
	if _, err := r.Next(); err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("Next on an empty BlockGroup = %v, want a format error", err)
	}
}

// TestReadMKVAACBlockDuration checks that a BlockGroup carrying BlockDuration
// (as other Matroska muxers write for audio) yields the matching decoded
// duration when no DiscardPadding is present.
func TestReadMKVAACBlockDuration(t *testing.T) {
	// 20 ms at 48 kHz = 960 samples.
	var group []byte
	var block []byte
	block = append(block, 0x82, 0, 0, 0) // track 2, rel 0, flags 0
	block = append(block, bytes.Repeat([]byte{0x77}, 12)...)
	group = appendElem(group, idBlock, block)
	group = appendUint(group, idBlockDuration, 20)
	var cluster []byte
	cluster = appendUint(cluster, idTimestamp, 100)
	cluster = appendElem(cluster, idBlockGroup, group)
	p := filepath.Join(t.TempDir(), "duration.mkv")
	if err := os.WriteFile(p, syntheticMKV(syntheticAudioTrack(t, "A_AAC", []byte{0x11, 0x90}, 48000, 2), cluster), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := OpenMKV(p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	b, err := r.Next()
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if b.Track != 2 || b.TimeMs != 100 || b.AudioPTS != 0 || b.AudioDuration != 960 {
		t.Fatalf("block = %+v, want track 2 ts 100 pts 0 dur 960", b)
	}
	if len(b.Data) != 12 || !bytes.Equal(b.Data, bytes.Repeat([]byte{0x77}, 12)) {
		t.Fatalf("block data = %x", b.Data)
	}
}

// TestWriterAACDurationAccounting verifies the Matroska Duration of an AAC
// track is the presented length (media samples minus the priming delay),
// rounded like the MP4 writer and clamped at zero for a priming-only track.
func TestWriterAACDurationAccounting(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, frames, durations []int, pts []int64) Stats {
		t.Helper()
		path := filepath.Join(dir, name)
		w, err := NewWriterWithAudio(path, nil, testAACSpec())
		if err != nil {
			t.Fatal(err)
		}
		for i := range frames {
			if err := w.AddAACFrame(pts[i], durations[i], bytes.Repeat([]byte{byte(i + 1)}, 8)); err != nil {
				t.Fatal(err)
			}
		}
		stats, err := w.Close()
		if err != nil {
			t.Fatal(err)
		}
		return stats
	}
	// Only the priming frame: presented length is zero.
	if got := write("priming.mkv", []int{1}, []int{1024}, []int64{0}); got.DurationMs != 0 {
		t.Fatalf("priming-only duration = %d ms, want 0", got.DurationMs)
	}
	// 1024 + 480 media samples - 1024 priming = 480 samples = 10 ms.
	if got := write("short.mkv", []int{1, 1}, []int{1024, 480}, []int64{0, 1024}); got.DurationMs != 10 {
		t.Fatalf("short duration = %d ms, want 10", got.DurationMs)
	}
	// A non-integer millisecond: 1000 presented samples = 20.83 ms -> 21 ms.
	if got := write("round.mkv", []int{1, 1}, []int{1024, 1000}, []int64{0, 1024}); got.DurationMs != int64(math.Round(1000.0*1000/48000)) {
		t.Fatalf("rounded duration = %d ms, want 21", got.DurationMs)
	}
}
