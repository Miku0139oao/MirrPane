package airplayd

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

// fakeAACEncoder is a deterministic stand-in for decode.AACEncoder. It mimics
// the FFmpeg AAC encoder's output timeline: an initial priming packet with PTS
// -padding, then one packet per 1024-sample (frameSize) input frame with PTS
// at the frame's start sample, and a final packet when flushed. Each packet's
// payload is "aac!", a 16-bit frame index and the 16-bit sample count of the
// input frame that produced it (0 for the priming and final flush packets), so
// tests can match blocks end to end.
type fakeAACEncoder struct {
	frameSize int
	padding   int
	asc       []byte

	sent    int
	carry   []int16
	flushed bool
	closed  bool

	calls     []int    // samples per channel of every Encode call
	payloads  [][]byte // packets emitted so far, in order
	closes    int
	encodeErr error
	flushErr  error
}

func newFakeAACEncoder() *fakeAACEncoder {
	return &fakeAACEncoder{
		frameSize: 1024,
		padding:   1024,
		asc:       []byte{0x11, 0x90},
	}
}

func (f *fakeAACEncoder) emit(nb int) decode.EncodedPacket {
	idx := f.sent
	f.sent++
	data := make([]byte, 8)
	copy(data, "aac!")
	binary.BigEndian.PutUint16(data[4:], uint16(idx))
	binary.BigEndian.PutUint16(data[6:], uint16(nb))
	f.payloads = append(f.payloads, data)
	return decode.EncodedPacket{
		Data:     data,
		PTS:      int64(idx*f.frameSize - f.padding),
		Keyframe: true,
	}
}

func (f *fakeAACEncoder) Encode(pcm []int16) ([]decode.EncodedPacket, error) {
	if f.closed {
		return nil, errors.New("fake aac: encoder is closed")
	}
	if f.flushed {
		return nil, errors.New("fake aac: encoder is flushed")
	}
	if f.encodeErr != nil {
		return nil, f.encodeErr
	}
	if len(pcm)%2 != 0 {
		return nil, errors.New("fake aac: partial stereo sample")
	}
	f.calls = append(f.calls, len(pcm)/2)
	f.carry = append(f.carry, pcm...)
	frameVals := f.frameSize * 2
	var out []decode.EncodedPacket
	for len(f.carry) >= frameVals {
		f.carry = f.carry[frameVals:]
		out = append(out, f.emit(f.frameSize))
	}
	return out, nil
}

func (f *fakeAACEncoder) Flush() ([]decode.EncodedPacket, error) {
	if f.closed {
		return nil, errors.New("fake aac: encoder is closed")
	}
	if f.flushed {
		return nil, nil
	}
	f.flushed = true
	if f.flushErr != nil {
		return nil, f.flushErr
	}
	var out []decode.EncodedPacket
	if len(f.carry) > 0 {
		nb := len(f.carry) / 2
		f.carry = nil
		out = append(out, f.emit(nb))
	}
	// The encoder drains one final packet on flush: total packets are the
	// number of input frames plus the priming packet.
	out = append(out, f.emit(0))
	return out, nil
}

func (f *fakeAACEncoder) ExtraData() []byte   { return append([]byte(nil), f.asc...) }
func (f *fakeAACEncoder) FrameSize() int      { return f.frameSize }
func (f *fakeAACEncoder) InitialPadding() int { return f.padding }
func (f *fakeAACEncoder) Close() {
	f.closes++
	f.closed = true
}

// videoFixture returns the tiny H.264 fixture as AVC samples for the recorded
// video track.
func videoFixture(t *testing.T) (vs *record.VideoSpec, samples [][]byte, keys []bool) {
	t.Helper()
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
	return vs, samples, keys
}

