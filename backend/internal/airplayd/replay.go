package airplayd

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/recname"
	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

// Instant replay keeps the last part of the live mirror stream in memory and
// saves it on demand as a normal recording file.
//
// The ring stores H.264 access units in the length-prefixed AVC form plus
// 48 kHz stereo 16-bit PCM audio. Both tracks share one wall-clock timeline,
// audio is aligned to the anchor keyframe by trimming and rebasing its chunks,
// and the save path writes a normal Matroska work file with record.Writer and
// converts it to fast-start MP4 through convertRecordingToMP4 exactly like a
// screen recording does.
//
// Sources and encoding tradeoff:
//   - Android (scrcpy) sends periodic keyframes on its own, so its access units
//     are copied into the ring unchanged (passthrough, no encoding cost). While
//     replay is enabled the tap asks the phone for a fresh keyframe at most
//     every replayAndroidKeyframeIntervalMs so the ring always holds a recent
//     IDR anchor for short windows.
//   - AirPlay sends an IDR only when mirroring starts or the picture format
//     changes. A ring holding only passthrough samples would lose its only
//     keyframe after the opening one aged out, so an AirPlay stream past its
//     opening keyframe is re-encoded from the decoded pictures with the
//     hardware Media Foundation H.264 encoder, forcing an IDR every
//     replayKeyframeIntervalMs. The encoder is opened only while an AirPlay
//     session is live and replay is enabled. This is the deliberate cost of
//     instant replay on AirPlay: a real recent IDR anchor cannot exist without
//     encoding in real time, because the decoded pictures are not retained.
//     The software encoder fallback is skipped (it reserves hundreds of
//     megabytes) and the tap falls back to the passthrough ring, whose opening
//     keyframe still serves windows that start at the session's beginning.
//     When no hardware encoder is available, or replay is disabled (for
//     example through replay.enable), no encoding runs at all.
//
// Memory is bounded twice: by the retention window (the configured maximum
// span plus one keyframe of slack) and by a payload byte cap. Samples are
// stored as immutable byte slices; the save path copies only slice headers
// under the ring lock and does its file I/O after releasing it, so capture and
// the frame sink are never blocked behind a disk or encoder.
const (
	replayMinSeconds     = 1
	replayMaxSeconds     = 60
	replayDefaultSeconds = 30

	// replayDefaultMaxSpan is how much history the ring advertises (the
	// longest save window). The ring retains one keyframe slack beyond it so a
	// window that starts just after a keyframe still finds its anchor.
	replayDefaultMaxSpan = 60 * time.Second
	// replayDefaultMaxBytes bounds the buffered payload (video + audio). At
	// typical mirror bitrates this holds a full 60 seconds and more; a 4K
	// stream at a very high bitrate is capped by bytes instead of time.
	replayDefaultMaxBytes = 128 << 20
	// replayAnchorSlack is how far before the requested window start the
	// anchor keyframe may lie (and how much shorter than requested the
	// buffered history may be, capped at half the requested window). It
	// matches the Android keyframe interval.
	replayAnchorSlack = 5 * time.Second

	// replayKeyframeIntervalMs is the forced IDR spacing of the re-encoded
	// AirPlay ring stream. Two seconds keeps the anchor close to the window
	// start without spending much bitrate on keyframes.
	replayKeyframeIntervalMs = 2000
	// replayEncoderGOP is the nominal encoder GOP in frames (2 s at 60 fps);
	// keyframes are also forced explicitly by wall-clock time.
	replayEncoderGOP = 120

	// replayAndroidKeyframeIntervalMs is how old the newest Android keyframe
	// may get before the tap asks scrcpy for a fresh one (scrcpy's own
	// interval is 10 s). Every request restarts the phone's video encoder, so
	// requests are paced by replayAndroidKeyframeRequestGap.
	replayAndroidKeyframeIntervalMs = 5000
	replayAndroidKeyframeRequestGap = 4 * time.Second
	replayAndroidKeyframeReqTimeout = 2 * time.Second

	// replayAudioBytesPerMs is 48 kHz * 2 channels * 2 bytes per sample,
	// the bytes one millisecond of PCM occupies.
	replayAudioBytesPerMs = 48000 / 1000 * 2 * 2
)

// Errors returned by the replay API. They wrap sentinels so the control layer can
// pick an RPC error code without string matching.
var (
	errReplayInvalidInput = errors.New("即時重播選項無效")
	errReplayDisabled     = errors.New("即時重播已停用")
	errReplayNoLiveStream = errors.New("目前沒有進行中的鏡像，無法儲存即時重播")
	errReplayNotEnough    = errors.New("緩衝資料不足，無法儲存即時重播")
	errReplayBusy         = errors.New("已有即時重播片段正在儲存，請稍候")
	errReplayUnavailable  = errors.New("即時重播不可用")
)

// replaySaveOptions are the replay.save options, already decoded.
type replaySaveOptions struct {
	Seconds int
	Dir     string
	Format  string
	Quality string
	Name    string
}

// replaySaveResult is the replay.save response. Path is always the
// final playable file; Format is what was actually produced (an MP4 whose
// conversion failed falls back to the Matroska file with a Note).
type replaySaveResult struct {
	Path            string  `json:"path"`
	Format          string  `json:"format,omitempty"`
	DurationSeconds float64 `json:"durationSeconds,omitempty"`
	Bytes           uint64  `json:"bytes,omitempty"`
	Note            string  `json:"note,omitempty"`
}

// replayStatus is the replay half of state.
type replayStatus struct {
	Enabled         bool
	Available       bool
	BufferedSeconds float64
	Saving          bool
	Source          string
	Bytes           int
	Encoded         bool
}

// ---------- ring buffer ----------

type replayVideoSample struct {
	ts   int64  // replay timeline, milliseconds
	key  bool   // IDR sample (keyframe)
	data []byte // AVCC sample; immutable once pushed
}

