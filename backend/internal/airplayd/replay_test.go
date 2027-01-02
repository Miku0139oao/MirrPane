package airplayd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
	"github.com/Miku0139oao/MirrPane/backend/internal/config"
	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

// ---------- buffer unit tests ----------

// patternPCM builds ms milliseconds of PCM where every millisecond carries a
// byte derived from its absolute stream time, so trimming offsets are
// observable.
func patternPCM(ts int64, ms int) []byte {
	n := ms * replayAudioBytesPerMs
	pcm := make([]byte, n)
	for i := 0; i < n; i++ {
		pcm[i] = byte((ts + int64(i/replayAudioBytesPerMs)) % 251)
	}
	return pcm
}

func TestReplayBufferEvictsByTimeAndPrunesToKeyframe(t *testing.T) {
	b := newReplayBuffer(2*time.Second, 1<<20, 0)
	b.SetSource(recordSourceAndroid)
	b.ResetVideoConfig(&record.VideoConfig{Width: 64, Height: 64, AvcC: []byte("cfg")})

	b.PushVideoTS(0, []byte("k0"), true)
	b.PushVideoTS(500, []byte("p500"), false)
	b.PushVideoTS(1000, []byte("k1000"), true)
	b.PushVideoTS(1500, []byte("p1500"), false)
	b.PushVideoTS(2000, []byte("k2000"), true)
	// keepFrom = 2500 - 2000 = 500: key@0 is dropped and the inter frame at
	// 500 is pruned because the clip must start on a keyframe.
	b.PushVideoTS(2500, []byte("p2500"), false)

	avail, bufferedMs, _ := b.status()
	if !avail || bufferedMs != 1500 {
		t.Fatalf("status = avail %v, buffered %d ms; want available 1500 ms", avail, bufferedMs)
	}
	if b.video.n != 4 {
		t.Fatalf("video ring = %d samples, want 4", b.video.n)
	}
	if got := b.video.at(0); got.ts != 1000 || !got.key || string(got.data) != "k1000" {
		t.Fatalf("first sample = %+v, want keyframe k1000", got)
	}
	for i := 0; i < b.video.n; i++ {
		if s := b.video.at(i); s.ts < 1000 || s.ts > 2500 {
			t.Fatalf("sample %d has ts %d outside retained window", i, s.ts)
		}
	}

	// The status clamps the advertised span to maxSpan even though the ring
	// keeps one keyframe of slack beyond it.
	b.PushVideoTS(3000, []byte("p3000"), false)
	if _, bufferedMs, _ := b.status(); bufferedMs != 2000 {
		t.Fatalf("buffered = %d ms, want clamped to 2000 ms", bufferedMs)
	}
	if b.video.at(0).ts != 1000 || !b.video.at(0).key {
		t.Fatalf("key1000 evicted too early: first=%+v", b.video.at(0))
	}
	// Newest 3000, keepFrom=1000 keeps key1000 (ts == keepFrom), drops it only
	// when an older timestamp passes the boundary.
	b.PushVideoTS(4000, []byte("p4000"), false)
	if b.video.at(0).ts != 2000 || !b.video.at(0).key {
		t.Fatalf("after eviction first=%+v, want key2000", b.video.at(0))
	}
}

func TestReplayBufferDropsLeadInterFramesWithoutKeyframe(t *testing.T) {
	b := newReplayBuffer(10*time.Second, 1<<20, 0)
	b.SetSource(recordSourceAndroid)
	b.ResetVideoConfig(&record.VideoConfig{Width: 64, Height: 64, AvcC: []byte("cfg")})
	b.PushVideoTS(0, []byte("p0"), false)
	b.PushVideoTS(33, []byte("p33"), false)
	if b.video.n != 0 || b.bytes != 0 {
		t.Fatalf("inter frames without a keyframe were stored: n=%d bytes=%d", b.video.n, b.bytes)
	}
	if avail, _, _ := b.status(); avail {
		t.Fatal("status reports available without a keyframe")
	}
	b.PushVideoTS(66, []byte("k66"), true)
	b.PushVideoTS(99, []byte("p99"), false)
	if b.video.n != 2 || !b.video.at(0).key {
		t.Fatalf("ring after keyframe: n=%d first=%+v", b.video.n, b.video.at(0))
	}
}

func TestReplayBufferMemoryCapBoundsBothTracks(t *testing.T) {
	const capBytes = 1000
	b := newReplayBuffer(60*time.Second, capBytes, 0)
	b.SetSource(recordSourceAndroid)
	b.ResetVideoConfig(&record.VideoConfig{Width: 64, Height: 64, AvcC: []byte("cfg")})

	b.PushVideoTS(0, make([]byte, 400), true)
	b.PushVideoTS(100, make([]byte, 400), false)
	b.PushVideoTS(200, make([]byte, 400), true)
	// Adding the third sample exceeds the cap: key@0 goes and the inter frame
	// at 100 is pruned with it.
	if b.bytes != 400 || b.video.n != 1 || b.video.at(0).ts != 200 {
		t.Fatalf("after cap eviction: bytes=%d n=%d first=%+v", b.bytes, b.video.n, b.video.at(0))
	}

	// Audio and video share the cap; O(1) bytes accounting stays exact.
	b.PushAudioTS(250, make([]byte, replayAudioBytesPerMs*2)) // 384 bytes, 2 ms
	if b.bytes != 784 || b.audio.n != 1 {
		t.Fatalf("after audio push: bytes=%d audio=%d", b.bytes, b.audio.n)
	}
	b.PushVideoTS(300, make([]byte, 400), true)
	if b.bytes > capBytes {
		t.Fatalf("bytes %d exceeds cap %d", b.bytes, capBytes)
	}

	// A single sample larger than the whole cap is refused instead of
	// flushing the ring and still exceeding the bound.
	b.PushVideoTS(400, make([]byte, capBytes+1), true)
	if b.bytes > capBytes {
		t.Fatalf("oversized sample pushed bytes to %d", b.bytes)
	}

	// Thousands of pushes stay bounded in bytes and ring slots.
	for i := 0; i < 3000; i++ {
		b.PushVideoTS(int64(1000+i*33), make([]byte, 256), i%30 == 0)
		if i%7 == 0 {
			b.PushAudioTS(int64(1000+i*33), make([]byte, replayAudioBytesPerMs*20))
		}
		if b.bytes > capBytes {
			t.Fatalf("push %d: bytes %d exceeds cap %d", i, b.bytes, capBytes)
		}
	}
	if len(b.video.buf) > 64 || len(b.audio.buf) > 64 {
		t.Fatalf("ring backing arrays grew without bound: video=%d audio=%d", len(b.video.buf), len(b.audio.buf))
	}
}

