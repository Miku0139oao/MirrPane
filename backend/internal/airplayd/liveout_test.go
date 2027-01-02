package airplayd

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

// takeVideoTag returns the next video tag queued for sub, skipping audio tags
// that the always-present audio track interleaves with the pictures.
func takeVideoTag(t *testing.T, sub *liveSubscriber) liveTag {
	t.Helper()
	for {
		tag := takeLiveTag(t, sub)
		if tag.typ == 9 {
			return tag
		}
	}
}

// expectNoVideoTag fails if a video tag is queued for sub; queued audio tags
// are skipped.
func expectNoVideoTag(t *testing.T, sub *liveSubscriber) {
	t.Helper()
	for {
		select {
		case b, ok := <-sub.ch:
			if !ok {
				t.Fatal("subscriber channel closed unexpectedly")
			}
			if tag := decodeLiveTag(t, b); tag.typ == 9 {
				t.Fatalf("unexpected video tag queued: % x", tag.data[:5])
			}
		default:
			return
		}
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
	if !bytes.HasPrefix(tag.data, []byte{0x02, 0x00, 0x0a, 'o', 'n', 'M', 'e', 't', 'a', 'D', 'a', 't', 'a', 0x08}) {
		t.Fatalf("metadata does not start with an onMetaData ECMA array: % x", tag.data[:16])
	}
	nums, bools := parseLiveMetadata(t, tag.data)
	_, hasVideo := nums["videocodecid"]
	_, hasAudio := nums["audiocodecid"]
	if hasVideo != wantVideo || hasAudio != wantAudio {
		t.Fatalf("metadata video=%v audio=%v, want video=%v audio=%v", hasVideo, hasAudio, wantVideo, wantAudio)
	}
	if wantVideo {
		if nums["videocodecid"] != 7 || nums["width"] <= 0 || nums["height"] <= 0 {
			t.Fatalf("video metadata = %v, want AVC with a positive size", nums)
		}
	}
	if wantAudio {
		if nums["audiocodecid"] != 10 || nums["audiosamplerate"] != 48000 || !bools["stereo"] {
			t.Fatalf("audio metadata = %v %v, want AAC 48 kHz stereo", nums, bools)
		}
	}
}

// parseLiveMetadata reads the numeric and boolean properties of an
// onMetaData ECMA array (AMF0 subset the metadata tag uses).
func parseLiveMetadata(t *testing.T, data []byte) (map[string]float64, map[string]bool) {
	t.Helper()
	pos := 13 // 0x02 + u16 len + "onMetaData"
	if data[pos] != 0x08 {
		t.Fatalf("metadata array marker = %#x, want 8", data[pos])
	}
	count := int(binary.BigEndian.Uint32(data[pos+1 : pos+5]))
	pos += 5
	nums := map[string]float64{}
	bools := map[string]bool{}
	for i := 0; i < count; i++ {
		if pos+2 > len(data) {
			t.Fatalf("metadata truncated at %d", pos)
		}
		n := int(binary.BigEndian.Uint16(data[pos : pos+2]))
		pos += 2
		if pos+n >= len(data) {
			t.Fatalf("metadata key runs past the tag")
		}
		key := string(data[pos : pos+n])
		pos += n
		switch data[pos] {
		case 0x00:
			if pos+9 > len(data) {
				t.Fatalf("metadata number %q runs past the tag", key)
			}
			nums[key] = math.Float64frombits(binary.BigEndian.Uint64(data[pos+1 : pos+9]))
			pos += 9
		case 0x01:
			if pos+2 > len(data) {
				t.Fatalf("metadata boolean %q runs past the tag", key)
			}
			bools[key] = data[pos+1] != 0
			pos += 2
		default:
			t.Fatalf("metadata %q has unexpected AMF0 type %#x", key, data[pos])
		}
	}
	if pos+3 != len(data) || data[pos] != 0 || data[pos+1] != 0 || data[pos+2] != 9 {
		t.Fatalf("metadata does not end with the object end marker at %d/%d", pos, len(data))
	}
	return nums, bools
}

// expectVideoSample checks the AVCC payload of a video tag against the access
// unit it was built from.
func expectVideoSample(t *testing.T, tag liveTag, au []byte) {
	t.Helper()
	sample, _, _ := record.AVCCSample(record.SplitAnnexB(au))
	if len(tag.data) < 5 || !bytes.Equal(tag.data[5:], sample) {
		t.Fatalf("video tag payload = %d bytes, want the %d-byte AVCC sample of the access unit", len(tag.data)-5, len(sample))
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
	live.SetSource(recordSourceAndroid, false, true)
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

	// Audio at 50 ms: the audio track started with the first picture and was
	// filled with silence on the picture clock (960 samples up to the 20 ms
	// picture), so the real PCM follows it directly on the timeline.
	clock.advance(30 * time.Millisecond)
	pcm := make([]int16, 4800*2)
	live.WriteAudio(pcm, 48000, 2)
	live.waitAudio() // the AAC worker encodes off the audio producer thread
	asc := newFakeLiveAAC().asc
	expectAudioConfig(t, takeLiveTag(t, sub), asc, 0)
	wantTS := []uint32{0, 21, 42, 64, 85}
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
	live.mu.Lock()
	defer live.mu.Unlock()
	if !live.base.IsZero() || live.encode || live.aac != nil {
		t.Fatalf("tap state survived the last subscriber: base=%v encode=%v aac=%v", live.base, live.encode, live.aac)
	}
}

// A subscriber joining a passthrough stream (Android) receives nothing until
// the next keyframe, while the subscriber that was already watching keeps
// getting every picture.
func TestLiveOutputLateSubscriberStartsAtKeyframe(t *testing.T) {
	live, clock := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	cfg, err := record.ConfigFromSPSPPS([][]byte{fx.sps}, [][]byte{fx.pps})
	if err != nil {
		t.Fatalf("fixture config: %v", err)
	}
	live.SetSource(recordSourceAndroid, false, true)
	first, _ := live.addSub()
	live.WriteVideo(fx.aus[0], true)
	expectMetadata(t, takeLiveTag(t, first), true, true)
	expectVideoConfig(t, takeLiveTag(t, first), cfg.AvcC)
	firstKey := takeLiveTag(t, first)
	expectVideoTag(t, firstKey, 0, true)
	expectVideoSample(t, firstKey, fx.aus[0])

	late, _ := live.addSub()
	clock.advance(16 * time.Millisecond)
	live.WriteVideo(fx.aus[1], true) // P frame
	pTag := takeLiveTag(t, first)
	expectVideoTag(t, pTag, 16, false)
	expectVideoSample(t, pTag, fx.aus[1])
	expectNoLiveTag(t, late)

	clock.advance(16 * time.Millisecond)
	live.WriteVideo(fx.aus[0], true) // next keyframe
	expectVideoTag(t, takeLiveTag(t, first), 32, true)
	expectMetadata(t, takeLiveTag(t, late), true, true)
	expectVideoConfig(t, takeLiveTag(t, late), cfg.AvcC)
	lateKey := takeLiveTag(t, late)
	expectVideoTag(t, lateKey, 32, true)
	expectVideoSample(t, lateKey, fx.aus[0])
}

// An AirPlay stream that started without a consumer passes its opening
// keyframe through; a subscriber that joins after the next picture cannot wait
// for the phone's next keyframe (rotation only), so it is served by the
// encoder and the encoder's IDR starts it at once.
func TestLiveOutputLateAirPlaySubscriberSwitchesToEncode(t *testing.T) {
	if !decode.H264EncoderAvailable() {
		t.Skip("FFmpeg runtime has no h264_mf encoder")
	}
	live, clock := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	live.SetSource(recordSourceAirPlay, false, true)
	live.WriteVideo(fx.aus[0], true) // opening keyframe: nobody watching
	clock.advance(16 * time.Millisecond)
	live.WriteVideo(fx.aus[1], true) // first inter frame: past the opening keyframe
	if live.encode {
		t.Fatal("tap started encoding before a consumer needed the re-encoded stream")
	}

	late, _ := live.addSub()
	if !late.encoded || !live.encode || !live.WantsPictures() {
		t.Fatalf("late AirPlay subscriber did not switch the tap to encoding: encoded=%v encode=%v wants=%v", late.encoded, live.encode, live.WantsPictures())
	}
	clock.advance(16 * time.Millisecond)
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0)) // starts the encoder open
	live.waitEncoder()
	for i := 1; i < 30 && len(late.ch) == 0; i++ {
		clock.advance(16 * time.Millisecond)
		live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, i*5))
		live.waitEncoder()
	}
	expectMetadata(t, takeLiveTag(t, late), true, true)
	cfgTag := takeLiveTag(t, late)
	if cfgTag.typ != 9 || cfgTag.data[1] != 0 {
		t.Fatalf("late subscriber did not get the encoder's sequence header: % x", cfgTag.data[:5])
	}
	key := takeVideoTag(t, late)
	if key.typ != 9 || key.data[0] != 0x17 || key.data[1] != 1 {
		t.Fatalf("late subscriber did not start on the encoder's IDR: % x", key.data[:5])
	}
}

