package decode

import (
	"math"
	"testing"
)

// aacTone builds samples stereo 48 kHz 16-bit PCM: a 1 kHz tone that starts
// after startSample samples of digital silence, so the decoded result shows
// where the encoder's priming sits.
func aacTone(samples, startSample int) []int16 {
	pcm := make([]int16, samples*2)
	for i := startSample; i < samples; i++ {
		v := int16(12000 * math.Sin(2*math.Pi*1000*float64(i-startSample)/48000))
		pcm[i*2] = v
		pcm[i*2+1] = v
	}
	return pcm
}

// TestAACEncoderRoundTrip encodes a tone with the native AAC encoder, checks
// the packet timeline and the stream configuration, then decodes the packets
// with our own AAC decoder and verifies that the audio lines up once the
// priming samples are skipped.
func TestAACEncoderRoundTrip(t *testing.T) {
	if !AACEncoderAvailable() {
		t.Skip("FFmpeg runtime has no AAC encoder")
	}
	enc, err := NewAACEncoder(AACEncoderOptions{SampleRate: 48000, Channels: 2, BitRate: 256000})
	if err != nil {
		t.Fatalf("NewAACEncoder: %v", err)
	}
	defer enc.Close()
	frameSize := enc.FrameSize()
	if frameSize != 1024 {
		t.Fatalf("FrameSize = %d, want 1024", frameSize)
	}
	padding := enc.InitialPadding()
	if padding != 1024 {
		t.Fatalf("InitialPadding = %d, want the 1024 priming samples the MP4 edit list skips", padding)
	}
	extra := enc.ExtraData()
	if len(extra) < 2 {
		t.Fatalf("ExtraData = % x, want an AudioSpecificConfig", extra)
	}
	// AudioSpecificConfig: AAC-LC (object type 2), 48 kHz (index 3), stereo
	// (channel configuration 2) -> 00010 0011 0010 = 0x11 0x90.
	if extra[0] != 0x11 || extra[1] != 0x90 {
		t.Fatalf("AudioSpecificConfig = % x, want 11 90 (AAC-LC, 48 kHz, stereo)", extra)
	}

	const total = 48000 + 480 // one second and ten milliseconds: not a whole number of frames
	const start = 4800        // the tone starts 100 ms in
	pcm := aacTone(total, start)
	var packets []EncodedPacket
	for off := 0; off < total; off += 960 { // 20 ms chunks, as the recorder feeds
		end := min(off+960, total)
		out, err := enc.Encode(pcm[off*2 : end*2])
		if err != nil {
			t.Fatalf("Encode at %d: %v", off, err)
		}
		packets = append(packets, out...)
	}
	tail, err := enc.Flush()
	if err != nil {
		t.Fatalf("Flush: %v", err)
	}
	packets = append(packets, tail...)

	// One packet per input frame (the last one short) plus the priming packet.
	inputFrames := (total + frameSize - 1) / frameSize
	if len(packets) != inputFrames+1 {
		t.Fatalf("packets = %d, want %d (%d input frames + the priming packet)", len(packets), inputFrames+1, inputFrames)
	}
	for i, p := range packets {
		if len(p.Data) == 0 {
			t.Fatalf("packet %d is empty", i)
		}
		// Adding the priming count maps the packet timeline onto media sample
		// 0, 1024, 2048, ...: the offset the MP4 converter relies on.
		if got, want := p.PTS+int64(padding), int64(i)*int64(frameSize); got != want {
			t.Fatalf("packet %d PTS = %d (+%d padding = %d), want media sample %d", i, p.PTS, padding, got, want)
		}
	}

	dec, err := NewAudioDecoder(extra)
	if err != nil {
		t.Fatalf("NewAudioDecoder: %v", err)
	}
	defer dec.Close()
	var decoded []int16
	for i, p := range packets {
		frame, err := dec.Decode(p.Data)
		if err == ErrNoFrame {
			continue
		}
		if err != nil {
			t.Fatalf("decode packet %d: %v", i, err)
		}
		decoded = append(decoded, frame.Samples...)
	}
	decodedSamples := len(decoded) / 2
	if want := len(packets) * frameSize; decodedSamples != want {
		t.Fatalf("decoded %d samples, want %d (one AAC frame per packet)", decodedSamples, want)
	}
	// Find the onset of the tone in the decoded audio.
	onset := -1
	for i := 0; i < decodedSamples; i++ {
		if decoded[i*2] > 300 || decoded[i*2] < -300 {
			onset = i
			break
		}
	}
	if onset < 0 {
		t.Fatal("decoded audio contains no tone")
	}
	// The tone must appear where the input put it, after the priming samples,
	// up to the decoder's one-sample filter delay.
	if onset < start+padding || onset > start+padding+4 {
		t.Fatalf("decoded onset = %d, want input onset %d after %d priming samples (so %d..%d)", onset, start, padding, start+padding, start+padding+4)
	}
	// Skipping the priming leaves at least the whole input in the presented
	// audio; the encoder pads the last frame beyond it.
	if presented := decodedSamples - padding; presented < total {
		t.Fatalf("presented samples = %d, want at least the %d input samples", presented, total)
	}
}

// TestAACEncoderRejectsBadOptions guards the option checks and the encoder
// state errors.
func TestAACEncoderRejectsBadOptions(t *testing.T) {
	if !AACEncoderAvailable() {
		t.Skip("FFmpeg runtime has no AAC encoder")
	}
	for _, opts := range []AACEncoderOptions{
		{SampleRate: 0, Channels: 2},
		{SampleRate: 7999, Channels: 2},
		{SampleRate: 96001, Channels: 2},
		{SampleRate: 48000, Channels: 0},
		{SampleRate: 48000, Channels: 3},
	} {
		enc, err := NewAACEncoder(opts)
		if err == nil {
			enc.Close()
			t.Fatalf("NewAACEncoder(%+v) succeeded, want an option error", opts)
		}
	}

	enc, err := NewAACEncoder(AACEncoderOptions{SampleRate: 48000, Channels: 2})
	if err != nil {
		t.Fatalf("NewAACEncoder: %v", err)
	}
	defer enc.Close()
	if _, err := enc.Encode([]int16{1}); err == nil {
		t.Fatal("Encode accepted a partial stereo sample")
	}
	if _, err := enc.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if _, err := enc.Encode([]int16{1, 2}); err == nil {
		t.Fatal("Encode succeeded after Flush")
	}
	if out, err := enc.Flush(); err != nil || out != nil {
		t.Fatalf("second Flush = (%d packets, %v), want (nil, nil)", len(out), err)
	}
	enc.Close()
	if _, err := enc.Encode([]int16{1, 2}); err == nil {
		t.Fatal("Encode succeeded after Close")
	}
}