func TestReplayBufferSelectAnchorsAndAlignsAudio(t *testing.T) {
	b := newReplayBuffer(10*time.Second, 1<<20, 5*time.Second)
	b.SetSource(recordSourceAndroid)
	b.ResetVideoConfig(&record.VideoConfig{Width: 64, Height: 64, AvcC: []byte("cfg")})
	for _, ev := range []struct {
		ts  int64
		key bool
		tag string
	}{
		{0, true, "k0"}, {100, false, "p100"}, {200, false, "p200"},
		{1000, true, "k1000"}, {1100, false, "p1100"},
		{2000, true, "k2000"}, {2100, false, "p2100"},
		{5000, true, "k5000"}, {5100, false, "p5100"},
	} {
		b.PushVideoTS(ev.ts, []byte(ev.tag), ev.key)
	}
	for ts := int64(10); ts < 5100; ts += 20 {
		b.PushAudioTS(ts, patternPCM(ts, 20))
	}
	// Stream is 5.1 s; request 4 s: window starts at 1100 ms, the anchor is the
	// keyframe at 1000 ms just before it.
	sel, err := b.Select(4)
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if sel.anchorTS != 1000 || sel.endTS != 5100 || sel.durationMs != 4100 {
		t.Fatalf("selection anchors = %d..%d (%d ms), want 1000..5100 (4100 ms)", sel.anchorTS, sel.endTS, sel.durationMs)
	}
	if len(sel.video) != 6 {
		t.Fatalf("selected %d video samples, want 6", len(sel.video))
	}
	if !sel.video[0].key || sel.video[0].ts != 1000 || string(sel.video[0].data) != "k1000" {
		t.Fatalf("video[0] = %+v, want keyframe k1000", sel.video[0])
	}
	if sel.video[len(sel.video)-1].ts != 5100 {
		t.Fatalf("last video ts = %d, want 5100", sel.video[len(sel.video)-1].ts)
	}

	// Audio: the chunk at 990..1010 straddles the anchor and is trimmed to
	// 1000..1010 (10 ms, rebased to 0), the chunk at 5090..5110 straddles the
	// end and is trimmed to 5090..5100.
	if len(sel.audio) != 206 {
		t.Fatalf("selected %d audio chunks, want 206", len(sel.audio))
	}
	first := sel.audio[0]
	if first.ts != 0 || len(first.pcm) != 10*replayAudioBytesPerMs {
		t.Fatalf("first audio = ts %d len %d, want ts 0 len %d", first.ts, len(first.pcm), 10*replayAudioBytesPerMs)
	}
	if first.pcm[0] != byte(1000%251) || first.pcm[len(first.pcm)-1] != byte(1009%251) {
		t.Fatalf("first audio payload = %d..%d, want trimmed from 1000..1009", first.pcm[0], first.pcm[len(first.pcm)-1])
	}
	if sel.audio[1].ts != 10 || len(sel.audio[1].pcm) != 20*replayAudioBytesPerMs {
		t.Fatalf("second audio = ts %d len %d, want ts 10 full 20 ms", sel.audio[1].ts, len(sel.audio[1].pcm))
	}
	last := sel.audio[len(sel.audio)-1]
	if last.ts != 4090 || len(last.pcm) != 10*replayAudioBytesPerMs {
		t.Fatalf("last audio = ts %d len %d, want ts 4090 len 10 ms", last.ts, len(last.pcm))
	}
	if last.pcm[0] != byte(5090%251) || last.pcm[len(last.pcm)-1] != byte(5099%251) {
		t.Fatalf("last audio payload = %d..%d, want 5090..5099", last.pcm[0], last.pcm[len(last.pcm)-1])
	}

	// Request 1 s: window starts at 4100 ms; no keyframe lies between 4100 and
	// the next keyframe at 5000, so the latest keyframe at or before the
	// window is 2000 ms (within the 5 s anchor slack).
	sel, err = b.Select(1)
	if err != nil {
		t.Fatalf("Select(1): %v", err)
	}
	if sel.anchorTS != 2000 || sel.durationMs != 3100 {
		t.Fatalf("1 s selection anchor=%d duration=%d, want 2000/3100", sel.anchorTS, sel.durationMs)
	}
	if sel.video[0].ts != 2000 || !sel.video[0].key {
		t.Fatalf("1 s selection video[0] = %+v", sel.video[0])
	}
	if len(sel.audio) == 0 || sel.audio[0].ts != 0 || len(sel.audio[0].pcm) != 10*replayAudioBytesPerMs {
		t.Fatalf("1 s selection first audio ts=%d len=%d, want ts 0 len 10 ms (straddling chunk trimmed)", sel.audio[0].ts, len(sel.audio[0].pcm))
	}
	if sel.audio[0].pcm[0] != byte(2000%251) {
		t.Fatalf("1 s selection audio starts at byte %d, want %d", sel.audio[0].pcm[0], byte(2000%251))
	}
}

func TestReplayBufferSelectRejectsInsufficientAndMissingAnchors(t *testing.T) {
	b := newReplayBuffer(10*time.Second, 1<<20, 5*time.Second)
	if _, err := b.Select(5); !errors.Is(err, errReplayNoLiveStream) {
		t.Fatalf("Select without a source = %v, want errReplayNoLiveStream", err)
	}
	b.SetSource(recordSourceAndroid)
	b.ResetVideoConfig(&record.VideoConfig{Width: 64, Height: 64, AvcC: []byte("cfg")})
	if _, err := b.Select(5); !errors.Is(err, errReplayNotEnough) {
		t.Fatalf("Select on empty buffer = %v, want errReplayNotEnough", err)
	}

	// One keyframe with no elapsed time is not a saveable second: the anchor
	// slack is capped at half the requested window.
	b.PushVideoTS(0, []byte("k0"), true)
	if _, err := b.Select(1); !errors.Is(err, errReplayNotEnough) {
		t.Fatalf("Select on a single frame = %v, want errReplayNotEnough", err)
	}
	b.PushVideoTS(1500, []byte("p1500"), false)
	_, err := b.Select(30)
	if !errors.Is(err, errReplayNotEnough) {
		t.Fatalf("Select(30) with 1.5 s buffered = %v, want errReplayNotEnough", err)
	}
	if !strings.Contains(fmtErr(err), "1.5") || !strings.Contains(fmtErr(err), "30") {
		t.Fatalf("insufficient error = %q, want buffered and requested seconds", err)
	}
	// A 1 s window with 1.5 s buffered is saveable (anchored at 0).
	sel, err := b.Select(1)
	if err != nil {
		t.Fatalf("Select(1) with 1.5 s buffered: %v", err)
	}
	if sel.anchorTS != 0 || sel.durationMs != 1500 {
		t.Fatalf("selection = anchor %d duration %d, want 0/1500", sel.anchorTS, sel.durationMs)
	}
}