// A consumer that connected before the AirPlay stream started is started from
// the opening keyframe itself: the keyframe is repeated liveOpeningCopies
// times, one millisecond apart, so a player that probes the stream with about
// 40 frames (OBS's Media Source) and discards them starts on the next copy at
// once — no encoder wait. The stream stays on passthrough, the encoder is only
// pre-opened in the background, and the consumer's later inter frames arrive
// unchanged. A consumer that joins after those inter frames is served by the
// encoder, while the first consumer keeps the source stream.
func TestLiveOutputAirPlayStartWithWaitingSubscriber(t *testing.T) {
	live, clock := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	cfg, err := record.ConfigFromSPSPPS([][]byte{fx.sps}, [][]byte{fx.pps})
	if err != nil {
		t.Fatalf("fixture config: %v", err)
	}
	// The encoder announces its own SPS/PPS, as the Media Foundation encoder
	// does; they differ from the iPhone stream's.
	encSPS := mustHexBytes(t, "67640032acd94044012de5f0110000030001000003003c0f183196")
	encPPS := mustHexBytes(t, "68ebe3cb22c0")
	encCfg, err := record.ConfigFromSPSPPS([][]byte{encSPS}, [][]byte{encPPS})
	if err != nil {
		t.Fatalf("encoder config: %v", err)
	}
	fake := newFakeLiveVideo(fx.aus[0], fx.aus[1])
	live.openEncoder = func(width, height int, format int32, quality, gop int) (liveVideoEncoder, *record.VideoConfig, error) {
		return fake, encCfg, nil
	}
	// The fake stands in for the hardware encoder, so the warm pre-open is not
	// skipped as it is on a host without one.
	live.hardwareUnavailable = func(int32) bool { return false }
	live.SetSource(recordSourceAirPlay, false, true)
	sub, _ := live.addSub()
	clock.advance(10 * time.Second)  // the user starts mirroring ten seconds later
	live.WriteVideo(fx.aus[0], true) // opening keyframe: passthrough
	live.waitAudio()                 // the opening burst is queued by the audio worker
	expectMetadata(t, takeLiveTag(t, sub), true, true)
	expectVideoConfig(t, takeLiveTag(t, sub), cfg.AvcC)
	// Every copy is the opening keyframe, its timestamp one millisecond after
	// the previous one.
	for i := 0; i < liveOpeningCopies; i++ {
		tag := takeVideoTag(t, sub)
		expectVideoTag(t, tag, uint32(10000+i), true)
		expectVideoSample(t, tag, fx.aus[0])
	}
	if live.encode {
		t.Fatal("AirPlay stream started with a waiting consumer switched to the encoder instead of repeating the opening keyframe")
	}
	// The encoder is pre-opened in the background for a consumer that joins
	// later; the opening picture is not encoded.
	if !live.warm || !live.WantsPictures() {
		t.Fatalf("encoder was not pre-opened in the background: warm=%v wants=%v", live.warm, live.WantsPictures())
	}
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0))
	live.waitEncoder()
	if _, pts := fake.state(); len(pts) != 0 {
		t.Fatalf("the picture that opened the encoder was encoded: %v", pts)
	}

	// The phone's inter frames follow on the passthrough stream.
	clock.advance(80 * time.Millisecond) // 10080 ms, past the last copy at 10047
	live.WriteVideo(fx.aus[1], true)
	pTag := takeVideoTag(t, sub)
	expectVideoTag(t, pTag, 10080, false)
	expectVideoSample(t, pTag, fx.aus[1])

	// A consumer that joins now is past the opening keyframe: it is served by
	// the pre-opened encoder, whose own sequence header and IDR start it.
	late, _ := live.addSub()
	if !late.encoded || !live.encode {
		t.Fatalf("late consumer was not switched to the encoder: encoded=%v encode=%v", late.encoded, live.encode)
	}
	clock.advance(29 * time.Millisecond) // 10109 ms
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 1))
	live.waitEncoder()
	expectMetadata(t, takeLiveTag(t, late), true, true)
	expectVideoConfig(t, takeLiveTag(t, late), encCfg.AvcC)
	key := takeVideoTag(t, late)
	expectVideoTag(t, key, 10109, true)
	// The first consumer keeps the source stream: no encoder sequence header
	// or encoder picture reaches it.
	for {
		select {
		case b, ok := <-sub.ch:
			if !ok {
				t.Fatal("first consumer was dropped")
			}
			tag := decodeLiveTag(t, b)
			if tag.typ != 9 {
				continue
			}
			if tag.data[1] == 0 {
				t.Fatalf("first consumer got an encoder sequence header: % x", tag.data[:5])
			}
			if tag.ts == 10109 {
				t.Fatalf("first consumer got the encoder's IDR: % x", tag.data[:5])
			}
		default:
			goto drained
		}
	}
drained:
	if requests, pts := fake.state(); requests != 1 || len(pts) != 1 || pts[0] != 10109 {
		t.Fatalf("encoder requests=%d pictures=%v, want 1 request and picture [10109]", requests, pts)
	}
}

// Android passthrough needs a fresh keyframe when a consumer arrives: the tap
// asks the session for one both when the subscriber connects during a live
// session and when the session goes live with a subscriber already waiting.
func TestLiveOutputAndroidRequestsKeyframe(t *testing.T) {
	live, _ := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	requested := make(chan struct{}, 4)
	live.requestKeyframe = func() { requested <- struct{}{} }

	cfg, err := record.ConfigFromSPSPPS([][]byte{fx.sps}, [][]byte{fx.pps})
	if err != nil {
		t.Fatalf("fixture config: %v", err)
	}
	live.SetSource(recordSourceAndroid, false, true)
	sub, _ := live.addSub()
	select {
	case <-requested:
	case <-time.After(time.Second):
		t.Fatal("connecting to an Android stream did not request a keyframe")
	}
	live.WriteVideo(fx.aus[0], true)
	expectMetadata(t, takeLiveTag(t, sub), true, true)
	expectVideoConfig(t, takeLiveTag(t, sub), cfg.AvcC)
	key := takeLiveTag(t, sub)
	expectVideoTag(t, key, 0, true)
	expectVideoSample(t, key, fx.aus[0])
	// The keyframe answered the request; inside the burst the tap asks for the
	// next one at once, so a consumer that probed the stream with this
	// keyframe and discarded it (OBS with network buffering 0) starts on the
	// next keyframe.
	select {
	case <-requested:
	case <-time.After(time.Second):
		t.Fatal("the first keyframe did not trigger a follow-up request inside the burst")
	}
	live.removeSub(sub)
	live.SourceEnded(recordSourceAndroid)
	select {
	case <-requested:
		t.Fatal("unexpected keyframe request after the session ended")
	default:
	}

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

	// An AirPlay source never asks the Android session for a keyframe.
	live.SetSource(recordSourceAirPlay, false, true)
	ap, _ := live.addSub()
	live.SetSource(recordSourceAirPlay, false, true)
	select {
	case <-requested:
		t.Fatal("an AirPlay source requested an Android keyframe")
	default:
	}
	live.removeSub(ap)
}

// A consumer that probed an Android passthrough stream with the first keyframe
// and discarded it (OBS with network buffering 0) needs the next keyframe
// after the probe. The phone only makes one every 10 s on its own, so the tap
// keeps asking for fresh keyframes: at once after each keyframe inside the
// burst (the first liveKeyframeBurstFrames pictures the consumer received),
// paced apart while the window is open, and nothing after it.
func TestLiveOutputAndroidBurstRequestsKeyframes(t *testing.T) {
	live, clock := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	reqs := make(chan struct{}, 128)
	live.requestKeyframe = func() { reqs <- struct{}{} }
	expectReq := func(what string) {
		t.Helper()
		select {
		case <-reqs:
		case <-time.After(time.Second):
			t.Fatalf("no keyframe request: %s", what)
		}
	}
	expectNoReq := func(what string) {
		t.Helper()
		select {
		case <-reqs:
			t.Fatalf("unexpected keyframe request: %s", what)
		case <-time.After(25 * time.Millisecond):
		}
	}
	at := func(ms int) {
		t.Helper()
		now := int(clock.now().Sub(live.base).Milliseconds())
		clock.advance(time.Duration(ms-now) * time.Millisecond)
	}

	live.SetSource(recordSourceAndroid, false, true)
	sub, _ := live.addSub()
	expectReq("a consumer connecting to an Android stream")
	live.WriteVideo(fx.aus[0], true) // keyframe at 0 ms answers it (picture 1)
	expectReq("the first keyframe inside the burst asks for the next at once")
	clock.advance(16 * time.Millisecond)
	live.WriteVideo(fx.aus[1], true) // picture 2: P frame while the request is pending
	expectNoReq("a pending request is not doubled")

	// The phone answers each request with a keyframe; inside the burst (the
	// first 48 pictures, at 16 ms each here) the next request goes out as soon
	// as the answer arrives.
	for frame := 3; frame <= liveKeyframeBurstFrames-1; frame++ {
		at(16 * (frame - 1))
		live.WriteVideo(fx.aus[0], true)
		expectReq("burst keyframe asks for the next at once")
	}
	// Picture 48 is the last burst keyframe: the burst is over (48 pictures,
	// more than 500 ms), so the next request waits for the pacing gap.
	at(16 * (liveKeyframeBurstFrames - 1))
	live.WriteVideo(fx.aus[0], true)
	expectNoReq("the burst is over; the window is paced")
	at(800)
	live.WriteVideo(fx.aus[1], true)
	expectNoReq("less than the pacing gap since the last request")
	at(1050) // 314 ms after the 736 ms request
	live.WriteVideo(fx.aus[0], true)
	expectReq("the window asks again after the pacing gap")
	at(1100)
	live.WriteVideo(fx.aus[1], true)
	expectNoReq("a pending window request is not doubled")
	at(1500)
	live.WriteVideo(fx.aus[1], true)
	expectNoReq("still pending inside the window")
	// 2000 ms: the 2000 ms window from the first keyframe is closed.
	at(2000)
	live.WriteVideo(fx.aus[0], true)
	expectNoReq("the window closed; the phone's own keyframe schedule applies")

	// A consumer waiting for its first keyframe asks at once; a request that
	// produces no keyframe is retried after the timeout.
	late, _ := live.addSub()
	expectReq("a waiting consumer")
	at(2500)
	live.WriteVideo(fx.aus[1], true)
	expectNoReq("the request is still considered pending")
	at(3500) // 1500 ms after the request
	live.WriteVideo(fx.aus[1], true)
	expectReq("a request without a keyframe is retried after the timeout")
	live.WriteVideo(fx.aus[0], true) // starts the late consumer; its burst begins
	expectReq("the late consumer's first keyframe starts its own burst")
	live.removeSub(late)
	live.removeSub(sub)
	live.SourceEnded(recordSourceAndroid)
	expectNoReq("after the session ended")
}