type replayAudioSample struct {
	ts  int64  // replay timeline, milliseconds
	pcm []byte // interleaved s16le 48 kHz stereo; immutable once pushed
}

// replayRing is a growable circular queue. It zeroes evicted slots so popped
// payloads can be collected; slots are indexed oldest first.
type replayRing[T any] struct {
	buf  []T
	head int
	n    int
}

func (r *replayRing[T]) len() int { return r.n }

func (r *replayRing[T]) at(i int) *T {
	return &r.buf[(r.head+i)%len(r.buf)]
}

func (r *replayRing[T]) push(v T) {
	if r.n == len(r.buf) {
		if len(r.buf) == 0 {
			r.buf = make([]T, 16)
		} else {
			next := make([]T, len(r.buf)*2)
			for i := 0; i < r.n; i++ {
				next[i] = *r.at(i)
			}
			r.buf = next
			r.head = 0
		}
	}
	r.buf[(r.head+r.n)%len(r.buf)] = v
	r.n++
}

func (r *replayRing[T]) popFront() T {
	var zero T
	v := r.buf[r.head]
	r.buf[r.head] = zero
	r.head = (r.head + 1) % len(r.buf)
	r.n--
	if r.n == 0 {
		r.head = 0
		if len(r.buf) > 256 {
			r.buf = nil
		}
		return v
	}
	if len(r.buf) > 256 && r.n <= len(r.buf)/4 {
		next := make([]T, len(r.buf)/2)
		for i := 0; i < r.n; i++ {
			next[i] = *r.at(i)
		}
		r.buf = next
		r.head = 0
	}
	return v
}

func (r *replayRing[T]) clear() {
	for i := 0; i < r.n; i++ {
		*r.at(i) = *new(T)
	}
	r.buf = nil
	r.head, r.n = 0, 0
}

// replaySelection is a consistent snapshot of the samples that make up one
// clipped replay. Video keeps its absolute replay timestamps; audio is already
// trimmed to the clip and rebased so the first sample lands at 0 ms.
type replaySelection struct {
	source     string
	cfg        *record.VideoConfig
	anchorTS   int64
	endTS      int64
	durationMs int64
	encoded    bool
	video      []replayVideoSample
	audio      []replayAudioSample
}

// replayBuffer holds the last bounded seconds of video and audio. It is safe
// for concurrent use; locked sections only append or copy slice headers,
// never payload bytes.
type replayBuffer struct {
	mu sync.Mutex

	maxSpan     time.Duration // longest history advertised and selectable
	keepSpan    time.Duration // maxSpan + anchorSlack retention
	maxBytes    int           // payload byte cap for both tracks together
	anchorSlack time.Duration

	video replayRing[replayVideoSample]
	audio replayRing[replayAudioSample]
	bytes int

	cfg    *record.VideoConfig
	source string
	base   time.Time // replay timeline origin (first sample after Reset)

	lastVideoTS int64
	lastAudioTS int64
}

func newReplayBuffer(maxSpan time.Duration, maxBytes int, anchorSlack time.Duration) *replayBuffer {
	if maxSpan <= 0 {
		maxSpan = replayDefaultMaxSpan
	}
	if maxBytes <= 0 {
		maxBytes = replayDefaultMaxBytes
	}
	if anchorSlack < 0 {
		anchorSlack = 0
	}
	return &replayBuffer{
		maxSpan:     maxSpan,
		keepSpan:    maxSpan + anchorSlack,
		maxBytes:    maxBytes,
		anchorSlack: anchorSlack,
	}
}

// freeOSMemoryPending coalesces background debug.FreeOSMemory calls after a
// large replay buffer reset so Windows reclaims freed pages promptly without
// overlapping calls.
var freeOSMemoryPending atomic.Bool

const replayFreeOSMemoryThreshold = 8 << 20

func maybeFreeOSMemory(dropped int) {
	if dropped < replayFreeOSMemoryThreshold {
		return
	}
	if !freeOSMemoryPending.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer freeOSMemoryPending.Store(false)
		debug.FreeOSMemory()
	}()
}

// Reset drops every buffered sample and the stream configuration. The
// timeline origin restarts with the next sample.
func (b *replayBuffer) Reset() {
	b.mu.Lock()
	dropped := b.bytes
	b.video.clear()
	b.audio.clear()
	b.bytes = 0
	b.cfg = nil
	b.source = ""
	b.base = time.Time{}
	b.lastVideoTS, b.lastAudioTS = 0, 0
	b.mu.Unlock()
	maybeFreeOSMemory(dropped)
}

// SetSource records which live source produced the buffered samples; it is
// used for the {source} name placeholder and the no-live-session check.
func (b *replayBuffer) SetSource(source string) {
	b.mu.Lock()
	b.source = source
	b.mu.Unlock()
}

// ResetVideoConfig replaces the video decoder configuration and drops every
// buffered video sample: samples encoded under another SPS/PPS (a rotation, a
// resize or a switch between the source and re-encoded stream) cannot share a
// Matroska track, and the anchor must restart with the new configuration.
// Audio is independent of the video configuration and is kept.
func (b *replayBuffer) ResetVideoConfig(cfg *record.VideoConfig) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.video.n > 0 {
		s := b.video.popFront()
		b.bytes -= len(s.data)
	}
	b.video.clear()
	if cfg == nil {
		b.cfg = nil
		return
	}
	b.cfg = &record.VideoConfig{
		Width:  cfg.Width,
		Height: cfg.Height,
		AvcC:   append([]byte(nil), cfg.AvcC...),
	}
}

// HasVideoConfig reports whether a video configuration is currently set.
func (b *replayBuffer) HasVideoConfig() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cfg != nil
}

// TS returns the current replay timeline position in milliseconds, starting
// the timeline at now when this is the first call after Reset.
func (b *replayBuffer) TS(now time.Time) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tsLocked(now)
}

