package decode

import (
	"errors"
	"sync"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

// syntheticFrame builds a moving gradient in the layout the decoder hands to
// the encoder. The padded NV12 stride exercises the row-by-row plane copy.
func syntheticFrame(format int32, width, height, shift int) SystemFrame {
	f := SystemFrame{Width: width, Height: height, Format: format}
	chromaRows := (height + 1) / 2
	switch format {
	case pixelNV12:
		f.LineSize[0] = width + 16
		f.LineSize[1] = width + 16
		f.Data[0] = make([]byte, f.LineSize[0]*height)
		f.Data[1] = make([]byte, f.LineSize[1]*chromaRows)
		for y := 0; y < height; y++ {
			for x := 0; x < width; x++ {
				f.Data[0][y*f.LineSize[0]+x] = byte(x + y*2 + shift)
			}
		}
		for y := 0; y < chromaRows; y++ {
			for x := 0; x+1 < width; x += 2 {
				f.Data[1][y*f.LineSize[1]+x] = 100
				f.Data[1][y*f.LineSize[1]+x+1] = 150
			}
		}
	default:
		chromaWidth := (width + 1) / 2
		f.LineSize[0] = width
		f.LineSize[1] = chromaWidth
		f.LineSize[2] = chromaWidth
		f.Data[0] = make([]byte, f.LineSize[0]*height)
		f.Data[1] = make([]byte, f.LineSize[1]*chromaRows)
		f.Data[2] = make([]byte, f.LineSize[2]*chromaRows)
		for y := 0; y < height; y++ {
			for x := 0; x < width; x++ {
				f.Data[0][y*f.LineSize[0]+x] = byte(x + y*2 + shift)
			}
		}
		for i := range f.Data[1] {
			f.Data[1][i] = 100
			f.Data[2][i] = 150
		}
	}
	return f
}

// TestH264EncoderRoundTrip encodes synthetic pictures with the Media
// Foundation encoder, validates the Annex-B/AVCC conversion the recorder
// relies on, and decodes the result again with our own decoder.
func TestH264EncoderRoundTrip(t *testing.T) {
	if !H264EncoderAvailable() {
		t.Skip("FFmpeg runtime has no h264_mf encoder")
	}
	const width, height = 320, 240
	for _, tc := range []struct {
		name   string
		format int32
	}{
		{"nv12", pixelNV12},
		{"yuv420p", pixelYUV420P},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enc, err := NewH264Encoder(H264EncoderOptions{Width: width, Height: height, Format: tc.format, FrameRate: 50, Quality: 80})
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
			var packets []EncodedPacket
			for i := 0; i < frames; i++ {
				out, err := enc.Encode(syntheticFrame(tc.format, width, height, i*7), int64(i*20))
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
		})
	}
}

// TestH264EncoderRequestKeyframe verifies that RequestKeyframe turns the next
// picture into an IDR without disturbing the following pictures, so a consumer
// that joins mid-stream can start at once.
func TestH264EncoderRequestKeyframe(t *testing.T) {
	if !H264EncoderAvailable() {
		t.Skip("FFmpeg runtime has no h264_mf encoder")
	}
	const width, height = 320, 240
	// A GOP far beyond the test length leaves only the requested keyframes.
	enc, err := NewH264Encoder(H264EncoderOptions{Width: width, Height: height, Format: pixelNV12, FrameRate: 60, Quality: 80, GOP: 600})
	if err != nil {
		t.Fatalf("NewH264Encoder: %v", err)
	}
	defer enc.Close()
	keyAt := map[int64]bool{}
	for i := 0; i < 30; i++ {
		if i == 10 || i == 21 {
			enc.RequestKeyframe()
		}
		pts := int64(i * 16)
		out, err := enc.Encode(syntheticFrame(pixelNV12, width, height, i*7), pts)
		if err != nil {
			t.Fatalf("Encode frame %d: %v", i, err)
		}
		for _, p := range out {
			_, key, picture := record.AVCCSample(record.SplitAnnexB(p.Data))
			if !picture {
				t.Fatalf("frame %d: packet has no picture NAL", i)
			}
			if key != p.Keyframe {
				t.Fatalf("frame %d: keyframe flag %v, AVCCSample says %v", i, p.Keyframe, key)
			}
			if p.Keyframe {
				keyAt[p.PTS] = true
			}
		}
	}
	tail, err := enc.Flush()
	if err != nil {
		t.Fatalf("Flush: %v", err)
	}
	for _, p := range tail {
		if p.Keyframe {
			keyAt[p.PTS] = true
		}
	}
	if !keyAt[0] {
		t.Fatal("first picture is not a keyframe")
	}
	if !keyAt[160] {
		t.Fatalf("picture after the first RequestKeyframe is not a keyframe (keyframes at %v)", keyAt)
	}
	if !keyAt[21*16] {
		t.Fatalf("picture after the second RequestKeyframe is not a keyframe (keyframes at %v)", keyAt)
	}
	if len(keyAt) != 3 {
		t.Fatalf("keyframes at %v, want only the first picture and the two requests", keyAt)
	}
}