// An audio-only AirPlay session streams AAC without any video tags and starts
// subscribers on the first audio frame.
func TestLiveOutputAudioOnlyStream(t *testing.T) {
	live, clock := newTestLiveOutput(t)
	live.SetSource(recordSourceAirPlay, true, true)
	sub, _ := live.addSub()
	pcm := make([]int16, 4800*2) // 100 ms at t=0
	live.WriteAudio(pcm, 48000, 2)
	live.waitAudio()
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
	live.waitAudio()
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
	live.SetSource(recordSourceAndroid, false, true)
	sub, _ := live.addSub()
	live.WriteVideo(fx.aus[0], true)
	takeLiveTag(t, sub) // metadata
	takeLiveTag(t, sub) // config
	takeLiveTag(t, sub) // keyframe
	live.WriteAudio(make([]int16, 2048*2), 48000, 2)
	live.waitAudio()
	takeLiveTag(t, sub) // audio config
	takeLiveTag(t, sub) // audio frame 0
	takeLiveTag(t, sub) // audio frame 1

	clock.advance(time.Second)
	live.ResetStream()
	live.WriteVideo(fx.aus[1], true) // P frame of the old stream: dropped
	expectNoLiveTag(t, sub)
	cfg, err := record.ConfigFromSPSPPS([][]byte{fx.sps}, [][]byte{fx.pps})
	if err != nil {
		t.Fatalf("fixture config: %v", err)
	}
	live.WriteVideo(fx.aus[0], true) // new stream keyframe
	expectMetadata(t, takeLiveTag(t, sub), true, true)
	expectVideoConfig(t, takeLiveTag(t, sub), cfg.AvcC)
	resetKey := takeLiveTag(t, sub)
	expectVideoTag(t, resetKey, 1000, true)
	expectVideoSample(t, resetKey, fx.aus[0])

	clock.advance(20 * time.Millisecond)
	live.WriteAudio(make([]int16, 2048*2), 48000, 2)
	live.waitAudio()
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
		clock.advance(16 * time.Millisecond)
		live.WritePicture(testSystemFrame(decode.PixelNV12, width, height, 0)) // starts the encoder open
		live.waitEncoder()
		for i := 1; i < 30; i++ {
			clock.advance(16 * time.Millisecond)
			live.WritePicture(testSystemFrame(decode.PixelNV12, width, height, i*7))
			live.waitEncoder() // the encoder worker runs asynchronously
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
	firstKeyTS := key.ts

	// Source access units are never passed through while the tap encodes:
	// only the encoder's packets reach the subscribers.
	live.WriteVideo(fx.aus[0], true)
	expectNoLiveTag(t, sub)

	// Audio is encoded on the same wall clock while the tap encodes.
	clock.advance(100 * time.Millisecond)
	live.WriteAudio(make([]int16, 4800*2), 48000, 2)
	live.waitAudio()
	audioCfg := takeLiveTag(t, sub)
	if audioCfg.typ != 8 || audioCfg.data[0] != 0xAF || audioCfg.data[1] != 0x00 || !bytes.Equal(audioCfg.data[2:], newFakeLiveAAC().asc) {
		t.Fatalf("encode-mode audio sequence header = % x", audioCfg.data)
	}
	var prevAudioTS uint32
	audioFrames := 0
	for len(sub.ch) > 0 {
		tag := decodeLiveTag(t, <-sub.ch)
		if tag.typ != 8 || tag.data[1] != 0x01 {
			t.Fatalf("unexpected tag in encode-mode audio drain: type %d data % x", tag.typ, tag.data[:2])
		}
		if audioFrames > 0 && tag.ts <= prevAudioTS {
			t.Fatalf("encode-mode audio timestamps went backwards: %d after %d", tag.ts, prevAudioTS)
		}
		prevAudioTS = tag.ts
		audioFrames++
	}
	if audioFrames == 0 {
		t.Fatal("encode-mode stream produced no audio frames")
	}

	// Rotate the picture: the encoder reopens with a new sequence header and
	// keyframe whose timestamps keep moving forward.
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
			if tag.ts < firstKeyTS {
				t.Fatalf("keyframe after the size change has ts %d, before the first keyframe's %d", tag.ts, firstKeyTS)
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
	// The encoder stays open (warm) for a grace period so a consumer that
	// reconnects does not wait for the half-second open again; it is released
	// once the grace has passed.
	if live.enc == nil || !live.warm {
		t.Fatal("encoder was not kept warm after the last subscriber left")
	}
	clock.advance(liveWarmGrace + time.Second)
	live.WriteVideo(fx.aus[1], true)
	if live.enc != nil || live.encode || !live.base.IsZero() {
		t.Fatalf("warm encoder was not released after the grace period: enc=%v encode=%v base=%v", live.enc != nil, live.encode, live.base)
	}
}

// A source frame that reaches no consumer because every consumer of an
// AirPlay tap receives the re-encoded stream must not move the audio timeline:
// the audio track follows the encoder's picture timestamps, and a source frame
// that was skipped must not emit audio tags on its own.
func TestLiveOutputPassthroughFrameSkippedWhileEncodingDoesNotTickAudio(t *testing.T) {
	live, clock, _ := newTestLiveOutputWithFakeEncoder(t)
	fx := loadRecordFixture(t)
	live.SetSource(recordSourceAirPlay, false, true)
	live.WriteVideo(fx.aus[1], true) // past the opening keyframe
	sub, _ := live.addSub()
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0)) // opens the encoder
	live.waitEncoder()
	clock.advance(29 * time.Millisecond)
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 7))
	live.waitEncoder()
	expectMetadata(t, takeLiveTag(t, sub), true, true)
	if cfgTag := takeLiveTag(t, sub); cfgTag.typ != 9 || cfgTag.data[1] != 0 {
		t.Fatalf("first encoder tag is not an AVC sequence header: % x", cfgTag.data[:5])
	}
	expectVideoTag(t, takeVideoTag(t, sub), 29, true)

	// A source frame well past the keyframe: the subscriber is on the
	// re-encoded stream, so it receives neither the frame nor an audio tick.
	clock.advance(50 * time.Millisecond)
	live.WriteVideo(fx.aus[0], true)
	expectNoLiveTag(t, sub)
}

// A consumer that stops reading is dropped at the queue boundary, exactly
// when one more tag than liveSubscriberBuffer is queued; a second consumer
// that keeps reading is unaffected and the tap stays active for it.
func TestLiveOutputDropsSlowConsumer(t *testing.T) {
	live, _ := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	live.SetSource(recordSourceAndroid, false, true)
	slow, _ := live.addSub()
	live.WriteVideo(fx.aus[0], true) // metadata + config + keyframe = 3 tags for slow
	fast, _ := live.addSub()
	drainFast := func() int {
		n := 0
		for {
			select {
			case _, ok := <-fast.ch:
				if !ok {
					t.Fatalf("fast consumer was dropped after %d tags", n)
				}
				n++
			default:
				return n
			}
		}
	}
	live.WriteVideo(fx.aus[0], true) // starts fast: metadata + config + keyframe
	if n := drainFast(); n != 3 {
		t.Fatalf("fast consumer got %d opening tags, want 3", n)
	}
	if queued := len(slow.ch); queued != 4 {
		t.Fatalf("slow consumer queued %d tags, want 4", queued)
	}
	// Fill the slow queue to exactly liveSubscriberBuffer tags.
	for i := 0; i < liveSubscriberBuffer-4; i++ {
		live.WriteVideo(fx.aus[1], true)
		if n := drainFast(); n != 1 {
			t.Fatalf("fast consumer got %d tags for one picture, want 1", n)
		}
	}
	if len(slow.ch) != liveSubscriberBuffer {
		t.Fatalf("slow queue = %d, want the %d-tag buffer", len(slow.ch), liveSubscriberBuffer)
	}
	if live.Clients() != 2 {
		t.Fatalf("a consumer at the buffer boundary was dropped: %d clients", live.Clients())
	}
	// One more tag overflows the queue: only the slow consumer goes.
	live.WriteVideo(fx.aus[1], true)
	if live.Clients() != 1 {
		t.Fatalf("slow consumer was not dropped at the boundary: %d clients", live.Clients())
	}
	if n := drainFast(); n != 1 {
		t.Fatalf("fast consumer got %d tags after the slow one was dropped, want 1", n)
	}
	if live.base.IsZero() || live.encode {
		t.Fatalf("tap stopped with a consumer still connected: base=%v encode=%v", live.base, live.encode)
	}
	// The dropped consumer's queue drains to a closed channel.
	for range slow.ch {
	}
	if _, ok := <-slow.ch; ok {
		t.Fatal("dropped consumer's channel was not closed")
	}
	// The tap ends once the surviving consumer leaves.
	live.removeSub(fast)
	live.mu.Lock()
	defer live.mu.Unlock()
	if !live.base.IsZero() || live.encode || live.aac != nil {
		t.Fatalf("tap state survived the last subscriber: base=%v encode=%v aac=%v", live.base, live.encode, live.aac)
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
	// A page on another site must not be able to embed the stream.
	crossSite := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:47821/live.flv", nil)
	crossSite.Host = "127.0.0.1:47821"
	crossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	rec = httptest.NewRecorder()
	srv.Config.Handler.ServeHTTP(rec, crossSite)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site fetch status = %d, want 403", rec.Code)
	}
	badOrigin := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:47821/live.flv", nil)
	badOrigin.Host = "127.0.0.1:47821"
	badOrigin.Header.Set("Origin", "http://evil.example")
	rec = httptest.NewRecorder()
	srv.Config.Handler.ServeHTTP(rec, badOrigin)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("foreign Origin status = %d, want 403", rec.Code)
	}
	if live.Clients() != 0 {
		t.Fatalf("a rejected request started the tap: %d clients", live.Clients())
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
	if live.Clients() != 1 {
		t.Fatalf("Clients while streaming = %d, want 1", live.Clients())
	}

	// Closing the connection unregisters the consumer and releases the tap
	// and its encoders.
	resp.Body.Close()
	deadline := time.Now().Add(3 * time.Second)
	for live.Clients() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if live.Clients() != 0 {
		t.Fatalf("Clients after the response closed = %d, want 0", live.Clients())
	}
	live.mu.Lock()
	base, aac := live.base, live.aac
	live.mu.Unlock()
	if !base.IsZero() || aac != nil {
		t.Fatalf("tap survived the HTTP disconnect: base=%v aac=%v", base, aac)
	}
}

// The control state reports the live stream's URL and consumer count for the
// UI.
func TestLiveOutputReportedInAPIState(t *testing.T) {
	live, _ := newTestLiveOutput(t)
	live.SetURL("http://127.0.0.1:47821/live.flv")
	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60}
	query := func(api *controlAPI) apiState {
		t.Helper()
		raw := mustControl(t, api, "state", nil)
		var body apiState
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("decode state: %v", err)
		}
		return body
	}
	api := newControlAPI(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, live, nil, nil)
	if body := query(api); body.ObsURL != "http://127.0.0.1:47821/live.flv" || body.ObsClients != 0 {
		t.Fatalf("live fields with no consumer = url %q clients %d, want the URL and 0", body.ObsURL, body.ObsClients)
	}
	live.SetSource(recordSourceAndroid, false, true)
	sub, _ := live.addSub()
	defer live.removeSub(sub)
	if body := query(api); body.ObsURL != "http://127.0.0.1:47821/live.flv" || body.ObsClients != 1 {
		t.Fatalf("live fields with one consumer = url %q clients %d", body.ObsURL, body.ObsClients)
	}
	// Without a live output the fields are omitted.
	noLive := newControlAPI(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, nil, nil, nil)
	if body := query(noLive); body.ObsURL != "" || body.ObsClients != 0 {
		t.Fatalf("live fields without a live output = url %q clients %d", body.ObsURL, body.ObsClients)
	}
}

