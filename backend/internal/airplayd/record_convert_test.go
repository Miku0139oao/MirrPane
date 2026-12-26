package airplayd

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

// testTonePCM returns ms milliseconds of a stereo 48 kHz sine at freq, as the
// interleaved little-endian 16-bit PCM the recorder stores.
func testTonePCM(ms int, freq float64) []byte {
	n := 48000 * ms / 1000
	pcm := make([]byte, n*4)
	for i := 0; i < n; i++ {
		v := int16(8000 * math.Sin(2*math.Pi*freq*float64(i)/48000))
		binary.LittleEndian.PutUint16(pcm[i*4:], uint16(v))
		binary.LittleEndian.PutUint16(pcm[i*4+2:], uint16(v))
	}
	return pcm
}

// writeTestMKV writes a Matroska recording the way the screen recorder does:
// the tiny H.264 fixture as the video track (when video is true) and the given
// PCM blocks as the audio track (when audio is non-nil, even if empty).
func writeTestMKV(t *testing.T, path string, video bool, videoTimes []int64, audio [][]byte, audioTimes []int64, endMs int64) {
	t.Helper()
	var vs *record.VideoSpec
	var samples [][]byte
	var keys []bool
	if video {
		fx := loadRecordFixture(t)
		cfg, err := record.ConfigFromSPSPPS([][]byte{fx.sps}, [][]byte{fx.pps})
		if err != nil {
			t.Fatalf("fixture SPS/PPS: %v", err)
		}
		vs = &record.VideoSpec{Width: cfg.Width, Height: cfg.Height, AvcC: cfg.AvcC}
		for _, au := range fx.aus {
			sample, key, picture := record.AVCCSample(record.SplitAnnexB(au))
			if !picture || len(sample) == 0 {
				t.Fatal("fixture access unit has no picture")
			}
			samples = append(samples, sample)
			keys = append(keys, key)
		}
		if videoTimes == nil {
			videoTimes = []int64{0, 33, 66, 100}
		}
	}
	w, err := record.NewWriter(path, vs, audio != nil)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	for i, sample := range samples {
		if err := w.AddVideo(videoTimes[i], keys[i], sample); err != nil {
			t.Fatalf("AddVideo %d: %v", i, err)
		}
	}
	for i, pcm := range audio {
		if err := w.AddAudio(audioTimes[i], pcm); err != nil {
			t.Fatalf("AddAudio %d: %v", i, err)
		}
	}
	w.MarkEnd(endMs)
	if _, err := w.Close(); err != nil {
		t.Fatalf("Close MKV: %v", err)
	}
}

// ffmpegProbe is what a real ffmpeg build sees in a converted MP4.
type ffmpegProbe struct {
	ok       bool   // false when ffmpeg is not installed (as on CI)
	listing  string // ffmpeg's input stream table
	hasAudio bool
	// pcm is the decoded stereo 48 kHz audio. ffmpeg's raw PCM output keeps
	// the decoder's full last AAC frame (the padding the container's stts and
	// mdhd trim off), so it can be up to one frame longer than the presented
	// duration.
	pcm []byte
}

// ffmpegCheck decodes mp4Path with an installed ffmpeg: the whole file must
// decode without a single error line. It returns ok=false when ffmpeg is not
// on PATH, as on CI.
func ffmpegCheck(t *testing.T, mp4Path string) ffmpegProbe {
	t.Helper()
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Log("ffmpeg not on PATH; skipping the external decode check")
		return ffmpegProbe{}
	}
	cmd := exec.Command(ff, "-v", "error", "-nostdin", "-i", mp4Path, "-f", "null", "-")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil || stderr.Len() > 0 {
		t.Fatalf("ffmpeg could not decode %s: err=%v stderr=%q", filepath.Base(mp4Path), err, stderr.String())
	}
	info := exec.Command(ff, "-hide_banner", "-nostdin", "-i", mp4Path)
	var infoOut bytes.Buffer
	info.Stderr = &infoOut
	_ = info.Run() // -i alone exits 1 after printing the stream table
	probe := ffmpegProbe{ok: true, listing: infoOut.String(), hasAudio: strings.Contains(infoOut.String(), "Audio:")}
	if !probe.hasAudio {
		return probe
	}
	extract := exec.Command(ff, "-v", "error", "-nostdin", "-i", mp4Path, "-vn", "-f", "s16le", "-ac", "2", "-ar", "48000", "-")
	var out, errOut bytes.Buffer
	extract.Stdout = &out
	extract.Stderr = &errOut
	if err := extract.Run(); err != nil || errOut.Len() > 0 {
		t.Fatalf("ffmpeg could not extract audio from %s: err=%v stderr=%q", filepath.Base(mp4Path), err, errOut.String())
	}
	probe.pcm = out.Bytes()
	return probe
}