func (b *replayBuffer) tsLocked(now time.Time) int64 {
	if b.base.IsZero() {
		b.base = now
		return 0
	}
	ts := now.Sub(b.base).Milliseconds()
	if ts < 0 {
		return 0
	}
	return ts
}

// PushVideo stores one AVCC sample at the current wall-clock time, taking
// ownership of sample. It returns the timeline timestamp the sample received.
func (b *replayBuffer) PushVideo(now time.Time, sample []byte, key bool) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pushVideoLocked(b.tsLocked(now), sample, key)
}

// PushVideoTS stores one AVCC sample at an explicit timeline timestamp, used
// by the re-encode path whose encoder packets carry the timestamp of the
// picture they came from. It takes ownership of sample.
func (b *replayBuffer) PushVideoTS(ts int64, sample []byte, key bool) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pushVideoLocked(ts, sample, key)
}

func (b *replayBuffer) pushVideoLocked(ts int64, sample []byte, key bool) int64 {
	if len(sample) == 0 || len(sample) > b.maxBytes {
		return ts
	}
	if ts < b.lastVideoTS {
		ts = b.lastVideoTS
	}
	if ts < 0 {
		ts = 0
	}
	b.video.push(replayVideoSample{ts: ts, key: key, data: sample})
	b.bytes += len(sample)
	if ts > b.lastVideoTS {
		b.lastVideoTS = ts
	}
	b.evictLocked(b.newestLocked())
	return ts
}

// PushAudio stores one chunk of interleaved s16le 48 kHz stereo PCM at the
// current wall-clock time, taking ownership of pcm.
func (b *replayBuffer) PushAudio(now time.Time, pcm []byte) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pushAudioLocked(b.tsLocked(now), pcm)
}

// PushAudioTS is PushAudio at an explicit timeline timestamp.
func (b *replayBuffer) PushAudioTS(ts int64, pcm []byte) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pushAudioLocked(ts, pcm)
}

func (b *replayBuffer) pushAudioLocked(ts int64, pcm []byte) int64 {
	if len(pcm) < 4 || len(pcm) > b.maxBytes {
		return ts
	}
	if ts < b.lastAudioTS {
		ts = b.lastAudioTS
	}
	if ts < 0 {
		ts = 0
	}
	b.audio.push(replayAudioSample{ts: ts, pcm: pcm})
	b.bytes += len(pcm)
	if ts > b.lastAudioTS {
		b.lastAudioTS = ts
	}
	b.evictLocked(b.newestLocked())
	return ts
}

func (b *replayBuffer) newestLocked() int64 {
	if b.lastAudioTS > b.lastVideoTS {
		return b.lastAudioTS
	}
	return b.lastVideoTS
}

func audioChunkMs(pcm []byte) int64 {
	return int64(len(pcm)) / replayAudioBytesPerMs
}

// pruneVideoFrontLocked drops video samples before the first keyframe: a clip
// must open on an IDR, so leading inter frames can never be saved. If no
// keyframe remains the whole video ring is dropped.
func (b *replayBuffer) pruneVideoFrontLocked() {
	for b.video.n > 0 && !b.video.at(0).key {
		s := b.video.popFront()
		b.bytes -= len(s.data)
	}
}

// evictLocked enforces the time and byte caps. The caller holds b.mu.
func (b *replayBuffer) evictLocked(newest int64) {
	keepFrom := newest - int64(b.keepSpan/time.Millisecond)
	for b.video.n > 0 && b.video.at(0).ts < keepFrom {
		s := b.video.popFront()
		b.bytes -= len(s.data)
	}
	for b.audio.n > 0 {
		a := b.audio.at(0)
		if a.ts+audioChunkMs(a.pcm) > keepFrom {
			break
		}
		popped := b.audio.popFront()
		b.bytes -= len(popped.pcm)
	}
	b.pruneVideoFrontLocked()
	for b.bytes > b.maxBytes && (b.video.n > 0 || b.audio.n > 0) {
		dropVideo := b.video.n > 0 && (b.audio.n == 0 || b.video.at(0).ts <= b.audio.at(0).ts)
		if dropVideo {
			s := b.video.popFront()
			b.bytes -= len(s.data)
			b.pruneVideoFrontLocked()
		} else {
			a := b.audio.popFront()
			b.bytes -= len(a.pcm)
		}
	}
}

// status returns the saveable video state: whether a configuration and at
// least one anchorable frame exist, the duration since the earliest available
// keyframe (clamped to maxSpan), and the buffered payload bytes.
func (b *replayBuffer) status() (available bool, bufferedMs int64, bytes int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cfg == nil || b.video.n == 0 || b.source == "" {
		return false, 0, b.bytes
	}
	first := b.video.at(0)
	last := b.video.at(b.video.n - 1)
	span := last.ts - first.ts
	if span < 0 {
		span = 0
	}
	if maxMs := int64(b.maxSpan / time.Millisecond); span > maxMs {
		span = maxMs
	}
	return true, span, b.bytes
}