// writeTestAACMKV writes an MP4 work file the way the recording worker does:
// the tiny H.264 fixture as the video track (when video is true) and AAC
// frames produced by enc from the given PCM chunks on the wall-clock audio
// timeline (leading silence, jitter tolerance and gap fill exactly as the
// converter's PCM path). It returns the work file's stats.
func writeTestAACMKV(t *testing.T, path string, video bool, videoTimes []int64, pcm [][]byte, pcmTimes []int64, endMs int64, enc recordAACEncoder) record.Stats {
	t.Helper()
	var vs *record.VideoSpec
	var samples [][]byte
	var keys []bool
	if video {
		vs, samples, keys = videoFixture(t)
		if videoTimes == nil {
			videoTimes = []int64{0, 33, 66, 100}
		}
	}
	spec := &record.AudioSpec{
		Codec:               record.AudioAAC,
		SampleRate:          48000,
		Channels:            2,
		AudioSpecificConfig: enc.ExtraData(),
		EncoderDelay:        enc.InitialPadding(),
		FrameSamples:        enc.FrameSize(),
	}
	w, err := record.NewWriterWithAudio(path, vs, spec)
	if err != nil {
		t.Fatalf("NewWriterWithAudio: %v", err)
	}
	for i, s := range samples {
		if err := w.AddVideo(videoTimes[i], keys[i], s); err != nil {
			t.Fatalf("AddVideo %d: %v", i, err)
		}
	}
	tl := &audioTimeline{enc: enc, padding: int64(enc.InitialPadding())}
	for i, chunk := range pcm {
		if err := tl.addPCM(w, pcmTimes[i], chunk); err != nil {
			t.Fatalf("addPCM %d: %v", i, err)
		}
	}
	if err := tl.finish(w); err != nil {
		t.Fatalf("finish: %v", err)
	}
	w.MarkEnd(endMs)
	stats, err := w.Close()
	if err != nil {
		t.Fatalf("Close MKV: %v", err)
	}
	return stats
}