var ffmpegDurationRe = regexp.MustCompile(`Duration: (\d+):(\d+):(\d+)\.(\d+)`)

// durationMs reads the container duration ffmpeg prints for the input.
func (p ffmpegProbe) durationMs(t *testing.T) int64 {
	t.Helper()
	m := ffmpegDurationRe.FindStringSubmatch(p.listing)
	if m == nil {
		t.Fatalf("no Duration line in ffmpeg output:\n%s", p.listing)
	}
	ms := int64(0)
	for _, d := range m[1:4] {
		ms = ms*60 + int64(d[0]-'0')*10 + int64(d[1]-'0')
	}
	ms *= 1000
	frac := m[4]
	scale := int64(100)
	for i := 0; i < 3; i++ {
		d := int64(0)
		if i < len(frac) {
			d = int64(frac[i] - '0')
		}
		ms += d * scale
		scale /= 10
	}
	return ms
}

// checkDuration compares the duration ffmpeg prints (centiseconds, truncated)
// with the exact millisecond duration the container carries.
func checkDuration(t *testing.T, probe ffmpegProbe, wantMs int64) {
	t.Helper()
	got := probe.durationMs(t)
	if got > wantMs || got < wantMs-10 {
		t.Fatalf("ffmpeg reports duration %d ms, want %d ms (printed to the centisecond)", got, wantMs)
	}
}

// pcmRMS returns the root-mean-square of the left channel over [start, start+n)
// samples of interleaved stereo 16-bit PCM.
func pcmRMS(pcm []byte, start, n int) float64 {
	var sum float64
	for i := start; i < start+n; i++ {
		v := float64(int16(binary.LittleEndian.Uint16(pcm[i*4:])))
		sum += v * v
	}
	return math.Sqrt(sum / float64(n))
}