// Select snapshots the last seconds of the buffer, trimmed to start at the
// latest keyframe at or just before the window start. The returned slices are
// copies of the ring headers; the payload buffers are immutable and stay alive
// through the selection even if the ring evicts them afterwards. The caller
// must NOT hold b.mu.
func (b *replayBuffer) Select(seconds int) (replaySelection, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.source == "" {
		return replaySelection{}, errReplayNoLiveStream
	}
	firstKey := 0
	for firstKey < b.video.n && !b.video.at(firstKey).key {
		firstKey++
	}
	if b.cfg == nil || firstKey >= b.video.n {
		return replaySelection{}, fmt.Errorf("%w：尚無可用的畫面", errReplayNotEnough)
	}
	endTS := b.video.at(b.video.n - 1).ts
	earliestTS := b.video.at(firstKey).ts
	availableMs := endTS - earliestTS
	requestedMs := int64(seconds) * 1000
	slackMs := int64(b.anchorSlack / time.Millisecond)
	// The anchor slack covers the keyframe interval between the window start
	// and the keyframe before it, never more than half the requested window:
	// asking for 1 s right after the first frame must not succeed just because
	// the keyframe interval is 5 s.
	if half := requestedMs / 2; slackMs > half {
		slackMs = half
	}
	if availableMs+slackMs < requestedMs {
		return replaySelection{}, fmt.Errorf("%w：目前只有 %.1f 秒，需要 %d 秒",
			errReplayNotEnough, float64(availableMs)/1000, seconds)
	}
	windowStart := endTS - requestedMs
	if windowStart < earliestTS {
		windowStart = earliestTS
	}
	anchorIdx := firstKey
	for i := firstKey; i < b.video.n; i++ {
		s := b.video.at(i)
		if s.key && s.ts <= windowStart {
			anchorIdx = i
		}
	}
	anchor := *b.video.at(anchorIdx)
	anchorTS := anchor.ts

	video := make([]replayVideoSample, 0, b.video.n-anchorIdx)
	for i := anchorIdx; i < b.video.n; i++ {
		video = append(video, *b.video.at(i))
	}

	var audio []replayAudioSample
	for i := 0; i < b.audio.n; i++ {
		a := *b.audio.at(i)
		start := a.ts
		end := a.ts + audioChunkMs(a.pcm)
		if end <= anchorTS {
			continue
		}
		if start >= endTS {
			break
		}
		sStart, sEnd := start, end
		if sStart < anchorTS {
			sStart = anchorTS
		}
		if sEnd > endTS {
			sEnd = endTS
		}
		if sEnd <= sStart {
			continue
		}
		from := int((sStart - start) * replayAudioBytesPerMs)
		to := int((sEnd - start) * replayAudioBytesPerMs)
		if from < 0 {
			from = 0
		}
		if to > len(a.pcm) {
			to = len(a.pcm)
		}
		if to <= from {
			continue
		}
		audio = append(audio, replayAudioSample{
			ts:  sStart - anchorTS,
			pcm: a.pcm[from:to],
		})
	}

	cfg := &record.VideoConfig{
		Width:  b.cfg.Width,
		Height: b.cfg.Height,
		AvcC:   append([]byte(nil), b.cfg.AvcC...),
	}
	return replaySelection{
		source:     b.source,
		cfg:        cfg,
		anchorTS:   anchorTS,
		endTS:      endTS,
		durationMs: endTS - anchorTS,
		video:      video,
		audio:      audio,
	}, nil
}

// ---------- replay tap ----------

// replayTap wires the replay buffer to the screen recorder: it receives the
// live access units and audio, drives the re-encode path for AirPlay, asks
// Android for periodic keyframes and owns the save operation.
type replayTap struct {
	rec     *screenRecorder
	enabled atomic.Bool
	buf     *replayBuffer

	// requestKeyframe asks the Android session for a fresh keyframe. Nil when
	// no Android session exists. Set before the first frame.
	requestKeyframe func()

	mu           sync.Mutex
	source       string
	sourceCfg    *record.VideoConfig // latest SPS/PPS of the source stream
	wantEncode   bool
	encFailed    bool
	encoded      bool // ring currently fed by re-encoded samples
	enc          *liveEncoder
	encCfg       *record.VideoConfig
	encodedCfg   *record.VideoConfig // config the encoded ring samples were produced with
	encW, encH   int
	openW, openH int
	openFormat   int32
	openQuality  int
	encOpening   bool
	encGen       uint64
	encDone      chan struct{}
	firstCapture bool
	keyPending   bool
	lastKeyTS    int64
	lastEncTS    int64
	lastPicTS    int64
	qualityPref  string

	// Android passthrough keyframe pacing.
	haveSrcKey    bool
	lastSrcKeyTS  int64
	keyReqPending bool
	lastKeyReqAt  time.Time

	// nals is the SplitAnnexBInto scratch for WriteVideo, reused under mu.
	nals [][]byte
}

func newReplayTap(rec *screenRecorder) *replayTap {
	return &replayTap{
		rec:         rec,
		buf:         newReplayBuffer(replayDefaultMaxSpan, replayDefaultMaxBytes, replayAnchorSlack),
		qualityPref: recordQualityHigh,
	}
}

func cloneVideoConfig(cfg *record.VideoConfig) *record.VideoConfig {
	if cfg == nil {
		return nil
	}
	return &record.VideoConfig{
		Width:  cfg.Width,
		Height: cfg.Height,
		AvcC:   append([]byte(nil), cfg.AvcC...),
	}
}

func sameVideoConfig(a, b *record.VideoConfig) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Width == b.Width && a.Height == b.Height && bytes.Equal(a.AvcC, b.AvcC)
}

// resetLocked drops the buffered stream state and retires any encoder. The
// caller holds t.mu. The buffer source is left to the caller so a reset can be
// followed by SetSource without a window in which old samples look live.
func (t *replayTap) resetLocked() {
	t.retireEncoderLocked()
	t.sourceCfg = nil
	t.wantEncode = false
	t.encFailed = false
	t.encoded = false
	t.encodedCfg = nil
	t.lastKeyTS = 0
	t.lastEncTS = 0
	t.lastPicTS = 0
	t.haveSrcKey = false
	t.lastSrcKeyTS = 0
	t.keyReqPending = false
	t.lastKeyReqAt = time.Time{}
	t.nals = nil
	t.buf.Reset()
}

// retireEncoderLocked detaches the encoder worker; the worker finishes the
// picture in flight and closes the native encoder on its own goroutine. The
// caller holds t.mu.
func (t *replayTap) retireEncoderLocked() {
	t.encGen++
	t.encOpening = false
	t.encCfg = nil
	t.encW, t.encH = 0, 0
	t.openW, t.openH = 0, 0
	t.openFormat = 0
	t.firstCapture = true
	t.keyPending = false
	if t.enc != nil {
		t.enc.stop()
		t.enc = nil
	}
}

