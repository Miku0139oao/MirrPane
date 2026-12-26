package airplayd

import (
	"bytes"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

// waitNotConverting polls the recorder until its background MP4 conversion
// settles, failing the test when it does not finish in time.
func waitNotConverting(t *testing.T, r *screenRecorder) apiRecording {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		st := r.Status()
		if !st.Converting {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("MP4 conversion did not settle: %+v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A recording with the default MP4 format captures Matroska while it runs,
// converts in the background after Stop, reports Converting (without advancing
// Seq) until the conversion finishes, refuses a new recording meanwhile,
// removes the Matroska capture on success and advances Seq with the MP4.
func TestScreenRecorderMP4ConvertsAfterStop(t *testing.T) {
	r, clock := newTestRecorder(t)
	fx := loadRecordFixture(t)
	started := make(chan struct{})
	release := make(chan struct{})
	type call struct{ mkv, mp4 string }
	calls := make(chan call, 1)
	r.convertFn = func(mkvPath, mp4Path string) (record.Stats, error) {
		calls <- call{mkvPath, mp4Path}
		close(started)
		<-release
		return record.Stats{Bytes: 4096, DurationMs: 150, Blocks: 7}, nil
	}

	path, err := r.Start(recordOptions{source: recordSourceAirPlay, withAudio: true, format: recordFormatMP4})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if filepath.Ext(path) != ".mp4" {
		t.Fatalf("MP4 recording path = %q, want .mp4", path)
	}
	mkvPath := strings.TrimSuffix(path, ".mp4") + ".mkv"

	r.WriteVideo(fx.aus[0], true)
	*clock = clock.Add(33 * time.Millisecond)
	pcm := make([]int16, 1920)
	r.WriteAudio(pcm, 48000, 2)
	*clock = clock.Add(20 * time.Millisecond)
	r.waitRecording() // let the recording worker apply the queued samples
	// While recording, the capture is the Matroska file; the MP4 appears only
	// when the conversion runs.
	if fi, err := os.Stat(mkvPath); err != nil || fi.Size() == 0 {
		t.Fatalf("capture MKV missing while recording: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("MP4 exists before the recording stopped: %v", err)
	}

	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	<-started
	st := r.Status()
	if st.Active || !st.Converting || st.Path != path || st.Seq != 0 || st.ElapsedMs == 0 || st.Bytes == 0 {
		t.Fatalf("converting status = %+v, want Converting at %q with no Seq advance", st, path)
	}
	if _, err := r.Start(recordOptions{source: recordSourceAirPlay, format: recordFormatMP4}); err == nil || !strings.Contains(err.Error(), "轉換") {
		t.Fatalf("Start during conversion = %v, want a conversion-in-progress refusal", err)
	}

	// Close waits for the conversion in progress so the file is complete.
	closed := make(chan struct{})
	go func() {
		r.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("Close returned while the MP4 conversion was still running")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return after the conversion finished")
	}

	if got := <-calls; got.mkv != mkvPath || got.mp4 != path {
		t.Fatalf("conversion called with (%q, %q), want (%q, %q)", got.mkv, got.mp4, mkvPath, path)
	}
	st = r.Status()
	if st.Active || st.Converting || st.Seq != 1 || st.Path != path || st.Bytes != 4096 || st.ElapsedMs != 150 || st.Note != "" {
		t.Fatalf("settled status = %+v, want the MP4 with Seq 1", st)
	}
	if _, err := os.Stat(mkvPath); !os.IsNotExist(err) {
		t.Fatalf("Matroska capture was not removed after conversion: %v", err)
	}
}

// Close on an active MP4 recording finalizes the capture and waits for its
// conversion, so an orderly shutdown leaves a complete MP4.
func TestScreenRecorderMP4CloseFinalizes(t *testing.T) {
	r, clock := newTestRecorder(t)
	fx := loadRecordFixture(t)
	started := make(chan struct{})
	release := make(chan struct{})
	r.convertFn = func(mkvPath, mp4Path string) (record.Stats, error) {
		close(started)
		<-release
		return record.Stats{Bytes: 2048, DurationMs: 40, Blocks: 2}, nil
	}
	path, err := r.Start(recordOptions{source: recordSourceAndroid, format: recordFormatMP4})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	mkvPath := strings.TrimSuffix(path, ".mp4") + ".mkv"
	r.WriteVideo(fx.aus[0], true)
	*clock = clock.Add(40 * time.Millisecond)

	closed := make(chan struct{})
	go func() {
		r.Close()
		close(closed)
	}()
	<-started
	select {
	case <-closed:
		t.Fatal("Close returned while the conversion of an active MP4 recording was running")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-closed
	st := r.Status()
	if st.Converting || st.Seq != 1 || st.Path != path || st.Bytes != 2048 || st.ElapsedMs != 40 || st.Note != "" {
		t.Fatalf("status after Close = %+v", st)
	}
	if _, err := os.Stat(mkvPath); !os.IsNotExist(err) {
		t.Fatalf("Matroska capture left behind after Close: %v", err)
	}
}

// A failed conversion keeps the complete Matroska recording and reports it
// with a note saying why the MP4 could not be produced, appended to any note
// the stop already carried.
func TestScreenRecorderMP4ConversionFailureKeepsMKV(t *testing.T) {
	convertErr := errors.New("aac 編碼器不可用")
	for name, tc := range map[string]struct {
		stop     func(r *screenRecorder)
		wantNote string
	}{
		"manual stop": {
			stop:     func(r *screenRecorder) { _ = r.Stop() },
			wantNote: "無法轉換為 MP4：aac 編碼器不可用",
		},
		"source stop note": {
			stop: func(r *screenRecorder) {
				r.StopSource(recordSourceAirPlay, "畫面格式變更，已自動結束錄影")
			},
			wantNote: "畫面格式變更，已自動結束錄影；無法轉換為 MP4：aac 編碼器不可用",
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, clock := newTestRecorder(t)
			fx := loadRecordFixture(t)
			r.convertFn = func(mkvPath, mp4Path string) (record.Stats, error) {
				return record.Stats{}, convertErr
			}
			path, err := r.Start(recordOptions{source: recordSourceAirPlay, withAudio: true, format: recordFormatMP4})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			mkvPath := strings.TrimSuffix(path, ".mp4") + ".mkv"
			r.WriteVideo(fx.aus[0], true)
			*clock = clock.Add(33 * time.Millisecond)
			r.WriteAudio(make([]int16, 1920), 48000, 2)
			*clock = clock.Add(20 * time.Millisecond)
			tc.stop(r)
			if st := r.Status(); !st.Converting || st.Path != path {
				t.Fatalf("status right after stop = %+v, want Converting at %q", st, path)
			}
			st := waitNotConverting(t, r)
			fi, err := os.Stat(mkvPath)
			if err != nil {
				t.Fatalf("Matroska recording lost after failed conversion: %v", err)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("failed conversion still produced an MP4: %v", err)
			}
			if st.Active || st.Seq != 1 || st.Path != mkvPath || st.Bytes != uint64(fi.Size()) || st.ElapsedMs == 0 || st.Note != tc.wantNote {
				t.Fatalf("status after failed conversion = %+v, want the MKV with note %q", st, tc.wantNote)
			}
		})
	}
}

// Stopping an MP4 recording that never received a sample produces no file, no
// conversion and the usual explanation.
func TestScreenRecorderMP4EmptyRecording(t *testing.T) {
	r, _ := newTestRecorder(t)
	converted := false
	r.convertFn = func(mkvPath, mp4Path string) (record.Stats, error) {
		converted = true
		return record.Stats{}, nil
	}
	path, err := r.Start(recordOptions{source: recordSourceAirPlay, format: recordFormatMP4})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	st := r.Status()
	if st.Active || st.Converting || st.Seq != 1 || st.Path != "" || st.Note != "沒有收到可錄製的內容" {
		t.Fatalf("status = %+v, want an empty recording ending", st)
	}
	if converted {
		t.Fatal("conversion ran for a recording with no content")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("empty MP4 recording left a file: %v", err)
	}
	if _, err := os.Stat(strings.TrimSuffix(path, ".mp4") + ".mkv"); !os.IsNotExist(err) {
		t.Fatalf("empty MP4 recording left its Matroska work file: %v", err)
	}
}

// An MP4 recording needs both its .mp4 name and its .mkv work name free, so a
// conversion never overwrites an earlier file of either kind.
func TestFreeRecordingPathMP4(t *testing.T) {
	dir := t.TempDir()
	stem := filepath.Join(dir, "MirrPane-20261222-120000")
	check := func(format, wantPath, wantWork string) {
		t.Helper()
		path, work, err := freeRecordingPath(stem, format)
		if err != nil {
			t.Fatalf("freeRecordingPath(%s): %v", format, err)
		}
		if path != wantPath || work != wantWork {
			t.Fatalf("freeRecordingPath(%s) = (%q, %q), want (%q, %q)", format, path, work, wantPath, wantWork)
		}
	}
	write := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	check(recordFormatMP4, stem+".mp4", stem+".mkv")
	check(recordFormatMKV, stem+".mkv", stem+".mkv")

	write("MirrPane-20261222-120000.mp4")
	check(recordFormatMP4, stem+"-2.mp4", stem+"-2.mkv")

	write("MirrPane-20261222-120000.mkv")
	check(recordFormatMP4, stem+"-2.mp4", stem+"-2.mkv")
	check(recordFormatMKV, stem+"-2.mkv", stem+"-2.mkv")

	// The .mp4 name of -2 is free but its .mkv work name is taken: skip to -3.
	write("MirrPane-20261222-120000-2.mkv")
	check(recordFormatMP4, stem+"-3.mp4", stem+"-3.mkv")
	check(recordFormatMKV, stem+"-3.mkv", stem+"-3.mkv")
}

// testToneSamples returns n interleaved stereo samples of a 440 Hz sine.
func testToneSamples(n int) []int16 {
	pcm := make([]int16, n*2)
	for i := 0; i < n; i++ {
		v := int16(8000 * math.Sin(2*math.Pi*440*float64(i)/48000))
		pcm[i*2], pcm[i*2+1] = v, v
	}
	return pcm
}

// End to end with the real converter and the FFmpeg AAC encoder: a recorder
// MP4 session leaves a playable .mp4 with both tracks, no Matroska file and
// no partial file, and ffmpeg decodes it cleanly.
func TestScreenRecorderMP4EndToEnd(t *testing.T) {
	if !decode.AACEncoderAvailable() {
		t.Skip("FFmpeg runtime has no AAC encoder")
	}
	r, clock := newTestRecorder(t)
	fx := loadRecordFixture(t)
	path, err := r.Start(recordOptions{source: recordSourceAirPlay, withAudio: true, format: recordFormatMP4})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	r.WriteVideo(fx.aus[0], true)
	*clock = clock.Add(40 * time.Millisecond)
	r.WriteAudio(testToneSamples(4800), 48000, 2) // 100 ms of tone
	for _, au := range fx.aus[1:] {
		*clock = clock.Add(33 * time.Millisecond)
		r.WriteVideo(au, true)
	}
	*clock = clock.Add(100 * time.Millisecond)
	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	st := waitNotConverting(t, r)
	if st.Active || st.Converting || st.Seq != 1 || st.Path != path || st.Note != "" || st.Bytes == 0 || st.ElapsedMs != 239 {
		t.Fatalf("settled status = %+v, want the 239 ms MP4", st)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("converted MP4 missing: %v", err)
	}
	if st.Bytes != uint64(fi.Size()) {
		t.Fatalf("status bytes = %d, file size = %d", st.Bytes, fi.Size())
	}
	for _, gone := range []string{strings.TrimSuffix(path, ".mp4") + ".mkv", path + ".partial"} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("leftover file after conversion: %s (%v)", gone, err)
		}
	}
	probe := ffmpegCheck(t, path)
	if !probe.ok {
		return
	}
	for _, want := range []string{"Video: h264", "Audio: aac", "160x90"} {
		if !strings.Contains(probe.listing, want) {
			t.Fatalf("ffmpeg stream listing lacks %q:\n%s", want, probe.listing)
		}
	}
	// 40 ms of leading silence (1920 samples) + 100 ms of tone = 6720 samples.
	if samples := len(probe.pcm) / 4; samples < 6720 || samples > 6720+1024 {
		t.Fatalf("decoded %d audio samples, want 6720 presented", samples)
	}
	// The tone starts after 40 ms of leading silence (1920 samples).
	if rms := pcmRMS(probe.pcm, 1920+96, 4800-192); rms < 800 {
		t.Fatalf("decoded tone RMS %.0f, want the tone after the leading silence", rms)
	}
	if rms := pcmRMS(probe.pcm, 96, 1920-192); rms > 150 {
		t.Fatalf("leading silence RMS %.0f, want silence", rms)
	}
}

// capturedWork is a work file read inside a fake conversion: its track
// descriptors and every block.
type capturedWork struct {
	video  *record.VideoSpec
	audio  *record.MKVAudioSpec
	blocks []record.MKVBlock
	err    error
}

func readCapturedWork(mkvPath string) capturedWork {
	cw := capturedWork{}
	rd, err := record.OpenMKV(mkvPath)
	if err != nil {
		cw.err = err
		return cw
	}
	defer rd.Close()
	info := rd.Info()
	cw.video, cw.audio = info.Video, info.Audio
	for {
		b, err := rd.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			cw.err = err
			break
		}
		cw.blocks = append(cw.blocks, b)
	}
	return cw
}

func waitCapturedWork(t *testing.T, ch <-chan capturedWork) capturedWork {
	t.Helper()
	select {
	case cw := <-ch:
		if cw.err != nil {
			t.Fatalf("reading the work file: %v", cw.err)
		}
		return cw
	case <-time.After(10 * time.Second):
		t.Fatal("the MP4 conversion did not run")
	}
	return capturedWork{}
}

// splitWorkAudio returns the audio blocks of a captured work file with their
// sample positions and durations checked against the expected sequence.
func checkCapturedAudio(t *testing.T, blocks []record.MKVBlock, wantPTS []int64, wantDur []int) []record.MKVBlock {
	t.Helper()
	var audio []record.MKVBlock
	for _, b := range blocks {
		if b.Track == 2 {
			audio = append(audio, b)
		}
	}
	if len(audio) != len(wantPTS) {
		t.Fatalf("work file has %d audio blocks, want %d", len(audio), len(wantPTS))
	}
	for i, b := range audio {
		if b.AudioPTS != wantPTS[i] || b.AudioDuration != wantDur[i] {
			t.Fatalf("audio block %d = pts %d dur %d, want %d/%d", i, b.AudioPTS, b.AudioDuration, wantPTS[i], wantDur[i])
		}
	}
	return audio
}

// An MP4 recording with the AAC encoder available encodes the captured audio
// on the recording worker: the work file carries an A_AAC track whose frames
// follow the wall-clock sample timeline (leading silence, priming, trimmed
// final frame) and match the encoder's packets.
func TestScreenRecorderMP4CapturesAACWorkFile(t *testing.T) {
	r, clock := newTestRecorder(t)
	fx := loadRecordFixture(t)
	enc := newFakeAACEncoder()
	r.aacAvailable = func() bool { return true }
	opens := 0
	r.openAAC = func() (recordAACEncoder, error) {
		opens++
		return enc, nil
	}
	works := make(chan capturedWork, 1)
	r.convertFn = func(mkvPath, mp4Path string) (record.Stats, error) {
		cw := readCapturedWork(mkvPath)
		works <- cw
		return record.Stats{Bytes: 4096, DurationMs: 239, Blocks: len(cw.blocks)}, nil
	}
	path, err := r.Start(recordOptions{source: recordSourceAirPlay, withAudio: true, format: recordFormatMP4})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !r.workAAC {
		t.Fatal("MP4 Start with audio did not select the AAC work file")
	}
	r.WriteVideo(fx.aus[0], true)
	*clock = clock.Add(40 * time.Millisecond)
	r.WriteAudio(testToneSamples(4800), 48000, 2) // 100 ms of tone
	for _, au := range fx.aus[1:] {
		*clock = clock.Add(33 * time.Millisecond)
		r.WriteVideo(au, true)
	}
	*clock = clock.Add(100 * time.Millisecond)
	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	cw := waitCapturedWork(t, works)
	st := waitNotConverting(t, r)
	if st.Active || st.Converting || st.Seq != 1 || st.Path != path || st.Note != "" || st.ElapsedMs != 239 || st.Bytes != 4096 {
		t.Fatalf("settled status = %+v, want the converted 239 ms MP4", st)
	}
	if opens != 1 {
		t.Fatalf("AAC encoder opened %d times, want 1", opens)
	}
	if cw.video == nil || cw.video.Width != 160 || cw.video.Height != 90 {
		t.Fatalf("work video track = %+v, want the 160x90 fixture", cw.video)
	}
	a := cw.audio
	if a == nil || a.Codec != record.AudioAAC || a.SampleRate != 48000 || a.Channels != 2 {
		t.Fatalf("work audio track = %+v, want AAC 48 kHz stereo", a)
	}
	if a.EncoderDelay != 1024 || a.FrameSamples != 1024 || !bytes.Equal(a.AudioSpecificConfig, []byte{0x11, 0x90}) {
		t.Fatalf("work AAC header = %+v, want 1024 priming/frames and ASC 11 90", a)
	}
	// 40 ms leading silence + 100 ms tone = 6720 samples: 7 input frames and
	// 6720 - 6*1024 = 576 samples in the trimmed final frame.
	wantPTS := []int64{0, 1024, 2048, 3072, 4096, 5120, 6144, 7168}
	wantDur := []int{1024, 1024, 1024, 1024, 1024, 1024, 1024, 576}
	audio := checkCapturedAudio(t, cw.blocks, wantPTS, wantDur)
	if len(enc.payloads) != len(audio) {
		t.Fatalf("encoder emitted %d packets, work file has %d", len(enc.payloads), len(audio))
	}
	for i := range audio {
		if !bytes.Equal(audio[i].Data, enc.payloads[i]) {
			t.Fatalf("work audio block %d differs from encoder packet %x", i, enc.payloads[i])
		}
	}
	video := 0
	for _, b := range cw.blocks {
		if b.Track == 1 {
			video++
		}
	}
	if video != 4 {
		t.Fatalf("work file has %d video blocks, want 4", video)
	}
	wantCalls := []int{1920, 4800}
	if len(enc.calls) != 2 || enc.calls[0] != wantCalls[0] || enc.calls[1] != wantCalls[1] {
		t.Fatalf("encoder input calls = %v, want %v (leading silence then the tone)", enc.calls, wantCalls)
	}
	if enc.closes != 1 {
		t.Fatalf("encoder closed %d times, want 1", enc.closes)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("fake conversion left an MP4: %v", err)
	}
	if _, err := os.Stat(strings.TrimSuffix(path, ".mp4") + ".mkv"); !os.IsNotExist(err) {
		t.Fatalf("work file left behind after conversion: %v", err)
	}
}

// An audio-only MP4 recording captures an A_AAC track alone in its work file:
// the four 40 ms chunks land contiguously on the sample timeline, and the
// final frame is trimmed to the exact captured length.
func TestScreenRecorderMP4AudioOnlyCapturesAACWorkFile(t *testing.T) {
	r, clock := newTestRecorder(t)
	enc := newFakeAACEncoder()
	r.aacAvailable = func() bool { return true }
	r.openAAC = func() (recordAACEncoder, error) { return enc, nil }
	works := make(chan capturedWork, 1)
	r.convertFn = func(mkvPath, mp4Path string) (record.Stats, error) {
		cw := readCapturedWork(mkvPath)
		works <- cw
		return record.Stats{Bytes: 2048, DurationMs: 160, Blocks: len(cw.blocks)}, nil
	}
	path, err := r.Start(recordOptions{source: recordSourceAirPlay, audioOnly: true, format: recordFormatMP4})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	pcm := testToneSamples(1920) // 40 ms
	for i := 0; i < 4; i++ {
		*clock = clock.Add(20 * time.Millisecond)
		r.WriteAudio(pcm, 48000, 2)
	}
	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	cw := waitCapturedWork(t, works)
	st := waitNotConverting(t, r)
	if st.Active || st.Converting || st.Seq != 1 || st.Path != path || st.Note != "" || st.ElapsedMs != 160 || st.Bytes != 2048 {
		t.Fatalf("settled status = %+v, want the 160 ms audio-only MP4", st)
	}
	if cw.video != nil {
		t.Fatalf("audio-only work file carries a video track: %+v", cw.video)
	}
	if a := cw.audio; a == nil || a.Codec != record.AudioAAC {
		t.Fatalf("work audio track = %+v, want AAC", a)
	}
	// 7680 samples: 7 full frames + 512 in the final frame, 9 frames with the
	// priming packet.
	wantPTS := []int64{0, 1024, 2048, 3072, 4096, 5120, 6144, 7168, 8192}
	wantDur := []int{1024, 1024, 1024, 1024, 1024, 1024, 1024, 1024, 512}
	audio := checkCapturedAudio(t, cw.blocks, wantPTS, wantDur)
	if len(audio) != len(enc.payloads) {
		t.Fatalf("work file has %d audio blocks, encoder emitted %d", len(audio), len(enc.payloads))
	}
	if len(cw.blocks) != len(audio) {
		t.Fatalf("audio-only work file has %d non-audio blocks", len(cw.blocks)-len(audio))
	}
}

// Without an AAC encoder at Start, or when the encoder fails to open on the
// worker, an MP4 recording falls back to the lossless PCM work file; an MKV
// recording always stays PCM and never opens the AAC encoder.
func TestScreenRecorderAudioWorkFileCodecSelection(t *testing.T) {
	fx := loadRecordFixture(t)
	chunk := testToneSamples(1920) // 40 ms
	runMP4 := func(t *testing.T, selectEncoder func(r *screenRecorder, calls *int)) (capturedWork, int) {
		t.Helper()
		r, clock := newTestRecorder(t)
		calls := 0
		selectEncoder(r, &calls)
		works := make(chan capturedWork, 1)
		r.convertFn = func(mkvPath, mp4Path string) (record.Stats, error) {
			cw := readCapturedWork(mkvPath)
			works <- cw
			return record.Stats{Bytes: 1024, DurationMs: 100, Blocks: len(cw.blocks)}, nil
		}
		if _, err := r.Start(recordOptions{source: recordSourceAirPlay, withAudio: true, format: recordFormatMP4}); err != nil {
			t.Fatalf("Start: %v", err)
		}
		r.WriteVideo(fx.aus[0], true)
		*clock = clock.Add(33 * time.Millisecond)
		r.WriteAudio(chunk, 48000, 2)
		*clock = clock.Add(20 * time.Millisecond)
		if err := r.Stop(); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		cw := waitCapturedWork(t, works)
		waitNotConverting(t, r)
		return cw, calls
	}
	checkPCM := func(t *testing.T, cw capturedWork) {
		t.Helper()
		if cw.video == nil {
			t.Fatal("fallback work file lost its video track")
		}
		if a := cw.audio; a == nil || a.Codec != record.AudioPCM || a.SampleRate != 48000 || a.Channels != 2 || a.BitDepth != 16 {
			t.Fatalf("work audio track = %+v, want 48 kHz stereo 16-bit PCM", a)
		}
		var audio []record.MKVBlock
		for _, b := range cw.blocks {
			if b.Track == 2 {
				audio = append(audio, b)
			}
		}
		if len(audio) != 1 || !bytes.Equal(audio[0].Data, pcm16LE(chunk)) {
			t.Fatalf("work file audio = %d blocks, want the captured PCM chunk unchanged", len(audio))
		}
	}

	t.Run("unavailable at start", func(t *testing.T) {
		cw, calls := runMP4(t, func(r *screenRecorder, calls *int) {
			r.aacAvailable = func() bool { return false }
			r.openAAC = func() (recordAACEncoder, error) {
				*calls = *calls + 1
				return nil, errors.New("must not be called")
			}
		})
		checkPCM(t, cw)
		if calls != 0 {
			t.Fatalf("AAC encoder opened %d times although unavailable at Start", calls)
		}
	})
	t.Run("encoder open fails", func(t *testing.T) {
		cw, calls := runMP4(t, func(r *screenRecorder, calls *int) {
			r.aacAvailable = func() bool { return true }
			r.openAAC = func() (recordAACEncoder, error) {
				*calls = *calls + 1
				return nil, errors.New("aac unavailable")
			}
		})
		checkPCM(t, cw)
		if calls != 1 {
			t.Fatalf("AAC open attempts = %d, want 1 before falling back to PCM", calls)
		}
	})
	t.Run("mkv keeps PCM", func(t *testing.T) {
		r, clock := newTestRecorder(t)
		r.aacAvailable = func() bool { return true }
		opened := false
		r.openAAC = func() (recordAACEncoder, error) {
			opened = true
			return newFakeAACEncoder(), nil
		}
		path, err := r.Start(recordOptions{source: recordSourceAndroid, withAudio: true, format: recordFormatMKV})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if r.workAAC {
			t.Fatal("MKV Start selected the AAC work file")
		}
		r.WriteVideo(fx.aus[0], true)
		*clock = clock.Add(33 * time.Millisecond)
		r.WriteAudio(chunk, 48000, 2)
		if err := r.Stop(); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if st := r.Status(); st.Path != path || st.Note != "" || st.Bytes == 0 {
			t.Fatalf("MKV status = %+v", st)
		}
		if opened {
			t.Fatal("an MKV recording opened the AAC encoder")
		}
		checkPCM(t, readCapturedWork(path))
	})
}

// End to end with synthetic AAC frames from a fake encoder and the real
// converter: the recording stops, the finished AAC work file is remuxed into
// an MP4 without re-encoding, the work file and partial are gone, and the
// status reports the MP4's exact size and duration.
func TestScreenRecorderMP4EndToEndRemuxesAAC(t *testing.T) {
	r, clock := newTestRecorder(t)
	fx := loadRecordFixture(t)
	enc := newFakeAACEncoder()
	r.aacAvailable = func() bool { return true }
	r.openAAC = func() (recordAACEncoder, error) { return enc, nil }
	path, err := r.Start(recordOptions{source: recordSourceAirPlay, withAudio: true, format: recordFormatMP4})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	r.WriteVideo(fx.aus[0], true)
	*clock = clock.Add(40 * time.Millisecond)
	r.WriteAudio(testToneSamples(4800), 48000, 2)
	for _, au := range fx.aus[1:] {
		*clock = clock.Add(33 * time.Millisecond)
		r.WriteVideo(au, true)
	}
	*clock = clock.Add(100 * time.Millisecond)
	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	st := waitNotConverting(t, r)
	if st.Active || st.Converting || st.Seq != 1 || st.Path != path || st.Note != "" || st.Bytes == 0 || st.ElapsedMs != 239 {
		t.Fatalf("settled status = %+v, want the 239 ms remuxed MP4", st)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("remuxed MP4 missing: %v", err)
	}
	if st.Bytes != uint64(fi.Size()) {
		t.Fatalf("status bytes = %d, file size = %d", st.Bytes, fi.Size())
	}
	for _, gone := range []string{strings.TrimSuffix(path, ".mp4") + ".mkv", path + ".partial"} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("leftover file after remux: %s (%v)", gone, err)
		}
	}
	if len(enc.payloads) != 8 {
		t.Fatalf("encoder produced %d frames, want 8", len(enc.payloads))
	}
	checkMP4ContainsAACFrames(t, path, enc.payloads)
}

