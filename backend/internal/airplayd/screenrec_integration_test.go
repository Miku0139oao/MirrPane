//go:build windows && amd64

package airplayd

import (
	"context"
	"io"
	"log"
	"os"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/audioout"
	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/mirror"
	"github.com/Miku0139oao/MirrPane/backend/internal/receiver"
	"github.com/Miku0139oao/MirrPane/backend/internal/scrcpy"
)

func discardLogger() *log.Logger { return log.New(io.Discard, "", 0) }

// The frame sink is the only path AirPlay video takes into the recorder: the
// first access unit arrives while nothing records (it still teaches the
// recorder the stream configuration), and a later bare IDR must start the
// file through sink.Handle.
func TestFrameSinkHandleFeedsScreenRecorder(t *testing.T) {
	fx := loadRecordFixture(t)
	dec, err := decode.NewDecoder()
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	rec := newScreenRecorder(discardLogger(), t.TempDir())
	rec.tickEvery = 0
	rec.encoderAvailable = func() bool { return false } // exercise the passthrough fallback
	sink := newFrameSink(dec, nil, nil, rec, nil, nil, nil)
	defer sink.Close()

	if !sink.Handle(&mirror.Frame{Data: fx.aus[0], Valid: true}) {
		t.Fatal("the fixture IDR did not decode through the sink")
	}
	path, err := rec.Start(recordOptions{format: recordFormatMKV, source: recordSourceAirPlay, withAudio: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !sink.Handle(&mirror.Frame{Data: fx.idrOnly, Valid: true}) {
		t.Fatal("the bare IDR did not decode through the sink")
	}
	for _, au := range fx.aus[1:] {
		sink.Handle(&mirror.Frame{Data: au, Valid: true})
	}
	if err := rec.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	st := rec.Status()
	if st.Active || st.Path != path || st.Note != "" || st.Bytes == 0 {
		t.Fatalf("status after Stop = %+v", st)
	}
	parsed := parseRecordingFile(t, path)
	if len(parsed.tracks) != 2 || parsed.tracks[0] != 1 || parsed.tracks[1] != 2 {
		t.Fatalf("tracks = %v, want [1 2]", parsed.tracks)
	}
	if len(parsed.blocks) != 4 || parsed.blocks[0].track != 1 || !parsed.blocks[0].key {
		t.Fatalf("blocks = %+v, want the bare IDR and three P frames", parsed.blocks)
	}
}

// The receiver callbacks built by receiverWiring are what Main hands to
// receiver.New: OnAudio must feed the recorder (and still the speaker), and
// OnState must end only the AirPlay-owned recording when AirPlay leaves live.
func TestReceiverWiringFeedsRecorder(t *testing.T) {
	fx := loadRecordFixture(t)
	rec := newScreenRecorder(discardLogger(), t.TempDir())
	rec.tickEvery = 0
	rec.encoderAvailable = func() bool { return false } // passthrough ownership test
	state := newRuntimeState()
	// The Android manager and the wiring share one sink, as they do in Main:
	// an idle Android Stop must not reset that sink under an AirPlay stream.
	sink := &frameSink{screen: rec}
	am := newAndroidManager(discardLogger(), sink, state, nil, rec, nil, nil)
	speaker := audioout.NewReceiverPlayer("")
	defer speaker.Close()
	var frames, audio atomic.Uint64
	wiring := &receiverWiring{
		sink:        sink,
		speaker:     speaker,
		recorder:    rec,
		state:       state,
		android:     am,
		frameCount:  &frames,
		audioFrames: &audio,
		running:     func() *receiver.Receiver { return nil },
	}
	ev := wiring.events()

	ev.OnState(receiver.StatusLive, "mirroring")
	if got, _, _, _ := state.snapshot(); got != receiver.StatusLive {
		t.Fatalf("OnState did not update the runtime state: %v", got)
	}
	path, err := rec.Start(recordOptions{format: recordFormatMKV, source: recordSourceAirPlay, withAudio: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	rec.WriteVideo(fx.aus[0], true) // open the file so audio is kept
	pcm := make([]int16, 1920)
	for i := 0; i < 3; i++ {
		ev.OnAudio(&decode.AudioFrame{Samples: pcm, SampleRate: 48000, Channels: 2})
	}
	if got := audio.Load(); got != 3 {
		t.Fatalf("OnAudio counted %d frames, want 3", got)
	}
	ev.OnState(receiver.StatusIdle, "sender stopped mirroring")
	st := rec.Status()
	if st.Active || st.Path != path || st.Note != "AirPlay 鏡像已結束" {
		t.Fatalf("AirPlay end status = %+v", st)
	}
	parsed := parseRecordingFile(t, path)
	var audioBlocks int
	for _, b := range parsed.blocks {
		if b.track == 2 {
			audioBlocks++
		}
	}
	if audioBlocks != 3 {
		t.Fatalf("audio blocks = %d, want 3 (OnAudio -> recorder)", audioBlocks)
	}

	// An Android recording must survive AirPlay idle events: AirPlay reports
	// idle for unrelated control traffic (trust resets, pair-verify closes)
	// while the Android session is still mirroring and recording.
	if _, err := rec.Start(recordOptions{format: recordFormatMKV, source: recordSourceAndroid, withAudio: false}); err != nil {
		t.Fatalf("Start android: %v", err)
	}
	rec.WriteVideo(fx.aus[0], true)
	ev.OnState(receiver.StatusIdle, "trust cleared")
	if !rec.Status().Active {
		t.Fatalf("an AirPlay idle event ended the Android recording: %+v", rec.Status())
	}
	rec.StopAuto("")

	// The reverse: an idle Android manager owns nothing, so Stop (which the
	// android.disconnect control method calls unconditionally) must leave an
	// AirPlay recording running.
	if _, err := rec.Start(recordOptions{format: recordFormatMKV, source: recordSourceAirPlay, withAudio: false}); err != nil {
		t.Fatalf("Start airplay: %v", err)
	}
	rec.WriteVideo(fx.aus[0], true)
	am.Stop()
	if !rec.Status().Active {
		t.Fatalf("an idle Android Stop ended the AirPlay recording: %+v", rec.Status())
	}
	rec.StopAuto("")
}

// Stop on a live Android manager ends an Android-owned recording with its
// reason and stops an AirPlay recording never.
func TestAndroidStopEndsOwnRecordingOnly(t *testing.T) {
	fx := loadRecordFixture(t)
	rec, _ := newTestRecorder(t)
	state := newRuntimeState()
	am := newAndroidManager(discardLogger(), nil, state, nil, rec, nil, nil)
	am.mu.Lock()
	am.phase = androidLive
	am.mu.Unlock()
	if _, err := rec.Start(recordOptions{format: recordFormatMKV, source: recordSourceAndroid, withAudio: false}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	rec.WriteVideo(fx.aus[0], true)
	am.Stop()
	st := rec.Status()
	if st.Active || st.Path == "" || st.Note != "Android 鏡像已結束" {
		t.Fatalf("Android Stop status = %+v", st)
	}
	if got, _, _, _ := state.snapshot(); got != receiver.StatusIdle {
		t.Fatalf("Android Stop left phase %v", got)
	}
}

// fakeAudioSession replays scrcpy audio packets without an adb device.
type fakeAudioSession struct {
	packets []scrcpy.AudioPacket
	read    int
}

func (f *fakeAudioSession) ReadAudio(context.Context) (scrcpy.AudioPacket, error) {
	if f.read >= len(f.packets) {
		return scrcpy.AudioPacket{}, io.EOF
	}
	p := f.packets[f.read]
	f.read++
	return p, nil
}

// pumpAudio is the Android audio path into the recorder: codec-config and
// short packets are skipped, and every PCM chunk reaches the recording.
func TestAndroidPumpAudioFeedsRecorder(t *testing.T) {
	fx := loadRecordFixture(t)
	rec := newScreenRecorder(discardLogger(), t.TempDir())
	rec.tickEvery = 0
	state := newRuntimeState()
	am := newAndroidManager(discardLogger(), nil, state, nil, rec, nil, nil)
	path, err := rec.Start(recordOptions{format: recordFormatMKV, source: recordSourceAndroid, withAudio: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	rec.WriteVideo(fx.aus[0], true) // the video writer must exist before audio is kept
	pcm := make([]byte, 1920*4)     // 20 ms of 48 kHz stereo s16le
	for i := range pcm {
		pcm[i] = byte(i)
	}
	sess := &fakeAudioSession{packets: []scrcpy.AudioPacket{
		{Config: true, Data: pcm}, // codec configuration: not PCM, skipped
		{Data: pcm[:3]},           // shorter than one sample: skipped
		{Data: pcm},
		{Data: pcm},
	}}
	am.pumpAudio(context.Background(), sess)
	if sess.read != len(sess.packets) {
		t.Fatalf("pumpAudio stopped after %d of %d packets", sess.read, len(sess.packets))
	}
	if err := rec.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if st := rec.Status(); st.Path != path || st.Note != "" {
		t.Fatalf("status = %+v", st)
	}
	parsed := parseRecordingFile(t, path)
	var audioBlocks int
	for _, b := range parsed.blocks {
		if b.track == 2 {
			audioBlocks++
		}
	}
	if audioBlocks != 2 {
		t.Fatalf("audio blocks = %d, want 2 (pumpAudio -> recorder)", audioBlocks)
	}
}

// An AirPlay recording armed after the stream's opening IDR re-encodes the
// decoded pictures: the sink hands each decoded frame to the recorder and the
// file opens on the first one, without waiting for a keyframe the sender will
// not send.
func TestFrameSinkEncodesAirPlayMidStream(t *testing.T) {
	if !decode.H264EncoderAvailable() {
		t.Skip("FFmpeg runtime has no h264_mf encoder")
	}
	fx := loadRecordFixture(t)
	dec, err := decode.NewDecoder()
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	rec := newScreenRecorder(discardLogger(), t.TempDir())
	rec.tickEvery = 0
	sink := newFrameSink(dec, nil, nil, rec, nil, nil, nil)
	defer sink.Close()

	if !sink.Handle(&mirror.Frame{Data: fx.aus[0], Valid: true}) {
		t.Fatal("the fixture IDR did not decode through the sink")
	}
	path, err := rec.Start(recordOptions{format: recordFormatMKV, source: recordSourceAirPlay, withAudio: false})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !rec.encode {
		t.Fatal("mid-stream AirPlay recording did not choose the encoder")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file opened before a decoded picture arrived: %v", err)
	}
	// The first picture after Start starts the encoder open in the
	// background; wait for it so the following pictures are encoded.
	if !sink.Handle(&mirror.Frame{Data: fx.idrOnly, Valid: true}) {
		t.Fatal("a fixture frame did not decode through the sink")
	}
	rec.waitEncoder()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the encoder open did not create the file: %v", err)
	}
	for _, au := range [][]byte{fx.idrOnly, fx.aus[1], fx.aus[2], fx.aus[3]} {
		if !sink.Handle(&mirror.Frame{Data: au, Valid: true}) {
			t.Fatal("a fixture frame did not decode through the sink")
		}
		// The encoder worker runs asynchronously; let it catch up so the
		// small queue never drops one of the four pictures.
		rec.waitEncoder()
	}
	if err := rec.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	st := rec.Status()
	if st.Active || st.Path != path || st.Note != "" || st.Bytes == 0 {
		t.Fatalf("status after Stop = %+v", st)
	}
	parsed := parseRecordingFile(t, path)
	if !reflect.DeepEqual(parsed.tracks, []uint64{1}) {
		t.Fatalf("tracks = %v, want [1]", parsed.tracks)
	}
	if len(parsed.blocks) < 4 || !parsed.blocks[0].key || parsed.blocks[0].track != 1 || parsed.blocks[0].ts != 0 {
		t.Fatalf("blocks = %+v, want an encoded keyframe at 0 first", parsed.blocks)
	}
}