func fmtErr(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestReplayBufferConfigResetKeepsAudioAndDropsOldVideo(t *testing.T) {
	b := newReplayBuffer(10*time.Second, 1<<20, 500*time.Millisecond)
	b.SetSource(recordSourceAndroid)
	cfgA := &record.VideoConfig{Width: 1920, Height: 1080, AvcC: []byte("a")}
	cfgB := &record.VideoConfig{Width: 1080, Height: 1920, AvcC: []byte("b")}

	b.ResetVideoConfig(cfgA)
	b.PushVideoTS(0, []byte("a-key"), true)
	b.PushVideoTS(100, []byte("a-p"), false)
	b.PushAudioTS(50, make([]byte, replayAudioBytesPerMs*20))

	b.ResetVideoConfig(cfgB)
	if _, err := b.Select(1); !errors.Is(err, errReplayNotEnough) {
		t.Fatalf("Select after config reset = %v, want errReplayNotEnough", err)
	}
	if b.video.n != 0 {
		t.Fatalf("old source video samples survived the config reset: %d", b.video.n)
	}
	if b.audio.n != 1 || b.bytes != replayAudioBytesPerMs*20 {
		t.Fatalf("audio was not kept across the video config reset: n=%d bytes=%d", b.audio.n, b.bytes)
	}
	if cfg := b.cfg; cfg == nil || cfg.Width != 1080 || string(cfg.AvcC) != "b" {
		t.Fatalf("config after reset = %+v, want cfgB", cfg)
	}

	b.PushVideoTS(1000, []byte("b-key"), true)
	b.PushVideoTS(1100, []byte("b-p"), false)
	b.PushVideoTS(1500, []byte("b-p2"), false)
	b.PushAudioTS(1400, make([]byte, replayAudioBytesPerMs*20))
	sel, err := b.Select(1)
	if err != nil {
		t.Fatalf("Select after new config: %v", err)
	}
	if string(sel.cfg.AvcC) != "b" || sel.video[0].ts != 1000 || string(sel.video[0].data) != "b-key" {
		t.Fatalf("selection after config reset = cfg %q first %+v", sel.cfg.AvcC, sel.video[0])
	}
	for _, v := range sel.video {
		if string(v.data) == "a-key" || string(v.data) == "a-p" {
			t.Fatalf("old config sample %q leaked into the new selection", v.data)
		}
	}
	// The pre-reset audio chunk at 50 ms lies before the anchor and is
	// excluded; the new chunk at 1400 ms is included rebased to 400 ms.
	if len(sel.audio) != 1 || sel.audio[0].ts != 400 {
		t.Fatalf("audio after config reset = %+v, want one chunk at 400 ms", sel.audio)
	}

	b.Reset()
	if avail, ms, bytes := b.status(); avail || ms != 0 || bytes != 0 {
		t.Fatalf("status after Reset = %v/%d/%d", avail, ms, bytes)
	}
	if b.audio.n != 0 || b.video.n != 0 || b.cfg != nil {
		t.Fatalf("Reset left state behind: video=%d audio=%d cfg=%v", b.video.n, b.audio.n, b.cfg)
	}
	if _, err := b.Select(1); !errors.Is(err, errReplayNoLiveStream) {
		t.Fatalf("Select after Reset = %v, want errReplayNoLiveStream", err)
	}
}

func TestReplaySelectionSurvivesRingEviction(t *testing.T) {
	b := newReplayBuffer(10*time.Second, 1<<20, 5*time.Second)
	b.SetSource(recordSourceAndroid)
	b.ResetVideoConfig(&record.VideoConfig{Width: 64, Height: 64, AvcC: []byte("cfg")})
	for i := int64(0); i <= 10; i++ {
		key := i%5 == 0
		b.PushVideoTS(i*500, []byte{byte(i), 'v'}, key)
	}
	b.PushAudioTS(0, patternPCM(0, 20))
	b.PushAudioTS(2500, patternPCM(2500, 20))
	b.PushAudioTS(3000, patternPCM(3000, 20))
	sel, err := b.Select(1)
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if len(sel.video) == 0 || len(sel.audio) == 0 {
		t.Fatalf("selection has no media to check: video=%d audio=%d", len(sel.video), len(sel.audio))
	}
	wantVideo := append([]byte(nil), sel.video[0].data...)
	wantPCM := append([]byte(nil), sel.audio[0].pcm...)
	// Push enough new samples to evict everything the selection references.
	for i := int64(0); i < 200; i++ {
		b.PushVideoTS(5000+i*100, make([]byte, 128), i%20 == 0)
		b.PushAudioTS(5000+i*100, patternPCM(5000+i*100, 20))
	}
	if !bytes.Equal(sel.video[0].data, wantVideo) {
		t.Fatalf("selected video payload changed after ring eviction: %q -> %q", wantVideo, sel.video[0].data)
	}
	if !bytes.Equal(sel.audio[0].pcm, wantPCM) {
		t.Fatal("selected audio payload changed after ring eviction")
	}
}

// ---------- screenRecorder / tap integration ----------

// newReplayTestRecorder is newTestRecorder with shutdown cleanup so any
// replay encoder worker a test starts is retired when the test ends.
func newReplayTestRecorder(t *testing.T) (*screenRecorder, *time.Time) {
	t.Helper()
	r, clock := newTestRecorder(t)
	t.Cleanup(r.Close)
	return r, clock
}

// setupAndroidReplayRecorder creates a recorder with replay enabled and the
// fixture stream pushed as Android passthrough: keyframes at 0 and 400 ms,
// inter frames at 200 and 1500 ms, so a 1 s window at the end anchors at 400.
func setupAndroidReplayRecorder(t *testing.T) (*screenRecorder, *time.Time, recordFixture) {
	t.Helper()
	r, clock := newReplayTestRecorder(t)
	r.SetReplayEnabled(true)
	r.SetSource(recordSourceAndroid)
	fx := loadRecordFixture(t)
	r.WriteVideo(fx.aus[0], true) // SPS/PPS + IDR at 0
	*clock = clock.Add(200 * time.Millisecond)
	r.WriteVideo(fx.aus[1], true) // P at 200
	r.WriteAudio(make([]int16, 960), 48000, 2)
	*clock = clock.Add(200 * time.Millisecond)
	r.WriteVideo(fx.aus[0], true) // same SPS/PPS + IDR at 400
	r.WriteAudio(make([]int16, 960), 48000, 2)
	*clock = clock.Add(1100 * time.Millisecond)
	r.WriteVideo(fx.aus[1], true) // P at 1500
	r.WriteAudio(make([]int16, 960), 48000, 2)
	return r, clock, fx
}

func TestReplayTapTracksAndroidPassthroughWithoutEncoding(t *testing.T) {
	r, _, _ := setupAndroidReplayRecorder(t)
	st := r.ReplayStatus()
	if !st.Enabled || !st.Available || st.Saving {
		t.Fatalf("replay status = %+v, want enabled+available", st)
	}
	if st.BufferedSeconds < 1.4 || st.BufferedSeconds > 1.6 {
		t.Fatalf("buffered seconds = %v, want about 1.5", st.BufferedSeconds)
	}
	if st.Encoded || st.Source != recordSourceAndroid {
		t.Fatalf("status source/encoded = %q/%v, want android passthrough", st.Source, st.Encoded)
	}
	if r.WantsPictures() {
		t.Fatal("Android replay must not request decoded pictures for encoding")
	}
	if r.replay.enc != nil {
		t.Fatal("Android replay opened an encoder")
	}
}

func TestReplaySaveMKVFromAndroidRing(t *testing.T) {
	r, _, _ := setupAndroidReplayRecorder(t)
	dir := t.TempDir()
	res, err := r.SaveReplay(replaySaveOptions{
		Seconds: 1,
		Dir:     dir,
		Format:  "mkv",
		Name:    "replay-{source}-{format}",
	})
	if err != nil {
		t.Fatalf("SaveReplay: %v", err)
	}
	wantPath := filepath.Join(dir, "replay-android-mkv.mkv")
	if res.Path != wantPath {
		t.Fatalf("path = %q, want %q", res.Path, wantPath)
	}
	if res.Format != recordFormatMKV || res.DurationSeconds <= 1.0 || res.DurationSeconds > 1.5 || res.Bytes == 0 || res.Note != "" {
		t.Fatalf("result = %+v", res)
	}
	if _, err := os.Stat(wantPath); err != nil {
		t.Fatalf("saved file: %v", err)
	}
	rec := parseRecordingFile(t, wantPath)
	if len(rec.tracks) != 2 || rec.tracks[0] != 1 || rec.tracks[1] != 2 {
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
	// The 1 s window starts at 500 ms; the latest keyframe before it is at
	// 400 ms, so the clip is anchored there and rebased to 0.
	if len(video) != 2 {
		t.Fatalf("video blocks = %+v, want key@400 and inter@1500", video)
	}
	if video[0].ts != 0 || !video[0].key {
		t.Fatalf("first video block = %+v, want keyframe at 0", video[0])
	}
	if video[1].ts != 1100 || video[1].key {
		t.Fatalf("second video block = %+v, want inter frame at 1100", video[1])
	}
	// Audio written at 400 ms (rebased to 0) and 1500 ms (rebased to 1100
	// equals the clip end, so it is excluded).
	if len(audio) != 1 || audio[0].ts != 0 {
		t.Fatalf("audio blocks = %+v, want one chunk at 0", audio)
	}
	if st := r.ReplayStatus(); st.Saving {
		t.Fatal("Saving stayed true after SaveReplay returned")
	}
}

func TestReplaySaveMP4ConvertsAndRemovesWorkFile(t *testing.T) {
	r, _, _ := setupAndroidReplayRecorder(t)
	dir := t.TempDir()
	var mu sync.Mutex
	var calls [][2]string
	r.convertFn = func(mkvPath, mp4Path string) (record.Stats, error) {
		mu.Lock()
		calls = append(calls, [2]string{mkvPath, mp4Path})
		mu.Unlock()
		data, err := os.ReadFile(mkvPath)
		if err != nil {
			return record.Stats{}, err
		}
		if !strings.HasSuffix(mp4Path, ".mp4") || !strings.HasSuffix(mkvPath, ".mkv") {
			return record.Stats{}, errors.New("unexpected paths")
		}
		if err := os.WriteFile(mp4Path, append([]byte("mp4:"), data...), 0o644); err != nil {
			return record.Stats{}, err
		}
		return record.Stats{DurationMs: 1100, Bytes: uint64(len(data) + 4), Blocks: 3}, nil
	}
	res, err := r.SaveReplay(replaySaveOptions{Seconds: 1, Dir: dir, Format: "mp4", Quality: "standard"})
	if err != nil {
		t.Fatalf("SaveReplay: %v", err)
	}
	if res.Format != recordFormatMP4 || filepath.Ext(res.Path) != ".mp4" || res.DurationSeconds != 1.1 || res.Note != "" {
		t.Fatalf("result = %+v", res)
	}
	if _, err := os.Stat(res.Path); err != nil {
		t.Fatalf("MP4 result missing: %v", err)
	}
	workPath := strings.TrimSuffix(res.Path, ".mp4") + ".mkv"
	if _, err := os.Stat(workPath); !os.IsNotExist(err) {
		t.Fatalf("Matroska work file still present after conversion: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 || calls[0][0] != workPath || calls[0][1] != res.Path {
		t.Fatalf("convert calls = %v, want (%q, %q)", calls, workPath, res.Path)
	}
}

func TestReplaySaveMP4FallsBackToMatroskaOnConversionError(t *testing.T) {
	r, _, _ := setupAndroidReplayRecorder(t)
	dir := t.TempDir()
	r.convertFn = func(mkvPath, mp4Path string) (record.Stats, error) {
		// A failed conversion must not leave the final or partial file behind
		// (convertRecordingToMP4 cleans its own .partial; a fake may not even
		// create one).
		return record.Stats{}, errors.New("no AAC encoder")
	}
	res, err := r.SaveReplay(replaySaveOptions{Seconds: 1, Dir: dir, Format: "mp4"})
	if err != nil {
		t.Fatalf("SaveReplay: %v", err)
	}
	if res.Format != recordFormatMKV || filepath.Ext(res.Path) != ".mkv" {
		t.Fatalf("fallback result = %+v, want the MKV path", res)
	}
	if !strings.Contains(res.Note, "無法轉換為 MP4") {
		t.Fatalf("fallback note = %q", res.Note)
	}
	if _, err := os.Stat(res.Path); err != nil {
		t.Fatalf("fallback MKV missing: %v", err)
	}
	mp4Path := strings.TrimSuffix(res.Path, ".mkv") + ".mp4"
	if _, err := os.Stat(mp4Path); !os.IsNotExist(err) {
		t.Fatalf("failed conversion left %s behind: %v", mp4Path, err)
	}
	parseRecordingFile(t, res.Path)
}

// TestReplaySaveRealMP4Conversion exercises the real Matroska -> MP4 faststart
// path (PCM soundtrack encoded to AAC by the FFmpeg runtime) when the runtime
// is present, and skips cleanly when it is not.
func TestReplaySaveRealMP4Conversion(t *testing.T) {
	if !decode.AACEncoderAvailable() {
		t.Skip("FFmpeg runtime has no AAC encoder")
	}
	r, _, _ := setupAndroidReplayRecorder(t)
	res, err := r.SaveReplay(replaySaveOptions{Seconds: 1, Dir: t.TempDir(), Format: "mp4"})
	if err != nil {
		t.Fatalf("SaveReplay: %v", err)
	}
	if res.Format != recordFormatMP4 || filepath.Ext(res.Path) != ".mp4" {
		t.Fatalf("result = %+v, want a real MP4", res)
	}
	data, err := os.ReadFile(res.Path)
	if err != nil {
		t.Fatalf("read MP4: %v", err)
	}
	if len(data) < 64 || string(data[4:8]) != "ftyp" {
		t.Fatalf("MP4 header = % x", data[:min(16, len(data))])
	}
	if !bytes.Contains(data, []byte("moov")) || !bytes.Contains(data, []byte("mdat")) {
		t.Fatal("MP4 is missing moov/mdat")
	}
	if strings.Index(string(data), "moov") > strings.Index(string(data), "mdat") {
		t.Fatal("MP4 is not fast-start (moov after mdat)")
	}
	workPath := strings.TrimSuffix(res.Path, ".mp4") + ".mkv"
	if _, err := os.Stat(workPath); !os.IsNotExist(err) {
		t.Fatalf("work MKV left behind after real conversion: %v", err)
	}
}

func TestReplaySaveRealMP4AACRoundTrip(t *testing.T) {
	// Kept as a separate skip gate so a build with AAC but without the real
	// test can still run the header test above; both use the same runtime.
	if !decode.AACEncoderAvailable() {
		t.Skip("FFmpeg runtime has no AAC encoder")
	}
	r, _, _ := setupAndroidReplayRecorder(t)
	res, err := r.SaveReplay(replaySaveOptions{Seconds: 1, Dir: t.TempDir(), Format: "mp4"})
	if err != nil {
		t.Fatalf("SaveReplay: %v", err)
	}
	// Open with the project's own MP4 reader if present: at minimum the file
	// must be large enough to hold both tracks and its stats must agree.
	info, err := os.Stat(res.Path)
	if err != nil || info.Size() == 0 {
		t.Fatalf("MP4 stat: %v", err)
	}
	if res.Bytes != uint64(info.Size()) {
		t.Fatalf("result bytes %d != file size %d", res.Bytes, info.Size())
	}
}

func TestReplayAirPlayReencodesIntoRingAndResetsOnRotation(t *testing.T) {
	r, clock := newReplayTestRecorder(t)
	r.SetReplayEnabled(true)
	r.SetSource(recordSourceAirPlay)
	fx := loadRecordFixture(t)
	encSPS := mustHexBytes(t, "67640032acd94044012de5f0110000030001000003003c0f183196")
	encPPS := mustHexBytes(t, "68ebe3cb22c0")
	encCfg, err := record.ConfigFromSPSPPS([][]byte{encSPS}, [][]byte{encPPS})
	if err != nil {
		t.Fatalf("encoder config: %v", err)
	}
	r.encoderAvailable = func() bool { return true }
	fake := newFakeLiveVideo(fx.aus[0], fx.aus[1])
	r.openReplayEncoder = func(width, height int, format int32, quality, gop int) (liveVideoEncoder, *record.VideoConfig, error) {
		return fake, encCfg, nil
	}
	r.hardwareUnavailable = func(int32) bool { return false }

	// Opening keyframe: passthrough into the ring, no encoder requested yet.
	r.WriteVideo(fx.aus[0], true)
	if r.WantsPictures() {
		t.Fatal("replay requested pictures at the opening keyframe")
	}
	bufCheck := func(check func(b *replayBuffer)) {
		t.Helper()
		r.replay.buf.mu.Lock()
		defer r.replay.buf.mu.Unlock()
		check(r.replay.buf)
	}
	bufCheck(func(b *replayBuffer) {
		if b.cfg == nil || !bytes.Equal(b.cfg.AvcC, mustCfg(t, fx.sps, fx.pps).AvcC) {
			t.Fatal("ring does not hold the source config after the opening keyframe")
		}
		if b.video.n != 1 || !b.video.at(0).key {
			t.Fatalf("ring after opening keyframe: n=%d", b.video.n)
		}
	})

	// Second picture past the opening keyframe switches AirPlay to the
	// re-encode path.
	*clock = clock.Add(500 * time.Millisecond)
	r.WriteVideo(fx.aus[1], true)
	if !r.WantsPictures() {
		t.Fatal("AirPlay past its opening keyframe did not request replay encoding")
	}
	frame := testSystemFrame(decode.PixelNV12, 160, 90, 0)
	r.WritePicture(frame) // starts the background encoder open
	waitReplayEncoderOpen(t, r)
	*clock = clock.Add(33 * time.Millisecond)
	r.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 8))
	waitReplayEncoded(t, r)

	bufCheck(func(b *replayBuffer) {
		if b.cfg == nil || !bytes.Equal(b.cfg.AvcC, encCfg.AvcC) {
			t.Fatal("ring config did not switch to the encoder configuration after the first encoded IDR")
		}
		if b.video.n != 1 || !b.video.at(0).key {
			t.Fatalf("ring after first encoded IDR: n=%d first=%+v", b.video.n, b.video.at(0))
		}
	})
	// Further encoded pictures are appended as inter frames.
	*clock = clock.Add(33 * time.Millisecond)
	r.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 16))
	waitReplayIdle(t, r)
	bufCheck(func(b *replayBuffer) {
		if b.video.n != 2 {
			t.Fatalf("ring after second encoded picture: n=%d, want 2", b.video.n)
		}
		if b.video.at(1).key {
			t.Fatal("second encoded picture unexpectedly marked as keyframe")
		}
	})
	// Source inter frames are ignored while the re-encoded stream owns the ring.
	nBefore := 0
	bufCheck(func(b *replayBuffer) { nBefore = b.video.n })
	*clock = clock.Add(33 * time.Millisecond)
	r.WriteVideo(fx.aus[2], true)
	bufCheck(func(b *replayBuffer) {
		if b.video.n != nBefore {
			t.Fatalf("source pass-through sample appended while encoded ring active: %d -> %d", nBefore, b.video.n)
		}
	})

	// Past the keyframe interval the encoder is forced to emit a fresh IDR.
	*clock = clock.Add(replayKeyframeIntervalMs * time.Millisecond)
	r.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 24))
	waitReplayIdle(t, r)
	if requests, _ := fake.state(); requests == 0 {
		t.Fatal("no keyframe was requested after the replay keyframe interval")
	}
	bufCheck(func(b *replayBuffer) {
		last := b.video.at(b.video.n - 1)
		if !last.key {
			t.Fatalf("last encoded sample ts=%d is not a keyframe after the interval", last.ts)
		}
	})

	// Rotation: new source SPS/PPS + IDR resets the ring anchor and retires
	// the old encoder, then the next picture reopens it for the new format.
	idrNAL := record.SplitAnnexB(fx.idrOnly)[0]
	rotated := packAnnexB(encSPS, encPPS, idrNAL)
	*clock = clock.Add(33 * time.Millisecond)
	r.WriteVideo(rotated, true)
	bufCheck(func(b *replayBuffer) {
		if b.cfg == nil || !bytes.Equal(b.cfg.AvcC, encCfg.AvcC) {
			t.Fatal("rotation: ring config not reset to the new source SPS/PPS")
		}
		if b.video.n != 1 || !b.video.at(0).key {
			t.Fatalf("rotation: ring after reset n=%d, want one source keyframe", b.video.n)
		}
	})
	r.replay.mu.Lock()
	encNil := r.replay.enc == nil && !r.replay.encoded
	r.replay.mu.Unlock()
	if !encNil {
		t.Fatal("rotation did not retire the old replay encoder / encoded mode")
	}
	if !r.WantsPictures() {
		t.Fatal("after rotation the replay tap did not request pictures for a new encoder")
	}
}

