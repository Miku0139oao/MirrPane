package airplayd

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/config"
	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
	"github.com/Miku0139oao/MirrPane/backend/internal/receiver"
	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

type recordFixture struct {
	sps, pps []byte
	// aus holds Annex-B access units: the config + SEI + IDR unit, then three
	// P-slice units, taken from record/testdata/tiny.h264.
	aus [][]byte
	// idrOnly is the IDR access unit without its parameter sets, the shape an
	// AirPlay frame has after the stream's first frame.
	idrOnly []byte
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
		idrOnly: packAnnexB(nals[3]),
	}
}

func newTestRecorder(t *testing.T) (*screenRecorder, *time.Time) {
	t.Helper()
	clock := time.Unix(1700000000, 0)
	r := newScreenRecorder(log.New(io.Discard, "", 0), t.TempDir())
	r.now = func() time.Time { return clock }
	// The wall-clock ticker runs on the real clock; tests advance the fake
	// clock and call r.tick() themselves.
	r.tickEvery = 0
	return r, &clock
}

func TestScreenRecorderCapturesVideoAndAudio(t *testing.T) {
	r, clock := newTestRecorder(t)
	fx := loadRecordFixture(t)

	path, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAirPlay, withAudio: true})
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
	// The finished file really carries what was fed: both tracks, the two video
	// samples and only the two valid PCM chunks (the 44.1 kHz call is ignored),
	// with audio stamped from the same wall clock as video.
	rec := parseRecordingFile(t, path)
	if !reflect.DeepEqual(rec.tracks, []uint64{1, 2}) {
		t.Fatalf("tracks = %v, want [1 2]", rec.tracks)
	}
	if rec.cues != 1 {
		t.Fatalf("Cues elements = %d, want 1", rec.cues)
	}
	var video, audio []mkvBlock
	for _, b := range rec.blocks {
		if b.track == 1 {
			video = append(video, b)
		} else {
			audio = append(audio, b)
		}
	}
	if len(video) != 2 || video[0].ts != 0 || !video[0].key || video[1].ts != 33 || video[1].key {
		t.Fatalf("video blocks = %+v, want IDR at 0 and P at 33", video)
	}
	if len(audio) != 2 || audio[0].ts != 53 || audio[1].ts != 83 {
		t.Fatalf("audio blocks = %+v, want wall-clock 53 and 83", audio)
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
	path2, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAirPlay, withAudio: true})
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
	path, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAirPlay, audioOnly: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	fx := loadRecordFixture(t)
	pcm := make([]int16, 1920)
	for i := 0; i < 5; i++ {
		*clock = clock.Add(20 * time.Millisecond)
		r.WriteAudio(pcm, 48000, 2)
	}
	// A real video access unit is ignored on an audio-only recording: it must
	// neither add a video track nor reach the file.
	r.WriteVideo(fx.aus[0], true)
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
	rec := parseRecordingFile(t, path)
	if !reflect.DeepEqual(rec.tracks, []uint64{2}) {
		t.Fatalf("audio-only tracks = %v, want [2] only", rec.tracks)
	}
	if len(rec.blocks) != 5 {
		t.Fatalf("audio-only blocks = %d, want 5", len(rec.blocks))
	}
	for i, b := range rec.blocks {
		if b.track != 2 || b.ts != int64(i*20) {
			t.Fatalf("audio block %d = %+v, want track 2 at %d ms", i, b, i*20)
		}
	}
}