// The converter copies the video samples and encodes the PCM to AAC: the MP4
// has both tracks, the edit list skips the encoder priming so the audio lines
// up with the picture, leading silence and a real hole are filled with digital
// silence, and the source Matroska file is left for the caller.
func TestConvertRecordingToMP4AudioVideo(t *testing.T) {
	if !decode.AACEncoderAvailable() {
		t.Skip("FFmpeg runtime has no AAC encoder")
	}
	dir := t.TempDir()
	mkvPath := filepath.Join(dir, "rec.mkv")
	mp4Path := filepath.Join(dir, "rec.mp4")
	// Video at 0/33/66/100 ms with the end hint at 400 ms; audio is a 20 ms
	// tone at 100 ms (100 ms of leading silence), then a second tone at 220 ms
	// with a 100 ms hole that must be filled with silence. 11520 samples total.
	audio := [][]byte{testTonePCM(20, 440), testTonePCM(20, 880)}
	writeTestMKV(t, mkvPath, true, nil, audio, []int64{100, 220}, 400)

	stats, err := convertRecordingToMP4(mkvPath, mp4Path)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if _, err := os.Stat(mkvPath); err != nil {
		t.Fatalf("conversion touched its source MKV: %v", err)
	}
	if _, err := os.Stat(mp4Path + ".partial"); !os.IsNotExist(err) {
		t.Fatalf("partial file left behind: %v", err)
	}
	fi, err := os.Stat(mp4Path)
	if err != nil {
		t.Fatalf("MP4 not written: %v", err)
	}
	if stats.Bytes != uint64(fi.Size()) {
		t.Fatalf("stats.Bytes = %d, file size = %d", stats.Bytes, fi.Size())
	}
	if stats.DurationMs != 400 {
		t.Fatalf("stats.DurationMs = %d, want 400 (the video end hint)", stats.DurationMs)
	}
	// 4 video samples + 13 AAC packets (12 input frames + the priming packet).
	if stats.Blocks != 4+13 {
		t.Fatalf("stats.Blocks = %d, want %d", stats.Blocks, 4+13)
	}

	probe := ffmpegCheck(t, mp4Path)
	if !probe.ok {
		return
	}
	for _, want := range []string{"Video: h264", "Audio: aac", "160x90"} {
		if !strings.Contains(probe.listing, want) {
			t.Fatalf("ffmpeg stream listing lacks %q:\n%s", want, probe.listing)
		}
	}
	checkDuration(t, probe, 400)
	// ffmpeg trims the priming frame via the edit list but keeps the decoder's
	// full last AAC frame; the presented length is 11520 samples.
	samples := len(probe.pcm) / 4
	if samples < 11520 || samples > 11520+1024 {
		t.Fatalf("decoded %d audio samples, want 11520 presented (+ at most one padded AAC frame)", samples)
	}
	// The AAC priming skip must place input sample 0 at presentation sample 0:
	// silence, tone, silence, tone at their exact offsets.
	const margin = 96 // let the MDCT overlap ring across the hard edges
	check := func(name string, start, n int, wantSilent bool) {
		t.Helper()
		rms := pcmRMS(probe.pcm, start+margin, n-2*margin)
		if wantSilent && rms > 150 {
			t.Fatalf("%s at samples %d..%d is not silent: RMS %.0f", name, start, start+n, rms)
		}
		if !wantSilent && rms < 800 {
			t.Fatalf("%s at samples %d..%d is missing: RMS %.0f", name, start, start+n, rms)
		}
	}
	check("leading silence", 0, 4800, true)
	check("first tone", 4800, 960, false)
	check("gap silence", 5760, 4800, true)
	check("second tone", 10560, 960, false)
	if samples > 11520 {
		// Whatever the decoder padded past the presented end is silence.
		if rms := pcmRMS(probe.pcm, 11520+margin, samples-11520-margin); rms > 150 {
			t.Fatalf("padding past the presented audio end is not silent: RMS %.0f", rms)
		}
	}
}

// An audio-only recording converts to an MP4 with only the AAC track, and
// arrival jitter below the gap threshold is treated as continuous audio rather
// than padded with silence.
func TestConvertRecordingToMP4AudioOnly(t *testing.T) {
	if !decode.AACEncoderAvailable() {
		t.Skip("FFmpeg runtime has no AAC encoder")
	}
	dir := t.TempDir()
	mkvPath := filepath.Join(dir, "voice.mkv")
	mp4Path := filepath.Join(dir, "voice.mp4")
	// Two 20 ms blocks; the second is stamped 25 ms after the first, 5 ms of
	// jitter that must not insert silence. 1920 samples total, 2 input frames,
	// so 3 AAC packets and a 40 ms presented duration.
	audio := [][]byte{testTonePCM(20, 440), testTonePCM(20, 440)}
	writeTestMKV(t, mkvPath, false, nil, audio, []int64{0, 25}, 60)

	stats, err := convertRecordingToMP4(mkvPath, mp4Path)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if stats.Blocks != 3 {
		t.Fatalf("stats.Blocks = %d, want 3 AAC packets", stats.Blocks)
	}
	if stats.DurationMs != 40 {
		t.Fatalf("stats.DurationMs = %d, want 40 (1920 samples)", stats.DurationMs)
	}
	probe := ffmpegCheck(t, mp4Path)
	if !probe.ok {
		return
	}
	if !strings.Contains(probe.listing, "Audio: aac") || strings.Contains(probe.listing, "Video:") {
		t.Fatalf("audio-only MP4 stream listing:\n%s", probe.listing)
	}
	checkDuration(t, probe, 40)
	samples := len(probe.pcm) / 4
	if samples < 1920 || samples > 1920+1024 {
		t.Fatalf("decoded %d audio samples, want 1920 presented (+ at most one padded AAC frame)", samples)
	}
	if rms := pcmRMS(probe.pcm, 96, 1920-192); rms < 800 {
		t.Fatalf("decoded tone RMS %.0f, want the 440 Hz tone", rms)
	}
	if samples > 1920 {
		if rms := pcmRMS(probe.pcm, 1920+96, samples-1920-96); rms > 150 {
			t.Fatalf("padding past the presented audio end is not silent: RMS %.0f", rms)
		}
	}
}