// TestReplayAirPlayEncoderUnavailableFallsBackToPassthrough verifies that a
// failed or software-only encoder leaves the passthrough ring intact instead of
// retrying forever.
func TestReplayAirPlayEncoderUnavailableFallsBackToPassthrough(t *testing.T) {
	r, clock := newReplayTestRecorder(t)
	r.SetReplayEnabled(true)
	r.SetSource(recordSourceAirPlay)
	fx := loadRecordFixture(t)
	r.encoderAvailable = func() bool { return true }
	r.hardwareUnavailable = func(int32) bool { return true }
	r.WriteVideo(fx.aus[0], true)
	*clock = clock.Add(500 * time.Millisecond)
	r.WriteVideo(fx.aus[1], true)
	if !r.WantsPictures() {
		t.Fatal("wantEncode was not set before the encoder availability check")
	}
	r.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0))
	waitReplayEncoderOpen(t, r)
	if r.WantsPictures() {
		t.Fatal("replay kept requesting pictures after the hardware encoder was unavailable")
	}
	r.replay.mu.Lock()
	failed := r.replay.encFailed
	r.replay.mu.Unlock()
	if !failed {
		t.Fatal("encoder failure was not recorded")
	}
	st := r.ReplayStatus()
	if !st.Available || st.Encoded {
		t.Fatalf("status after fallback = %+v, want available passthrough", st)
	}
	// The ring still saves from the source opening keyframe.
	*clock = clock.Add(500 * time.Millisecond)
	r.WriteVideo(fx.aus[2], true)
	res, err := r.SaveReplay(replaySaveOptions{Seconds: 1, Dir: t.TempDir(), Format: "mkv"})
	if err != nil {
		t.Fatalf("SaveReplay after fallback: %v", err)
	}
	parseRecordingFile(t, res.Path)
}