func TestScreenRecorderStopsWhenFormatChanges(t *testing.T) {
	r, clock := newTestRecorder(t)
	r.encoderAvailable = func() bool { return false }
	fx := loadRecordFixture(t)
	path, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAirPlay, withAudio: true})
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
	if _, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAirPlay, withAudio: true}); err != nil {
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
	if _, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAirPlay, withAudio: true}); err != nil {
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
	h := apiHandler(info, 7000, cfg, state, nil, nil, nil, "", nil, rec, nil, nil, nil)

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
	if filepath.Ext(started.Path) != ".mp4" {
		t.Fatalf("default recording path = %q, want an .mp4", started.Path)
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

	doBody := func(path, body string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Host = "127.0.0.1:54321"
		req.RemoteAddr = "127.0.0.1:1234"
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr.Code, rr.Body.String()
	}

	// A folder chosen in the settings arrives in the request body and moves
	// the recording there, creating the folder when needed.
	chosen := filepath.Join(t.TempDir(), "chosen", "clips")
	code, body = doBody("/api/record/start", `{"dir":`+jsonString(chosen)+`}`)
	if code != http.StatusOK {
		t.Fatalf("start in chosen folder = %d %s", code, body)
	}
	var chosenStart struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(body), &chosenStart); err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(chosenStart.Path) != chosen {
		t.Fatalf("chosen-folder recording = %q, want inside %q", chosenStart.Path, chosen)
	}
	if fi, err := os.Stat(chosen); err != nil || !fi.IsDir() {
		t.Fatalf("chosen recordings folder was not created: %v", err)
	}
	if code, body := do(http.MethodPost, "/api/record/stop"); code != http.StatusOK {
		t.Fatalf("stop chosen-folder recording = %d %s", code, body)
	}

	// The format arrives in the same body: "mkv" keeps the lossless Matroska
	// capture and is matched case-insensitively; an unknown format is refused
	// before anything is armed.
	code, body = doBody("/api/record/start", `{"format":"MKV"}`)
	if code != http.StatusOK {
		t.Fatalf("start with mkv = %d %s", code, body)
	}
	var mkvStart struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(body), &mkvStart); err != nil || filepath.Ext(mkvStart.Path) != ".mkv" {
		t.Fatalf("mkv start response = %q (%v), want an .mkv path", body, err)
	}
	if code, body := do(http.MethodPost, "/api/record/stop"); code != http.StatusOK {
		t.Fatalf("stop mkv recording = %d %s", code, body)
	}
	if code, body := doBody("/api/record/start", `{"format":"avi"}`); code != http.StatusConflict || !strings.Contains(body, "未知的錄影格式") {
		t.Fatalf("start with unknown format = %d %s, want 409 naming the format rule", code, body)
	}
	if st := getState(); st.Recording == nil || st.Recording.Active {
		t.Fatalf("refused format left a recording armed: %+v", st.Recording)
	}

	// The quality level travels in the same body; an unknown level is refused.
	if code, body := doBody("/api/record/start", `{"format":"mkv","quality":"small"}`); code != http.StatusOK {
		t.Fatalf("start with small quality = %d %s", code, body)
	}
	if code, body := do(http.MethodPost, "/api/record/stop"); code != http.StatusOK {
		t.Fatalf("stop small-quality recording = %d %s", code, body)
	}
	if code, body := doBody("/api/record/start", `{"quality":"ultra"}`); code != http.StatusConflict || !strings.Contains(body, "未知的錄影品質") {
		t.Fatalf("start with unknown quality = %d %s, want 409 naming the quality rule", code, body)
	}
	if st := getState(); st.Recording == nil || st.Recording.Active {
		t.Fatalf("refused quality left a recording armed: %+v", st.Recording)
	}

	// The settings page reports the quality level it will ask for before any
	// stream starts; the recorder stores it for the warm encoder. An empty
	// value means the default high, and an unknown level is a 400.
	if code, body := doBody("/api/record/quality", `{"quality":"small"}`); code != http.StatusOK || strings.TrimSpace(body) != `{"ok":true}` {
		t.Fatalf("POST /api/record/quality small = %d %s", code, body)
	}
	if rec.warmQualityPref != recordQualitySmall {
		t.Fatalf("stored quality preference = %q, want small", rec.warmQualityPref)
	}
	if code, body := doBody("/api/record/quality", `{}`); code != http.StatusOK {
		t.Fatalf("POST /api/record/quality {} = %d %s, want 200 (high)", code, body)
	}
	if rec.warmQualityPref != "" {
		t.Fatalf("empty quality stored %q, want the default high", rec.warmQualityPref)
	}
	if code, body := doBody("/api/record/quality", `{"quality":"ultra"}`); code != http.StatusBadRequest || !strings.Contains(body, "未知的錄影品質") {
		t.Fatalf("POST /api/record/quality ultra = %d %s, want 400", code, body)
	}
	if code, body := doBody("/api/record/quality", `not json`); code != http.StatusBadRequest {
		t.Fatalf("POST /api/record/quality bad body = %d %s, want 400", code, body)
	}
	if code, _ := do(http.MethodGet, "/api/record/quality"); code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/record/quality = %d, want 405", code)
	}

	// The file name template arrives as "name"; its extension follows the
	// format and placeholders expand from the live source.
	code, body = doBody("/api/record/start", `{"format":"mkv","name":"clip-{source}-{format}.mkv"}`)
	if code != http.StatusOK {
		t.Fatalf("start with name template = %d %s", code, body)
	}
	var namedStart struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(body), &namedStart); err != nil {
		t.Fatal(err)
	}
	if filepath.Base(namedStart.Path) != "clip-airplay-mkv.mkv" {
		t.Fatalf("named recording = %q, want clip-airplay-mkv.mkv", namedStart.Path)
	}
	if code, body := do(http.MethodPost, "/api/record/stop"); code != http.StatusOK {
		t.Fatalf("stop named recording = %d %s", code, body)
	}

	// A malformed body is a bad request, and a relative folder is refused by
	// the recorder without leaving a recording armed.
	if code, body := doBody("/api/record/start", `{"dir":`); code != http.StatusBadRequest {
		t.Fatalf("start with malformed body = %d %s, want 400", code, body)
	}
	if code, body := doBody("/api/record/start", `{"dir":"relative\\clips"}`); code != http.StatusConflict || !strings.Contains(body, "絕對路徑") {
		t.Fatalf("start with relative folder = %d %s, want 409 naming the absolute-path rule", code, body)
	}
	if st := getState(); st.Recording == nil || st.Recording.Active {
		t.Fatalf("refused start left a recording armed: %+v", st.Recording)
	}
}

// jsonString quotes s as a JSON string.
func jsonString(s string) string {
	data, _ := json.Marshal(s)
	return string(data)
}

// ---------- a compact EBML reader for the recording files ----------

type mkvElem struct {
	id   uint32
	data []byte
}

type mkvBlock struct {
	track int
	ts    int64
	key   bool
}

