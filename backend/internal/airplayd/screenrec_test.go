package airplayd

import (
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/config"
	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
	"github.com/Miku0139oao/MirrPane/backend/internal/receiver"
	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

type recordFixture struct {
	sps, pps []byte
	// aus holds Annex-B access units: the config + SEI + IDR unit, then three
	// P-slice units, taken from record/testdata/tiny.h264.
	aus [][]byte
}

func packAnnexB(nals ...[]byte) []byte {
	var out []byte
	for _, nal := range nals {
		out = append(out, 0, 0, 0, 1)
		out = append(out, nal...)
	}
	return out
}

func mustHexBytes(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func loadRecordFixture(t *testing.T) recordFixture {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "record", "testdata", "tiny.h264"))
	if err != nil {
		t.Fatal(err)
	}
	nals := record.SplitAnnexB(data)
	if len(nals) != 7 {
		t.Fatalf("fixture has %d NALs, want 7", len(nals))
	}
	sps, pps := record.ExtractParameterSets(nals)
	if len(sps) != 1 || len(pps) != 1 {
		t.Fatal("fixture has no single SPS/PPS pair")
	}
	if nals[2][0]&0x1f != 6 || nals[3][0]&0x1f != 5 || nals[4][0]&0x1f != 1 {
		t.Fatal("fixture layout changed (want SPS, PPS, SEI, IDR, P...)")
	}
	return recordFixture{
		sps: sps[0],
		pps: pps[0],
		aus: [][]byte{
			packAnnexB(sps[0], pps[0], nals[2], nals[3]),
			packAnnexB(nals[4]),
			packAnnexB(nals[5]),
			packAnnexB(nals[6]),
		},
	}
}

func newTestRecorder(t *testing.T) (*screenRecorder, *time.Time) {
	t.Helper()
	clock := time.Unix(1700000000, 0)
	r := newScreenRecorder(log.New(io.Discard, "", 0), t.TempDir())
	r.now = func() time.Time { return clock }
	return r, &clock
}