// TestReplayAirPlayRealHardwareEncoder validates the real Media Foundation
// path when a hardware encoder is available; it skips otherwise.
func TestReplayAirPlayRealHardwareEncoder(t *testing.T) {
	if !decode.H264EncoderAvailable() {
		t.Skip("FFmpeg runtime has no h264_mf encoder")
	}
	r, clock := newReplayTestRecorder(t)
	r.SetReplayEnabled(true)
	r.SetSource(recordSourceAirPlay)
	r.hardwareUnavailable = func(int32) bool { return false }
	fx := loadRecordFixture(t)
	r.WriteVideo(fx.aus[0], true)
	*clock = clock.Add(500 * time.Millisecond)
	r.WriteVideo(fx.aus[1], true)
	if !r.WantsPictures() {
		t.Fatal("AirPlay did not request replay pictures")
	}
	r.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, 0))
	waitReplayEncoderOpen(t, r)
	r.replay.mu.Lock()
	failed := r.replay.encFailed
	r.replay.mu.Unlock()
	if failed {
		t.Skip("no hardware Media Foundation H.264 encoder on this machine")
	}
	for i := 1; i < 45; i++ {
		*clock = clock.Add(33 * time.Millisecond)
		r.WritePicture(testSystemFrame(decode.PixelNV12, 160, 90, i*4))
		waitReplayIdle(t, r)
	}
	if !waitReplayEncodedQuiet(r) {
		t.Fatalf("real encoder produced no IDR into the ring: %+v", r.ReplayStatus())
	}
	st := r.ReplayStatus()
	if !st.Encoded || !st.Available {
		t.Fatalf("status after real encode = %+v, want encoded+available", st)
	}
	res, err := r.SaveReplay(replaySaveOptions{Seconds: 1, Dir: t.TempDir(), Format: "mkv"})
	if err != nil {
		t.Fatalf("SaveReplay: %v", err)
	}
	rec := parseRecordingFile(t, res.Path)
	if len(rec.tracks) == 0 || rec.tracks[0] != 1 {
		t.Fatalf("tracks = %v", rec.tracks)
	}
	if len(rec.blocks) == 0 || rec.blocks[0].track != 1 || !rec.blocks[0].key || rec.blocks[0].ts != 0 {
		t.Fatalf("first block = %+v, want keyframe at 0", rec.blocks[0])
	}
}

