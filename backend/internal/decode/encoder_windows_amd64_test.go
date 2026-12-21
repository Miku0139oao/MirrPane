package decode

import (
	"errors"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

// TestH264EncoderRoundTrip encodes synthetic RGBA pictures with the Media
// Foundation encoder, validates the Annex-B/AVCC conversion the recorder
// relies on, and decodes the result again with our own decoder.
func TestH264EncoderRoundTrip(t *testing.T) {
	if !H264EncoderAvailable() {
		t.Skip("FFmpeg runtime has no h264_mf encoder")
	}
	const width, height = 320, 240
	enc, err := NewH264Encoder(H264EncoderOptions{Width: width, Height: height, FrameRate: 50, Quality: 80})
	if err != nil {
		t.Fatalf("NewH264Encoder: %v", err)
	}
	defer enc.Close()
	if w, h := enc.Dimensions(); w != width || h != height {
		t.Fatalf("Dimensions = %dx%d, want %dx%d", w, h, width, height)
	}
	extra := enc.ExtraData()
	sps, pps := record.ExtractParameterSets(record.SplitAnnexB(extra))
	if len(sps) == 0 || len(pps) == 0 {
		t.Fatalf("ExtraData has no SPS/PPS: % x", extra)
	}
	cfg, err := record.ConfigFromSPSPPS(sps, pps)
	if err != nil {
		t.Fatalf("ConfigFromSPSPPS(encoder extradata): %v", err)
	}
	if cfg.Width != width || cfg.Height != height {
		t.Fatalf("extradata says %dx%d, want %dx%d", cfg.Width, cfg.Height, width, height)
	}

	const frames = 20
	stride := width * 4
	pix := make([]byte, stride*height)
	var packets []EncodedPacket
	for i := 0; i < frames; i++ {
		// A moving gradient gives the encoder real content to code.
		for y := 0; y < height; y++ {
			row := pix[y*stride:]
			for x := 0; x < width; x++ {
				row[x*4+0] = byte(x + i*7)
				row[x*4+1] = byte(y + i*3)
				row[x*4+2] = byte((x + y) / 2)
				row[x*4+3] = 0xff
			}
		}
		out, err := enc.Encode(pix, stride, width, height, int64(i*20))
		if err != nil {
			t.Fatalf("Encode frame %d: %v", i, err)
		}
		packets = append(packets, out...)
	}
	tail, err := enc.Flush()
	if err != nil {
		t.Fatalf("Flush: %v", err)
	}
	packets = append(packets, tail...)
	if len(packets) < frames {
		t.Fatalf("encoder produced %d packets for %d frames", len(packets), frames)
	}
	if !packets[0].Keyframe {
		t.Fatal("first packet is not a keyframe")
	}

	dec, err := NewDecoderWithOptions(Options{PreferHardware: false, ColorRange: "auto", ScaleFilter: "fast"})
	if err != nil {
		t.Fatalf("NewDecoderWithOptions: %v", err)
	}
	defer dec.Close()

	lastPTS := int64(-1)
	decoded := 0
	for i, p := range packets {
		sample, key, picture := record.AVCCSample(record.SplitAnnexB(p.Data))
		if !picture || len(sample) == 0 {
			t.Fatalf("packet %d has no picture NAL", i)
		}
		if key != p.Keyframe {
			t.Fatalf("packet %d keyframe flag %v, AVCCSample says %v", i, p.Keyframe, key)
		}
		if p.PTS < lastPTS {
			t.Fatalf("packet %d PTS %d went backwards from %d", i, p.PTS, lastPTS)
		}
		lastPTS = p.PTS

		// Feed the encoder's own Annex-B packet to the decoder.
		img, err := dec.DecodeAccessUnit(p.Data)
		if errors.Is(err, ErrNoFrame) {
			continue
		}
		if err != nil {
			t.Fatalf("decode packet %d: %v", i, err)
		}
		if img.Width != width || img.Height != height {
			t.Fatalf("decoded picture %d is %dx%d, want %dx%d", i, img.Width, img.Height, width, height)
		}
		decoded++
	}
	if decoded < frames-2 {
		t.Fatalf("decoded %d pictures from %d packets, want about %d", decoded, len(packets), frames)
	}
}

// TestH264EncoderRoundsOddSize verifies that odd source sizes are rounded down
// to the even size 4:2:0 requires.
func TestH264EncoderRoundsOddSize(t *testing.T) {
	if !H264EncoderAvailable() {
		t.Skip("FFmpeg runtime has no h264_mf encoder")
	}
	enc, err := NewH264Encoder(H264EncoderOptions{Width: 321, Height: 241})
	if err != nil {
		t.Fatalf("NewH264Encoder: %v", err)
	}
	defer enc.Close()
	if w, h := enc.Dimensions(); w != 320 || h != 240 {
		t.Fatalf("Dimensions = %dx%d, want 320x240", w, h)
	}
}