func TestScreenRecorderCapturesVideoAndAudio(t *testing.T) {
	r, clock := newTestRecorder(t)
	fx := loadRecordFixture(t)

	path, err := r.Start(recordOptions{withAudio: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if filepath.Ext(path) != ".mkv" {
		t.Fatalf("recording path %q is not an MKV", path)
	}
	st := r.Status()
	if !st.Active || st.Path != path || st.Seq != 0 || st.Note != "" {
		t.Fatalf("armed status = %+v", st)
	}

	// Parameter sets alone and a P frame before the first IDR must not create
	// the file: a Matroska AVC track has to open on a keyframe.
	r.WriteVideo(packAnnexB(fx.sps, fx.pps), true)
	r.WriteVideo(fx.aus[1], true)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file was created before an IDR: %v", err)
	}

	r.WriteVideo(fx.aus[0], true) // SPS+PPS+SEI+IDR starts the file at t=0
	*clock = clock.Add(33 * time.Millisecond)
	r.WriteVideo(fx.aus[1], true)
	*clock = clock.Add(20 * time.Millisecond)
	pcm := make([]int16, 1920) // 20 ms of 48 kHz stereo
	r.WriteAudio(pcm, 48000, 2)
	*clock = clock.Add(30 * time.Millisecond)
	r.WriteAudio(pcm, 44100, 2) // wrong format: ignored, not recorded
	r.WriteAudio(pcm, 48000, 2)
	if st := r.Status(); !st.Active || st.Bytes == 0 {
		t.Fatalf("active status after samples = %+v", st)
	}
	*clock = clock.Add(200 * time.Millisecond)
	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	st = r.Status()
	if st.Active || st.Seq != 1 || st.Path != path || st.Note != "" {
		t.Fatalf("finished status = %+v", st)
	}
	if st.Bytes == 0 || st.ElapsedMs <= 0 {
		t.Fatalf("finished status has no size/duration: %+v", st)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("recording file: %v", err)
	}
	if uint64(info.Size()) != st.Bytes {
		t.Fatalf("status bytes = %d, file = %d", st.Bytes, info.Size())
	}
	if err := r.Stop(); err == nil {
		t.Fatal("second Stop was accepted")
	}
	// Writes after Stop are ignored.
	r.WriteVideo(fx.aus[2], true)
	r.WriteAudio(pcm, 48000, 2)

	// A fresh Start after the clock moved gets a different file name; stopping
	// before any sample leaves no file and explains why.
	*clock = clock.Add(time.Second)
	path2, err := r.Start(recordOptions{withAudio: true})
	if err != nil {
		t.Fatalf("second Start: %v", err)
	}
	if path2 == path {
		t.Fatalf("second recording reused %q", path)
	}
	r.StopAuto("")
	st = r.Status()
	if st.Active || st.Seq != 2 || st.Path != "" || st.Bytes != 0 || st.Note == "" {
		t.Fatalf("empty recording status = %+v", st)
	}
}

func TestScreenRecorderAudioOnly(t *testing.T) {
	r, clock := newTestRecorder(t)
	path, err := r.Start(recordOptions{audioOnly: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	pcm := make([]int16, 1920)
	for i := 0; i < 5; i++ {
		*clock = clock.Add(20 * time.Millisecond)
		r.WriteAudio(pcm, 48000, 2)
	}
	// Video is ignored on an audio-only recording.
	r.WriteVideo(packAnnexB(), true)
	st := r.Status()
	if !st.Active || st.Bytes == 0 {
		t.Fatalf("audio-only active status = %+v", st)
	}
	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	st = r.Status()
	if st.Active || st.Seq != 1 || st.Path != path || st.Note != "" || st.Bytes == 0 || st.ElapsedMs <= 0 {
		t.Fatalf("audio-only finished status = %+v", st)
	}
	if info, err := os.Stat(path); err != nil || info.Size() == 0 {
		t.Fatalf("audio-only file missing or empty: %v", err)
	}
}

func TestScreenRecorderStopsWhenFormatChanges(t *testing.T) {
	r, clock := newTestRecorder(t)
	fx := loadRecordFixture(t)
	path, err := r.Start(recordOptions{withAudio: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	r.WriteVideo(fx.aus[0], true)
	*clock = clock.Add(33 * time.Millisecond)
	// The same SPS/PPS repeated on the next keyframe is harmless.
	r.WriteVideo(fx.aus[0], true)
	if !r.Status().Active {
		t.Fatalf("repeated parameter sets ended the recording: %+v", r.Status())
	}
	*clock = clock.Add(33 * time.Millisecond)
	// A different SPS/PPS (1080x2400 High) cannot be a mid-track change.
	newConfig := packAnnexB(
		mustHexBytes(t, "67640032acd94044012de5f0110000030001000003003c0f183196"),
		mustHexBytes(t, "68ebe3cb22c0"),
	)
	r.WriteVideo(newConfig, true)
	st := r.Status()
	if st.Active || st.Seq != 1 || st.Path != path || !strings.Contains(st.Note, "格式變更") || st.Bytes == 0 {
		t.Fatalf("format change status = %+v", st)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("format change lost the saved file: %v", err)
	}

	// A configuration change before the first IDR is simply adopted.
	*clock = clock.Add(time.Second)
	if _, err := r.Start(recordOptions{withAudio: true}); err != nil {
		t.Fatalf("Start after format change: %v", err)
	}
	r.WriteVideo(newConfig, true)
	if st := r.Status(); !st.Active {
		t.Fatalf("configuration before the first IDR ended the recording: %+v", st)
	}
	r.WriteVideo(fx.aus[0], true)
	if st := r.Status(); !st.Active {
		t.Fatalf("recording did not start on the IDR: %+v", st)
	}
	r.StopAuto("")
}

func TestSinkResetEndsRecording(t *testing.T) {
	r, _ := newTestRecorder(t)
	fx := loadRecordFixture(t)
	if _, err := r.Start(recordOptions{withAudio: true}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	r.WriteVideo(fx.aus[0], true)
	// No decoder or shared memory is involved in ResetStream stopping the
	// recording, so a bare sink exercises the media-ownership boundary.
	s := &frameSink{screen: r}
	s.ResetStream()
	st := r.Status()
	if st.Active || st.Seq != 1 || st.Path == "" {
		t.Fatalf("ResetStream did not end the recording: %+v", st)
	}
}

func TestRecordAPIEndpoints(t *testing.T) {
	state := newRuntimeState()
	rec := newScreenRecorder(log.New(io.Discard, "", 0), t.TempDir())
	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60}
	h := apiHandler(info, 7000, cfg, state, nil, nil, nil, "", nil, rec)

	do := func(method, path string) (int, string) {
		req := httptest.NewRequest(method, path, nil)
		req.Host = "127.0.0.1:54321"
		req.RemoteAddr = "127.0.0.1:1234"
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr.Code, rr.Body.String()
	}
	getState := func() apiState {
		t.Helper()
		code, body := do(http.MethodGet, "/api/state")
		if code != http.StatusOK {
			t.Fatalf("GET /api/state = %d %s", code, body)
		}
		var st apiState
		if err := json.Unmarshal([]byte(body), &st); err != nil {
			t.Fatal(err)
		}
		return st
	}

	// No live source: refuse rather than arm a recording that cannot start.
	if code, _ := do(http.MethodPost, "/api/record/start"); code != http.StatusConflict {
		t.Fatalf("start while idle = %d, want 409", code)
	}
	if st := getState(); st.Recording == nil || st.Recording.Active || st.Recording.Seq != 0 {
		t.Fatalf("idle recording state = %+v", st.Recording)
	}

	state.set(receiver.StatusLive, "mirroring")
	code, body := do(http.MethodPost, "/api/record/start")
	if code != http.StatusOK {
		t.Fatalf("start while live = %d %s", code, body)
	}
	var started struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(body), &started); err != nil || started.Path == "" {
		t.Fatalf("start response = %q (%v)", body, err)
	}
	st := getState()
	if st.Recording == nil || !st.Recording.Active || st.Recording.Path != started.Path {
		t.Fatalf("active recording state = %+v", st.Recording)
	}

	// Stopping with no samples finishes with an explanation instead of an
	// empty file, and the state keeps the finished record for the UI.
	if code, body := do(http.MethodPost, "/api/record/stop"); code != http.StatusOK {
		t.Fatalf("stop = %d %s", code, body)
	}
	st = getState()
	if st.Recording == nil || st.Recording.Active || st.Recording.Seq != 1 || st.Recording.Note == "" || st.Recording.Path != "" {
		t.Fatalf("finished recording state = %+v", st.Recording)
	}
	if code, _ := do(http.MethodPost, "/api/record/stop"); code != http.StatusConflict {
		t.Fatalf("second stop = %d, want 409", code)
	}
	if code, _ := do(http.MethodGet, "/api/record/start"); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET start = %d, want 405", code)
	}
}