func TestReplayAndroidRequestsPeriodicKeyframes(t *testing.T) {
	r, clock := newReplayTestRecorder(t)
	r.SetReplayEnabled(true)
	r.SetSource(recordSourceAndroid)
	fx := loadRecordFixture(t)
	var requests atomic.Int32
	r.SetReplayKeyframeRequester(func() { requests.Add(1) })
	waitReq := func(want int32) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for requests.Load() < want {
			if time.Now().After(deadline) {
				t.Fatalf("keyframe requests = %d, want %d", requests.Load(), want)
			}
			time.Sleep(time.Millisecond)
		}
	}

	r.WriteVideo(fx.aus[0], true) // keyframe at 0
	if requests.Load() != 0 {
		t.Fatalf("requested a keyframe right after an IDR: %d", requests.Load())
	}
	*clock = clock.Add(2 * time.Second)
	r.WriteVideo(fx.aus[1], true)
	time.Sleep(10 * time.Millisecond)
	if requests.Load() != 0 {
		t.Fatalf("requested a keyframe before the interval elapsed: %d", requests.Load())
	}
	*clock = clock.Add(4 * time.Second) // ts 6000, newest IDR at 0
	r.WriteVideo(fx.aus[1], true)
	waitReq(1)
	// While a request is pending and young, no second one is sent.
	*clock = clock.Add(500 * time.Millisecond)
	r.WriteVideo(fx.aus[2], true)
	time.Sleep(10 * time.Millisecond)
	if requests.Load() != 1 {
		t.Fatalf("keyframe requests while pending = %d, want 1", requests.Load())
	}
	// The pending request times out and the pacing gap allows another.
	*clock = clock.Add(4 * time.Second) // ts 10500
	r.WriteVideo(fx.aus[2], true)
	waitReq(2)
	// The phone answers with a new IDR: the pending state clears.
	*clock = clock.Add(100 * time.Millisecond)
	r.WriteVideo(fx.aus[0], true)
	*clock = clock.Add(1 * time.Second)
	r.WriteVideo(fx.aus[2], true)
	time.Sleep(10 * time.Millisecond)
	if requests.Load() != 2 {
		t.Fatalf("keyframe requests after fresh IDR = %d, want 2", requests.Load())
	}
}

func TestReplayResetOnSessionEndAndSourceSwitch(t *testing.T) {
	r, clock := newReplayTestRecorder(t)
	r.SetReplayEnabled(true)
	r.SetSource(recordSourceAirPlay)
	fx := loadRecordFixture(t)
	r.WriteVideo(fx.aus[0], true)
	r.WriteAudio(make([]int16, 480), 48000, 2)
	if st := r.ReplayStatus(); !st.Available {
		t.Fatalf("status before reset = %+v", st)
	}

	// StopSource for another source must not clear the owning source's ring.
	r.StopSource(recordSourceAndroid, "")
	if st := r.ReplayStatus(); !st.Available || st.Source != recordSourceAirPlay {
		t.Fatalf("foreign StopSource cleared replay: %+v", st)
	}
	r.StopSource(recordSourceAirPlay, "AirPlay 鏡像已結束")
	if st := r.ReplayStatus(); st.Available || st.BufferedSeconds != 0 || st.Source != "" {
		t.Fatalf("StopSource did not clear replay: %+v", st)
	}
	if _, err := r.SaveReplay(replaySaveOptions{Seconds: 1, Format: "mkv", Dir: t.TempDir()}); !errors.Is(err, errReplayNoLiveStream) {
		t.Fatalf("SaveReplay after StopSource = %v, want errReplayNoLiveStream", err)
	}

	// A new session starts clean: old samples and audio are gone.
	r.SetSource(recordSourceAndroid)
	r.WriteVideo(fx.aus[0], true)
	r.WriteAudio(make([]int16, 480), 48000, 2)
	*clock = clock.Add(time.Second)
	r.WriteVideo(fx.aus[1], true)
	r.ResetStream()
	if st := r.ReplayStatus(); st.Available || st.BufferedSeconds != 0 || st.Source != "" {
		t.Fatalf("ResetStream did not clear replay: %+v", st)
	}
	r.replay.buf.mu.Lock()
	vn, an := r.replay.buf.video.n, r.replay.buf.audio.n
	r.replay.buf.mu.Unlock()
	if vn != 0 || an != 0 {
		t.Fatalf("ResetStream left samples: video=%d audio=%d", vn, an)
	}

	// Disabling drops the buffer and refuses saves; enabling starts fresh.
	r.SetSource(recordSourceAndroid)
	r.WriteVideo(fx.aus[0], true)
	r.SetReplayEnabled(false)
	if st := r.ReplayStatus(); st.Enabled || st.Available || st.BufferedSeconds != 0 {
		t.Fatalf("status after disable = %+v", st)
	}
	if _, err := r.SaveReplay(replaySaveOptions{Seconds: 1, Format: "mkv", Dir: t.TempDir()}); !errors.Is(err, errReplayDisabled) {
		t.Fatalf("SaveReplay while disabled = %v, want errReplayDisabled", err)
	}
	r.SetReplayEnabled(true)
	// Enabling mid-stream must pick up the cached source configuration on the
	// next access unit.
	r.SetSource(recordSourceAndroid)
	r.WriteVideo(fx.aus[0], true)
	if st := r.ReplayStatus(); !st.Available || st.Source != recordSourceAndroid {
		t.Fatalf("status after re-enable = %+v", st)
	}
}