type mkvRecording struct {
	tracks []uint64
	blocks []mkvBlock
	cues   int
}

func mkvReadID(b []byte) (uint32, int) {
	if len(b) == 0 {
		return 0, 0
	}
	length := 0
	switch {
	case b[0]&0x80 != 0:
		length = 1
	case b[0]&0x40 != 0:
		length = 2
	case b[0]&0x20 != 0:
		length = 3
	case b[0]&0x10 != 0:
		length = 4
	default:
		return 0, 0
	}
	if len(b) < length {
		return 0, 0
	}
	var id uint32
	for i := 0; i < length; i++ {
		id = id<<8 | uint32(b[i])
	}
	return id, length
}

func mkvReadSize(b []byte) (size uint64, unknown bool, n int) {
	if len(b) == 0 {
		return 0, false, 0
	}
	mask := byte(0x80)
	n = 1
	for n <= 8 && b[0]&mask == 0 {
		mask >>= 1
		n++
	}
	if n > 8 || len(b) < n {
		return 0, false, 0
	}
	v := uint64(b[0] & (mask - 1))
	allOnes := v == uint64(mask-1)
	for i := 1; i < n; i++ {
		v = v<<8 | uint64(b[i])
		allOnes = allOnes && b[i] == 0xff
	}
	return v, allOnes, n
}

func mkvParse(buf []byte) []mkvElem {
	var out []mkvElem
	for len(buf) > 0 {
		id, idLen := mkvReadID(buf)
		if idLen == 0 {
			return out
		}
		size, unknown, sizeLen := mkvReadSize(buf[idLen:])
		if sizeLen == 0 {
			return out
		}
		buf = buf[idLen+sizeLen:]
		if unknown || size > uint64(len(buf)) {
			size = uint64(len(buf))
		}
		out = append(out, mkvElem{id: id, data: buf[:size]})
		buf = buf[size:]
	}
	return out
}

func mkvUint(b []byte) uint64 {
	var v uint64
	for _, x := range b {
		v = v<<8 | uint64(x)
	}
	return v
}

// parseRecordingFile reads the parts of a recording the tests assert on: its
// track numbers, every SimpleBlock (track, absolute timestamp, keyframe flag)
// and how many Cues elements the file carries.
func parseRecordingFile(t *testing.T, path string) mkvRecording {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	top := mkvParse(raw)
	if len(top) != 2 || top[0].id != 0x1a45dfa3 || top[1].id != 0x18538067 {
		t.Fatalf("unexpected top-level elements: %d", len(top))
	}
	var rec mkvRecording
	for _, e := range mkvParse(top[1].data) {
		switch e.id {
		case 0x1654ae6b: // Tracks
			for _, te := range mkvParse(e.data) {
				if te.id != 0xae {
					continue
				}
				for _, f := range mkvParse(te.data) {
					if f.id == 0xd7 {
						rec.tracks = append(rec.tracks, mkvUint(f.data))
					}
				}
			}
		case 0x1f43b675: // Cluster
			var base int64
			for _, f := range mkvParse(e.data) {
				switch f.id {
				case 0xe7:
					base = int64(mkvUint(f.data))
				case 0xa3:
					if len(f.data) < 4 {
						t.Fatalf("short SimpleBlock: %x", f.data)
					}
					rel := int16(binary.BigEndian.Uint16(f.data[1:3]))
					rec.blocks = append(rec.blocks, mkvBlock{
						track: int(f.data[0] & 0x7f),
						ts:    base + int64(rel),
						key:   f.data[3]&0x80 != 0,
					})
				}
			}
		case 0x1c53bb6b:
			rec.cues++
		}
	}
	return rec
}

// Without the H.264 encoder (an older runtime), an AirPlay recording armed
// mid-stream falls back to the passthrough path: it caches the live stream's
// configuration while idle and opens the file on the next IDR without waiting
// for parameter sets that never come again.
func TestScreenRecorderAirPlayStartsFromCachedConfig(t *testing.T) {
	r, clock := newTestRecorder(t)
	r.encoderAvailable = func() bool { return false }
	fx := loadRecordFixture(t)

	// Stream start while no recording runs: SPS/PPS + IDR are consumed by the
	// sink but must still teach the recorder the stream's configuration.
	r.WriteVideo(fx.aus[0], true)
	*clock = clock.Add(33 * time.Millisecond)
	r.WriteVideo(fx.aus[1], true)

	path, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAirPlay, withAudio: false})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	// A bare IDR (no SPS/PPS, as every AirPlay frame after the first is) now
	// starts the file.
	*clock = clock.Add(33 * time.Millisecond)
	r.WriteVideo(fx.idrOnly, true)
	r.waitRecording() // the worker opens the file on its own goroutine
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the cached configuration did not start the file on the next IDR: %v", err)
	}
	*clock = clock.Add(33 * time.Millisecond)
	r.WriteVideo(fx.aus[2], true)
	*clock = clock.Add(33 * time.Millisecond)
	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	st := r.Status()
	if st.Active || st.Seq != 1 || st.Path != path || st.Note != "" || st.Bytes == 0 {
		t.Fatalf("finished status = %+v", st)
	}
	rec := parseRecordingFile(t, path)
	if !reflect.DeepEqual(rec.tracks, []uint64{1}) || len(rec.blocks) != 2 || !rec.blocks[0].key || rec.blocks[1].key {
		t.Fatalf("recording = %+v, want a video track with IDR then P", rec)
	}
}

