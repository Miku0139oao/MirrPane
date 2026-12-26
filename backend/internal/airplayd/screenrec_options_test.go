package airplayd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/config"
	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
	"github.com/Miku0139oao/MirrPane/backend/internal/receiver"
	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

func postRecordBody(t *testing.T, h http.Handler, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/record/start", strings.NewReader(body))
	req.Host = "127.0.0.1:54321"
	req.RemoteAddr = "127.0.0.1:1234"
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr.Code, rr.Body.String()
}

// {"audioOnly": true} in POST /api/record/start records only the soundtrack of
// a live video session: the video access units are ignored, the audio track is
// written alone (MKV or converted MP4), and the finished state reports it
// through the usual Path/Seq fields.
func TestRecordStartAudioOnlyOption(t *testing.T) {
	fx := loadRecordFixture(t)
	t.Run("mkv", func(t *testing.T) {
		r, clock := newTestRecorder(t)
		state := newRuntimeState()
		state.set(receiver.StatusLive, "mirroring")
		info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
		cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60}
		h := apiHandler(info, 7000, cfg, state, nil, nil, nil, "", nil, r, nil, nil, nil)

		code, body := postRecordBody(t, h, `{"audioOnly":true,"format":"mkv"}`)
		if code != http.StatusOK {
			t.Fatalf("start audioOnly mkv = %d %s", code, body)
		}
		var resp struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal([]byte(body), &resp); err != nil || resp.Path == "" {
			t.Fatalf("start response = %q (%v)", body, err)
		}
		if !r.audioOnly || !r.withAudio || r.encode {
			t.Fatalf("options after audioOnly start: audioOnly=%v withAudio=%v encode=%v", r.audioOnly, r.withAudio, r.encode)
		}
		// A video access unit of the live session is ignored by an audio-only
		// recording; only the audio chunks reach the file.
		r.WriteVideo(fx.aus[0], true)
		pcm := make([]int16, 1920)
		for i := 0; i < 4; i++ {
			*clock = clock.Add(20 * time.Millisecond)
			r.WriteAudio(pcm, 48000, 2)
		}
		if err := r.Stop(); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		st := r.Status()
		if st.Active || st.Seq != 1 || st.Path != resp.Path || st.Note != "" || st.Bytes == 0 {
			t.Fatalf("finished audioOnly status = %+v", st)
		}
		rec := parseRecordingFile(t, resp.Path)
		if len(rec.tracks) != 1 || rec.tracks[0] != 2 {
			t.Fatalf("tracks = %v, want audio track 2 only", rec.tracks)
		}
		if len(rec.blocks) != 4 {
			t.Fatalf("blocks = %d, want the 4 audio chunks", len(rec.blocks))
		}
	})
	t.Run("mp4", func(t *testing.T) {
		r, clock := newTestRecorder(t)
		state := newRuntimeState()
		state.set(receiver.StatusLive, "mirroring")
		info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
		cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60}
		var convertedVideo bool = true
		r.convertFn = func(mkvPath, mp4Path string) (record.Stats, error) {
			convertedVideo = false
			if err := os.WriteFile(mp4Path, []byte("mp4"), 0o644); err != nil {
				t.Errorf("writing fake mp4: %v", err)
			}
			return record.Stats{Bytes: 1024, DurationMs: 80, Blocks: 4}, nil
		}
		h := apiHandler(info, 7000, cfg, state, nil, nil, nil, "", nil, r, nil, nil, nil)
		code, body := postRecordBody(t, h, `{"audioOnly":true}`)
		if code != http.StatusOK {
			t.Fatalf("start audioOnly mp4 = %d %s", code, body)
		}
		var resp struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal([]byte(body), &resp); err != nil || !strings.HasSuffix(resp.Path, ".mp4") {
			t.Fatalf("start response = %q (%v), want an .mp4 path", body, err)
		}
		pcm := make([]int16, 1920)
		for i := 0; i < 4; i++ {
			*clock = clock.Add(20 * time.Millisecond)
			r.WriteAudio(pcm, 48000, 2)
		}
		if err := r.Stop(); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		st := waitNotConverting(t, r)
		if convertedVideo || st.Active || st.Seq != 1 || st.Path != resp.Path || st.Note != "" || st.ElapsedMs != 80 {
			t.Fatalf("settled audioOnly mp4 status = %+v (converted=%v)", st, convertedVideo)
		}
		// The Matroska work file of the audio-only recording had the audio track
		// alone.
		mkv := strings.TrimSuffix(resp.Path, ".mp4") + ".mkv"
		if _, err := os.Stat(mkv); !os.IsNotExist(err) {
			t.Fatalf("work file left behind after audio-only MP4 conversion: %v", err)
		}
	})
	// The recorder accepts an audio-only option for an Android video session too
	// (where withAudio is normally taken from the session).
	t.Run("android session", func(t *testing.T) {
		r, clock := newTestRecorder(t)
		path, err := r.Start(recordOptions{source: recordSourceAndroid, audioOnly: true, format: recordFormatMKV})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if !r.withAudio {
			t.Fatal("audioOnly start did not enable the audio track")
		}
		r.WriteVideo(fx.aus[0], true)
		*clock = clock.Add(20 * time.Millisecond)
		r.WriteAudio(make([]int16, 1920), 48000, 2)
		if err := r.Stop(); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if st := r.Status(); st.Path != path || st.Bytes == 0 {
			t.Fatalf("status = %+v", st)
		}
		if rec := parseRecordingFile(t, path); len(rec.tracks) != 1 || rec.tracks[0] != 2 {
			t.Fatalf("tracks = %v, want [2]", rec.tracks)
		}
	})
}