// writeUnclosedAACMKV writes a work file the way a process killed without
// Close leaves it: the header names the AAC track, clusters flushed so far
// are on disk, Duration is still the placeholder and there are no Cues.
func writeUnclosedAACMKV(t *testing.T, path string, video bool, videoMs, frames int) {
	t.Helper()
	dir := t.TempDir()
	openPath := filepath.Join(dir, "open.mkv")
	var vs *record.VideoSpec
	var samples [][]byte
	var keys []bool
	if video {
		vs, samples, keys = videoFixture(t)
	}
	spec := &record.AudioSpec{
		Codec:               record.AudioAAC,
		SampleRate:          48000,
		Channels:            2,
		AudioSpecificConfig: []byte{0x11, 0x90},
		EncoderDelay:        1024,
		FrameSamples:        1024,
	}
	w, err := record.NewWriterWithAudio(openPath, vs, spec)
	if err != nil {
		t.Fatalf("NewWriterWithAudio: %v", err)
	}
	defer w.Close()
	if video {
		for i, ts := 0, int64(0); ts <= int64(videoMs); i, ts = i+1, ts+33 {
			if err := w.AddVideo(ts, keys[i%len(keys)], samples[i%len(samples)]); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := 0; i < frames; i++ {
		dur := 1024
		if i == frames-1 {
			dur = 480
		}
		f := make([]byte, 16)
		copy(f, "aac!")
		binary.BigEndian.PutUint32(f[4:], uint32(i))
		if err := w.AddAACFrame(int64(i)*1024, dur, f); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Tick(1 << 30); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if info, err := os.Stat(openPath); err == nil && info.Size() >= int64(w.Bytes()) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("writer did not reach the disk")
		}
		time.Sleep(time.Millisecond)
	}
	raw, err := os.ReadFile(openPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func pcm16LE(samples []int16) []byte {
	pcm := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(s))
	}
	return pcm
}

func enqueueAudioLE(wk *recordWorker, ts int64, samples []int16) {
	wk.enqueue(recordWork{kind: recordWorkAudio, ts: ts, data: pcm16LE(samples)})
}

// TestRecordWorkerEncodesAACWorkFile drives the recording worker with AAC
// requested: the worker opens the encoder, feeds it leading silence and gap
// fill on the sample timeline outside any producer lock, and writes A_AAC
// blocks whose sample positions, durations (including the trimmed final
// frame) and payloads match the encoder's packets.
func TestRecordWorkerEncodesAACWorkFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "work.mkv")
	enc := newFakeAACEncoder()
	opens := 0
	var mu sync.Mutex
	var notes []string
	wk := newRecordWorker(path, nil, recordAudioOptions{
		withAudio: true,
		aac:       true,
		openAAC: func() (recordAACEncoder, error) {
			opens++
			return enc, nil
		},
	}, 0, 0, nil, nil, func(note string) {
		mu.Lock()
		notes = append(notes, note)
		mu.Unlock()
	})
	chunk := testToneSamples(960) // 20 ms
	enqueueAudioLE(wk, 40, chunk) // 40 ms of leading silence (1920 samples)
	enqueueAudioLE(wk, 200, chunk)
	wk.requestClose(0, false)
	wk.wait()
	stats, openErr, writeErr, closeErr := wk.result()
	if openErr != nil || writeErr != nil || closeErr != nil {
		t.Fatalf("worker errors: open=%v write=%v close=%v", openErr, writeErr, closeErr)
	}
	if opens != 1 || enc.closes != 1 {
		t.Fatalf("encoder opened %d times, closed %d times, want 1/1", opens, enc.closes)
	}
	// 40 ms leading silence + 20 ms + 60 ms gap silence + 20 ms = 140 ms.
	wantCalls := []int{1920, 960, 4800, 1920, 960}
	if len(enc.calls) != len(wantCalls) {
		t.Fatalf("encoder input calls = %v, want %v", enc.calls, wantCalls)
	}
	for i := range wantCalls {
		if enc.calls[i] != wantCalls[i] {
			t.Fatalf("encoder input calls = %v, want %v", enc.calls, wantCalls)
		}
	}
	// 10560 input samples: 10 full AAC frames + 320 samples -> 12 packets.
	if stats.Blocks != 12 {
		t.Fatalf("stats.Blocks = %d, want 12 AAC frames", stats.Blocks)
	}
	if stats.DurationMs != 220 {
		t.Fatalf("stats.DurationMs = %d, want 220 (10560 presented samples)", stats.DurationMs)
	}

	r, err := record.OpenMKV(path)
	if err != nil {
		t.Fatalf("OpenMKV: %v", err)
	}
	defer r.Close()
	info := r.Info()
	if info.Audio == nil || info.Audio.Codec != record.AudioAAC {
		t.Fatalf("work file audio = %+v, want A_AAC", info.Audio)
	}
	if info.Audio.EncoderDelay != 1024 || info.Audio.FrameSamples != 1024 || len(info.Audio.AudioSpecificConfig) != 2 {
		t.Fatalf("AAC track header = %+v, want ASC with 1024-sample frames and 1024 priming", info.Audio)
	}
	if len(enc.payloads) != 12 {
		t.Fatalf("encoder emitted %d packets, want 12", len(enc.payloads))
	}
	for i := 0; i < 12; i++ {
		b, err := r.Next()
		if err != nil {
			t.Fatalf("Next %d: %v", i, err)
		}
		wantDur := 1024
		if i == 11 {
			wantDur = 320
		}
		if b.Track != 2 || b.AudioPTS != int64(i)*1024 || b.AudioDuration != wantDur {
			t.Fatalf("block %d = track %d pts %d dur %d, want track 2 pts %d dur %d", i, b.Track, b.AudioPTS, b.AudioDuration, i*1024, wantDur)
		}
		if !bytes.Equal(b.Data, enc.payloads[i]) {
			t.Fatalf("block %d payload = %x, want the encoder's packet %x", i, b.Data, enc.payloads[i])
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(notes) != 0 {
		t.Fatalf("worker reported errors: %v", notes)
	}
}

// TestRecordWorkerFallsBackToPCM checks the worker's clean fallback when AAC
// cannot be opened or cannot describe its stream: the work file is written
// with the lossless PCM track instead, byte for byte as captured.
func TestRecordWorkerFallsBackToPCM(t *testing.T) {
	chunk := testToneSamples(960)
	cases := map[string]func() (recordAACEncoder, error){
		"open fails":  func() (recordAACEncoder, error) { return nil, errors.New("no aac encoder") },
		"nil encoder": func() (recordAACEncoder, error) { return nil, nil },
		"invalid config": func() (recordAACEncoder, error) {
			enc := newFakeAACEncoder()
			enc.frameSize = 0
			return enc, nil
		},
	}
	for name, open := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "work.mkv")
			var notes []string
			var mu sync.Mutex
			wk := newRecordWorker(path, nil, recordAudioOptions{withAudio: true, aac: true, openAAC: open},
				0, 0, nil, nil, func(note string) {
					mu.Lock()
					notes = append(notes, note)
					mu.Unlock()
				})
			pcm := pcm16LE(chunk)
			wk.enqueue(recordWork{kind: recordWorkAudio, ts: 0, data: pcm})
			wk.requestClose(0, false)
			wk.wait()
			stats, openErr, writeErr, closeErr := wk.result()
			if openErr != nil || writeErr != nil || closeErr != nil {
				t.Fatalf("worker errors: open=%v write=%v close=%v", openErr, writeErr, closeErr)
			}
			if stats.Blocks != 1 || stats.DurationMs != 20 {
				t.Fatalf("stats = %+v, want one 20 ms PCM block", stats)
			}
			r, err := record.OpenMKV(path)
			if err != nil {
				t.Fatalf("OpenMKV: %v", err)
			}
			defer r.Close()
			if a := r.Info().Audio; a == nil || a.Codec != record.AudioPCM || a.BitDepth != 16 {
				t.Fatalf("work file audio = %+v, want 16-bit PCM", a)
			}
			b, err := r.Next()
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
			if b.Track != 2 || !bytes.Equal(b.Data, pcm) {
				t.Fatalf("PCM block = track %d (%d bytes), want the captured PCM", b.Track, len(b.Data))
			}
			mu.Lock()
			defer mu.Unlock()
			if len(notes) != 0 {
				t.Fatalf("fallback reported errors: %v", notes)
			}
		})
	}
}