// ResetStream is a media-ownership boundary: the configuration cached for the
// old stream must not be paired with the next stream's frames.
func TestScreenRecorderResetStreamForgetsCachedConfig(t *testing.T) {
	r, _ := newTestRecorder(t)
	fx := loadRecordFixture(t)
	r.WriteVideo(fx.aus[0], true) // learn the configuration while idle
	r.ResetStream()
	path, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAirPlay, withAudio: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	r.WriteVideo(fx.idrOnly, true) // no configuration after the reset
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("an IDR started a file without a configuration after ResetStream: %v", err)
	}
	if st := r.Status(); !st.Active {
		t.Fatalf("the recording ended instead of waiting: %+v", st)
	}
	r.StopAuto("")
	if st := r.Status(); st.Path != "" || st.Note == "" {
		t.Fatalf("empty recording status = %+v", st)
	}
}

// A quiet source (a resting phone screen, a video-only capture) sends no new
// blocks, so nothing would flush the queued IDR or its cluster. tick() is the
// wall-clock driver that puts them on disk while the recording is still open.
func TestScreenRecorderTickFlushesQuietSource(t *testing.T) {
	r, clock := newTestRecorder(t)
	fx := loadRecordFixture(t)
	path, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAndroid, withAudio: false})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { r.StopAuto("") })
	r.WriteVideo(fx.aus[0], true) // IDR at t=0; nothing else ever arrives
	r.waitRecording()
	if rec := parseRecordingFile(t, path); len(rec.blocks) != 0 {
		t.Fatalf("blocks reached the file before the interleave window: %+v", rec.blocks)
	}
	headerOnly, err := os.Stat(path)
	if err != nil {
		t.Fatalf("recording file: %v", err)
	}
	*clock = clock.Add(3 * time.Second)
	r.tick()
	if !r.Status().Active {
		t.Fatalf("tick ended the recording: %+v", r.Status())
	}
	// The completed cluster is written by the writer goroutine; wait for it to
	// reach the file while the recording stays open.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if info, err := os.Stat(path); err == nil && info.Size() > headerOnly.Size() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("tick did not write the quiet source's IDR to the file")
		}
		time.Sleep(time.Millisecond)
	}
	rec := parseRecordingFile(t, path)
	if len(rec.blocks) != 1 || !rec.blocks[0].key || rec.blocks[0].track != 1 {
		t.Fatalf("tick did not flush the quiet source's IDR: %+v", rec.blocks)
	}
	if rec.cues != 0 {
		t.Fatal("an open recording already wrote its Cues")
	}
	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if st := r.Status(); st.Path != path || st.Note != "" || st.Bytes == 0 {
		t.Fatalf("finished status = %+v", st)
	}
}

// Audio timestamps follow the wall clock like video, so a gap in the audio
// stream does not shift every later sample ahead of the picture.
func TestScreenRecorderAudioFollowsWallClock(t *testing.T) {
	r, clock := newTestRecorder(t)
	fx := loadRecordFixture(t)
	path, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAirPlay, withAudio: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	r.WriteVideo(fx.aus[0], true) // base at t=0
	pcm := make([]int16, 1920)
	*clock = clock.Add(20 * time.Millisecond)
	r.WriteAudio(pcm, 48000, 2)
	// A 500 ms silence (or dropped packets): the next chunk must land at the
	// wall clock, not 20 ms after the previous sample count.
	*clock = clock.Add(500 * time.Millisecond)
	r.WriteAudio(pcm, 48000, 2)
	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	rec := parseRecordingFile(t, path)
	var audio []int64
	for _, b := range rec.blocks {
		if b.track == 2 {
			audio = append(audio, b.ts)
		}
	}
	if !reflect.DeepEqual(audio, []int64{20, 520}) {
		t.Fatalf("audio timestamps = %v, want wall-clock [20 520]", audio)
	}
}

// A recording belongs to the source that started it: the other source's stop
// paths must leave it alone.
func TestScreenRecorderStopSourceOwnership(t *testing.T) {
	r, clock := newTestRecorder(t)
	fx := loadRecordFixture(t)
	if _, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAndroid, withAudio: false}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	r.WriteVideo(fx.aus[0], true)
	*clock = clock.Add(33 * time.Millisecond)
	r.StopSource(recordSourceAirPlay, "AirPlay 鏡像已結束")
	if st := r.Status(); !st.Active {
		t.Fatalf("an AirPlay idle event ended an Android recording: %+v", st)
	}
	r.StopSource(recordSourceAndroid, "Android 鏡像已結束")
	st := r.Status()
	if st.Active || st.Path == "" || st.Note != "Android 鏡像已結束" {
		t.Fatalf("Android stop status = %+v", st)
	}
}

// Start refuses an unknown source rather than arming a recording no stop path
// would own.
func TestScreenRecorderStartRequiresKnownSource(t *testing.T) {
	r, _ := newTestRecorder(t)
	if _, err := r.Start(recordOptions{format: recordFormatMKV, withAudio: true}); err == nil {
		t.Fatal("Start accepted an empty source")
	}
	if st := r.Status(); st.Active {
		t.Fatalf("a refused Start armed the recorder: %+v", st)
	}
}

