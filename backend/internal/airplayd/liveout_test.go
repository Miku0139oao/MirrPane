package airplayd

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/config"
	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

// liveClock is a settable wall clock for the live output's timestamps.
type liveClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *liveClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *liveClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fakeLiveAAC mimics the real AAC encoder's packet shape: 1024-sample frames,
// a 1024-sample priming delay and packet PTS values of -1024, 0, 1024, … so
// that PTS + padding is the sample index of each frame on the input timeline.
type fakeLiveAAC struct {
	frameSize int
	padding   int
	asc       []byte
	pending   []int16
	frame     int
	closed    bool
}

func newFakeLiveAAC() *fakeLiveAAC {
	return &fakeLiveAAC{
		frameSize: 1024,
		padding:   1024,
		asc:       []byte{0x11, 0x90, 0x56, 0xe5, 0x00},
	}
}

func (f *fakeLiveAAC) Encode(pcm []int16) ([]decode.EncodedPacket, error) {
	f.pending = append(f.pending, pcm...)
	var out []decode.EncodedPacket
	for len(f.pending) >= f.frameSize*2 {
		f.pending = f.pending[f.frameSize*2:]
		out = append(out, decode.EncodedPacket{
			Data: []byte{0x21, byte(f.frame), byte(f.frame >> 8)},
			PTS:  int64(f.frame)*int64(f.frameSize) - int64(f.padding),
		})
		f.frame++
	}
	return out, nil
}

func (f *fakeLiveAAC) Flush() ([]decode.EncodedPacket, error) { return nil, nil }
func (f *fakeLiveAAC) ExtraData() []byte                      { return append([]byte(nil), f.asc...) }
func (f *fakeLiveAAC) FrameSize() int                         { return f.frameSize }
func (f *fakeLiveAAC) InitialPadding() int                    { return f.padding }
func (f *fakeLiveAAC) Close()                                 { f.closed = true }

func newTestLiveOutput(t *testing.T) (*liveOutput, *liveClock) {
	t.Helper()
	live := newLiveOutput(discardLogger())
	clock := &liveClock{t: time.Unix(1700000000, 0)}
	live.now = clock.now
	// Every AAC encoder the live output opens starts at frame 0, as the real
	// encoder does.
	live.newAAC = func() (liveAACEncoder, error) { return newFakeLiveAAC(), nil }
	t.Cleanup(live.Close)
	return live, clock
}

type liveTag struct {
	typ  byte
	ts   uint32
	data []byte
}

// decodeLiveTag parses one complete FLV tag (header, data, PreviousTagSize).
func decodeLiveTag(t *testing.T, b []byte) liveTag {
	t.Helper()
	if len(b) < 15 {
		t.Fatalf("FLV tag too short: %d bytes", len(b))
	}
	size := int(b[1])<<16 | int(b[2])<<8 | int(b[3])
	ts := uint32(b[4])<<16 | uint32(b[5])<<8 | uint32(b[6]) | uint32(b[7])<<24
	if len(b) != 11+size+4 {
		t.Fatalf("FLV tag length = %d, want %d", len(b), 11+size+4)
	}
	if prev := binary.BigEndian.Uint32(b[11+size:]); prev != uint32(11+size) {
		t.Fatalf("PreviousTagSize = %d, want %d", prev, 11+size)
	}
	return liveTag{typ: b[0], ts: ts, data: b[11 : 11+size]}
}

func takeLiveTag(t *testing.T, sub *liveSubscriber) liveTag {
	t.Helper()
	select {
	case b, ok := <-sub.ch:
		if !ok {
			t.Fatal("subscriber channel closed while waiting for a tag")
		}
		return decodeLiveTag(t, b)
	default:
		t.Fatal("no FLV tag queued for the subscriber")
		return liveTag{}
	}
}

func expectNoLiveTag(t *testing.T, sub *liveSubscriber) {
	t.Helper()
	select {
	case b, ok := <-sub.ch:
		if ok {
			t.Fatalf("unexpected FLV tag queued: type %d, %d bytes", b[0], len(b))
		}
		t.Fatal("subscriber channel closed unexpectedly")
	default:
	}
}