// The SRT relay opens the live stream with ?consumer=srt: it holds the tap
// and the encoders like any other subscriber, but it is reported as an SRT
// caller (srtClients), not as an OBS client (obsClients).
func TestLiveOutputSRTSubscriberNotCountedAsOBSClient(t *testing.T) {
	live, _ := newTestLiveOutput(t)
	live.SetURL("http://127.0.0.1:47821/live.flv")
	srv := httptest.NewServer(liveLoopbackOnly(live))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/live.flv?consumer=srt")
	if err != nil {
		t.Fatalf("GET live.flv?consumer=srt: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SRT-tagged request = %d, want 200", resp.StatusCode)
	}
	subs := func() (total int, baseZero bool) {
		live.mu.Lock()
		defer live.mu.Unlock()
		return len(live.subs), live.base.IsZero()
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		total, baseZero := subs()
		if total == 1 {
			if baseZero {
				t.Fatal("the SRT-tagged subscriber did not start the tap")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the SRT-tagged subscriber never registered")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if live.Clients() != 0 {
		t.Fatalf("Clients with only the SRT relay connected = %d, want 0", live.Clients())
	}

	obs, ok := live.addSub()
	if !ok {
		t.Fatal("addSub refused")
	}
	if live.Clients() != 1 {
		t.Fatalf("Clients with the SRT relay and one OBS consumer = %d, want 1", live.Clients())
	}
	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60}
	api := newControlAPI(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, nil, live, nil, nil)
	var body apiState
	if err := json.Unmarshal(mustControl(t, api, "state", nil), &body); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if body.ObsClients != 1 {
		t.Fatalf("ObsClients = %d, want 1 (the SRT relay is not an OBS client)", body.ObsClients)
	}
	live.removeSub(obs)
	if live.Clients() != 0 {
		t.Fatalf("Clients after the OBS consumer left = %d, want 0", live.Clients())
	}

	// Closing the SRT relay's connection releases the tap as well.
	resp.Body.Close()
	deadline = time.Now().Add(3 * time.Second)
	for {
		if total, _ := subs(); total == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the SRT-tagged subscriber was not released after its response closed")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// On a host where the hardware encoder already fell back to the software one,
// the live output does not pre-open an encoder for a stream nobody is
// watching (the software fallback holds hundreds of megabytes); a consumer
// that needs the re-encoded stream still opens it.
func TestLiveOutputSkipsWarmSoftwareEncoder(t *testing.T) {
	live, clock := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	cfg, err := record.ConfigFromSPSPPS([][]byte{fx.sps}, [][]byte{fx.pps})
	if err != nil {
		t.Fatalf("fixture config: %v", err)
	}
	opens := 0
	live.openEncoder = func(width, height int, format int32, quality, gop int) (liveVideoEncoder, *record.VideoConfig, error) {
		opens++
		f := newFakeLiveVideo(fx.aus[0], fx.aus[1])
		f.software = true
		return f, cfg, nil
	}
	live.encoderAvailable = func() bool { return true }
	live.hardwareUnavailable = func(int32) bool { return true }
	live.SetSource(recordSourceAirPlay, false, true)
	live.WriteVideo(fx.aus[0], true) // opening keyframe
	clock.advance(33 * time.Millisecond)
	live.WriteVideo(fx.aus[1], true) // past it: the warm pre-open is requested
	if !live.warm || !live.WantsPictures() {
		t.Fatalf("mid-stream AirPlay stream did not request the warm encoder: warm=%v wants=%v", live.warm, live.WantsPictures())
	}
	clock.advance(16 * time.Millisecond)
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0))
	live.waitEncoder()
	if opens != 0 || live.enc != nil || live.warm || live.WantsPictures() {
		t.Fatalf("software warm pre-open: opens=%d enc=%v warm=%v wants=%v, want it skipped", opens, live.enc != nil, live.warm, live.WantsPictures())
	}
	// Further pictures do not retry the skipped pre-open.
	clock.advance(16 * time.Millisecond)
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 1))
	if opens != 0 {
		t.Fatalf("skipped warm pre-open was retried: opens=%d", opens)
	}

	// A consumer that needs the re-encoded stream still gets the software
	// encoder.
	sub, _ := live.addSub()
	if !live.encode || !sub.encoded {
		t.Fatalf("late consumer did not switch to the encoder: encode=%v encoded=%v", live.encode, sub.encoded)
	}
	clock.advance(16 * time.Millisecond)
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 2))
	live.waitEncoder()
	if opens != 1 || live.enc == nil {
		t.Fatalf("consumer-driven open: opens=%d enc=%v, want one software open", opens, live.enc != nil)
	}
	clock.advance(16 * time.Millisecond)
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 3))
	live.waitEncoder()
	expectMetadata(t, takeLiveTag(t, sub), true, true)
	takeLiveTag(t, sub) // AVC sequence header
	key := takeLiveTag(t, sub)
	expectVideoTag(t, key, 32, true)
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
	live.SetSource(recordSourceAndroid, false, true)
	sub, ok := live.addSub()
	if !ok {
		t.Fatal("addSub refused")
	}
	var buf bytes.Buffer
	buf.Write(record.FLVFileHeader(true, true))
	drain := func() {
		live.waitAudio()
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

// SourceEnded only ends the source it names: an AirPlay idle event while
// Android mirrors leaves the live stream alone, and the owning source's end
// drops the per-stream configuration while connected subscribers stay.
func TestLiveOutputSourceEndedOwnership(t *testing.T) {
	live, _ := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	live.SetSource(recordSourceAndroid, false, true)
	sub, _ := live.addSub()
	live.WriteVideo(fx.aus[0], true)
	takeLiveTag(t, sub) // metadata
	takeLiveTag(t, sub) // config
	takeLiveTag(t, sub) // keyframe

	live.SourceEnded(recordSourceAirPlay) // another source's event: ignored
	if live.source != recordSourceAndroid || live.streamCfg == nil || live.streamPictures == 0 {
		t.Fatalf("foreign SourceEnded reset the Android tap: source=%q cfg=%v pictures=%d", live.source, live.streamCfg != nil, live.streamPictures)
	}
	live.WriteVideo(fx.aus[1], true) // the stream keeps flowing
	expectVideoTag(t, takeLiveTag(t, sub), 0, false)

	live.SourceEnded(recordSourceAndroid)
	if live.source != "" || live.streamCfg != nil || live.streamPictures != 0 {
		t.Fatalf("SourceEnded left stream state: source=%q cfg=%v pictures=%d", live.source, live.streamCfg != nil, live.streamPictures)
	}
	if live.Clients() != 1 || sub.started {
		t.Fatalf("subscriber after SourceEnded: clients=%d started=%v, want connected and waiting for the new stream", live.Clients(), sub.started)
	}
	live.WriteVideo(fx.aus[0], true) // no source owns the display
	expectNoLiveTag(t, sub)
}

// With no consumer connected nothing is encoded, but the stream configuration
// is still remembered so a passthrough fallback (no H.264 encoder available)
// can start a subscriber that connects after the stream's first picture. An
// AirPlay stream past its opening keyframe pre-opens the encoder in the
// background (one picture is requested from the sink to learn the picture
// layout) so a consumer connecting later skips the half-second open.
func TestLiveOutputIdleWithoutConsumers(t *testing.T) {
	live, clock := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	cfg, err := record.ConfigFromSPSPPS([][]byte{fx.sps}, [][]byte{fx.pps})
	if err != nil {
		t.Fatalf("fixture config: %v", err)
	}
	live.SetSource(recordSourceAirPlay, false, true)
	live.WriteVideo(fx.aus[0], true) // opening keyframe: passthrough-able
	if live.encode || live.WantsPictures() || live.enc != nil {
		t.Fatalf("work happened before the stream was past its opening keyframe: encode=%v wants=%v enc=%v", live.encode, live.WantsPictures(), live.enc != nil)
	}
	clock.advance(33 * time.Millisecond)
	live.WriteVideo(fx.aus[1], true) // past the opening keyframe: warm up
	live.WriteAudio(make([]int16, 4800*2), 48000, 2)
	if live.aac != nil || live.enc != nil || !live.base.IsZero() {
		t.Fatalf("work happened with no consumer: aac=%v enc=%v base=%v", live.aac != nil, live.enc != nil, live.base)
	}
	if live.encode || !live.warm || !live.WantsPictures() {
		t.Fatalf("mid-stream AirPlay tap did not request a picture to pre-open the encoder: encode=%v warm=%v wants=%v", live.encode, live.warm, live.WantsPictures())
	}
	if live.streamCfg == nil || live.streamPictures != 2 {
		t.Fatalf("idle tap did not track the stream: cfg=%v pictures=%d", live.streamCfg != nil, live.streamPictures)
	}

	live.encoderAvailable = func() bool { return false } // no h264_mf: passthrough fallback
	sub, _ := live.addSub()
	if live.encode {
		t.Fatal("encode mode without an available encoder")
	}
	live.WriteVideo(fx.aus[0], true)
	expectMetadata(t, takeLiveTag(t, sub), true, true)
	expectVideoConfig(t, takeLiveTag(t, sub), cfg.AvcC)
	key := takeLiveTag(t, sub)
	expectVideoTag(t, key, 0, true) // the tap's clock starts when the consumer connects
	expectVideoSample(t, key, fx.aus[0])
}

// When the AAC encoder cannot be opened the audio track is dropped (once)
// instead of failing the tap or retrying on every block.
func TestLiveOutputAACOpenFailure(t *testing.T) {
	live, _ := newTestLiveOutput(t)
	opens := 0
	live.newAAC = func() (liveAACEncoder, error) {
		opens++
		return nil, errors.New("no aac encoder")
	}
	live.SetSource(recordSourceAirPlay, true, true)
	sub, _ := live.addSub()
	live.WriteAudio(make([]int16, 4800*2), 48000, 2)
	if live.withAudio || live.aac != nil {
		t.Fatalf("failed AAC open left audio state: withAudio=%v aac=%v", live.withAudio, live.aac != nil)
	}
	live.WriteAudio(make([]int16, 4800*2), 48000, 2)
	if opens != 1 {
		t.Fatalf("AAC encoder opened %d times after a failure, want 1", opens)
	}
	expectNoLiveTag(t, sub)
}

// Resetting the stream while the tap encodes releases the encoder and returns
// the new stream to passthrough.
func TestLiveOutputResetWhileEncoding(t *testing.T) {
	if !decode.H264EncoderAvailable() {
		t.Skip("FFmpeg runtime has no h264_mf encoder")
	}
	live, clock := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	cfg, err := record.ConfigFromSPSPPS([][]byte{fx.sps}, [][]byte{fx.pps})
	if err != nil {
		t.Fatalf("fixture config: %v", err)
	}
	live.SetSource(recordSourceAirPlay, false, true)
	live.WriteVideo(fx.aus[1], true) // past the first picture
	sub, _ := live.addSub()
	if !live.encode {
		t.Fatal("mid-stream AirPlay tap did not start encoding")
	}
	for i := 0; i < 30 && len(sub.ch) == 0; i++ {
		clock.advance(16 * time.Millisecond)
		live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, i*3))
		live.waitEncoder() // the encoder worker runs asynchronously
	}
	for len(sub.ch) > 0 {
		<-sub.ch
	}
	if live.enc == nil {
		t.Fatal("encoder was not opened")
	}
	live.ResetStream()
	if live.enc != nil || live.encode || live.streamPictures != 0 || live.streamCfg != nil {
		t.Fatalf("reset in encode mode left state: enc=%v encode=%v pictures=%d cfg=%v", live.enc != nil, live.encode, live.streamPictures, live.streamCfg != nil)
	}
	wantTS := uint32(clock.now().Sub(live.base).Milliseconds())
	live.WriteVideo(fx.aus[0], true)
	live.waitAudio() // the opening burst is queued by the audio worker
	expectMetadata(t, takeLiveTag(t, sub), true, true)
	expectVideoConfig(t, takeLiveTag(t, sub), cfg.AvcC)
	expectVideoTag(t, takeLiveTag(t, sub), wantTS, true)
}