// The recording quality level selects the H.264 quality target used when the
// receiver re-encodes a mid-stream AirPlay recording; passthrough recordings
// ignore it, and an unknown level is refused before anything is armed.
func TestScreenRecorderStartQuality(t *testing.T) {
	r, _ := newTestRecorder(t)
	for _, tc := range []struct {
		name string
		want int
	}{
		{"", 90},
		{recordQualityHigh, 90},
		{recordQualityStandard, 75},
		{recordQualitySmall, 50},
	} {
		if _, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAirPlay, quality: tc.name}); err != nil {
			t.Fatalf("Start quality %q: %v", tc.name, err)
		}
		if r.quality != tc.want {
			t.Fatalf("quality %q -> %d, want %d", tc.name, r.quality, tc.want)
		}
		if err := r.Stop(); err != nil {
			t.Fatalf("Stop: %v", err)
		}
		if r.quality != 0 {
			t.Fatalf("quality survived Stop: %d", r.quality)
		}
	}
	if _, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAirPlay, quality: "ultra"}); err == nil || !strings.Contains(err.Error(), "未知的錄影品質") {
		t.Fatalf("Start with unknown quality: %v", err)
	}
	if st := r.Status(); st.Active {
		t.Fatalf("refused quality armed the recorder: %+v", st)
	}
}

// The real wall-clock ticker — not just tick() called by hand — drives a
// quiet recording to disk: with the clock advanced past the cluster span and
// no new blocks, the IDR reaches the file while the recording stays open.
func TestScreenRecorderTickerFlushesQuietSource(t *testing.T) {
	fx := loadRecordFixture(t)
	r := newScreenRecorder(log.New(io.Discard, "", 0), t.TempDir())
	var clock atomic.Int64
	clock.Store(time.Unix(1700000000, 0).UnixNano())
	r.now = func() time.Time { return time.Unix(0, clock.Load()) }
	r.tickEvery = 5 * time.Millisecond
	path, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAndroid, withAudio: false})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	r.WriteVideo(fx.aus[0], true) // IDR at t=0; nothing else arrives
	r.waitRecording()
	headerOnly, err := os.Stat(path)
	if err != nil {
		t.Fatalf("recording file: %v", err)
	}
	clock.Add(int64(3 * time.Second))
	deadline := time.Now().Add(5 * time.Second)
	for {
		if info, err := os.Stat(path); err == nil && info.Size() > headerOnly.Size() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the wall-clock ticker never flushed the quiet recording")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// The writer is idle now (no new blocks), so the file can be parsed.
	rec := parseRecordingFile(t, path)
	if len(rec.blocks) != 1 || !rec.blocks[0].key || rec.blocks[0].track != 1 {
		t.Fatalf("ticker-flushed blocks = %+v, want the IDR alone", rec.blocks)
	}
	if !r.Status().Active {
		t.Fatalf("the ticker ended the recording: %+v", r.Status())
	}
	r.StopAuto("")
}

// testSystemFrame builds a moving gradient in the plane layout the decoder
// hands to the encoder.
func testSystemFrame(format int32, width, height, shift int) decode.SystemFrame {
	f := decode.SystemFrame{Width: width, Height: height, Format: format}
	chromaRows := (height + 1) / 2
	if format == decode.PixelNV12 {
		f.LineSize[0] = width + 32
		f.LineSize[1] = width + 32
		f.Data[0] = make([]byte, f.LineSize[0]*height)
		f.Data[1] = make([]byte, f.LineSize[1]*chromaRows)
		for y := 0; y < height; y++ {
			for x := 0; x < width; x++ {
				f.Data[0][y*f.LineSize[0]+x] = byte(x + y + shift)
			}
		}
		for i := range f.Data[1] {
			f.Data[1][i] = 128
		}
		return f
	}
	chromaWidth := (width + 1) / 2
	f.LineSize[0], f.LineSize[1], f.LineSize[2] = width, chromaWidth, chromaWidth
	f.Data[0] = make([]byte, width*height)
	f.Data[1] = make([]byte, chromaWidth*chromaRows)
	f.Data[2] = make([]byte, chromaWidth*chromaRows)
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			f.Data[0][y*width+x] = byte(x + y + shift)
		}
	}
	for i := range f.Data[1] {
		f.Data[1][i] = 128
		f.Data[2][i] = 128
	}
	return f
}