func expectVideoTag(t *testing.T, tag liveTag, ts uint32, keyframe bool) {
	t.Helper()
	if tag.typ != 9 {
		t.Fatalf("tag type = %d, want video (9)", tag.typ)
	}
	if tag.ts != ts {
		t.Fatalf("video tag ts = %d, want %d", tag.ts, ts)
	}
	frameType := byte(2)
	if keyframe {
		frameType = 1
	}
	if tag.data[0] != frameType<<4|7 || tag.data[1] != 1 {
		t.Fatalf("video tag header = % x, want frameType %d AVC NALU", tag.data[:2], frameType)
	}
}

func expectVideoConfig(t *testing.T, tag liveTag, avcC []byte) {
	t.Helper()
	if tag.typ != 9 {
		t.Fatalf("tag type = %d, want video (9)", tag.typ)
	}
	want := append([]byte{0x17, 0x00, 0x00, 0x00, 0x00}, avcC...)
	if !bytes.Equal(tag.data, want) {
		t.Fatalf("video sequence header = % x, want % x", tag.data, want)
	}
}

func expectAudioConfig(t *testing.T, tag liveTag, asc []byte, ts uint32) {
	t.Helper()
	if tag.typ != 8 {
		t.Fatalf("tag type = %d, want audio (8)", tag.typ)
	}
	if tag.ts != ts {
		t.Fatalf("audio sequence header ts = %d, want %d", tag.ts, ts)
	}
	want := append([]byte{0xAF, 0x00}, asc...)
	if !bytes.Equal(tag.data, want) {
		t.Fatalf("audio sequence header = % x, want % x", tag.data, want)
	}
}

func expectAudioTag(t *testing.T, tag liveTag, ts uint32, frame int) {
	t.Helper()
	if tag.typ != 8 {
		t.Fatalf("tag type = %d, want audio (8)", tag.typ)
	}
	if tag.ts != ts {
		t.Fatalf("audio tag ts = %d, want %d", tag.ts, ts)
	}
	want := []byte{0xAF, 0x01, 0x21, byte(frame), byte(frame >> 8)}
	if !bytes.Equal(tag.data, want) {
		t.Fatalf("audio tag = % x, want % x", tag.data, want)
	}
}

func expectMetadata(t *testing.T, tag liveTag, wantVideo, wantAudio bool) {
	t.Helper()
	if tag.typ != 18 {
		t.Fatalf("tag type = %d, want script (18)", tag.typ)
	}
	hasVideo := bytes.Contains(tag.data, []byte("videocodecid"))
	hasAudio := bytes.Contains(tag.data, []byte("audiocodecid"))
	if hasVideo != wantVideo || hasAudio != wantAudio {
		t.Fatalf("metadata video=%v audio=%v, want video=%v audio=%v", hasVideo, hasAudio, wantVideo, wantAudio)
	}
	if !bytes.HasPrefix(tag.data, []byte{0x02, 0x00, 0x0a, 'o', 'n', 'M', 'e', 't', 'a', 'D', 'a', 't', 'a', 0x08}) {
		t.Fatalf("metadata does not start with an onMetaData ECMA array: % x", tag.data[:16])
	}
}

// A passthrough stream sends the metadata, the AVC sequence header and the
// keyframe to a new subscriber, then the following pictures; audio is placed
// on the wall clock with leading silence for the time before the first chunk.
func TestLiveOutputPassthroughVideoAndAudio(t *testing.T) {
	live, clock := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	cfg, err := record.ConfigFromSPSPPS([][]byte{fx.sps}, [][]byte{fx.pps})
	if err != nil {
		t.Fatalf("fixture config: %v", err)
	}
	live.SetSource(recordSourceAirPlay, false, true)
	sub, ok := live.addSub()
	if !ok {
		t.Fatal("addSub refused")
	}
	if live.Clients() != 1 {
		t.Fatalf("Clients = %d, want 1", live.Clients())
	}
	live.WriteVideo(fx.aus[0], true) // SPS/PPS + IDR
	expectMetadata(t, takeLiveTag(t, sub), true, true)
	expectVideoConfig(t, takeLiveTag(t, sub), cfg.AvcC)
	expectVideoTag(t, takeLiveTag(t, sub), 0, true)

	clock.advance(20 * time.Millisecond)
	live.WriteVideo(fx.aus[1], true) // P frame
	expectVideoTag(t, takeLiveTag(t, sub), 20, false)

	// Audio at 50 ms: the encoder is fed 2400 samples of leading silence so the
	// soundtrack starts where the recording clock does, then the real PCM.
	clock.advance(30 * time.Millisecond)
	pcm := make([]int16, 4800*2)
	live.WriteAudio(pcm, 48000, 2)
	asc := newFakeLiveAAC().asc
	expectAudioConfig(t, takeLiveTag(t, sub), asc, 0)
	wantTS := []uint32{0, 21, 42, 64, 85, 106, 128}
	for i, ts := range wantTS {
		expectAudioTag(t, takeLiveTag(t, sub), ts, i)
	}
	expectNoLiveTag(t, sub)

	// Non-48k/stereo PCM is ignored.
	live.WriteAudio(make([]int16, 2048*2), 44100, 2)
	expectNoLiveTag(t, sub)

	live.removeSub(sub)
	if live.Clients() != 0 {
		t.Fatalf("Clients after remove = %d, want 0", live.Clients())
	}
	if !live.base.IsZero() || live.encode || live.aac != nil {
		t.Fatalf("tap state survived the last subscriber: base=%v encode=%v aac=%v", live.base, live.encode, live.aac)
	}
}