// A new SPS/PPS mid-stream is withheld from subscribers until the keyframe
// that opens the new configuration; the keyframe is preceded by the new
// sequence header.
func TestLiveOutputMidStreamConfigChange(t *testing.T) {
	live, clock := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	newSPS := mustHexBytes(t, "67640032acd94044012de5f0110000030001000003003c0f183196")
	newPPS := mustHexBytes(t, "68ebe3cb22c0")
	newCfg, err := record.ConfigFromSPSPPS([][]byte{newSPS}, [][]byte{newPPS})
	if err != nil {
		t.Fatalf("new config: %v", err)
	}
	live.SetSource(recordSourceAndroid, false, true)
	sub, _ := live.addSub()
	live.WriteVideo(fx.aus[0], true)
	takeLiveTag(t, sub) // metadata
	takeLiveTag(t, sub) // config
	takeLiveTag(t, sub) // keyframe

	// The parameter sets arrive without a picture: the configuration is
	// updated but nothing is sent yet.
	live.WriteVideo(packAnnexB(newSPS, newPPS), true)
	expectNoLiveTag(t, sub)
	// A picture of the old configuration is withheld until a keyframe with the
	// new one arrives (the audio track may tick in the meantime).
	clock.advance(16 * time.Millisecond)
	live.WriteVideo(fx.aus[1], true)
	expectNoVideoTag(t, sub)

	nals := record.SplitAnnexB(fx.aus[0])
	keyWithNewConfig := packAnnexB(newSPS, newPPS, nals[len(nals)-1])
	clock.advance(16 * time.Millisecond)
	live.WriteVideo(keyWithNewConfig, true)
	live.waitAudio() // let the audio worker emit the silence fill from the keyframe tick
	cfgTag := takeLiveTag(t, sub)
	if cfgTag.typ != 9 || cfgTag.data[1] != 0 {
		t.Fatalf("expected the new sequence header, got % x", cfgTag.data[:5])
	}
	expectVideoConfig(t, cfgTag, newCfg.AvcC)
	expectVideoTag(t, takeLiveTag(t, sub), 32, true)
	// The audio track started with the first picture and keeps running.
	expectAudioConfig(t, takeLiveTag(t, sub), newFakeLiveAAC().asc, 0)
	expectAudioTag(t, takeLiveTag(t, sub), 0, 0)
	expectNoLiveTag(t, sub)

	// Pictures after the new keyframe use the new configuration and flow again.
	clock.advance(16 * time.Millisecond)
	live.WriteVideo(fx.aus[1], true)
	live.waitAudio()
	expectVideoTag(t, takeLiveTag(t, sub), 48, false)
	expectAudioTag(t, takeLiveTag(t, sub), 21, 1)
	expectNoLiveTag(t, sub)
}

// A pause longer than liveAudioMaxGapSamples restarts the audio timeline at
// the current wall clock instead of encoding the whole gap as silence, and
// the timestamps keep moving forward.
func TestLiveOutputLongAudioGapRestartsTimeline(t *testing.T) {
	live, clock := newTestLiveOutput(t)
	live.SetSource(recordSourceAirPlay, true, true)
	sub, _ := live.addSub()
	pcm := make([]int16, 4800*2)
	clock.advance(100 * time.Millisecond)
	live.WriteAudio(pcm, 48000, 2)
	live.waitAudio()
	drain := func() []liveTag {
		var tags []liveTag
		for len(sub.ch) > 0 {
			tags = append(tags, decodeLiveTag(t, <-sub.ch))
		}
		return tags
	}
	if tags := drain(); len(tags) < 5 {
		t.Fatalf("first audio block produced %d tags, want metadata, config and frames", len(tags))
	}

	clock.advance(5 * time.Second)
	live.WriteAudio(pcm, 48000, 2)
	live.waitAudio()
	tags := drain()
	if len(tags) != 4 {
		t.Fatalf("5 s gap produced %d tags, want 4 audio frames (timeline restarted, no silence burst)", len(tags))
	}
	wantTS := []uint32{5100, 5121, 5142, 5164}
	for i, tag := range tags {
		expectAudioTag(t, tag, wantTS[i], i)
	}
}

// A slow consumer dropped while the tap fills an audio gap with silence must
// not leave WriteAudio encoding on a released AAC encoder (which panicked).
func TestLiveOutputDropDuringSilenceDoesNotPanic(t *testing.T) {
	live, clock := newTestLiveOutput(t)
	live.SetSource(recordSourceAirPlay, true, true)
	sub, _ := live.addSub()
	pcm := make([]int16, 4800*2)
	for i := 0; i < 400 && live.Clients() > 0 && len(sub.ch) < liveSubscriberBuffer-6; i++ {
		clock.advance(100 * time.Millisecond)
		live.WriteAudio(pcm, 48000, 2)
		live.waitAudio()
	}
	if live.Clients() != 1 {
		t.Fatalf("consumer dropped while filling the queue: %d clients", live.Clients())
	}
	// A 500 ms gap fills 24 silent frames; the queue overflows inside the
	// silence backfill and the last subscriber is dropped there.
	clock.advance(500 * time.Millisecond)
	live.WriteAudio(pcm, 48000, 2)
	live.waitAudio()
	if live.Clients() != 0 {
		t.Fatalf("slow consumer survived the overflow: %d clients", live.Clients())
	}
	if live.aac != nil || !live.base.IsZero() {
		t.Fatalf("tap state survived the drop: aac=%v base=%v", live.aac != nil, live.base.IsZero())
	}
	// A later block is ignored cleanly.
	live.WriteAudio(pcm, 48000, 2)
}

// avccSampleToAnnexB converts a length-prefixed AVC sample back into Annex-B
// NAL units for the in-process decoder.
func avccSampleToAnnexB(sample []byte) []byte {
	var out []byte
	for len(sample) >= 4 {
		n := int(binary.BigEndian.Uint32(sample[:4]))
		if n <= 0 || 4+n > len(sample) {
			return out
		}
		out = append(out, 0, 0, 0, 1)
		out = append(out, sample[4:4+n]...)
		sample = sample[4+n:]
	}
	return out
}

// The live FLV stream decodes in-process with the pinned FFmpeg runtime (no
// external ffmpeg needed, so this runs in CI): the passthrough H.264 pictures
// decode through our video decoder and the real AAC encoder's frames decode
// through our AAC decoder with the expected AudioSpecificConfig.
func TestLiveOutputFLVDecodesInProcess(t *testing.T) {
	if !decode.AACEncoderAvailable() {
		t.Skip("FFmpeg runtime has no AAC encoder")
	}
	live := newLiveOutput(discardLogger())
	clock := &liveClock{t: time.Unix(1700000000, 0)}
	live.now = clock.now
	t.Cleanup(live.Close)
	fx := loadRecordFixture(t)
	live.SetSource(recordSourceAndroid, false, true)
	sub, ok := live.addSub()
	if !ok {
		t.Fatal("addSub refused")
	}
	var tags []liveTag
	collect := func() {
		live.waitAudio()
		for len(sub.ch) > 0 {
			tags = append(tags, decodeLiveTag(t, <-sub.ch))
		}
	}
	for _, au := range fx.aus {
		clock.advance(33 * time.Millisecond)
		live.WriteVideo(au, true)
		collect()
	}
	tone := testToneSamples(4800)
	for off := 0; off < 4800; off += 960 {
		clock.advance(20 * time.Millisecond)
		live.WriteAudio(tone[off*2:(off+960)*2], 48000, 2)
		collect()
	}
	live.Close()

	// Video: rebuild Annex-B from the avcC's parameter sets and each sample.
	var avcC []byte
	dec, err := decode.NewDecoder()
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	defer dec.Close()
	videoTags, pictures := 0, 0
	for _, tag := range tags {
		if tag.typ != 9 {
			continue
		}
		switch tag.data[1] {
		case 0: // sequence header
			avcC = tag.data[5:]
		case 1: // NALU
			if avcC == nil {
				t.Fatal("video sample before the AVC sequence header")
			}
			annexB := avccSampleToAnnexB(tag.data[5:])
			if videoTags == 0 {
				annexB = append(packAnnexB(fx.sps, fx.pps), annexB...)
			}
			img, err := dec.DecodeAccessUnit(annexB)
			if err != nil && !errors.Is(err, decode.ErrNoFrame) {
				t.Fatalf("decoding live FLV video tag %d: %v", videoTags, err)
			}
			if err == nil && img != nil && img.Width > 0 && img.Height > 0 {
				pictures++
			}
			videoTags++
		}
	}
	if videoTags != len(fx.aus) || pictures == 0 {
		t.Fatalf("decoded %d of %d live FLV pictures (tags %d)", pictures, len(fx.aus), videoTags)
	}

	// Audio: the sequence header must be AAC-LC 48 kHz stereo and every frame
	// must decode.
	var asc []byte
	audioDec, frames := (*decode.AudioDecoder)(nil), 0
	for _, tag := range tags {
		if tag.typ != 8 || len(tag.data) < 2 || tag.data[0] != 0xAF {
			continue
		}
		switch tag.data[1] {
		case 0: // sequence header
			asc = tag.data[2:]
			if len(asc) < 2 || asc[0] != 0x11 || asc[1] != 0x90 {
				t.Fatalf("live FLV AudioSpecificConfig = % x, want 11 90 (AAC-LC, 48 kHz, stereo)", asc)
			}
			audioDec, err = decode.NewAudioDecoder(asc)
			if err != nil {
				t.Fatalf("NewAudioDecoder: %v", err)
			}
			defer audioDec.Close()
		case 1: // raw AAC frame
			if audioDec == nil {
				t.Fatal("audio frame before the AAC sequence header")
			}
			frame, err := audioDec.Decode(tag.data[2:])
			if errors.Is(err, decode.ErrNoFrame) {
				continue
			}
			if err != nil {
				t.Fatalf("decoding live FLV AAC frame %d: %v", frames, err)
			}
			if len(frame.Samples) == 0 {
				t.Fatalf("live FLV AAC frame %d decoded to no samples", frames)
			}
			frames++
		}
	}
	if frames == 0 {
		t.Fatal("live FLV stream carried no decodable AAC frames")
	}
}