// AirPlay only sends a keyframe when the stream starts or the picture format
// changes, so a recording armed mid-stream encodes the decoded pictures from
// the first one on. Audio joins on the same wall clock.
func TestScreenRecorderAirPlayMidStreamEncodes(t *testing.T) {
	if !decode.H264EncoderAvailable() {
		t.Skip("FFmpeg runtime has no h264_mf encoder")
	}
	r, clock := newTestRecorder(t)
	fx := loadRecordFixture(t)
	r.WriteVideo(fx.aus[0], true) // the stream's opening IDR passed while idle

	path, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAirPlay, withAudio: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !r.encode || !r.WantsPictures() {
		t.Fatalf("mid-stream AirPlay recording did not choose the encoder: encode=%v", r.encode)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file was created before a decoded picture arrived: %v", err)
	}

	const w, h = 160, 90
	pcm := make([]int16, 1920)
	r.WritePicture(testSystemFrame(decode.PixelNV12, w, h, 0)) // starts the encoder open
	r.waitEncoder()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the encoder open did not create the file: %v", err)
	}
	// The first encoded picture starts the timeline at 0.
	r.WritePicture(testSystemFrame(decode.PixelNV12, w, h, 9))
	r.WriteAudio(pcm, 48000, 2)
	*clock = clock.Add(20 * time.Millisecond)
	r.WritePicture(testSystemFrame(decode.PixelNV12, w, h, 18))
	r.WriteAudio(pcm, 48000, 2)
	r.waitEncoder() // let the encoder worker finish the two queued pictures
	if st := r.Status(); !st.Active || st.Bytes == 0 {
		t.Fatalf("active status = %+v", st)
	}
	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	st := r.Status()
	if st.Active || st.Path != path || st.Note != "" || st.Bytes == 0 || st.ElapsedMs <= 0 {
		t.Fatalf("finished status = %+v", st)
	}
	if r.WantsPictures() {
		t.Fatal("WantsPictures is still true after Stop")
	}
	rec := parseRecordingFile(t, path)
	if !reflect.DeepEqual(rec.tracks, []uint64{1, 2}) {
		t.Fatalf("tracks = %v, want [1 2]", rec.tracks)
	}
	var video, audio []mkvBlock
	for _, b := range rec.blocks {
		if b.track == 1 {
			video = append(video, b)
		} else {
			audio = append(audio, b)
		}
	}
	if len(video) < 2 {
		t.Fatalf("video blocks = %+v, want the encoded frames", video)
	}
	if video[0].ts != 0 || !video[0].key {
		t.Fatalf("first video block = %+v, want a keyframe at 0", video[0])
	}
	for i := 1; i < len(video); i++ {
		if video[i].ts < video[i-1].ts {
			t.Fatalf("video timestamps went backwards: %+v", video)
		}
	}
	if len(audio) != 2 || audio[0].ts != 0 || audio[1].ts != 20 {
		t.Fatalf("audio blocks = %+v, want wall-clock 0 and 20", audio)
	}
}

// An AirPlay stream past its opening keyframe pre-opens the hardware encoder
// while nothing records, so a recording armed mid-stream starts at once
// instead of waiting for the encoder's open; after the recording ends the
// still-live stream pre-opens it again, and a source end drops it.
func TestScreenRecorderPreopensEncoderForMidStreamRecording(t *testing.T) {
	if !decode.H264EncoderAvailable() {
		t.Skip("FFmpeg runtime has no h264_mf encoder")
	}
	r, clock := newTestRecorder(t)
	fx := loadRecordFixture(t)
	r.SetSource(recordSourceAirPlay)
	r.WriteVideo(fx.aus[0], true) // the stream's opening IDR: still at the keyframe
	if r.WantsPictures() {
		t.Fatal("the opening keyframe already requested the warm encoder")
	}
	r.WriteVideo(fx.aus[1], true) // past the opening keyframe
	if !r.WantsPictures() {
		t.Fatal("an idle AirPlay stream past its keyframe did not request the warm encoder")
	}
	const w, h = 160, 90
	r.WritePicture(testSystemFrame(decode.PixelNV12, w, h, 0))
	r.waitWarmEncoder()
	if r.warmEnc == nil {
		t.Skip("no hardware H.264 encoder to keep warm")
	}
	if r.WantsPictures() {
		t.Fatal("WantsPictures is true with the warm encoder open")
	}

	path, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAirPlay, withAudio: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if r.enc == nil || r.worker == nil {
		t.Fatal("Start did not adopt the pre-opened encoder")
	}
	r.waitRecording()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the adopted encoder did not create the file: %v", err)
	}
	if !r.WantsPictures() {
		t.Fatal("the adopted recording does not want pictures")
	}
	r.WritePicture(testSystemFrame(decode.PixelNV12, w, h, 0))
	*clock = clock.Add(20 * time.Millisecond)
	r.WritePicture(testSystemFrame(decode.PixelNV12, w, h, 9))
	r.waitEncoder()
	if st := r.Status(); !st.Active || st.Bytes == 0 {
		t.Fatalf("active status = %+v", st)
	}
	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	rec := parseRecordingFile(t, path)
	var video int
	for _, b := range rec.blocks {
		if b.track == 1 {
			video++
		}
	}
	if video < 2 {
		t.Fatalf("video blocks = %d, want the encoded pictures", video)
	}

	// The stream is still live: the next picture pre-opens the encoder again.
	r.WriteVideo(fx.aus[2], true)
	if !r.WantsPictures() {
		t.Fatal("a stopped recording on a live stream did not request the warm encoder again")
	}
	r.WritePicture(testSystemFrame(decode.PixelNV12, w, h, 3))
	r.waitWarmEncoder()
	if r.warmEnc == nil {
		t.Fatal("the warm encoder was not reopened after Stop")
	}
	// The stream ending drops the warm encoder.
	r.StopSource(recordSourceAirPlay, "AirPlay 鏡像已結束")
	if r.warmEnc != nil || r.WantsPictures() {
		t.Fatal("StopSource kept the warm encoder")
	}
	r.ResetStream()
}