// TestH264EncoderRoundsOddSize verifies that odd source sizes are rounded down
// to the even size 4:2:0 requires, and that the odd picture still encodes.
func TestH264EncoderRoundsOddSize(t *testing.T) {
	if !H264EncoderAvailable() {
		t.Skip("FFmpeg runtime has no h264_mf encoder")
	}
	enc, err := NewH264Encoder(H264EncoderOptions{Width: 321, Height: 241, Format: pixelYUV420P})
	if err != nil {
		t.Fatalf("NewH264Encoder: %v", err)
	}
	defer enc.Close()
	if w, h := enc.Dimensions(); w != 320 || h != 240 {
		t.Fatalf("Dimensions = %dx%d, want 320x240", w, h)
	}
	if _, err := enc.Encode(syntheticFrame(pixelYUV420P, 321, 241, 0), 0); err != nil {
		t.Fatalf("Encode odd picture: %v", err)
	}
	if _, err := enc.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
}

// The attempt order puts the combination that last worked first, and a
// combination not seen before is tried software-first while another encoder
// is open so a failing hardware cascade cannot shut Media Foundation down
// under it (see encoderOpen).
func TestEncoderAttemptsOrder(t *testing.T) {
	encoderOpen.mu.Lock()
	defer encoderOpen.mu.Unlock()
	savedKnown, savedLive := encoderOpen.known, encoderOpen.live
	defer func() { encoderOpen.known, encoderOpen.live = savedKnown, savedLive }()
	encoderOpen.known = map[encoderOpenKey]encoderAttempt{}
	encoderOpen.live = 0

	hwKey := encoderOpenKey{hardware: true, format: pixelNV12}
	attempts, cached := encoderAttempts(hwKey)
	if cached || len(attempts) != 6 || !attempts[0].hardware || attempts[0].profile != profileHigh || attempts[5].hardware {
		t.Fatalf("fresh hardware key attempts = %+v cached=%v, want hardware High first then software", attempts, cached)
	}
	swKey := encoderOpenKey{hardware: false, format: pixelNV12}
	attempts, cached = encoderAttempts(swKey)
	if cached || len(attempts) != 3 || attempts[0].hardware {
		t.Fatalf("fresh software key attempts = %+v cached=%v, want software only", attempts, cached)
	}

	// Another encoder is open: a hardware key not seen before tries software
	// first.
	encoderOpen.live = 1
	otherKey := encoderOpenKey{hardware: true, format: pixelYUV420P}
	attempts, cached = encoderAttempts(otherKey)
	if cached || len(attempts) != 6 || attempts[0].hardware || attempts[0].profile != profileHigh || attempts[2].hardware || !attempts[3].hardware {
		t.Fatalf("unseen key with live encoder attempts = %+v cached=%v, want software first", attempts, cached)
	}

	// A remembered choice is tried first and not repeated.
	encoderOpen.known[hwKey] = encoderAttempt{false, profileMain}
	attempts, cached = encoderAttempts(hwKey)
	if !cached || len(attempts) != 6 || attempts[0] != (encoderAttempt{false, profileMain}) {
		t.Fatalf("cached key attempts = %+v cached=%v, want the remembered attempt first", attempts, cached)
	}
	seen := map[encoderAttempt]int{}
	for _, a := range attempts {
		seen[a]++
	}
	if len(seen) != 6 {
		t.Fatalf("cached key attempts repeat an attempt: %+v", attempts)
	}
}

// Concurrent opens and closes must keep working on a machine without a
// hardware encoder: every hardware attempt that finds no MFT there would
// otherwise unbalance the process-wide MFStartup/MFShutdown count and crash
// the encoders already open (see encoderOpen).
func TestEncoderConcurrentOpenClose(t *testing.T) {
	if !H264EncoderAvailable() {
		t.Skip("FFmpeg runtime has no h264_mf encoder")
	}
	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 3; i++ {
				enc, err := NewH264Encoder(H264EncoderOptions{Width: 160, Height: 90, Format: pixelNV12, FrameRate: 60, Quality: 80, Hardware: true})
				if err != nil {
					errs <- err
					return
				}
				if _, err := enc.Encode(syntheticFrame(pixelNV12, 160, 90, i), int64(i*16)); err != nil {
					errs <- err
				}
				enc.Close()
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent encoder: %v", err)
	}
}

func TestH264EncoderRejectsNegativeStride(t *testing.T) {
	e := &H264Encoder{
		ctx:    &codecContext{},
		frame:  &avFrame{},
		srcW:   16,
		srcH:   16,
		width:  16,
		height: 16,
		format: pixelNV12,
	}
	frame := SystemFrame{
		Width:    16,
		Height:   16,
		Format:   pixelNV12,
		Data:     [3][]byte{make([]byte, 16*16), make([]byte, 16*8)},
		LineSize: [3]int{-16, 16},
	}
	if _, err := e.Encode(frame, 0); err == nil {
		t.Fatal("Encode accepted negative LineSize")
	}
}