// A subscriber joining mid-stream receives nothing until the next keyframe,
// while the subscriber that was already watching keeps getting every picture.
func TestLiveOutputLateSubscriberStartsAtKeyframe(t *testing.T) {
	live, clock := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	live.SetSource(recordSourceAirPlay, false, true)
	first, _ := live.addSub()
	live.WriteVideo(fx.aus[0], true)
	takeLiveTag(t, first) // metadata
	takeLiveTag(t, first) // config
	expectVideoTag(t, takeLiveTag(t, first), 0, true)

	late, _ := live.addSub()
	clock.advance(16 * time.Millisecond)
	live.WriteVideo(fx.aus[1], true) // P frame
	expectVideoTag(t, takeLiveTag(t, first), 16, false)
	expectNoLiveTag(t, late)

	clock.advance(16 * time.Millisecond)
	live.WriteVideo(fx.aus[0], true) // next keyframe
	expectVideoTag(t, takeLiveTag(t, first), 32, true)
	expectMetadata(t, takeLiveTag(t, late), true, true)
	expectVideoConfig(t, takeLiveTag(t, late), live.streamCfg.AvcC)
	expectVideoTag(t, takeLiveTag(t, late), 32, true)
}

// Android passthrough needs a fresh keyframe when a consumer arrives: the tap
// asks the session for one both when the subscriber connects during a live
// session and when the session goes live with a subscriber already waiting.
func TestLiveOutputAndroidRequestsKeyframe(t *testing.T) {
	live, _ := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	requested := make(chan struct{}, 4)
	live.requestKeyframe = func() { requested <- struct{}{} }

	live.SetSource(recordSourceAndroid, false, true)
	sub, _ := live.addSub()
	select {
	case <-requested:
	case <-time.After(time.Second):
		t.Fatal("connecting to an Android stream did not request a keyframe")
	}
	live.WriteVideo(fx.aus[0], true)
	expectMetadata(t, takeLiveTag(t, sub), true, true)
	expectVideoConfig(t, takeLiveTag(t, sub), live.streamCfg.AvcC)
	expectVideoTag(t, takeLiveTag(t, sub), 0, true)
	live.removeSub(sub)

	// A subscriber waiting before the session starts gets the request when
	// the source goes live.
	waiting, _ := live.addSub()
	select {
	case <-requested:
		t.Fatal("requested a keyframe before any source was live")
	default:
	}
	live.SetSource(recordSourceAndroid, false, false)
	select {
	case <-requested:
	case <-time.After(time.Second):
		t.Fatal("session going live did not request a keyframe for the waiting subscriber")
	}
	live.removeSub(waiting)
}

// An audio-only AirPlay session streams AAC without any video tags and starts
// subscribers on the first audio frame.
func TestLiveOutputAudioOnlyStream(t *testing.T) {
	live, clock := newTestLiveOutput(t)
	live.SetSource(recordSourceAirPlay, true, true)
	sub, _ := live.addSub()
	pcm := make([]int16, 4800*2) // 100 ms at t=0
	live.WriteAudio(pcm, 48000, 2)
	expectMetadata(t, takeLiveTag(t, sub), false, true)
	expectAudioConfig(t, takeLiveTag(t, sub), newFakeLiveAAC().asc, 0)
	for i, ts := range []uint32{0, 21, 42, 64} {
		expectAudioTag(t, takeLiveTag(t, sub), ts, i)
	}
	// A 100 ms gap is filled with silence so the encoder keeps producing
	// frames across the pause: the 4800 silent samples complete five frames
	// (85…170 ms) and the new PCM adds one more at 192 ms.
	clock.advance(200 * time.Millisecond)
	live.WriteAudio(make([]int16, 1024*2), 48000, 2)
	for i, ts := range []uint32{85, 106, 128, 149, 170, 192} {
		expectAudioTag(t, takeLiveTag(t, sub), ts, 4+i)
	}
	expectNoLiveTag(t, sub)
}