// A video-only source (no real audio) still presents an AAC audio track: it
// is filled with silence on the picture clock from the first keyframe, so
// FFmpeg-based consumers see both streams and finish probing the FLV as soon
// as the video is known. Real audio, once it arrives, continues on the same
// timeline instead of being replaced by silence.
func TestLiveOutputSilenceAudioTrackWithoutSourceAudio(t *testing.T) {
	live, clock := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	cfg, err := record.ConfigFromSPSPPS([][]byte{fx.sps}, [][]byte{fx.pps})
	if err != nil {
		t.Fatalf("fixture config: %v", err)
	}
	live.SetSource(recordSourceAndroid, false, false) // video-only source
	if a, v := live.headerFlags(); !a || !v {
		t.Fatalf("headerFlags = audio %v video %v, want both for a video stream with an audio track", a, v)
	}
	sub, _ := live.addSub()
	live.WriteVideo(fx.aus[0], true) // keyframe at 0 ms
	expectMetadata(t, takeLiveTag(t, sub), true, true)
	expectVideoConfig(t, takeLiveTag(t, sub), cfg.AvcC)
	expectVideoTag(t, takeLiveTag(t, sub), 0, true)
	expectNoLiveTag(t, sub)

	// 50 ms later a P frame ticks the audio track: 2400 samples of silence
	// become two AAC frames.
	clock.advance(50 * time.Millisecond)
	live.WriteVideo(fx.aus[1], true)
	live.waitAudio()
	expectVideoTag(t, takeLiveTag(t, sub), 50, false)
	expectAudioConfig(t, takeLiveTag(t, sub), newFakeLiveAAC().asc, 0)
	expectAudioTag(t, takeLiveTag(t, sub), 0, 0)
	expectAudioTag(t, takeLiveTag(t, sub), 21, 1)
	expectNoLiveTag(t, sub)

	// Real audio is not expected from this source and is ignored.
	live.WriteAudio(make([]int16, 1024*2), 48000, 2)
	expectNoLiveTag(t, sub)
}

// When real audio arrives after the track has been filled with silence, it is
// appended on the same timeline; the picture clock stops injecting silence
// while real audio keeps arriving.
func TestLiveOutputAudioResumesAfterSilenceFill(t *testing.T) {
	live, clock := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	live.SetSource(recordSourceAndroid, false, true)
	sub, _ := live.addSub()
	live.WriteVideo(fx.aus[0], true) // keyframe at 0 ms, audio track starts
	takeLiveTag(t, sub)              // metadata
	takeLiveTag(t, sub)              // config
	takeLiveTag(t, sub)              // keyframe

	clock.advance(50 * time.Millisecond)
	live.WriteVideo(fx.aus[1], true)
	live.waitAudio()
	takeVideoTag(t, sub) // video tag at 50 ms
	expectAudioConfig(t, takeLiveTag(t, sub), newFakeLiveAAC().asc, 0)
	expectAudioTag(t, takeLiveTag(t, sub), 0, 0)
	expectAudioTag(t, takeLiveTag(t, sub), 21, 1)

	// Real audio at 70 ms: the 960-sample gap since the last silent frame is
	// below the gap threshold, so the samples follow the silence directly.
	clock.advance(20 * time.Millisecond)
	live.WriteAudio(make([]int16, 1024*2), 48000, 2)
	live.waitAudio()
	expectAudioTag(t, takeLiveTag(t, sub), 42, 2)

	// A picture 30 ms later does not inject silence: real audio owns the
	// timeline again.
	clock.advance(30 * time.Millisecond)
	live.WriteVideo(fx.aus[1], true)
	live.waitAudio()
	expectVideoTag(t, takeLiveTag(t, sub), 100, false)
	expectNoLiveTag(t, sub)
	live.WriteAudio(make([]int16, 1024*2), 48000, 2)
	live.waitAudio()
	expectAudioTag(t, takeLiveTag(t, sub), 64, 3)
	expectNoLiveTag(t, sub)
}

// fakeLiveVideo stands in for the Media Foundation encoder in the live-output
// tests. Like the hardware encoder it returns one packet per picture: an IDR
// when RequestKeyframe was called (or for the first picture) and a P frame
// otherwise. The software MF encoder, used where no hardware encoder exists,
// holds back 16 pictures before its first output; the timing tests drive this
// fake so keyframe decisions can be asserted exactly on any machine.
type fakeLiveVideo struct {
	mu       sync.Mutex
	idr, p   []byte
	force    bool
	requests int
	pts      []int64
	closed   bool
	// software makes Hardware report false, as the Media Foundation software
	// encoder does.
	software bool
	// err, when set, fails every Encode call, as a lost GPU device does.
	err error
	// gate, when set, makes the next Encode call signal entered and wait for
	// the channel to close before returning; tests use it to keep a picture
	// in flight while they submit another.
	gate    chan struct{}
	entered chan struct{}
}

func newFakeLiveVideo(idr, p []byte) *fakeLiveVideo {
	return &fakeLiveVideo{idr: idr, p: p}
}

func (f *fakeLiveVideo) RequestKeyframe() {
	f.mu.Lock()
	f.force = true
	f.requests++
	f.mu.Unlock()
}

func (f *fakeLiveVideo) Encode(frame decode.SystemFrame, ptsMs int64) ([]decode.EncodedPacket, error) {
	f.mu.Lock()
	gate, entered := f.gate, f.entered
	f.gate, f.entered = nil, nil
	f.mu.Unlock()
	if gate != nil {
		close(entered)
		<-gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, errors.New("fake encoder is closed")
	}
	if f.err != nil {
		return nil, f.err
	}
	key := f.force || len(f.pts) == 0
	f.force = false
	f.pts = append(f.pts, ptsMs)
	data := f.p
	if key {
		data = f.idr
	}
	return []decode.EncodedPacket{{Data: data, PTS: ptsMs, Keyframe: key}}, nil
}

func (f *fakeLiveVideo) Close() {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
}

func (f *fakeLiveVideo) Hardware() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.software
}

// state reports how many keyframes were requested and the timestamps of the
// pictures encoded so far.
func (f *fakeLiveVideo) state() (requests int, pts []int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests, append([]int64(nil), f.pts...)
}

// holdNext makes the next Encode call block until the returned release
// function is called; the returned entered channel closes when Encode starts.
func (f *fakeLiveVideo) holdNext() (entered <-chan struct{}, release func()) {
	gate := make(chan struct{})
	enteredCh := make(chan struct{})
	f.mu.Lock()
	f.gate, f.entered = gate, enteredCh
	f.mu.Unlock()
	return enteredCh, func() { close(gate) }
}

// newTestLiveOutputWithFakeEncoder is newTestLiveOutput with the H.264 encoder
// replaced by fakeLiveVideo, producing the fixture's IDR and P access units.
// The returned function reports the encoder opened most recently.
func newTestLiveOutputWithFakeEncoder(t *testing.T) (*liveOutput, *liveClock, func() *fakeLiveVideo) {
	t.Helper()
	live, clock := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	cfg, err := record.ConfigFromSPSPPS([][]byte{fx.sps}, [][]byte{fx.pps})
	if err != nil {
		t.Fatalf("fixture config: %v", err)
	}
	var mu sync.Mutex
	var opened []*fakeLiveVideo
	live.openEncoder = func(width, height int, format int32, quality, gop int) (liveVideoEncoder, *record.VideoConfig, error) {
		f := newFakeLiveVideo(fx.aus[0], fx.aus[1])
		mu.Lock()
		opened = append(opened, f)
		mu.Unlock()
		return f, cfg, nil
	}
	latest := func() *fakeLiveVideo {
		mu.Lock()
		defer mu.Unlock()
		if len(opened) == 0 {
			return nil
		}
		return opened[len(opened)-1]
	}
	return live, clock, latest
}

// drainKeyframes reads every queued tag of sub and returns the timestamps of
// the video keyframes (NALU tags, not sequence headers).
func drainKeyframes(t *testing.T, sub *liveSubscriber) []uint32 {
	t.Helper()
	var keys []uint32
	for {
		select {
		case b, ok := <-sub.ch:
			if !ok {
				t.Fatal("subscriber dropped")
			}
			tag := decodeLiveTag(t, b)
			if tag.typ == 9 && tag.data[0] == 0x17 && tag.data[1] == 1 {
				keys = append(keys, tag.ts)
			}
		default:
			return keys
		}
	}
}