// An MP4 recording whose video is re-encoded by the picture encoder still
// encodes its audio to AAC on the recording worker: the worker created by the
// background encoder open carries the A_AAC track and the audio joins on the
// wall clock set by the first encoded picture.
func TestScreenRecorderMP4EncodedVideoUsesAACWorkFile(t *testing.T) {
	r, clock := newTestRecorder(t)
	fx := loadRecordFixture(t)
	cfg, err := record.ConfigFromSPSPPS([][]byte{fx.sps}, [][]byte{fx.pps})
	if err != nil {
		t.Fatalf("fixture config: %v", err)
	}
	r.encoderAvailable = func() bool { return true }
	r.openEncoder = func(width, height int, format int32, quality, gop int) (recordVideoEncoder, *record.VideoConfig, error) {
		return &fakeRecordEncoder{hardware: true}, cfg, nil
	}
	r.aacAvailable = func() bool { return true }
	aac := newFakeAACEncoder()
	r.openAAC = func() (recordAACEncoder, error) { return aac, nil }
	works := make(chan capturedWork, 1)
	r.convertFn = func(mkvPath, mp4Path string) (record.Stats, error) {
		cw := readCapturedWork(mkvPath)
		works <- cw
		return record.Stats{Bytes: 2048, DurationMs: 60, Blocks: len(cw.blocks)}, nil
	}
	if _, err := r.Start(recordOptions{source: recordSourceAirPlay, forceEncode: true, withAudio: true, format: recordFormatMP4}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !r.workAAC {
		t.Fatal("an encoded-video MP4 recording did not select the AAC work file")
	}
	r.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0))
	r.waitEncoder()
	r.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 9))
	*clock = clock.Add(20 * time.Millisecond)
	r.WriteAudio(testToneSamples(1920), 48000, 2) // 40 ms joining at 20 ms
	r.waitEncoder()
	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	cw := waitCapturedWork(t, works)
	st := waitNotConverting(t, r)
	if st.Seq != 1 || st.Path == "" || st.Note != "" {
		t.Fatalf("settled status = %+v, want the converted MP4", st)
	}
	if cw.video == nil || cw.audio == nil || cw.audio.Codec != record.AudioAAC {
		t.Fatalf("work tracks = video %+v audio %+v, want encoded video and A_AAC audio", cw.video, cw.audio)
	}
	video := 0
	for _, b := range cw.blocks {
		if b.Track == 1 {
			video++
		}
	}
	if video < 2 {
		t.Fatalf("work file has %d video blocks, want the encoded pictures", video)
	}
	// 20 ms leading silence (960 samples) + 1920 samples = 2880: 2 full frames
	// plus 2880 - 2*1024 = 832 in the trimmed final frame.
	wantPTS := []int64{0, 1024, 2048, 3072}
	wantDur := []int{1024, 1024, 1024, 832}
	checkCapturedAudio(t, cw.blocks, wantPTS, wantDur)
}