// A stream reset (new mirror session) keeps the HTTP consumer connected: it
// receives the new stream's metadata, sequence header and keyframe, and its
// timestamps keep moving forward instead of jumping back to zero.
func TestLiveOutputResetStreamContinuesTimeline(t *testing.T) {
	live, clock := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	live.SetSource(recordSourceAirPlay, false, true)
	sub, _ := live.addSub()
	live.WriteVideo(fx.aus[0], true)
	takeLiveTag(t, sub) // metadata
	takeLiveTag(t, sub) // config
	takeLiveTag(t, sub) // keyframe
	live.WriteAudio(make([]int16, 2048*2), 48000, 2)
	takeLiveTag(t, sub) // audio config
	takeLiveTag(t, sub) // audio frame 0
	takeLiveTag(t, sub) // audio frame 1

	clock.advance(time.Second)
	live.ResetStream()
	live.WriteVideo(fx.aus[1], true) // P frame of the old stream: dropped
	expectNoLiveTag(t, sub)
	live.WriteVideo(fx.aus[0], true) // new stream keyframe
	expectMetadata(t, takeLiveTag(t, sub), true, true)
	expectVideoConfig(t, takeLiveTag(t, sub), live.streamCfg.AvcC)
	expectVideoTag(t, takeLiveTag(t, sub), 1000, true)

	clock.advance(20 * time.Millisecond)
	live.WriteAudio(make([]int16, 2048*2), 48000, 2)
	// The timeline restarted at the reset (1000 ms); the gap to 1020 ms is
	// filled with silence, so the first frame lands back at 1000 ms and the
	// next one 21 ms later — never earlier than the previous audio.
	expectAudioConfig(t, takeLiveTag(t, sub), newFakeLiveAAC().asc, 1000)
	expectAudioTag(t, takeLiveTag(t, sub), 1000, 0)
	expectAudioTag(t, takeLiveTag(t, sub), 1021, 1)
}

// An AirPlay tap started after the stream's opening keyframe re-encodes the
// decoded pictures with the Media Foundation encoder; the encoder's IDR opens
// the FLV stream and a size change restarts the encoder with a new sequence
// header.
func TestLiveOutputMidStreamEncode(t *testing.T) {
	if !decode.H264EncoderAvailable() {
		t.Skip("FFmpeg runtime has no h264_mf encoder")
	}
	live, clock := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	live.SetSource(recordSourceAirPlay, false, true)
	live.WriteVideo(fx.aus[1], true) // streamPictures > 0, no subscriber yet
	sub, _ := live.addSub()
	if !live.WantsPictures() {
		t.Fatal("a mid-stream AirPlay tap did not ask for decoded pictures")
	}
	if !live.encode {
		t.Fatal("a mid-stream AirPlay tap is not in encode mode")
	}

	feed := func(width, height int) {
		for i := 0; i < 30; i++ {
			clock.advance(16 * time.Millisecond)
			live.WritePicture(testSystemFrame(decode.PixelNV12, width, height, i*7))
			if len(sub.ch) > 0 {
				return
			}
		}
		t.Fatalf("encoder produced no packets for %dx%d pictures", width, height)
	}
	feed(160, 90)
	expectMetadata(t, takeLiveTag(t, sub), true, true)
	cfgTag := takeLiveTag(t, sub)
	if cfgTag.typ != 9 || !bytes.Equal(cfgTag.data[:2], []byte{0x17, 0x00}) {
		t.Fatalf("first encoder tag is not an AVC sequence header: % x", cfgTag.data[:5])
	}
	key := takeLiveTag(t, sub)
	if key.typ != 9 || !bytes.Equal(key.data[:2], []byte{0x17, 0x01}) {
		t.Fatalf("second encoder tag is not a keyframe: % x", key.data[:5])
	}

	// Drain whatever else the first encoder produced, then rotate the picture.
	for len(sub.ch) > 0 {
		<-sub.ch
	}
	feed(128, 72)
	var sawConfig, sawKey bool
	for i := 0; i < 10 && (!sawConfig || !sawKey); i++ {
		tag := takeLiveTag(t, sub)
		if tag.typ != 9 {
			continue
		}
		switch tag.data[1] {
		case 0x00:
			sawConfig = true
		case 0x01:
			if tag.data[0] != 0x17 {
				t.Fatalf("new stream did not open on a keyframe: % x", tag.data[:2])
			}
			sawKey = true
		}
	}
	if !sawConfig || !sawKey {
		t.Fatalf("size change sent config=%v keyframe=%v, want both", sawConfig, sawKey)
	}

	live.removeSub(sub)
	if live.WantsPictures() {
		t.Fatal("WantsPictures stayed true after the last subscriber left")
	}
	if live.enc != nil {
		t.Fatal("encoder was not released with the last subscriber")
	}
}