// A consumer joining an encoding tap gets an IDR on the next encoded picture,
// the next liveKeyframeBurstFrames pictures after its first keyframe are all
// keyframes (so a player that probes the stream with FFmpeg's 40-frame FLV
// probe and then starts at the next keyframe starts within a frame of
// finishing its probe), and after the burst keyframes follow wall-clock time
// (0.25 s on the hardware encoder), not a frame count: at 34 fps a 30-frame GOP
// would last almost a second.
func TestLiveOutputEncoderKeyframesOnJoinAndWallClock(t *testing.T) {
	live, clock, fake := newTestLiveOutputWithFakeEncoder(t)
	fx := loadRecordFixture(t)
	live.SetSource(recordSourceAirPlay, false, true)
	live.WriteVideo(fx.aus[1], true) // past the opening keyframe
	first, _ := live.addSub()
	if !live.encode {
		t.Fatal("mid-stream AirPlay tap did not start encoding")
	}
	// Open the encoder.
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0))
	live.waitEncoder()
	if _, pts := fake().state(); len(pts) != 0 {
		t.Fatalf("the picture that opened the encoder was encoded: %v", pts)
	}

	// Feed pictures at 29 ms (34 fps). The burst runs from the first keyframe
	// (29 ms) and covers the first 48 pictures (29..1392 ms), so each is forced
	// as an IDR; after that the hardware encoder's 250 ms interval applies:
	// 1392+250 = 1642 ms is reached by picture 57 at 1653 ms, 1653+250 = 1903 ms
	// by picture 66 at 1914 ms, and 1914+250 = 2164 ms by picture 75 at
	// 2175 ms.
	for i := 1; i <= 75; i++ {
		clock.advance(29 * time.Millisecond)
		live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, i*7))
		live.waitEncoder()
	}
	keyTimes := drainKeyframes(t, first)
	var want []uint32
	for k := 1; k <= liveKeyframeBurstFrames; k++ {
		want = append(want, uint32(29*k))
	}
	want = append(want, 1653, 1914, 2175)
	if !slices.Equal(keyTimes, want) {
		t.Fatalf("keyframe timestamps = %v, want %v (burst, then 250 ms interval at 34 fps)", keyTimes, want)
	}
	if requests, _ := fake().state(); requests != len(want) {
		t.Fatalf("encoder keyframe requests = %d, want %d", requests, len(want))
	}

	// A late subscriber starts on the very next picture: its own burst forces
	// the IDR instead of waiting for the periodic keyframe.
	late, _ := live.addSub()
	clock.advance(29 * time.Millisecond) // 2204 ms, 29 ms after the last keyframe
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 99))
	live.waitEncoder()
	expectMetadata(t, takeLiveTag(t, late), true, true)
	if cfgTag := takeLiveTag(t, late); cfgTag.typ != 9 || cfgTag.data[1] != 0 {
		t.Fatalf("late subscriber did not get the AVC sequence header: % x", cfgTag.data[:5])
	}
	lateKey := takeVideoTag(t, late)
	expectVideoTag(t, lateKey, 2204, true)
	if keys := drainKeyframes(t, first); len(keys) != 1 || keys[0] != 2204 {
		t.Fatalf("first subscriber saw keyframes %v for the join, want the forced IDR at 2204", keys)
	}
	if requests, _ := fake().state(); requests != len(want)+1 {
		t.Fatalf("encoder keyframe requests = %d, want %d (burst, interval, late join)", requests, len(want)+1)
	}
}

// The software encoder holds back about 16 pictures, so the steady keyframe
// interval stays at 500 ms on it while the burst still forces every picture
// for its first liveKeyframeBurstFrames pictures.
func TestLiveOutputSoftwareEncoderKeyframeInterval(t *testing.T) {
	live, clock, fake := newTestLiveOutputWithFakeEncoder(t)
	fx := loadRecordFixture(t)
	live.SetSource(recordSourceAirPlay, false, true)
	live.WriteVideo(fx.aus[1], true) // past the opening keyframe
	sub, _ := live.addSub()
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0)) // opens the encoder
	live.waitEncoder()
	fake().software = true
	for i := 1; i <= 70; i++ {
		clock.advance(29 * time.Millisecond)
		live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, i*7))
		live.waitEncoder()
	}
	keyTimes := drainKeyframes(t, sub)
	var want []uint32
	for k := 1; k <= liveKeyframeBurstFrames; k++ {
		want = append(want, uint32(29*k))
	}
	// 1392+500 = 1892 ms is reached by picture 66 at 1914 ms.
	want = append(want, 1914)
	if !slices.Equal(keyTimes, want) {
		t.Fatalf("software encoder keyframe timestamps = %v, want %v", keyTimes, want)
	}
}

// An encoder that fails a picture (a lost GPU device) is replaced by a fresh
// one, and the consumer's stream continues from its opening IDR.
func TestLiveOutputReopensFailedEncoder(t *testing.T) {
	live, clock, fake := newTestLiveOutputWithFakeEncoder(t)
	fx := loadRecordFixture(t)
	live.SetSource(recordSourceAirPlay, false, true)
	live.WriteVideo(fx.aus[1], true) // past the opening keyframe
	sub, _ := live.addSub()
	write := func() {
		clock.advance(29 * time.Millisecond)
		live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0))
		live.waitEncoder()
	}
	write() // opens the encoder
	write()
	first := fake()
	first.mu.Lock()
	first.err = errors.New("device lost")
	first.mu.Unlock()
	drainKeyframes(t, sub)
	write() // fails
	write() // opens the replacement
	write()
	if fake() == first {
		t.Fatal("the failed encoder was kept")
	}
	if keys := drainKeyframes(t, sub); len(keys) == 0 {
		t.Fatal("the replacement encoder sent no keyframe")
	}
	if live.encErrors != 0 || live.encFailed {
		t.Fatalf("after recovery: errors=%d failed=%v, want cleared", live.encErrors, live.encFailed)
	}
}

// An encoder that fails again after every reopen is given up instead of being
// reopened (and logged) for every picture.
func TestLiveOutputGivesUpOnPersistentEncodeErrors(t *testing.T) {
	live, clock, _ := newTestLiveOutputWithFakeEncoder(t)
	fx := loadRecordFixture(t)
	opens := 0
	open := live.openEncoder
	live.openEncoder = func(width, height int, format int32, quality, gop int) (liveVideoEncoder, *record.VideoConfig, error) {
		opens++
		enc, cfg, err := open(width, height, format, quality, gop)
		enc.(*fakeLiveVideo).err = errors.New("device lost")
		return enc, cfg, err
	}
	live.SetSource(recordSourceAirPlay, false, true)
	live.WriteVideo(fx.aus[1], true) // past the opening keyframe
	sub, _ := live.addSub()
	for range 20 {
		clock.advance(29 * time.Millisecond)
		live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0))
		live.waitEncoder()
	}
	if opens != liveEncodeErrorLimit {
		t.Fatalf("encoder opened %d times, want %d", opens, liveEncodeErrorLimit)
	}
	if !live.encFailed || live.encode || live.enc != nil || live.WantsPictures() {
		t.Fatalf("failed=%v encode=%v enc=%v wants=%v, want re-encoding given up", live.encFailed, live.encode, live.enc != nil, live.WantsPictures())
	}
	if sub.encoded {
		t.Fatal("the consumer still waits for the re-encoded stream")
	}
}

// When the encoder cannot be opened, an AirPlay stream falls back to
// passthrough: the failed pre-open is not retried for every picture, and a
// consumer that joins later starts on the phone's next keyframe (a rotation)
// instead of waiting on an encoder that does not exist.
func TestLiveOutputEncoderOpenFailureFallsBackToPassthrough(t *testing.T) {
	live, clock := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	cfg, err := record.ConfigFromSPSPPS([][]byte{fx.sps}, [][]byte{fx.pps})
	if err != nil {
		t.Fatalf("fixture config: %v", err)
	}
	opens := 0
	live.openEncoder = func(width, height int, format int32, quality, gop int) (liveVideoEncoder, *record.VideoConfig, error) {
		opens++
		return nil, nil, errors.New("no encoder")
	}
	live.hardwareUnavailable = func(int32) bool { return false }
	live.SetSource(recordSourceAirPlay, false, true)
	live.WriteVideo(fx.aus[0], true) // opening keyframe: nobody watching
	clock.advance(16 * time.Millisecond)
	live.WriteVideo(fx.aus[1], true) // past it: the encoder is pre-opened in the background
	if !live.warm || live.encode || !live.WantsPictures() {
		t.Fatalf("mid-stream AirPlay stream did not pre-open the encoder: warm=%v encode=%v wants=%v", live.warm, live.encode, live.WantsPictures())
	}
	clock.advance(16 * time.Millisecond)
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0)) // opens (and fails)
	live.waitEncoder()
	if live.enc != nil || live.warm || live.WantsPictures() || opens != 1 {
		t.Fatalf("failed encoder open: enc=%v warm=%v wants=%v opens=%d, want fallback after one attempt", live.enc != nil, live.warm, live.WantsPictures(), opens)
	}
	// A consumer that joins now cannot be served by the encoder: it stays on
	// passthrough, ignores the phone's inter frame and starts on the next
	// keyframe, with no further open attempted.
	late, _ := live.addSub()
	if late.encoded || live.encode {
		t.Fatalf("late consumer was switched to a failed encoder: encoded=%v encode=%v", late.encoded, live.encode)
	}
	clock.advance(16 * time.Millisecond)
	live.WriteVideo(fx.aus[1], true) // P frame: does not start the consumer
	expectNoVideoTag(t, late)
	clock.advance(16 * time.Millisecond)
	live.WriteVideo(fx.aus[0], true) // next keyframe starts it
	expectMetadata(t, takeLiveTag(t, late), true, true)
	expectVideoConfig(t, takeLiveTag(t, late), cfg.AvcC)
	expectVideoTag(t, takeVideoTag(t, late), 32, true)
	if live.encode || opens != 1 {
		t.Fatalf("passthrough after the failed open: encode=%v opens=%d, want no retry", live.encode, opens)
	}
}