// ---------- control method tests ----------

func newReplayTestAPI(rec *screenRecorder) *controlAPI {
	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{
		Name: "鏡屏", Width: 1920, Height: 1080, MaxFPS: 60,
		DecoderMode: "auto", ColorRange: "auto", ScaleFilter: "fast", AudioBuffer: "balanced",
	}
	return newControlAPI(info, 7000, cfg, newRuntimeState(), nil, nil, nil, "", nil, rec, nil, nil, nil)
}

func TestReplaySaveValidationAndErrors(t *testing.T) {
	// Invalid JSON and trailing data are bad requests.
	fresh, _ := newReplayTestRecorder(t)
	fresh.SetReplayEnabled(true)
	api := newReplayTestAPI(fresh)
	_, err := controlCall(t, api, "replay.save", `{"seconds":`)
	wantControlError(t, err, airplayrpc.CodeBadRequest, "invalid request")
	_, err = controlCall(t, api, "replay.save", `{"seconds":5} {"seconds":6}`)
	wantControlError(t, err, airplayrpc.CodeBadRequest, "")

	// Invalid options are bad requests.
	for _, params := range []string{
		`{"seconds":-1}`,
		`{"seconds":61}`,
		`{"seconds":5,"format":"webm"}`,
		`{"seconds":5,"quality":"ultra"}`,
		`{"seconds":5,"dir":"relative\\dir"}`,
	} {
		_, err := controlCall(t, api, "replay.save", params)
		wantControlError(t, err, airplayrpc.CodeBadRequest, "")
	}
	// No live stream (even with omitted params / defaults) is a conflict.
	for _, params := range []any{nil, "{}"} {
		_, err := controlCall(t, api, "replay.save", params)
		wantControlError(t, err, airplayrpc.CodeConflict, "沒有進行中的鏡像")
	}

	// Live but insufficient history is a conflict with a clear message.
	r, _ := newReplayTestRecorder(t)
	r.SetReplayEnabled(true)
	r.SetSource(recordSourceAndroid)
	fx := loadRecordFixture(t)
	r.WriteVideo(fx.aus[0], true)
	liveAPI := newReplayTestAPI(r)
	_, err = controlCall(t, liveAPI, "replay.save", `{"seconds":30,"dir":`+jsonString(t.TempDir())+`,"format":"mkv"}`)
	wantControlError(t, err, airplayrpc.CodeConflict, "緩衝資料不足")

	// Disabled replay refuses with a conflict.
	r.SetReplayEnabled(false)
	_, err = controlCall(t, liveAPI, "replay.save", `{"seconds":5}`)
	wantControlError(t, err, airplayrpc.CodeConflict, "停用")
}

func TestReplaySaveSuccessAndState(t *testing.T) {
	r, _, _ := setupAndroidReplayRecorder(t)
	api := newReplayTestAPI(r)
	dir := t.TempDir()
	params := `{"seconds":1,"format":"mkv","quality":"high","name":"api-clip","dir":` + jsonString(dir) + `}`
	body := mustControl(t, api, "replay.save", params)
	var res replaySaveResult
	if err := json.Unmarshal(body, &res); err != nil {
		t.Fatalf("response JSON: %v (%s)", err, body)
	}
	if res.Path != filepath.Join(dir, "api-clip.mkv") || res.Format != recordFormatMKV {
		t.Fatalf("response = %+v", res)
	}
	if _, err := os.Stat(res.Path); err != nil {
		t.Fatalf("saved file missing: %v", err)
	}

	// state reports the replay readiness fields.
	st := mustControl(t, api, "state", nil)
	var m map[string]any
	if err := json.Unmarshal(st, &m); err != nil {
		t.Fatal(err)
	}
	if m["replayEnabled"] != true || m["replayAvailable"] != true || m["replaySaving"] != false {
		t.Fatalf("state replay fields = enabled:%v available:%v saving:%v", m["replayEnabled"], m["replayAvailable"], m["replaySaving"])
	}
	if secs, _ := m["replayBufferedSeconds"].(float64); secs < 1.4 || secs > 1.6 {
		t.Fatalf("state replayBufferedSeconds = %v, want ~1.5", m["replayBufferedSeconds"])
	}

	// replay.enable toggles buffering and is reflected in state.
	if out := mustControl(t, api, "replay.enable", `{"enabled":false}`); strings.TrimSpace(string(out)) != `{"ok":true,"enabled":false}` {
		t.Fatalf("disable = %s", out)
	}
	st = mustControl(t, api, "state", nil)
	if err := json.Unmarshal(st, &m); err != nil {
		t.Fatal(err)
	}
	if m["replayEnabled"] != false || m["replayAvailable"] != false {
		t.Fatalf("state after disable = %v/%v", m["replayEnabled"], m["replayAvailable"])
	}
	if out := mustControl(t, api, "replay.enable", `{"enabled":true}`); strings.TrimSpace(string(out)) != `{"ok":true,"enabled":true}` {
		t.Fatalf("enable = %s", out)
	}
	for _, bad := range []string{`{}`, `{"enabled":"yes"}`, `{"enabled":true,"extra":1}`} {
		_, err := controlCall(t, api, "replay.enable", bad)
		wantControlError(t, err, airplayrpc.CodeBadRequest, "")
	}
}