// A video-only recording converts with the picture track alone, and a Matroska
// file that declares an audio track but never received a block still produces a
// video-only MP4 rather than an empty AAC track.
func TestConvertRecordingToMP4VideoOnly(t *testing.T) {
	if !decode.AACEncoderAvailable() {
		t.Skip("FFmpeg runtime has no AAC encoder")
	}
	for name, audio := range map[string][][]byte{
		"no audio track":    nil,
		"empty audio track": {},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			mkvPath := filepath.Join(dir, "clip.mkv")
			mp4Path := filepath.Join(dir, "clip.mp4")
			writeTestMKV(t, mkvPath, true, nil, audio, nil, 134)
			stats, err := convertRecordingToMP4(mkvPath, mp4Path)
			if err != nil {
				t.Fatalf("convert: %v", err)
			}
			if stats.Blocks != 4 {
				t.Fatalf("stats.Blocks = %d, want the 4 video samples", stats.Blocks)
			}
			if stats.DurationMs != 134 {
				t.Fatalf("stats.DurationMs = %d, want 134", stats.DurationMs)
			}
			probe := ffmpegCheck(t, mp4Path)
			if !probe.ok {
				return
			}
			if !strings.Contains(probe.listing, "Video: h264") || probe.hasAudio {
				t.Fatalf("video-only MP4 stream listing:\n%s", probe.listing)
			}
			checkDuration(t, probe, 134)
		})
	}
}