// Reset runs at a media-ownership boundary (ResetStream): every sample and
// the encoder belong to the old stream.
func (t *replayTap) Reset() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.resetLocked()
	t.source = ""
	t.mu.Unlock()
}

// SourceEnded drops the buffer only when source was the owner of the replay
// stream, so an Android stop path cannot clear an AirPlay replay and vice
// versa.
func (t *replayTap) SourceEnded(source string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.source == source {
		t.resetLocked()
		t.source = ""
	}
	t.mu.Unlock()
}

// SetSource announces the source that owns the display. A change of source is
// a media-ownership boundary for the replay ring.
func (t *replayTap) SetSource(source string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.source != source {
		t.resetLocked()
		t.source = source
		if source != "" {
			t.buf.SetSource(source)
		}
	}
	t.mu.Unlock()
}

// seed arms a freshly enabled tap with the already-live stream's source and
// cached configuration, so frames are buffered from the first access unit on
// even if the stream does not repeat its parameter sets.
func (t *replayTap) seed(source string, cfg *record.VideoConfig, pictures int) {
	if t == nil || !t.enabled.Load() || source == "" || cfg == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.source == source && t.sourceCfg != nil {
		return
	}
	t.resetLocked()
	t.source = source
	t.sourceCfg = cloneVideoConfig(cfg)
	t.buf.ResetVideoConfig(cfg)
	t.buf.SetSource(source)
	if source == recordSourceAirPlay && pictures > 1 && t.canEncodeLocked() {
		t.wantEncode = true
	}
}

func (t *replayTap) setEnabled(on bool) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.enabled.Load() == on {
		t.mu.Unlock()
		return
	}
	t.enabled.Store(on)
	if !on {
		t.resetLocked()
		t.source = ""
	}
	t.mu.Unlock()
}

// Close releases the replay encoder and buffer during shutdown.
func (t *replayTap) Close() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.enabled.Store(false)
	t.resetLocked()
	t.source = ""
	t.mu.Unlock()
}

// feedReplayVideo hands one live access unit from the frame sink to the replay
// ring. The caller holds the recorder's lock.
func (r *screenRecorder) feedReplayVideo(data []byte, picture, keyframe, cfgChanged bool) {
	if r.replay == nil || !r.replay.enabled.Load() {
		return
	}
	r.replay.WriteVideo(r.streamSource, r.streamCfg, r.streamPictures, data, picture, keyframe, cfgChanged, r.now())
}

// WriteVideo feeds one source access unit. It is called with the recorder's
// lock held (so t.nals is only touched from one goroutine) and takes t.mu
// briefly. sourceCfg is the stream configuration the recorder cached for the
// live stream; pictures counts picture access units since ResetStream.
func (t *replayTap) WriteVideo(source string, sourceCfg *record.VideoConfig, pictures int, data []byte, picture, keyframe, cfgChanged bool, now time.Time) {
	if t == nil || !t.enabled.Load() || source == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.source != source {
		t.resetLocked()
		t.source = source
		t.buf.SetSource(source)
	}
	if cfgChanged {
		// A new SPS/PPS (session start, rotation or resize) invalidates every
		// buffered video sample and the encoder built for the old format.
		t.retireEncoderLocked()
		t.encoded = false
		t.encodedCfg = nil
		t.encFailed = false
		t.wantEncode = false
		t.haveSrcKey = false
		t.lastSrcKeyTS = 0
		t.keyReqPending = false
		t.lastKeyReqAt = time.Time{}
		t.sourceCfg = cloneVideoConfig(sourceCfg)
		t.buf.ResetVideoConfig(sourceCfg)
	} else if sourceCfg != nil && !sameVideoConfig(t.sourceCfg, sourceCfg) {
		t.sourceCfg = cloneVideoConfig(sourceCfg)
		if !t.encoded {
			t.buf.ResetVideoConfig(sourceCfg)
		}
	}
	if sourceCfg == nil {
		return
	}
	if source == recordSourceAirPlay && t.encoded {
		// The re-encoded ring stream owns the video track; source inter frames
		// reference a keyframe that is no longer in the ring.
		return
	}
	if picture {
		nals := record.SplitAnnexBInto(t.nals, data)
		t.nals = nals
		sample, key, has := record.AVCCSample(nals)
		if has && len(sample) > 0 {
			key = key || keyframe
			ts := t.buf.PushVideo(now, sample, key)
			if source == recordSourceAndroid {
				if key {
					t.haveSrcKey = true
					t.lastSrcKeyTS = ts
					t.keyReqPending = false
				}
				t.maybeRequestAndroidKeyframeLocked(now, ts)
			} else if source == recordSourceAirPlay && pictures > 1 && t.canEncodeLocked() {
				t.wantEncode = true
			}
		}
	}
}

// canEncodeLocked reports whether the re-encode path may be started for the
// current stream. The caller holds t.mu.
func (t *replayTap) canEncodeLocked() bool {
	if t.encFailed || t.rec == nil || t.rec.encoderAvailable == nil {
		return false
	}
	return t.rec.encoderAvailable()
}

// maybeRequestAndroidKeyframeLocked keeps a recent IDR anchor in an Android
// passthrough ring by asking scrcpy to restart its encoder when the newest
// keyframe is older than replayAndroidKeyframeIntervalMs. Requests are paced
// so a stalled or ignoring session is not flooded. The caller holds t.mu.
func (t *replayTap) maybeRequestAndroidKeyframeLocked(now time.Time, ts int64) {
	if t.requestKeyframe == nil {
		return
	}
	// The source's own keyframe interval is about 10 s; wait until the newest
	// keyframe is actually getting old before paying for an encoder restart.
	if t.haveSrcKey && ts-t.lastSrcKeyTS < replayAndroidKeyframeIntervalMs {
		return
	}
	if !t.lastKeyReqAt.IsZero() {
		elapsed := now.Sub(t.lastKeyReqAt)
		if t.keyReqPending && elapsed < replayAndroidKeyframeReqTimeout {
			return
		}
		if elapsed < replayAndroidKeyframeRequestGap {
			return
		}
	}
	t.keyReqPending = true
	t.lastKeyReqAt = now
	ask := t.requestKeyframe
	go ask()
}