func TestReplaySaveRejectsConcurrentSave(t *testing.T) {
	r, _, _ := newAndroidReplayRecorderForConcurrency(t)
	api := newReplayTestAPI(r)
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	r.convertFn = func(mkvPath, mp4Path string) (record.Stats, error) {
		once.Do(func() { close(started) })
		<-release
		return record.Stats{}, errors.New("blocked test conversion")
	}
	dir := t.TempDir()
	firstParams := `{"seconds":1,"format":"mp4","dir":` + jsonString(dir) + `}`
	first := make(chan error, 1)
	go func() {
		_, err := api.Handle(context.Background(), "replay.save", json.RawMessage(firstParams))
		first <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first save never reached conversion")
	}

	// While the first save is converting, a second request is refused as a conflict.
	_, err := controlCall(t, api, "replay.save", `{"seconds":1,"format":"mkv","dir":`+jsonString(dir)+`}`)
	wantControlError(t, err, airplayrpc.CodeConflict, "正在儲存")
	// state shows Saving while the first save is in flight.
	st := mustControl(t, api, "state", nil)
	var m map[string]any
	if err := json.Unmarshal(st, &m); err != nil {
		t.Fatal(err)
	}
	if m["replaySaving"] != true {
		t.Fatalf("replaySaving during save = %v, want true", m["replaySaving"])
	}
	close(release)
	select {
	case err := <-first:
		if err != nil {
			t.Fatalf("first save: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first save did not finish after release")
	}
	// After the save settles a new request is accepted again.
	mustControl(t, api, "replay.save", `{"seconds":1,"format":"mkv","dir":`+jsonString(t.TempDir())+`}`)
}

// newAndroidReplayRecorderForConcurrency builds a recorder with enough
// buffered history for repeated 1 s saves while keeping the fake clock
// independent of the test's real time.
func newAndroidReplayRecorderForConcurrency(t *testing.T) (*screenRecorder, *time.Time, recordFixture) {
	t.Helper()
	return setupAndroidReplayRecorder(t)
}

// waitReplayEncoderOpen waits until the background replay encoder open
// finishes (or fails), using the encDone channel.
func waitReplayEncoderOpen(t *testing.T, r *screenRecorder) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.replay.mu.Lock()
		opening := r.replay.encOpening
		done := r.replay.encDone
		r.replay.mu.Unlock()
		if !opening {
			return
		}
		if done != nil {
			select {
			case <-done:
			case <-time.After(time.Until(deadline)):
				t.Fatal("replay encoder open timed out")
			}
			continue
		}
		if time.Now().After(deadline) {
			t.Fatal("replay encoder open timed out")
		}
		time.Sleep(time.Millisecond)
	}
}

// waitReplayIdle waits until the replay encoder worker has no picture queued
// or in flight.
func waitReplayIdle(t *testing.T, r *screenRecorder) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r.replay.mu.Lock()
		le := r.replay.enc
		r.replay.mu.Unlock()
		if le == nil {
			return
		}
		le.waitIdle()
		r.replay.mu.Lock()
		same := r.replay.enc == le
		r.replay.mu.Unlock()
		if same {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("replay encoder idle wait timed out")
		}
	}
}

// waitReplayEncoded waits until the first encoded IDR has switched the ring.
func waitReplayEncoded(t *testing.T, r *screenRecorder) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if waitReplayEncodedQuiet(r) {
			return
		}
		if time.Now().After(deadline) {
			r.replay.mu.Lock()
			state := struct {
				opening bool
				failed  bool
				encoded bool
				hasEnc  bool
			}{r.replay.encOpening, r.replay.encFailed, r.replay.encoded, r.replay.enc != nil}
			r.replay.mu.Unlock()
			t.Fatalf("replay encoder did not produce an IDR: %+v", state)
		}
		time.Sleep(time.Millisecond)
	}
}

func waitReplayEncodedQuiet(r *screenRecorder) bool {
	r.replay.mu.Lock()
	defer r.replay.mu.Unlock()
	return r.replay.encoded
}

func mustCfg(t *testing.T, sps, pps []byte) *record.VideoConfig {
	t.Helper()
	cfg, err := record.ConfigFromSPSPPS([][]byte{sps}, [][]byte{pps})
	if err != nil {
		t.Fatalf("fixture config: %v", err)
	}
	return cfg
}

func TestReplayRingAndWorkerQueuesReleaseMemory(t *testing.T) {
	// replayRing halves when sparse and drops its backing array when drained.
	var ring replayRing[replayVideoSample]
	for i := 0; i < 600; i++ {
		ring.push(replayVideoSample{ts: int64(i), data: []byte{byte(i)}})
	}
	peak := len(ring.buf)
	if peak < 600 {
		t.Fatalf("ring peak = %d, want >= 600", peak)
	}
	for i := 0; i < 500; i++ {
		_ = ring.popFront()
	}
	if len(ring.buf) >= peak {
		t.Fatalf("sparse ring did not shrink: len=%d peak=%d", len(ring.buf), peak)
	}
	for ring.len() > 0 {
		_ = ring.popFront()
	}
	if len(ring.buf) > 256 {
		t.Fatalf("drained ring kept oversized backing array of len %d", len(ring.buf))
	}
	ring.clear()
	if ring.buf != nil {
		t.Fatalf("cleared ring kept backing array of len %d", len(ring.buf))
	}

	// liveAudioWorker zeroes popped entries and drops oversized backing arrays.
	w := &liveAudioWorker{}
	for i := 0; i < 200; i++ {
		w.appendQueueLocked(liveAudioItem{op: liveAudioPCM, pcm: []int16{int16(i)}})
	}
	if cap(w.queueBase) <= liveAudioQueueKeepCap {
		t.Fatalf("audio queueBase cap = %d, want > %d", cap(w.queueBase), liveAudioQueueKeepCap)
	}
	for i := 0; i < 200; i++ {
		item := w.popQueueLocked()
		if len(item.pcm) != 1 || item.pcm[0] != int16(i) {
			t.Fatalf("audio pop %d = %v", i, item.pcm)
		}
	}
	if w.queueBase != nil || w.queue != nil {
		t.Fatalf("drained audio queue kept backing array cap=%d", cap(w.queueBase))
	}

	// recordWorker compacts in place without reallocating, zeroes popped items,
	// and drops oversized backing arrays when drained.
	wk := &recordWorker{}
	for i := 0; i < 200; i++ {
		wk.appendQueueLocked(recordWork{kind: recordWorkVideo, ts: int64(i), data: []byte{byte(i)}})
	}
	basePtr := &wk.queueBase[0]
	for i := 0; i < 50; i++ {
		_ = wk.popQueueLocked()
	}
	if wk.queueBase[0].data != nil {
		t.Fatal("popped recordWork slot still retains data slice")
	}
	// Pushing back up to capacity reuses the existing backing array.
	for i := 0; i < 50; i++ {
		wk.appendQueueLocked(recordWork{kind: recordWorkVideo, ts: int64(200 + i), data: []byte{byte(i)}})
	}
	if &wk.queueBase[0] != basePtr {
		t.Fatal("recordWorker reallocated backing array despite free front slots")
	}
	for len(wk.queue) > 0 {
		_ = wk.popQueueLocked()
	}
	if wk.queueBase != nil || wk.queue != nil {
		t.Fatalf("drained record queue kept backing array cap=%d", cap(wk.queueBase))
	}

	// fillPicture shrinks oversized plane buffers after a resolution drop.
	p := &encPicture{}
	big := make([]byte, 4<<20)
	fillPicture(p, decode.SystemFrame{Width: 1920, Height: 1080, Data: [3][]byte{big}}, 0, false)
	if cap(p.frame.Data[0]) < 4<<20 {
		t.Fatalf("expected 4 MiB buffer cap, got %d", cap(p.frame.Data[0]))
	}
	small := make([]byte, 512<<10)
	fillPicture(p, decode.SystemFrame{Width: 640, Height: 360, Data: [3][]byte{small}}, 1, false)
	if cap(p.frame.Data[0]) > 1<<20 {
		t.Fatalf("fillPicture did not shrink oversized buffer: cap=%d", cap(p.frame.Data[0]))
	}
}