// A failed conversion never leaves a partial or broken .mp4 behind: the
// temporary file is removed and the source Matroska file stays untouched.
func TestConvertRecordingToMP4FailureCleansUp(t *testing.T) {
	dir := t.TempDir()
	mp4Path := filepath.Join(dir, "out.mp4")

	if _, err := convertRecordingToMP4(filepath.Join(dir, "missing.mkv"), mp4Path); err == nil {
		t.Fatal("converting a missing MKV succeeded")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Fatalf("failed conversion left files behind: %v", names)
	}

	// A file that is not Matroska at all fails at the open and leaves nothing.
	bad := filepath.Join(dir, "bad.mkv")
	if err := os.WriteFile(bad, []byte("not a matroska file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := convertRecordingToMP4(bad, mp4Path); err == nil {
		t.Fatal("converting garbage succeeded")
	}
	if _, err := os.Stat(mp4Path); !os.IsNotExist(err) {
		t.Fatalf("failed conversion created the MP4: %v", err)
	}
	if _, err := os.Stat(mp4Path + ".partial"); !os.IsNotExist(err) {
		t.Fatalf("failed conversion left the partial file: %v", err)
	}
	if _, err := os.Stat(bad); err != nil {
		t.Fatalf("failed conversion removed its source: %v", err)
	}
}

// checkMP4ContainsAACFrames verifies that every AAC packet the encoder
// produced appears in the MP4 payload in order: the audio was remuxed, not
// re-encoded.
func checkMP4ContainsAACFrames(t *testing.T, mp4Path string, packets [][]byte) {
	t.Helper()
	raw, err := os.ReadFile(mp4Path)
	if err != nil {
		t.Fatalf("reading MP4: %v", err)
	}
	pos := 0
	for i, p := range packets {
		at := bytes.Index(raw[pos:], p)
		if at < 0 {
			t.Fatalf("AAC packet %d (% x) not found in the MP4 payload after offset %d", i, p, pos)
		}
		pos += at + len(p)
	}
}

// TestConvertRecordingToMP4RemuxesAACWorkFile converts a work file whose
// audio the recording worker already encoded: the AAC frames are copied into
// the MP4 unchanged (no encoder is involved; the frames here are synthetic)
// and the audio/video timeline of the work file is preserved.
func TestConvertRecordingToMP4RemuxesAACWorkFile(t *testing.T) {
	dir := t.TempDir()
	mkvPath := filepath.Join(dir, "rec.mkv")
	mp4Path := filepath.Join(dir, "rec.mp4")
	enc := newFakeAACEncoder()
	// Video at 0/33/66/100 ms, end hint 400 ms; audio tones at 100 and 220 ms
	// with 100 ms of leading silence and a 100 ms hole between them: 11520
	// samples, 13 AAC frames.
	audio := [][]byte{testTonePCM(20, 440), testTonePCM(20, 880)}
	workStats := writeTestAACMKV(t, mkvPath, true, nil, audio, []int64{100, 220}, 400, enc)
	if workStats.DurationMs != 400 {
		t.Fatalf("work file duration = %d, want 400 (end hint)", workStats.DurationMs)
	}
	if len(enc.payloads) != 13 {
		t.Fatalf("encoder produced %d frames, want 13", len(enc.payloads))
	}

	stats, err := convertRecordingToMP4(mkvPath, mp4Path)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if stats.Blocks != 4+13 {
		t.Fatalf("stats.Blocks = %d, want the 4 video samples and 13 remuxed AAC frames", stats.Blocks)
	}
	if stats.DurationMs != 400 {
		t.Fatalf("stats.DurationMs = %d, want 400", stats.DurationMs)
	}
	fi, err := os.Stat(mp4Path)
	if err != nil {
		t.Fatalf("MP4 not written: %v", err)
	}
	if stats.Bytes != uint64(fi.Size()) {
		t.Fatalf("stats.Bytes = %d, file size = %d", stats.Bytes, fi.Size())
	}
	if _, err := os.Stat(mp4Path + ".partial"); !os.IsNotExist(err) {
		t.Fatalf("partial file left behind: %v", err)
	}
	if _, err := os.Stat(mkvPath); err != nil {
		t.Fatalf("conversion touched its source MKV: %v", err)
	}
	checkMP4ContainsAACFrames(t, mp4Path, enc.payloads)
}

// With real AAC frames the remuxed MP4 decodes cleanly in ffmpeg and the AAC
// edit list trims the encoder priming, so the tones sit at the exact offsets
// the work file carries them at — the same placement the PCM conversion
// produces by encoding the same audio.
func TestConvertRecordingToMP4AACRemuxTonePlacement(t *testing.T) {
	if !decode.AACEncoderAvailable() {
		t.Skip("FFmpeg runtime has no AAC encoder")
	}
	enc, err := decode.NewAACEncoder(decode.AACEncoderOptions{SampleRate: 48000, Channels: 2, BitRate: decode.DefaultAACBitRate})
	if err != nil {
		t.Fatalf("NewAACEncoder: %v", err)
	}
	defer enc.Close()
	dir := t.TempDir()
	mkvPath := filepath.Join(dir, "rec.mkv")
	mp4Path := filepath.Join(dir, "rec.mp4")
	audio := [][]byte{testTonePCM(20, 440), testTonePCM(20, 880)}
	writeTestAACMKV(t, mkvPath, true, nil, audio, []int64{100, 220}, 400, enc)

	stats, err := convertRecordingToMP4(mkvPath, mp4Path)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if stats.Blocks != 4+13 || stats.DurationMs != 400 {
		t.Fatalf("stats = %+v, want %d blocks and 400 ms", stats, 4+13)
	}
	probe := ffmpegCheck(t, mp4Path)
	if !probe.ok {
		return
	}
	for _, want := range []string{"Video: h264", "Audio: aac", "160x90"} {
		if !strings.Contains(probe.listing, want) {
			t.Fatalf("ffmpeg stream listing lacks %q:\n%s", want, probe.listing)
		}
	}
	checkDuration(t, probe, 400)
	samples := len(probe.pcm) / 4
	if samples < 11520 || samples > 11520+1024 {
		t.Fatalf("decoded %d audio samples, want 11520 presented (+ at most one padded AAC frame)", samples)
	}
	const margin = 96
	check := func(name string, start, n int, wantSilent bool) {
		t.Helper()
		rms := pcmRMS(probe.pcm, start+margin, n-2*margin)
		if wantSilent && rms > 150 {
			t.Fatalf("%s at samples %d..%d is not silent: RMS %.0f", name, start, start+n, rms)
		}
		if !wantSilent && rms < 800 {
			t.Fatalf("%s at samples %d..%d is missing: RMS %.0f", name, start, start+n, rms)
		}
	}
	check("leading silence", 0, 4800, true)
	check("first tone", 4800, 960, false)
	check("gap silence", 5760, 4800, true)
	check("second tone", 10560, 960, false)
	if samples > 11520 {
		if rms := pcmRMS(probe.pcm, 11520+margin, samples-11520-margin); rms > 150 {
			t.Fatalf("padding past the presented audio end is not silent: RMS %.0f", rms)
		}
	}
}

// An audio-only AAC work file remuxes with the AAC track alone, keeping the
// presented duration (arrival jitter below the gap threshold stays continuous
// audio because the timeline was applied while capturing).
func TestConvertRecordingToMP4AACAudioOnly(t *testing.T) {
	t.Run("remux", func(t *testing.T) {
		dir := t.TempDir()
		mkvPath := filepath.Join(dir, "voice.mkv")
		mp4Path := filepath.Join(dir, "voice.mp4")
		enc := newFakeAACEncoder()
		audio := [][]byte{testTonePCM(20, 440), testTonePCM(20, 440)}
		writeTestAACMKV(t, mkvPath, false, nil, audio, []int64{0, 25}, 60, enc)
		stats, err := convertRecordingToMP4(mkvPath, mp4Path)
		if err != nil {
			t.Fatalf("convert: %v", err)
		}
		if stats.Blocks != 3 {
			t.Fatalf("stats.Blocks = %d, want 3 AAC frames", stats.Blocks)
		}
		if stats.DurationMs != 40 {
			t.Fatalf("stats.DurationMs = %d, want 40 (1920 presented samples)", stats.DurationMs)
		}
		checkMP4ContainsAACFrames(t, mp4Path, enc.payloads)
	})
	t.Run("ffmpeg decode", func(t *testing.T) {
		if !decode.AACEncoderAvailable() {
			t.Skip("FFmpeg runtime has no AAC encoder")
		}
		enc, err := decode.NewAACEncoder(decode.AACEncoderOptions{SampleRate: 48000, Channels: 2, BitRate: decode.DefaultAACBitRate})
		if err != nil {
			t.Fatalf("NewAACEncoder: %v", err)
		}
		defer enc.Close()
		dir := t.TempDir()
		mkvPath := filepath.Join(dir, "voice.mkv")
		mp4Path := filepath.Join(dir, "voice.mp4")
		audio := [][]byte{testTonePCM(20, 440), testTonePCM(20, 440)}
		writeTestAACMKV(t, mkvPath, false, nil, audio, []int64{0, 25}, 60, enc)
		stats, err := convertRecordingToMP4(mkvPath, mp4Path)
		if err != nil {
			t.Fatalf("convert: %v", err)
		}
		if stats.Blocks != 3 || stats.DurationMs != 40 {
			t.Fatalf("stats = %+v, want 3 frames and 40 ms", stats)
		}
		probe := ffmpegCheck(t, mp4Path)
		if !probe.ok {
			return
		}
		if !strings.Contains(probe.listing, "Audio: aac") || strings.Contains(probe.listing, "Video:") {
			t.Fatalf("audio-only MP4 stream listing:\n%s", probe.listing)
		}
		checkDuration(t, probe, 40)
		samples := len(probe.pcm) / 4
		if samples < 1920 || samples > 1920+1024 {
			t.Fatalf("decoded %d audio samples, want 1920 presented (+ at most one padded AAC frame)", samples)
		}
		if rms := pcmRMS(probe.pcm, 96, 1920-192); rms < 800 {
			t.Fatalf("decoded tone RMS %.0f, want the 440 Hz tone", rms)
		}
		if samples > 1920 {
			if rms := pcmRMS(probe.pcm, 1920+96, samples-1920-96); rms > 150 {
				t.Fatalf("padding past the presented audio end is not silent: RMS %.0f", rms)
			}
		}
	})
}

// A work file that declares an A_AAC track but never received a frame
// converts to a video-only MP4 rather than an empty AAC track.
func TestConvertRecordingToMP4AACVideoOnly(t *testing.T) {
	dir := t.TempDir()
	mkvPath := filepath.Join(dir, "clip.mkv")
	mp4Path := filepath.Join(dir, "clip.mp4")
	enc := newFakeAACEncoder()
	writeTestAACMKV(t, mkvPath, true, nil, nil, nil, 134, enc)
	if len(enc.payloads) != 0 {
		t.Fatalf("encoder produced %d frames without audio input", len(enc.payloads))
	}
	stats, err := convertRecordingToMP4(mkvPath, mp4Path)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if stats.Blocks != 4 {
		t.Fatalf("stats.Blocks = %d, want the 4 video samples", stats.Blocks)
	}
	if stats.DurationMs != 134 {
		t.Fatalf("stats.DurationMs = %d, want 134", stats.DurationMs)
	}
	if _, err := os.Stat(mp4Path); err != nil {
		t.Fatalf("video-only AAC work file produced no MP4: %v", err)
	}
}

// An AAC work file cut off by a crash (unclosed header with an unknown
// Segment size, no Cues, Duration still zero) and truncated mid-cluster still
// converts: the complete blocks before the cut are remuxed into the MP4.
func TestConvertRecordingToMP4ToleratesTruncatedAACMKV(t *testing.T) {
	dir := t.TempDir()
	mkvPath := filepath.Join(dir, "cut.mkv")
	mp4Path := filepath.Join(dir, "cut.mp4")
	writeUnclosedAACMKV(t, mkvPath, true, 800, 40)
	info, err := os.Stat(mkvPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(mkvPath, info.Size()*3/4); err != nil {
		t.Fatal(err)
	}
	// Count the complete blocks the lenient reader still finds.
	rd, err := record.OpenMKVLenient(mkvPath)
	if err != nil {
		t.Fatalf("OpenMKVLenient: %v", err)
	}
	complete, video, audio := 0, 0, 0
	for {
		b, err := rd.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			rd.Close()
			t.Fatalf("lenient Next: %v", err)
		}
		complete++
		if b.Track == 1 {
			video++
		} else if b.Track == 2 {
			audio++
		}
	}
	rd.Close()
	if video == 0 || audio == 0 {
		t.Fatalf("truncated AAC work file has %d video and %d audio blocks, want both", video, audio)
	}

	stats, err := convertRecordingToMP4(mkvPath, mp4Path)
	if err != nil {
		t.Fatalf("conversion of a truncated AAC work file: %v", err)
	}
	if stats.Blocks != complete {
		t.Fatalf("stats.Blocks = %d, want the %d complete blocks before the cut", stats.Blocks, complete)
	}
	if stats.DurationMs <= 0 {
		t.Fatalf("stats.DurationMs = %d, want the surviving audio/video timeline", stats.DurationMs)
	}
	if _, err := os.Stat(mp4Path); err != nil {
		t.Fatalf("no MP4 written from the truncated capture: %v", err)
	}
	if _, err := os.Stat(mp4Path + ".partial"); !os.IsNotExist(err) {
		t.Fatalf("partial file left behind: %v", err)
	}
}

// An AAC work file with an unsupported audio format is refused without
// leaving a partial MP4 behind.
func TestConvertRecordingToMP4RejectsUnsupportedAACFormat(t *testing.T) {
	dir := t.TempDir()
	mkvPath := filepath.Join(dir, "odd.mkv")
	mp4Path := filepath.Join(dir, "odd.mp4")
	w, err := record.NewWriterWithAudio(mkvPath, nil, &record.AudioSpec{
		Codec:               record.AudioAAC,
		SampleRate:          44100,
		Channels:            2,
		AudioSpecificConfig: []byte{0x12, 0x10},
		EncoderDelay:        1024,
		FrameSamples:        1024,
	})
	if err != nil {
		t.Fatalf("NewWriterWithAudio: %v", err)
	}
	if err := w.AddAACFrame(0, 1024, []byte{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := convertRecordingToMP4(mkvPath, mp4Path); err == nil || !strings.Contains(err.Error(), "不支援") {
		t.Fatalf("convert = %v, want an unsupported audio format error", err)
	}
	if _, err := os.Stat(mp4Path); !os.IsNotExist(err) {
		t.Fatalf("failed conversion created the MP4: %v", err)
	}
	if _, err := os.Stat(mp4Path + ".partial"); !os.IsNotExist(err) {
		t.Fatalf("failed conversion left the partial file: %v", err)
	}
}