// WantsPictures reports whether the frame sink should hand over the decoded
// picture for the replay encoder: every picture of an AirPlay stream that
// needs a re-encoded anchor, and one picture to start opening the encoder.
func (t *replayTap) WantsPictures() bool {
	if t == nil || !t.enabled.Load() {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.source != recordSourceAirPlay || !t.wantEncode || t.encFailed || t.encOpening {
		return false
	}
	return true
}

// WritePicture feeds one decoded picture to the replay encoder. The frame
// copy runs in the encoder worker's submit, outside t.mu, so the frame sink
// only waits for the short bookkeeping section.
func (t *replayTap) WritePicture(frame decode.SystemFrame, now time.Time) {
	if t == nil || !t.enabled.Load() || frame.Width <= 0 || frame.Height <= 0 {
		return
	}
	t.mu.Lock()
	if t.source != recordSourceAirPlay || !t.wantEncode || t.encFailed {
		t.mu.Unlock()
		return
	}
	if t.enc == nil || frame.Width != t.encW || frame.Height != t.encH {
		if t.enc != nil {
			t.retireEncoderLocked()
		}
		if !t.encOpening || frame.Width != t.openW || frame.Height != t.openH || frame.Format != t.openFormat {
			t.startEncoderOpenLocked(frame.Width, frame.Height, frame.Format)
		}
		t.mu.Unlock()
		return
	}
	le := t.enc
	ts := t.buf.TS(now)
	if ts < t.lastPicTS {
		ts = t.lastPicTS
	}
	t.lastPicTS = ts
	forceKey := false
	if !t.keyPending && (t.firstCapture || ts-t.lastKeyTS >= replayKeyframeIntervalMs) {
		forceKey = true
		t.keyPending = true
		t.firstCapture = false
	}
	t.mu.Unlock()
	le.submit(frame, ts, forceKey)
}

// startEncoderOpenLocked opens the hardware H.264 encoder in the background.
// The caller holds t.mu.
func (t *replayTap) startEncoderOpenLocked(width, height int, format int32) {
	rec := t.rec
	t.encGen++
	gen := t.encGen
	t.encOpening = true
	t.openW, t.openH, t.openFormat = width, height, format
	quality, _ := recordQualityTarget(t.qualityPref)
	t.openQuality = quality
	done := make(chan struct{})
	t.encDone = done
	go func() {
		defer close(done)
		if rec.hardwareUnavailable != nil && rec.hardwareUnavailable(format) {
			t.mu.Lock()
			if t.encGen == gen {
				t.encOpening = false
				t.encFailed = true
				t.wantEncode = false
			}
			t.mu.Unlock()
			rec.log.Printf("replay: hardware H.264 encoder unavailable; keeping the passthrough buffer")
			return
		}
		open := rec.openReplayEncoder
		if open == nil {
			open = func(width, height int, format int32, quality, gop int) (liveVideoEncoder, *record.VideoConfig, error) {
				enc, cfg, err := openH264Encoder(width, height, format, quality, gop)
				if enc == nil {
					return nil, cfg, err
				}
				return enc, cfg, err
			}
		}
		enc, cfg, err := open(width, height, format, quality, replayEncoderGOP)
		t.mu.Lock()
		if t.encGen != gen {
			t.mu.Unlock()
			if enc != nil {
				enc.Close()
			}
			return
		}
		t.encOpening = false
		if err != nil || enc == nil || cfg == nil {
			if enc != nil {
				enc.Close()
			}
			t.encFailed = true
			t.wantEncode = false
			t.mu.Unlock()
			if err != nil {
				rec.log.Printf("replay: H.264 encoder unavailable: %v; keeping the passthrough buffer", err)
			}
			return
		}
		if !enc.Hardware() {
			// The software fallback reserves hundreds of megabytes; instant
			// replay is not worth keeping it open continuously.
			enc.Close()
			t.encFailed = true
			t.wantEncode = false
			t.mu.Unlock()
			rec.log.Printf("replay: no hardware H.264 encoder; keeping the passthrough buffer")
			return
		}
		t.enc = newLiveEncoder(enc, cfg, t.onEncoded)
		t.encCfg = cfg
		t.encW, t.encH = width, height
		t.firstCapture = true
		t.keyPending = false
		t.lastKeyTS = 0
		t.mu.Unlock()
	}()
}

// onEncoded receives the replay encoder's packets on its worker goroutine.
func (t *replayTap) onEncoded(le *liveEncoder, _ int64, _ bool, packets []decode.EncodedPacket, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.enc != le {
		return
	}
	if err != nil {
		if t.rec != nil && t.rec.log != nil {
			t.rec.log.Printf("replay: encoder failed: %v; falling back to the passthrough buffer", err)
		}
		t.retireEncoderLocked()
		t.encFailed = true
		t.wantEncode = false
		t.encoded = false
		t.encodedCfg = nil
		if t.sourceCfg != nil {
			t.buf.ResetVideoConfig(t.sourceCfg)
		}
		return
	}
	// The forced picture's output has arrived; another keyframe may be
	// requested when the interval passes.
	t.keyPending = false
	for _, s := range convertRecordPackets(packets) {
		ts := s.ts
		if ts < t.lastEncTS {
			ts = t.lastEncTS
		}
		t.lastEncTS = ts
		if !t.encoded {
			if !s.keyframe || t.encCfg == nil {
				continue // wait for the encoder's first IDR to anchor the ring
			}
			t.buf.ResetVideoConfig(t.encCfg)
			t.encoded = true
			t.encodedCfg = cloneVideoConfig(t.encCfg)
			t.lastKeyTS = ts
			t.buf.PushVideoTS(ts, s.data, true)
			continue
		}
		if s.keyframe {
			// A reopened encoder (for example after a quality change) may
			// announce a different SPS/PPS; samples under two configurations
			// cannot share one Matroska track, so restart the ring on that IDR.
			if t.encCfg != nil && !sameVideoConfig(t.encodedCfg, t.encCfg) {
				t.buf.ResetVideoConfig(t.encCfg)
				t.encodedCfg = cloneVideoConfig(t.encCfg)
			}
			t.lastKeyTS = ts
		}
		t.buf.PushVideoTS(ts, s.data, s.keyframe)
	}
}

// WriteAudio feeds decoded 48 kHz stereo PCM to the replay ring, before any
// recording state is consulted so a replay works with no recording running.
func (t *replayTap) WriteAudio(samples []int16, now time.Time) {
	if t == nil || !t.enabled.Load() || len(samples) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.source == "" {
		return
	}
	pcm := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(s))
	}
	t.buf.PushAudio(now, pcm)
}

