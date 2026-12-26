package airplayd

import (
	"errors"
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