// A consumer that stops reading is dropped once its queue fills; the tap
// keeps working for nobody and the closed channel is never written to again.
func TestLiveOutputDropsSlowConsumer(t *testing.T) {
	live, _ := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	live.SetSource(recordSourceAirPlay, false, true)
	sub, _ := live.addSub()
	live.WriteVideo(fx.aus[0], true)
	for i := 0; i < liveSubscriberBuffer+20; i++ {
		live.WriteVideo(fx.aus[1], true)
	}
	if live.Clients() != 0 {
		t.Fatalf("slow consumer was not dropped: %d clients", live.Clients())
	}
	// Drain until the closed channel reports it.
	closed := false
	for !closed {
		select {
		case _, ok := <-sub.ch:
			if !ok {
				closed = true
			}
		default:
			t.Fatal("dropped consumer's queue was not closed")
		}
	}
	if !live.base.IsZero() || live.encode {
		t.Fatalf("tap still active after the slow consumer was dropped: base=%v encode=%v", live.base, live.encode)
	}
}

// The HTTP endpoint sends the FLV file header and then the stream's tags; a
// non-loopback Host header is refused so a DNS-rebinding page cannot read the
// picture, and other paths or methods are rejected.
func TestLiveOutputHTTP(t *testing.T) {
	live, _ := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	live.SetSource(recordSourceAirPlay, false, true)
	srv := httptest.NewServer(liveLoopbackOnly(live))
	defer srv.Close()

	foreign := httptest.NewRequest(http.MethodGet, "http://evil.example/live.flv", nil)
	foreign.Host = "evil.example"
	rec := httptest.NewRecorder()
	srv.Config.Handler.ServeHTTP(rec, foreign)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("foreign Host status = %d, want 403", rec.Code)
	}
	post := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/live.flv", nil)
	post.Host = "127.0.0.1:47821"
	rec = httptest.NewRecorder()
	srv.Config.Handler.ServeHTTP(rec, post)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", rec.Code)
	}

	resp, err := http.Get(srv.URL + "/live.flv")
	if err != nil {
		t.Fatalf("GET live.flv: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "video/x-flv" {
		t.Fatalf("live response = %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("live stream must not carry a CORS header")
	}
	header := make([]byte, 13)
	if _, err := io.ReadFull(resp.Body, header); err != nil {
		t.Fatalf("read FLV header: %v", err)
	}
	if string(header[:3]) != "FLV" || header[4] != 0x05 {
		t.Fatalf("FLV header = % x", header[:5])
	}
	live.WriteVideo(fx.aus[0], true)
	readTag := func() liveTag {
		t.Helper()
		hdr := make([]byte, 11)
		if _, err := io.ReadFull(resp.Body, hdr); err != nil {
			t.Fatalf("read tag header: %v", err)
		}
		size := int(hdr[1])<<16 | int(hdr[2])<<8 | int(hdr[3])
		rest := make([]byte, size+4)
		if _, err := io.ReadFull(resp.Body, rest); err != nil {
			t.Fatalf("read tag body: %v", err)
		}
		return decodeLiveTag(t, append(hdr, rest...))
	}
	expectMetadata(t, readTag(), true, true)
	cfgTag := readTag()
	if cfgTag.typ != 9 || cfgTag.data[1] != 0 {
		t.Fatalf("HTTP stream did not start with the AVC sequence header: %+v", cfgTag)
	}
	expectVideoTag(t, readTag(), 0, true)
}

// /api/state reports the live stream's URL and consumer count for the UI.
func TestLiveOutputReportedInAPIState(t *testing.T) {
	live, _ := newTestLiveOutput(t)
	live.SetURL("http://127.0.0.1:47821/live.flv")
	live.SetSource(recordSourceAndroid, false, true)
	sub, _ := live.addSub()
	defer live.removeSub(sub)

	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60}
	h := apiHandler(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, live)
	req := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	req.Host = "127.0.0.1:54321"
	req.RemoteAddr = "127.0.0.1:54321"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("state status = %d", rec.Code)
	}
	var body apiState
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if body.ObsURL != "http://127.0.0.1:47821/live.flv" || body.ObsClients != 1 {
		t.Fatalf("live fields = url %q clients %d", body.ObsURL, body.ObsClients)
	}
}