// setQualityPref validates and stores the H.264 quality target for the
// re-encoded (AirPlay) ring stream. An encoder open at another target is
// retired so the next picture reopens it at the new quality; the buffered ring
// is kept, and the new stream's first IDR becomes a fresh anchor.
func (t *replayTap) setQualityPref(name string) {
	if t == nil {
		return
	}
	target, ok := recordQualityTarget(name)
	if !ok {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.qualityPref == name {
		return
	}
	t.qualityPref = name
	if (t.enc != nil || t.encOpening) && t.openQuality != target {
		t.retireEncoderLocked()
	}
}

// Status reports the replay readiness for state.
func (t *replayTap) Status() replayStatus {
	if t == nil {
		return replayStatus{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st := replayStatus{
		Enabled: t.enabled.Load(),
		Source:  t.source,
		Encoded: t.encoded,
	}
	avail, bufferedMs, bytes := t.buf.status()
	st.Available = st.Enabled && t.source != "" && avail
	st.BufferedSeconds = float64(bufferedMs) / 1000
	st.Bytes = bytes
	return st
}

// selection snapshots the samples for a save request.
func (t *replayTap) selection(seconds int) (replaySelection, error) {
	if t == nil {
		return replaySelection{}, errReplayUnavailable
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.enabled.Load() {
		return replaySelection{}, errReplayDisabled
	}
	if t.source == "" {
		return replaySelection{}, errReplayNoLiveStream
	}
	sel, err := t.buf.Select(seconds)
	if err != nil {
		return replaySelection{}, err
	}
	sel.source = t.source
	sel.encoded = t.encoded
	return sel, nil
}

// ---------- screenRecorder replay API ----------

// SetReplayEnabled turns instant-replay buffering on or off. Disabling drops
// the buffer and retires the replay encoder immediately; enabling starts
// buffering the next live frame, seeded with the live stream's cached
// configuration so toggling replay on mid-session works without waiting for
// the next SPS/PPS.
func (r *screenRecorder) SetReplayEnabled(enabled bool) {
	if r == nil || r.replay == nil {
		return
	}
	r.replay.setEnabled(enabled)
	if !enabled {
		return
	}
	r.mu.Lock()
	source, cfg, pictures := r.streamSource, r.streamCfg, r.streamPictures
	r.mu.Unlock()
	r.replay.seed(source, cfg, pictures)
}

// SetReplayKeyframeRequester installs the Android keyframe request callback
// (androidManager.RequestKeyframe in production). Nil disables the requests.
func (r *screenRecorder) SetReplayKeyframeRequester(fn func()) {
	if r == nil || r.replay == nil {
		return
	}
	r.replay.mu.Lock()
	r.replay.requestKeyframe = fn
	r.replay.mu.Unlock()
}

// ReplayStatus reports replay readiness for state.
func (r *screenRecorder) ReplayStatus() replayStatus {
	if r == nil || r.replay == nil {
		return replayStatus{}
	}
	st := r.replay.Status()
	st.Saving = r.replaySaving.Load()
	return st
}

// replayReservePath picks the first free file name under dir for a replay
// save and reserves its Matroska work path exclusively so a concurrent
// recording start cannot choose the same name. The caller holds r.mu.
func (r *screenRecorder) reserveReplayPathLocked(stem, format string) (path, workPath string, err error) {
	for i := 1; i <= 9999; i++ {
		suffix := ""
		if i > 1 {
			suffix = fmt.Sprintf("-%d", i)
		}
		path = stem + suffix + "." + format
		workPath = path
		if format == recordFormatMP4 {
			workPath = stem + suffix + ".mkv"
		}
		if r.active.Load() && (workPath == r.workPath || path == r.workPath || workPath == r.path) {
			continue
		}
		free, err := recordingPathFree(path)
		if err != nil {
			return "", "", err
		}
		if !free {
			continue
		}
		if workPath != path {
			free, err = recordingPathFree(workPath)
			if err != nil {
				return "", "", err
			}
			if !free {
				continue
			}
		}
		f, err := os.OpenFile(workPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		_ = f.Close()
		return path, workPath, nil
	}
	return "", "", errors.New("同名檔案過多")
}

// SaveReplay clips the last opt.Seconds of the buffered live stream into a
// normal recording file. The Matroska work file is written through
// record.Writer; an MP4 result is produced by the same conversion and
// fast-start path screen recordings use. Concurrent saves are rejected with
// errReplayBusy, and an MP4 whose conversion fails falls back to the complete
// Matroska file with a Note instead of leaving a partial MP4 behind.
func (r *screenRecorder) SaveReplay(opt replaySaveOptions) (replaySaveResult, error) {
	if r == nil || r.replay == nil {
		return replaySaveResult{}, errReplayUnavailable
	}
	seconds := opt.Seconds
	if seconds == 0 {
		seconds = replayDefaultSeconds
	}
	if seconds < replayMinSeconds || seconds > replayMaxSeconds {
		return replaySaveResult{}, fmt.Errorf("%w：秒數必須介於 %d 到 %d 秒",
			errReplayInvalidInput, replayMinSeconds, replayMaxSeconds)
	}
	format := strings.ToLower(strings.TrimSpace(opt.Format))
	if format == "" {
		format = recordFormatMP4
	}
	if format != recordFormatMP4 && format != recordFormatMKV {
		return replaySaveResult{}, fmt.Errorf("%w：格式必須是 mp4 或 mkv", errReplayInvalidInput)
	}
	quality := strings.ToLower(strings.TrimSpace(opt.Quality))
	if quality == "" {
		quality = recordQualityHigh
	}
	if _, ok := recordQualityTarget(quality); !ok {
		return replaySaveResult{}, fmt.Errorf("%w：品質必須是 high、standard 或 small", errReplayInvalidInput)
	}
	dir := r.dir
	if d := strings.TrimSpace(opt.Dir); d != "" {
		if !filepath.IsAbs(d) {
			return replaySaveResult{}, fmt.Errorf("%w：資料夾必須是絕對路徑", errReplayInvalidInput)
		}
		dir = filepath.Clean(d)
	}
	if !r.replaySaving.CompareAndSwap(false, true) {
		return replaySaveResult{}, errReplayBusy
	}
	defer r.replaySaving.Store(false)

	sel, err := r.replay.selection(seconds)
	if err != nil {
		return replaySaveResult{}, err
	}
	// The quality target shapes the re-encoded AirPlay ring stream; changing
	// it now affects the next encoder open and keeps buffered data intact.
	r.replay.setQualityPref(quality)

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return replaySaveResult{}, fmt.Errorf("無法建立資料夾：%w", err)
	}
	source := sel.source
	if source != recordSourceAirPlay && source != recordSourceAndroid {
		source = recordSourceAirPlay
	}
	stem := recname.Render(recname.SanitizeTemplate(opt.Name), recname.Values{
		Time:   r.now(),
		Source: source,
		Format: format,
	})
	r.mu.Lock()
	path, workPath, err := r.reserveReplayPathLocked(filepath.Join(dir, stem), format)
	r.mu.Unlock()
	if err != nil {
		return replaySaveResult{}, fmt.Errorf("無法建立重播檔：%w", err)
	}
	cleanup := func() {
		_ = os.Remove(workPath)
		if path != workPath {
			_ = os.Remove(path)
		}
	}

	videoSpec := &record.VideoSpec{Width: sel.cfg.Width, Height: sel.cfg.Height, AvcC: sel.cfg.AvcC}
	var audioSpec *record.AudioSpec
	if len(sel.audio) > 0 {
		audioSpec = &record.AudioSpec{Codec: record.AudioPCM, SampleRate: 48000, Channels: 2, BitDepth: 16}
	}
	w, err := record.NewWriterWithAudio(workPath, videoSpec, audioSpec)
	if err != nil {
		cleanup()
		return replaySaveResult{}, fmt.Errorf("無法建立重播檔：%w", err)
	}
	var writeErr error
	for i := range sel.video {
		s := &sel.video[i]
		if err := w.AddVideoOwned(s.ts-sel.anchorTS, s.key, s.data); err != nil {
			writeErr = err
			break
		}
	}
	if writeErr == nil {
		for i := range sel.audio {
			a := &sel.audio[i]
			if err := w.AddAudio(a.ts, a.pcm); err != nil {
				writeErr = err
				break
			}
		}
	}
	w.MarkEnd(sel.endTS - sel.anchorTS)
	stats, closeErr := w.Close()
	if writeErr == nil {
		writeErr = closeErr
	}
	if writeErr != nil {
		cleanup()
		return replaySaveResult{}, fmt.Errorf("寫入重播檔失敗：%w", writeErr)
	}
	if stats.Blocks == 0 {
		cleanup()
		return replaySaveResult{}, errors.New("沒有可儲存的重播內容")
	}
	res := replaySaveResult{
		Path:            workPath,
		Format:          format,
		DurationSeconds: float64(stats.DurationMs) / 1000,
		Bytes:           stats.Bytes,
	}
	if format != recordFormatMP4 {
		r.log.Printf("replay: saved %s (%d ms, %d bytes)", res.Path, stats.DurationMs, stats.Bytes)
		return res, nil
	}
	convert := r.convertFn
	if convert == nil {
		convert = convertRecordingToMP4
	}
	cstats, cerr := convert(workPath, path)
	if cerr != nil {
		// The Matroska work file is a complete recording; keep it as the
		// result rather than failing the save or leaving a partial MP4.
		res.Format = recordFormatMKV
		res.Path = workPath
		res.Note = "無法轉換為 MP4：" + cerr.Error()
		r.log.Printf("replay: could not convert %s to MP4: %v; kept %s", path, cerr, workPath)
		return res, nil
	}
	if err := os.Remove(workPath); err != nil {
		r.log.Printf("replay: could not remove %s after conversion yet (%v); retrying", workPath, err)
		r.removeWorkFileLater(workPath, err)
	}
	res.Path = path
	res.Format = recordFormatMP4
	res.Bytes = cstats.Bytes
	if cstats.DurationMs > 0 {
		res.DurationSeconds = float64(cstats.DurationMs) / 1000
	}
	r.log.Printf("replay: saved %s (%d ms, %d bytes)", res.Path, cstats.DurationMs, cstats.Bytes)
	return res, nil
}