// An AAC work file with no audio content still declares its track and closes
// cleanly without frames; the video-only capture survives.
func TestRecordWorkerAACNoAudio(t *testing.T) {
	path := filepath.Join(t.TempDir(), "work.mkv")
	enc := newFakeAACEncoder()
	vs, samples, _ := videoFixture(t)
	wk := newRecordWorker(path, vs, recordAudioOptions{
		withAudio: true,
		aac:       true,
		openAAC:   func() (recordAACEncoder, error) { return enc, nil },
	}, 0, 0, nil, nil, nil)
	wk.enqueue(recordWork{kind: recordWorkVideo, ts: 0, keyframe: true, data: samples[0]})
	wk.requestClose(0, false)
	wk.wait()
	stats, openErr, writeErr, closeErr := wk.result()
	if openErr != nil || writeErr != nil || closeErr != nil {
		t.Fatalf("worker errors: open=%v write=%v close=%v", openErr, writeErr, closeErr)
	}
	if stats.Blocks != 1 {
		t.Fatalf("stats.Blocks = %d, want the video block alone", stats.Blocks)
	}
	if len(enc.calls) != 0 || len(enc.payloads) != 0 || enc.closes != 1 {
		t.Fatalf("encoder state: calls=%v packets=%d closes=%d, want no input and a close", enc.calls, len(enc.payloads), enc.closes)
	}
	r, err := record.OpenMKV(path)
	if err != nil {
		t.Fatalf("OpenMKV: %v", err)
	}
	defer r.Close()
	if a := r.Info().Audio; a == nil || a.Codec != record.AudioAAC {
		t.Fatalf("audio track = %+v, want the declared A_AAC track", a)
	}
}