// Pictures that arrive while a forced keyframe is still being encoded must
// not force a second one: the pending picture follows the IDR in flight, so a
// joining subscriber and the periodic interval produce exactly one keyframe
// each.
func TestLiveOutputEncoderNoDuplicateKeyframe(t *testing.T) {
	live, clock, fake := newTestLiveOutputWithFakeEncoder(t)
	fx := loadRecordFixture(t)
	live.SetSource(recordSourceAirPlay, false, true)
	live.WriteVideo(fx.aus[1], true)
	sub, _ := live.addSub()
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0)) // opens the encoder
	live.waitEncoder()
	// 600 ms later the wall-clock interval forces a keyframe; the next picture
	// is submitted while that IDR is still being encoded.
	f := fake()
	entered, release := f.holdNext()
	clock.advance(600 * time.Millisecond)
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 1))
	<-entered
	clock.advance(29 * time.Millisecond)
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 2))
	release()
	live.waitEncoder()
	// The first picture opened the encoder (not encoded); the IDR at 600 ms is
	// forced by the wall-clock interval, and the picture queued behind it is a
	// plain P frame.
	if keys := drainKeyframes(t, sub); len(keys) != 1 || keys[0] != 600 {
		t.Fatalf("keyframe timestamps = %v, want [600]", keys)
	}
	if requests, pts := f.state(); requests != 1 || len(pts) != 2 || pts[0] != 600 || pts[1] != 629 {
		t.Fatalf("encoder requests=%d pictures=%v, want 1 request and pictures [600 629]", requests, pts)
	}
}

// A slow encoder that holds its first output back (the software Media
// Foundation encoder buffers about 16 pictures) must not turn every picture
// into an IDR while the subscriber is still waiting for its first keyframe.
func TestLiveOutputEncoderSlowFirstOutput(t *testing.T) {
	live, clock, fake := newTestLiveOutputWithFakeEncoder(t)
	fx := loadRecordFixture(t)
	live.SetSource(recordSourceAirPlay, false, true)
	live.WriteVideo(fx.aus[1], true)
	sub, _ := live.addSub()
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0)) // opens the encoder
	live.waitEncoder()
	// Hold the first picture inside the encoder for a while, as the software
	// encoder does, and feed more pictures meanwhile.
	f := fake()
	entered, release := f.holdNext()
	clock.advance(29 * time.Millisecond)
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 1))
	<-entered
	for i := 2; i <= 10; i++ {
		clock.advance(29 * time.Millisecond)
		live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, i*7))
	}
	release()
	live.waitEncoder()
	if keys := drainKeyframes(t, sub); len(keys) != 1 || keys[0] != 29 {
		t.Fatalf("keyframe timestamps = %v, want only the opening IDR at 29", keys)
	}
	// Only the first picture was forced; the later submissions replaced each
	// other while the encoder was busy, so just the newest one (290 ms) was
	// encoded after it, without a keyframe request of its own.
	if requests, pts := f.state(); requests != 1 || len(pts) != 2 || pts[0] != 29 || pts[1] != 290 {
		t.Fatalf("encoder requests=%d pictures=%v, want 1 request and pictures [29 290]", requests, pts)
	}
}

// An AirPlay stream already past its opening keyframe pre-opens the encoder
// while nobody is watching, so a consumer that connects later gets its first
// picture without the encoder's half-second open. The warm encoder is reused
// for the subscriber and survives a disconnect for the grace period, so a
// reconnect is just as fast.
func TestLiveOutputPreopensEncoderForMidStreamAirPlay(t *testing.T) {
	live, clock, fake := newTestLiveOutputWithFakeEncoder(t)
	fx := loadRecordFixture(t)
	// The fake stands in for the hardware encoder, so the warm pre-open is not
	// skipped as it is on a host without one.
	live.hardwareUnavailable = func(int32) bool { return false }
	live.SetSource(recordSourceAirPlay, false, true)
	live.WriteVideo(fx.aus[0], true) // opening keyframe
	clock.advance(33 * time.Millisecond)
	live.WriteVideo(fx.aus[1], true) // past it: the encoder is pre-opened in the background
	if live.encode || !live.warm || !live.WantsPictures() {
		t.Fatalf("mid-stream AirPlay stream did not request a picture for the warm-up: encode=%v warm=%v wants=%v", live.encode, live.warm, live.WantsPictures())
	}
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0))
	live.waitEncoder()
	warmEnc := live.enc
	if warmEnc == nil {
		t.Fatal("warm-up did not open the encoder")
	}
	f := fake()
	if f == nil {
		t.Fatal("warm-up did not call the encoder opener")
	}
	if _, pts := f.state(); len(pts) != 0 {
		t.Fatalf("warm-up encoded pictures: %v", pts)
	}
	if live.WantsPictures() {
		t.Fatal("WantsPictures stayed true with a warm encoder and no subscriber")
	}
	if !live.base.IsZero() || live.aac != nil {
		t.Fatalf("warm-up started the tap's clock or audio before any subscriber: base=%v aac=%v", live.base, live.aac != nil)
	}

	sub, _ := live.addSub()
	if live.enc != warmEnc {
		t.Fatal("subscriber connect discarded the pre-opened encoder")
	}
	if live.base.IsZero() {
		t.Fatal("tap did not start its clock for the subscriber")
	}
	clock.advance(33 * time.Millisecond)
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 1))
	live.waitEncoder()
	expectMetadata(t, takeLiveTag(t, sub), true, true)
	takeLiveTag(t, sub) // AVC sequence header
	key := takeLiveTag(t, sub)
	expectVideoTag(t, key, 33, true)

	// Disconnect: the encoder stays warm with the tap's clock running.
	live.removeSub(sub)
	if live.enc != warmEnc || !live.warm {
		t.Fatalf("encoder was not kept warm after the subscriber left: enc=%v warm=%v", live.enc == warmEnc, live.warm)
	}
	clock.advance(2 * time.Second)
	live.WriteVideo(fx.aus[1], true) // within the grace period
	if live.enc != warmEnc {
		t.Fatal("warm encoder was released within the grace period")
	}
	again, _ := live.addSub()
	if live.enc != warmEnc {
		t.Fatal("reconnect discarded the warm encoder")
	}
	clock.advance(29 * time.Millisecond)
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 2))
	live.waitEncoder()
	expectMetadata(t, takeLiveTag(t, again), true, true)
	takeLiveTag(t, again) // AVC sequence header
	key2 := takeLiveTag(t, again)
	// Timestamps continue from the tap's clock, not from zero.
	if key2.typ != 9 || key2.data[0] != 0x17 || key2.ts != 2062 {
		t.Fatalf("reconnect keyframe = type %d data % x ts %d, want an IDR at 2062 ms", key2.typ, key2.data[:2], key2.ts)
	}
	if fake() != f {
		t.Fatal("reconnect opened a new encoder")
	}
	if requests, pts := f.state(); requests != 2 || len(pts) != 2 || pts[0] != 33 || pts[1] != 2062 {
		t.Fatalf("encoder requests=%d pictures=%v, want 2 requests and pictures [33 2062]", requests, pts)
	}
}

// The real Media Foundation encoder driven through the live output: the
// pre-opened encoder serves the subscriber and the stream opens on a keyframe
// followed by encoded pictures. The software encoder (used where no hardware
// encoder exists) holds its output back by about 16 pictures, so the test
// feeds enough pictures for either encoder to deliver.
func TestLiveOutputRealEncoderStreams(t *testing.T) {
	if !decode.H264EncoderAvailable() {
		t.Skip("FFmpeg runtime has no h264_mf encoder")
	}
	live, clock := newTestLiveOutput(t)
	fx := loadRecordFixture(t)
	// Earlier tests in this process may already have seen the hardware encoder
	// fall back to software, which skips the warm pre-open; this test exercises
	// the pre-opened real encoder path on every host.
	live.hardwareUnavailable = func(int32) bool { return false }
	live.SetSource(recordSourceAirPlay, false, true)
	live.WriteVideo(fx.aus[0], true)
	clock.advance(33 * time.Millisecond)
	live.WriteVideo(fx.aus[1], true) // warm-up starts the encoder open
	if !live.WantsPictures() {
		t.Fatal("mid-stream AirPlay stream did not request a picture for the warm-up")
	}
	live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0))
	live.waitEncoder()
	if live.enc == nil {
		t.Fatal("warm-up did not open the encoder")
	}
	sub, _ := live.addSub()
	// 100 pictures at 29 ms: past the 48-picture burst (and its 3 s cap) the
	// steady keyframe interval applies, so the stream must contain P frames as
	// well as the opening burst of keyframes.
	for i := 1; i <= 100; i++ {
		clock.advance(29 * time.Millisecond)
		live.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, i*7))
		live.waitEncoder()
	}
	var video []liveTag
	for len(sub.ch) > 0 {
		if tag := decodeLiveTag(t, <-sub.ch); tag.typ == 9 {
			video = append(video, tag)
		}
	}
	// The sequence header, then the opening keyframe and its pictures.
	if len(video) < 4 {
		t.Fatalf("encoder delivered %d video tags, want a sequence header, a keyframe and pictures", len(video))
	}
	if video[0].data[1] != 0 {
		t.Fatalf("first video tag is not the AVC sequence header: % x", video[0].data[:2])
	}
	if video[1].data[0] != 0x17 || video[1].data[1] != 1 {
		t.Fatalf("stream did not open on an encoder keyframe: % x", video[1].data[:2])
	}
	pictures, keys := 0, 0
	for _, tag := range video[1:] {
		if tag.data[1] != 1 {
			continue
		}
		pictures++
		if tag.data[0] == 0x17 {
			keys++
		}
	}
	if pictures < 60 || keys == 0 || keys == pictures {
		t.Fatalf("encoder stream has %d pictures and %d keyframes, want pictures with at least one keyframe and one P frame", pictures, keys)
	}
}

// The live output's optional consumer limit refuses connections over the cap
// without disturbing the connected ones, and a removed consumer frees a slot.
func TestLiveOutputSubscriberLimit(t *testing.T) {
	live, _ := newTestLiveOutput(t)
	live.SetMaxSubs(2)
	first, ok := live.addSub()
	if !ok {
		t.Fatal("first consumer refused below the limit")
	}
	second, ok := live.addSub()
	if !ok {
		t.Fatal("second consumer refused at the limit")
	}
	if extra, ok := live.addSub(); ok || extra != nil {
		t.Fatal("a consumer over the limit was accepted")
	}
	if got := live.Clients(); got != 2 {
		t.Fatalf("Clients = %d, want 2", got)
	}
	live.removeSub(first)
	third, ok := live.addSub()
	if !ok || third == nil {
		t.Fatal("consumer refused after a slot was freed")
	}
	// The HTTP endpoint answers 503 instead of hanging when the limit is hit.
	live.SetMaxSubs(1)
	rec := httptest.NewRecorder()
	live.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/live.flv", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("over-limit HTTP connection = %d, want 503", rec.Code)
	}
	live.removeSub(second)
	live.removeSub(third)
	live.SetMaxSubs(0)
	for range 70 {
		sub, ok := live.addSub()
		if !ok {
			t.Fatal("unlimited consumer refused")
		}
		live.removeSub(sub)
	}
}