// {"forceEncode": true} makes a recording that would normally be copied
// through unchanged open the H.264 encoder at the selected quality; without
// it passthrough stays the default, and an unavailable encoder is reported
// instead of silently falling back.
func TestRecordStartForceEncodeOption(t *testing.T) {
	fx := loadRecordFixture(t)
	cfg, err := record.ConfigFromSPSPPS([][]byte{fx.sps}, [][]byte{fx.pps})
	if err != nil {
		t.Fatalf("fixture config: %v", err)
	}

	t.Run("passthrough default", func(t *testing.T) {
		r, _ := newTestRecorder(t)
		opens := 0
		r.encoderAvailable = func() bool { return true }
		r.openEncoder = func(width, height int, format int32, quality, gop int) (recordVideoEncoder, *record.VideoConfig, error) {
			opens++
			return &fakeRecordEncoder{hardware: true}, cfg, nil
		}
		if _, err := r.Start(recordOptions{source: recordSourceAndroid, format: recordFormatMKV}); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if r.encode {
			t.Fatal("a normal Android recording chose the encoder instead of passthrough")
		}
		r.WriteVideo(fx.aus[0], true)
		r.waitRecording()
		if err := r.Stop(); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if opens != 0 {
			t.Fatalf("passthrough recording opened the encoder %d times", opens)
		}
	})

	t.Run("re-encodes Android at the selected quality", func(t *testing.T) {
		r, clock := newTestRecorder(t)
		r.encoderAvailable = func() bool { return true }
		var openedQuality int
		r.openEncoder = func(width, height int, format int32, quality, gop int) (recordVideoEncoder, *record.VideoConfig, error) {
			openedQuality = quality
			return &fakeRecordEncoder{hardware: true}, cfg, nil
		}
		path, err := r.Start(recordOptions{source: recordSourceAndroid, forceEncode: true, quality: recordQualitySmall, format: recordFormatMKV})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if !r.encode || r.quality != 50 {
			t.Fatalf("forceEncode start: encode=%v quality=%d, want true/50", r.encode, r.quality)
		}
		// The source stream is not written through: pictures arrive decoded.
		r.WriteVideo(fx.aus[0], true)
		if r.worker != nil {
			t.Fatal("forceEncode started a passthrough file from a source access unit")
		}
		r.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0))
		r.waitEncoder()
		if openedQuality != 50 {
			t.Fatalf("encoder opened at quality %d, want 50", openedQuality)
		}
		*clock = clock.Add(20 * time.Millisecond)
		r.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 9))
		r.waitEncoder()
		if err := r.Stop(); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		st := r.Status()
		if st.Active || st.Seq != 1 || st.Path != path || st.Note != "" || st.Bytes == 0 {
			t.Fatalf("finished status = %+v", st)
		}
		rec := parseRecordingFile(t, path)
		var video int
		for _, b := range rec.blocks {
			if b.track == 1 {
				video++
			}
		}
		if len(rec.tracks) != 1 || rec.tracks[0] != 1 || video < 2 {
			t.Fatalf("recording = tracks %v blocks %+v, want the encoded video track", rec.tracks, rec.blocks)
		}
		if !rec.blocks[0].key {
			t.Fatalf("first encoded block = %+v, want a keyframe", rec.blocks[0])
		}
	})

	t.Run("re-encodes an AirPlay stream at its opening keyframe", func(t *testing.T) {
		r, _ := newTestRecorder(t)
		r.encoderAvailable = func() bool { return true }
		if _, err := r.Start(recordOptions{source: recordSourceAirPlay, forceEncode: true, quality: recordQualityHigh, format: recordFormatMKV}); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if !r.encode {
			t.Fatal("forceEncode did not select the encoder for an AirPlay stream at its opening keyframe")
		}
		r.StopAuto("")
	})

	t.Run("refuses when the encoder is unavailable", func(t *testing.T) {
		r, _ := newTestRecorder(t)
		r.encoderAvailable = func() bool { return false }
		if _, err := r.Start(recordOptions{source: recordSourceAndroid, forceEncode: true, format: recordFormatMKV}); err == nil || !strings.Contains(err.Error(), "重新編碼") {
			t.Fatalf("Start with forceEncode and no encoder = %v, want a re-encode refusal", err)
		}
		if st := r.Status(); st.Active {
			t.Fatalf("refused forceEncode armed the recorder: %+v", st)
		}
		if _, err := os.Stat(r.dir); err == nil {
			entries, _ := os.ReadDir(r.dir)
			for _, e := range entries {
				if strings.HasSuffix(e.Name(), recordJournalSuffix) || strings.HasSuffix(e.Name(), ".mkv") {
					t.Fatalf("refused forceEncode left %s behind", e.Name())
				}
			}
		}
	})

	t.Run("api passes forceEncode and quality through", func(t *testing.T) {
		r, _ := newTestRecorder(t)
		r.encoderAvailable = func() bool { return true }
		state := newRuntimeState()
		state.set(receiver.StatusLive, "mirroring")
		info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
		cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60}
		h := apiHandler(info, 7000, cfg, state, nil, nil, nil, "", nil, r, nil, nil, nil)
		code, body := postRecordBody(t, h, `{"forceEncode":true,"quality":"small","format":"mkv"}`)
		if code != http.StatusOK {
			t.Fatalf("start forceEncode via API = %d %s", code, body)
		}
		if !r.encode || r.quality != 50 || r.format != recordFormatMKV {
			t.Fatalf("API forceEncode options: encode=%v quality=%d format=%q", r.encode, r.quality, r.format)
		}
		// Empty recording stop reports the usual explanation.
		req := httptest.NewRequest(http.MethodPost, "/api/record/stop", nil)
		req.Host = "127.0.0.1:54321"
		req.RemoteAddr = "127.0.0.1:1234"
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("stop = %d %s", rr.Code, rr.Body.String())
		}
		if st := r.Status(); st.Active || st.Seq != 1 || st.Note == "" {
			t.Fatalf("status after empty forceEncode recording = %+v", st)
		}
	})
}