// listenLive prefers the requested port and falls back to a free loopback
// port when it is taken, reporting the port it actually bound.
func TestListenLive(t *testing.T) {
	first, err := listenLive(0)
	if err != nil {
		t.Fatalf("listenLive(0): %v", err)
	}
	defer first.Close()
	addr, ok := first.Addr().(*net.TCPAddr)
	if !ok || !addr.IP.IsLoopback() || addr.Port == 0 {
		t.Fatalf("live listener bound %v, want a loopback port", first.Addr())
	}
	// Asking for a free port prefers it.
	probe, err := listenLive(0)
	if err != nil {
		t.Fatal(err)
	}
	freePort := probe.Addr().(*net.TCPAddr).Port
	probe.Close()
	preferred, err := listenLive(freePort)
	if err != nil {
		t.Fatalf("listenLive(%d): %v", freePort, err)
	}
	defer preferred.Close()
	if got := preferred.Addr().(*net.TCPAddr).Port; got != freePort {
		t.Fatalf("preferred port %d bound %d instead", freePort, got)
	}
	// A taken port falls back to another free one.
	second, err := listenLive(freePort)
	if err != nil {
		t.Fatalf("listenLive on a taken port: %v", err)
	}
	defer second.Close()
	if got := second.Addr().(*net.TCPAddr).Port; got == freePort {
		t.Fatalf("taken port %d was bound twice", freePort)
	}
}

// The FLV bytes the live output produces are accepted by ffmpeg (the demuxer
// OBS's Media Source uses): both the passthrough H.264 track and the encoded
// AAC track are recognised and decode without errors.
func TestLiveOutputFLVPlaysWithFFmpeg(t *testing.T) {
	if !decode.AACEncoderAvailable() {
		t.Skip("FFmpeg runtime has no AAC encoder")
	}
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found on PATH")
	}
	live := newLiveOutput(discardLogger())
	clock := &liveClock{t: time.Unix(1700000000, 0)}
	live.now = clock.now
	t.Cleanup(live.Close)
	fx := loadRecordFixture(t)
	live.SetSource(recordSourceAirPlay, false, true)
	sub, ok := live.addSub()
	if !ok {
		t.Fatal("addSub refused")
	}
	var buf bytes.Buffer
	buf.Write(record.FLVFileHeader(true, true))
	drain := func() {
		for {
			select {
			case b, open := <-sub.ch:
				if !open {
					return
				}
				buf.Write(b)
			default:
				return
			}
		}
	}
	for _, au := range fx.aus {
		clock.advance(33 * time.Millisecond)
		live.WriteVideo(au, true)
		drain()
	}
	tone := testTonePCM(400, 440)
	samples := make([]int16, len(tone)/2)
	for i := range samples {
		samples[i] = int16(binary.LittleEndian.Uint16(tone[i*2:]))
	}
	for off := 0; off < len(samples); off += 4800 * 2 {
		end := min(off+4800*2, len(samples))
		clock.advance(100 * time.Millisecond)
		live.WriteAudio(samples[off:end], 48000, 2)
		drain()
	}
	live.Close()

	path := filepath.Join(t.TempDir(), "live.flv")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(ff, "-hide_banner", "-v", "error", "-i", path, "-f", "null", "-").CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg could not decode the live FLV: %v\n%s", err, out)
	}
	if len(out) > 0 {
		t.Fatalf("ffmpeg reported errors decoding the live FLV: %s", out)
	}
	probe, _ := exec.Command(ff, "-hide_banner", "-i", path).CombinedOutput()
	text := string(probe)
	if !strings.Contains(text, "Video: h264") || !strings.Contains(text, "Audio: aac") {
		t.Fatalf("ffmpeg did not see both streams:\n%s", text)
	}
}