// The worker only opens an AAC encoder when asked: a PCM work file (the MKV
// recording format) never touches the encoder.
func TestRecordWorkerPCMDoesNotOpenAAC(t *testing.T) {
	path := filepath.Join(t.TempDir(), "work.mkv")
	opened := false
	wk := newRecordWorker(path, nil, recordAudioOptions{
		withAudio: true,
		aac:       false,
		openAAC: func() (recordAACEncoder, error) {
			opened = true
			return newFakeAACEncoder(), nil
		},
	}, 0, 0, nil, nil, nil)
	chunk := testToneSamples(960)
	wk.enqueue(recordWork{kind: recordWorkAudio, ts: 0, data: pcm16LE(chunk)})
	wk.requestClose(0, false)
	wk.wait()
	if opened {
		t.Fatal("a PCM work file opened the AAC encoder")
	}
	if _, _, _, closeErr := wk.result(); closeErr != nil {
		t.Fatalf("closeErr = %v", closeErr)
	}
}

// An encoder failure mid-recording is reported as a write error instead of
// silently dropping audio.
func TestRecordWorkerAACEncodeError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "work.mkv")
	enc := newFakeAACEncoder()
	enc.encodeErr = errors.New("aac encode failed")
	notes := make(chan string, 1)
	wk := newRecordWorker(path, nil, recordAudioOptions{
		withAudio: true,
		aac:       true,
		openAAC:   func() (recordAACEncoder, error) { return enc, nil },
	}, 0, 0, nil, nil, func(note string) {
		select {
		case notes <- note:
		default:
		}
	})
	enqueueAudioLE(wk, 0, testToneSamples(960))
	select {
	case note := <-notes:
		if !strings.Contains(note, "寫入錄影檔失敗") || !strings.Contains(note, "aac encode failed") {
			t.Fatalf("error note = %q, want the encode failure", note)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("encoder failure was not reported")
	}
	wk.requestClose(0, false)
	wk.wait()
	_, openErr, writeErr, closeErr := wk.result()
	if openErr != nil || closeErr != nil {
		t.Fatalf("openErr=%v closeErr=%v, want only the encode failure", openErr, closeErr)
	}
	if writeErr == nil || !strings.Contains(writeErr.Error(), "aac encode failed") {
		t.Fatalf("writeErr = %v, want the encode failure", writeErr)
	}
}

// The AAC work file the recording worker writes is a valid Matroska file that
// FFmpeg decodes without errors: CodecPrivate, CodecDelay, DefaultDuration
// and the DiscardPadding BlockGroup of the short final frame are understood by
// an independent demuxer/decoder.
func TestAACWorkMKVFFmpegDecodable(t *testing.T) {
	if !decode.AACEncoderAvailable() {
		t.Skip("FFmpeg runtime has no AAC encoder")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	enc, err := decode.NewAACEncoder(decode.AACEncoderOptions{SampleRate: 48000, Channels: 2, BitRate: decode.DefaultAACBitRate})
	if err != nil {
		t.Skipf("native AAC encoder unavailable: %v", err)
	}
	defer enc.Close()
	path := filepath.Join(t.TempDir(), "work.mkv")
	// 40 ms leading silence, 100 ms tone, then a video tail and an end hint
	// later than the audio.
	writeTestAACMKV(t, path, true, nil, [][]byte{testTonePCM(100, 440)}, []int64{40}, 300, enc)

	listing, _ := exec.Command(ffmpeg, "-hide_banner", "-nostdin", "-i", path).CombinedOutput()
	for _, want := range []string{"Video: h264", "Audio: aac", "48000 Hz, stereo"} {
		if !strings.Contains(string(listing), want) {
			t.Fatalf("ffmpeg stream listing lacks %q:\n%s", want, listing)
		}
	}
	cmd := exec.Command(ffmpeg, "-v", "error", "-nostdin", "-i", path, "-f", "null", "-")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil || stderr.Len() > 0 {
		t.Fatalf("ffmpeg could not decode the AAC work file: err=%v stderr=%q", err, stderr.String())
	}
}