// The warm encoder is pre-opened at the quality level the UI reported through
// SetQuality (POST /api/record/quality), so a recording armed mid-stream
// adopts it instead of discarding it and opening a second encoder at another
// target. Changing the level closes a warm encoder of the old target and
// re-arms the pre-open; the preference outlives recordings and stream resets.
func TestScreenRecorderWarmEncoderUsesConfiguredQuality(t *testing.T) {
	r, _ := newTestRecorder(t)
	fx := loadRecordFixture(t)
	cfg, err := record.ConfigFromSPSPPS([][]byte{fx.sps}, [][]byte{fx.pps})
	if err != nil {
		t.Fatalf("fixture config: %v", err)
	}
	r.encoderAvailable = func() bool { return true }
	r.hardwareUnavailable = func(int32) bool { return false }
	var mu sync.Mutex
	var opens []int
	r.openEncoder = func(width, height int, format int32, quality, gop int) (recordVideoEncoder, *record.VideoConfig, error) {
		mu.Lock()
		opens = append(opens, quality)
		mu.Unlock()
		return &fakeRecordEncoder{hardware: true}, cfg, nil
	}
	opensSnapshot := func() []int {
		mu.Lock()
		defer mu.Unlock()
		return append([]int(nil), opens...)
	}

	if err := r.SetQuality(recordQualitySmall); err != nil {
		t.Fatalf("SetQuality: %v", err)
	}
	r.SetSource(recordSourceAirPlay)
	r.WriteVideo(fx.aus[0], true) // the stream's opening IDR
	r.WriteVideo(fx.aus[1], true) // past the opening keyframe: pre-open requested
	if !r.WantsPictures() {
		t.Fatal("idle AirPlay stream did not request the warm encoder")
	}
	r.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0))
	r.waitWarmEncoder()
	if r.warmEnc == nil || r.warmQuality != 50 {
		t.Fatalf("warm encoder = %v, target = %d, want a warm encoder at 50", r.warmEnc != nil, r.warmQuality)
	}
	if got := opensSnapshot(); !reflect.DeepEqual(got, []int{50}) {
		t.Fatalf("encoder opens = %v, want one open at quality 50", got)
	}

	// A recording armed mid-stream at the configured quality adopts the warm
	// encoder: no second open.
	path, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAirPlay, quality: recordQualitySmall})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if r.enc == nil || r.warmEnc != nil {
		t.Fatal("Start did not adopt the pre-opened encoder")
	}
	r.waitRecording()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the adopted encoder did not create the file: %v", err)
	}
	r.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0))
	r.waitEncoder()
	if got := opensSnapshot(); !reflect.DeepEqual(got, []int{50}) {
		t.Fatalf("adopting the warm encoder opened the encoder again: %v", got)
	}
	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got := opensSnapshot(); !reflect.DeepEqual(got, []int{50}) {
		t.Fatalf("Stop opened the encoder: %v", got)
	}

	// The preference survives the recording: the still-live stream re-opens
	// the warm encoder at the same quality.
	r.WriteVideo(fx.aus[2], true)
	if !r.WantsPictures() {
		t.Fatal("stopped recording on a live stream did not request the warm encoder again")
	}
	r.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 3))
	r.waitWarmEncoder()
	if r.warmEnc == nil || r.warmQuality != 50 {
		t.Fatalf("warm encoder after Stop = %v, target = %d, want 50", r.warmEnc != nil, r.warmQuality)
	}
	if got := opensSnapshot(); !reflect.DeepEqual(got, []int{50, 50}) {
		t.Fatalf("encoder opens after Stop = %v, want [50 50]", got)
	}

	// Changing the quality closes the warm encoder of the old target and the
	// next picture re-opens it at the new one.
	if err := r.SetQuality(recordQualityHigh); err != nil {
		t.Fatalf("SetQuality(high): %v", err)
	}
	if r.warmEnc != nil {
		t.Fatal("SetQuality kept the warm encoder at the old quality")
	}
	if !r.WantsPictures() {
		t.Fatal("SetQuality did not re-arm the warm pre-open")
	}
	r.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 4))
	r.waitWarmEncoder()
	if r.warmEnc == nil || r.warmQuality != 90 {
		t.Fatalf("warm encoder after SetQuality(high) = %v, target = %d, want 90", r.warmEnc != nil, r.warmQuality)
	}
	if got := opensSnapshot(); !reflect.DeepEqual(got, []int{50, 50, 90}) {
		t.Fatalf("encoder opens after SetQuality(high) = %v, want [50 50 90]", got)
	}

	// The preference survives a stream reset.
	r.ResetStream()
	if r.warmQualityPref != recordQualityHigh {
		t.Fatalf("quality preference after ResetStream = %q, want high", r.warmQualityPref)
	}
}

// A new SPS/PPS with a different picture size drops the warm encoder so the
// next picture reopens it at the new size, and a recording started before
// that picture does not adopt an encoder of the old size.
func TestScreenRecorderWarmEncoderFollowsRotation(t *testing.T) {
	if !decode.H264EncoderAvailable() {
		t.Skip("FFmpeg runtime has no h264_mf encoder")
	}
	r, _ := newTestRecorder(t)
	fx := loadRecordFixture(t)
	r.SetSource(recordSourceAirPlay)
	r.WriteVideo(fx.aus[0], true)
	r.WriteVideo(fx.aus[1], true)
	if !r.WantsPictures() {
		t.Fatal("no warm encoder requested")
	}
	r.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0))
	r.waitWarmEncoder()
	if r.warmEnc == nil {
		t.Skip("no hardware H.264 encoder to keep warm")
	}
	newSPS := mustHexBytes(t, "67640032acd94044012de5f0110000030001000003003c0f183196")
	newPPS := mustHexBytes(t, "68ebe3cb22c0")
	r.WriteVideo(packAnnexB(newSPS, newPPS), true)
	if r.warmEnc != nil {
		t.Fatal("the warm encoder survived a picture size change")
	}
	if !r.WantsPictures() {
		t.Fatal("the warm encoder was not requested again at the new size")
	}
	path, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAirPlay})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if r.enc != nil {
		t.Fatal("Start adopted an encoder of the old picture size")
	}
	if !r.WantsPictures() {
		t.Fatal("the fresh recording does not want pictures")
	}
	r.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0))
	r.waitEncoder()
	if r.enc == nil {
		t.Fatal("the fresh recording did not open its encoder")
	}
	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a recording without encoded pictures left a file behind: %v", err)
	}
}

// An encoding recording ends with the reason when the picture size or the
// stream's SPS/PPS changes: one Matroska track cannot change format.
func TestScreenRecorderEncodeStopsOnFormatChange(t *testing.T) {
	if !decode.H264EncoderAvailable() {
		t.Skip("FFmpeg runtime has no h264_mf encoder")
	}
	fx := loadRecordFixture(t)
	t.Run("picture size", func(t *testing.T) {
		r, clock := newTestRecorder(t)
		r.WriteVideo(fx.aus[0], true)
		path, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAirPlay})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		r.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0)) // starts the encoder open
		r.waitEncoder()
		r.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0))
		*clock = clock.Add(20 * time.Millisecond)
		r.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 5))
		*clock = clock.Add(20 * time.Millisecond)
		r.WritePicture(testSystemFrame(decode.PixelNV12, 128, 72, 0))
		st := r.Status()
		if st.Active || st.Path != path || !strings.Contains(st.Note, "格式變更") || st.Bytes == 0 {
			t.Fatalf("format change status = %+v", st)
		}
		// Later pictures do not reopen the file.
		r.WritePicture(testSystemFrame(decode.PixelNV12, 128, 72, 3))
		if st2 := r.Status(); st2.Seq != 1 || st2.Active {
			t.Fatalf("status after a late picture = %+v", st2)
		}
	})
	t.Run("stream parameter sets", func(t *testing.T) {
		r, clock := newTestRecorder(t)
		r.WriteVideo(fx.aus[0], true)
		path, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAirPlay})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		r.WritePicture(testSystemFrame(decode.PixelYUV420P, 160, 90, 0)) // starts the encoder open
		r.waitEncoder()
		r.WritePicture(testSystemFrame(decode.PixelYUV420P, 160, 90, 0))
		*clock = clock.Add(20 * time.Millisecond)
		newConfig := packAnnexB(
			mustHexBytes(t, "67640032acd94044012de5f0110000030001000003003c0f183196"),
			mustHexBytes(t, "68ebe3cb22c0"),
		)
		r.WriteVideo(newConfig, true)
		st := r.Status()
		if st.Active || st.Path != path || !strings.Contains(st.Note, "格式變更") || st.Bytes == 0 {
			t.Fatalf("SPS change status = %+v", st)
		}
	})
}

// The destination folder can be chosen per recording; the default folder
// stays in use when none is chosen, and a relative path is refused.
func TestScreenRecorderCustomDirectory(t *testing.T) {
	r, clock := newTestRecorder(t)
	fx := loadRecordFixture(t)
	dir := filepath.Join(t.TempDir(), "nested", "clips")
	path, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAndroid, dir: dir})
	if err != nil {
		t.Fatalf("Start with dir: %v", err)
	}
	if filepath.Dir(path) != dir {
		t.Fatalf("recording path %q is not under %q", path, dir)
	}
	r.WriteVideo(fx.aus[0], true)
	*clock = clock.Add(33 * time.Millisecond)
	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if st := r.Status(); st.Path != path || st.Note != "" {
		t.Fatalf("status = %+v", st)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("recording not in the chosen folder: %v", err)
	}
	if _, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAndroid, dir: filepath.Join("relative", "clips")}); err == nil {
		t.Fatal("Start accepted a relative recording folder")
	}
	*clock = clock.Add(time.Second)
	path2, err := r.Start(recordOptions{format: recordFormatMKV, source: recordSourceAndroid})
	if err != nil {
		t.Fatalf("Start with default dir: %v", err)
	}
	if filepath.Dir(path2) == dir || filepath.Dir(path2) != r.dir {
		t.Fatalf("default Start wrote %q, want under %q", path2, r.dir)
	}
	r.StopAuto("")
}
