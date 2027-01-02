package airplayd

import (
	"bytes"
	"log"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

// liveOutput serves the mirrored stream as a native-quality FLV live stream on
// localhost, so OBS (Media Source → http://127.0.0.1:<port>/live.flv) and
// other local consumers receive the stream itself instead of capturing the
// scaled window.
//
// It taps the same H.264 access units the screen recorder sees. Android and
// AirPlay without an H.264 encoder pass the source bitstream through unchanged.
// The iPhone sends no keyframe after its opening one until the device rotates,
// so a consumer that joins an AirPlay stream past the opening keyframe is
// served by re-encoding decoded pictures with the Media Foundation encoder.
// The encoder is pre-opened in the background while the stream runs, so the
// join does not wait for its half-second open. A consumer that is already
// connected when the AirPlay stream starts is started from copies of the
// opening keyframe instead (see broadcastOpeningLocked) and stays on
// passthrough. Audio is the decoded 48 kHz stereo PCM re-encoded to AAC-LC by
// the FFmpeg runtime.
//
// Every stream carries an audio track: while the source sends no audio (an
// AirPlay stream before its audio starts, or a video-only source) the track is
// filled with silence on the picture clock. FFmpeg's demuxer only finishes
// probing a headerless FLV once all streams it expects are known, so a
// video-only stream would otherwise keep OBS waiting for seconds.
//
// The encoder runs on its own goroutine (see liveEncoder) so the frame sink —
// decode, UI publish — never waits for an encode, and it is opened ahead of
// time: kept warm for a short grace after the last consumer leaves, and
// pre-opened when an AirPlay stream is already past its opening keyframe.
//
// Nothing is encoded while no consumer needs the re-encoded stream; the
// encoder is opened in the background so a consumer that joins later starts
// without waiting for it.
type liveOutput struct {
	log *log.Logger
	now func() time.Time

	// requestKeyframe asks the Android session for a fresh keyframe (which
	// restarts the phone's video encoder). Nil outside Android sessions.
	requestKeyframe func()
	// encoderAvailable reports whether the FFmpeg runtime carries h264_mf.
	encoderAvailable func() bool
	// hardwareUnavailable reports whether a hardware encoder open for the
	// picture format already fell back to the software encoder in this process
	// (decode.H264HardwareEncoderUnavailable). The warm pre-open is skipped
	// then: only a hardware encoder is worth keeping open, the software
	// fallback reserves hundreds of megabytes. Tests replace it.
	hardwareUnavailable func(int32) bool
	// newAAC opens the AAC encoder; tests replace it with a fake.
	newAAC func() (liveAACEncoder, error)
	// openEncoder opens the H.264 encoder for the live stream; tests replace it
	// with a fake. The software Media Foundation encoder (used where no
	// hardware encoder exists) holds back about 16 pictures before its first
	// output; the hardware encoder returns one packet per picture.
	openEncoder func(width, height int, format int32, quality, gop int) (liveVideoEncoder, *record.VideoConfig, error)

	mu sync.Mutex

	// url is the localhost FLV endpoint, announced in state.
	url string

	// Stream ownership, set by SetSource at media boundaries.
	source    string
	audioOnly bool
	// withAudio reports whether the source sends real audio; WriteAudio only
	// accepts blocks while it is set.
	withAudio bool
	// audioTrack reports whether the stream carries an AAC audio track. It is
	// on for every stream until the AAC encoder fails to open, in which case
	// the stream falls back to video only.
	audioTrack bool
	aacFailed  bool
	// lastAudioAt is the wall-clock time of the last real audio block; once
	// the source has been silent for liveAudioHold the picture clock fills
	// the track with silence.
	lastAudioAt time.Time

	// Cached stream configuration, refreshed while a subscriber is connected
	// so a passthrough stream keeps its SPS/PPS across rotation.
	streamSPS, streamPPS [][]byte
	streamCfg            *record.VideoConfig
	// nals is the SplitAnnexBInto scratch for WriteVideo, reused under mu.
	nals [][]byte
	// streamPictures counts picture access units since the last stream reset:
	// picture 1 is the stream's opening keyframe. Once past it, an AirPlay tap
	// must encode decoded pictures for a consumer that still waits for its
	// first keyframe.
	streamPictures int
	// openingSample is the AVCC sample of an AirPlay stream's opening keyframe
	// (picture 1, when it is a keyframe), kept so a consumer that connects
	// while the stream is still at its opening keyframe can be started from
	// copies of it.
	openingSample []byte

	// Active tap, while at least one subscriber is connected.
	subs        map[*liveSubscriber]struct{}
	base        time.Time // wall-clock origin of the tap's timestamps
	encode      bool      // the encoder serves at least one consumer (AirPlay past its opening keyframe)
	enc         *liveEncoder
	picW, picH  int
	lastVideoTS int64
	// maxSubs caps simultaneous live consumers (OBS and the SRT relay alike);
	// 0 means no limit. A connection over the limit is refused before it joins
	// the tap.
	maxSubs int
	// lastKeyTS is the timestamp of the last keyframe of the encoder-driven
	// stream, for the wall-clock keyframe interval.
	lastKeyTS int64
	// keyPending reports that a picture forced to be a keyframe was submitted
	// and its output has not come back yet. While it is set no further keyframe
	// is requested: the IDR in flight will start every waiting subscriber, and
	// a slow (software) encoder would otherwise turn every picture into an IDR
	// until its first output arrives.
	keyPending bool
	// videoStarted is set once a video tag has reached a subscriber on this
	// tap; the audio track starts with the first picture.
	videoStarted bool

	// Android passthrough keyframe requests: keyReqPending is set when a
	// request was sent and no keyframe has arrived since; lastKeyReqAt is when
	// the last request was sent.
	keyReqPending bool
	lastKeyReqAt  time.Time

	// The H.264 encoder opens in the background — the GPU encoder takes about
	// half a second to initialize — so pictures are skipped until it is
	// ready. encGen invalidates an open that a reset, stop or size change
	// superseded; encDone closes when the in-flight open returns (tests wait
	// on it).
	// encOpening is true while the background open runs. encFailed records
	// that the open failed for this tap, so a passthrough stream does not try
	// again on every picture; a new tap clears it.
	// encErrors counts encode errors in a row; see noteEncodeErrorLocked.
	encOpening bool
	encFailed  bool
	encErrors  int
	encGen     uint64
	openW      int
	openH      int
	openFormat int32
	encDone    chan struct{}

	// warm keeps an open encoder (and the tap's clock) for an AirPlay stream
	// that is past its opening keyframe, opened in the background while
	// passthrough continues, and after the last subscriber leaves for
	// liveWarmGrace, so a consumer that joins later (a scene switch, an OBS
	// restart) gets its first picture without the encoder's half-second open.
	// warmTried stops a failed or expired warm-up from repeating until the
	// stream resets.
	warm      bool
	warmTried bool
	warmSince time.Time

	// Audio timeline in 48 kHz stereo samples, counted from the tap's base.
	// The AAC encoder and the timeline are owned by audioW (one ordered worker
	// goroutine, see liveaudio.go); the fields below are mirrored under mu for
	// the status/inspection paths and the opening burst's AudioSpecificConfig.
	audioW           *liveAudioWorker
	audioGen         uint64
	audioSeq         uint64
	audioASC         []byte
	aac              liveAACEncoder
	audioPadding     int64
	audioBaseSamples int64 // timeline sample index at which aac started
	audioNext        int64 // timeline sample index of the next input sample
	audioStarted     bool
	lastAudioTS      int64

	closed bool
}

// liveAACEncoder is the part of decode.AACEncoder the live output uses, so
// tests can substitute a deterministic encoder.
type liveAACEncoder interface {
	Encode(pcm []int16) ([]decode.EncodedPacket, error)
	Flush() ([]decode.EncodedPacket, error)
	ExtraData() []byte
	FrameSize() int
	InitialPadding() int
	Close()
}

const (
	// defaultLivePort is the preferred loopback port of the OBS live stream;
	// a taken port falls back to any free one and the UI shows the result.
	defaultLivePort = 47821
	// liveQuality is the H.264 quality target for the re-encoded AirPlay path.
	liveQuality = 90
	// liveKeyframeIntervalMs is the longest time between keyframes of the
	// re-encoded live stream on the software encoder, in milliseconds of
	// wall-clock time. It is time based rather than frame based so the interval
	// stays short when the sender runs at a lower frame rate (4K landscape
	// mirroring runs at about 34 fps). The software Media Foundation encoder
	// holds back about 16 pictures, so a shorter interval would turn nearly
	// every picture into an IDR.
	liveKeyframeIntervalMs = 500
	// liveKeyframeIntervalHWMs is the steady keyframe interval on the hardware
	// encoder, which returns one packet per picture with no lookahead: a
	// quarter of a second keeps the wait for a keyframe short (after a
	// consumer's probe, or after a decoder lost sync) without turning the
	// stream into a keyframe burst.
	liveKeyframeIntervalHWMs = 250
	// liveKeyframeBurstFrames is how many pictures a consumer receives in its
	// opening burst: every one of them is a keyframe on the re-encoded stream,
	// and an Android passthrough stream is asked for a fresh keyframe after
	// each. A consumer that does not buffer the frames FFmpeg reads while
	// probing the stream (OBS's Media Source with network buffering 0 sets
	// AVFMT_FLAG_NOBUFFER) discards what it read while probing and starts at
	// the first keyframe after the probe. FFmpeg's FLV probe reads 40 video
	// frames (fps_analyze_framecount 20 × 2 for the millisecond timebase)
	// unless fpsprobesize=0 is set, so 48 leaves a margin for the picture right
	// after the probe to be a keyframe at any frame rate. The burst starts
	// when the consumer receives its first keyframe, not when it connects, so
	// a consumer that connects before the stream starts is covered as well.
	liveKeyframeBurstFrames = 48
	// liveKeyframeBurstMs is the minimum duration of the opening burst, so a
	// consumer keeps receiving keyframes for half a second even at high frame
	// rates where 48 pictures pass faster than a player can start.
	liveKeyframeBurstMs = 500
	// liveKeyframeBurstMaxMs caps the frame-count burst at low frame rates
	// (48 pictures take longer than this below 16 fps).
	liveKeyframeBurstMaxMs = 3000
	// liveKeyframeWindowMs is how long after a consumer's first keyframe an
	// Android passthrough stream keeps asking the phone for keyframes, paced
	// apart once the burst is over. scrcpy's encoder only makes a keyframe
	// every 10 s on its own; without the window a consumer that probed would
	// wait for the phone's next natural keyframe.
	liveKeyframeWindowMs = 2000
	// liveOpeningCopies is how many copies of an AirPlay stream's opening
	// keyframe a waiting consumer receives, one millisecond apart: enough for
	// FFmpeg's 40-frame FLV probe to finish on copies and for the next frame
	// (the first one played) to be a keyframe too.
	liveOpeningCopies = liveKeyframeBurstFrames
	// liveKeyframeReqGap is the spacing between Android keyframe requests once
	// the burst is over: each request restarts the phone's video encoder, so
	// the requests are paced there.
	liveKeyframeReqGap = 300 * time.Millisecond
	// liveKeyframeReqTimeout: a keyframe request that has not produced a
	// keyframe in this long is considered lost and may be sent again.
	liveKeyframeReqTimeout = 1500 * time.Millisecond
	// liveGOP is the encoder's own keyframe distance in frames, a backstop for
	// the wall-clock interval above: two seconds at the encoder's 60 fps.
	liveGOP = 120
	// liveWarmGrace is how long an open encoder is kept after the last
	// subscriber leaves, so a consumer that reconnects (a scene switch, an OBS
	// restart) does not pay the encoder's half-second open again.
	liveWarmGrace = 15 * time.Second
	// liveAudioHold is how long after the last real audio block the audio
	// timeline is left to the source. Once the source has been silent this
	// long (or never sent audio), the picture clock fills the track with
	// silence.
	liveAudioHold = 200 * time.Millisecond
	// liveAudioBitRate is the AAC-LC bit rate of the live audio track.
	liveAudioBitRate = 192000
	// liveSubscriberBuffer is how many FLV tags a slow consumer may fall
	// behind before it is disconnected.
	liveSubscriberBuffer = 512
	// liveAudioMaxGapSamples is the longest pause in the audio timeline that
	// is filled with encoded silence; a longer gap restarts the timeline at
	// the current wall clock instead of encoding a burst of silent frames.
	liveAudioMaxGapSamples = 48000 // 1 s
	// liveWriteTimeout bounds one blocked write to a consumer that stopped
	// reading, so its HTTP handler cannot hang forever.
	liveWriteTimeout = 15 * time.Second
	// liveFlushBatch is how many queued tags one HTTP flush may cover before
	// the handler flushes what it wrote.
	liveFlushBatch = 64
)

// liveSubscriber is one connected HTTP consumer. All fields except ch are
// guarded by liveOutput.mu; ch carries complete FLV tags in stream order and
// is closed when the consumer is dropped.
type liveSubscriber struct {
	ch       chan []byte
	started  bool   // opening keyframe (or first audio for audio-only) sent
	metaSent bool   // onMetaData sent
	avcSent  bool   // AVC sequence header sent for avc
	avc      []byte // avcC carried by the subscriber's last sequence header
	aacSent  bool   // AAC sequence header sent for aac
	aac      []byte // AudioSpecificConfig carried by the last sequence header
	// encoded reports that this consumer receives the re-encoded stream rather
	// than the source bitstream: it joined an AirPlay stream past its opening
	// keyframe, which passthrough cannot start. Consumers that were started
	// from the opening keyframe stay on passthrough even while the encoder
	// serves a later consumer.
	encoded bool
	// srt marks the connection opened by the SRT relay (?consumer=srt): it
	// holds the tap and the encoders like any other subscriber, but Clients
	// and state count it as an SRT caller, not as an OBS client.
	srt bool
	// burstTS is the tap's millisecond timeline when the consumer received its
	// first keyframe and burstFrames counts the pictures sent to it since. The
	// consumer is in its opening burst until it has received
	// liveKeyframeBurstFrames pictures and liveKeyframeBurstMs has passed,
	// capped at liveKeyframeBurstMaxMs: pictures inside the burst are forced
	// to be keyframes (re-encoded stream) or trigger fresh keyframe requests
	// (Android passthrough).
	burstTS     int64
	burstFrames int
	// audioSeq is the last audio work sequence number at the moment the
	// subscriber started. Audio tags generated from work enqueued before the
	// subscriber started are not sent to it, so a late joiner never receives
	// audio that the synchronous encoder would have emitted before its first
	// picture.
	audioSeq uint64
}

// inBurst reports whether the consumer is inside its opening keyframe burst
// at tap time ts.
func (s *liveSubscriber) inBurst(ts int64) bool {
	if !s.started {
		return false
	}
	age := ts - s.burstTS
	if age >= liveKeyframeBurstMaxMs {
		return false
	}
	return s.burstFrames < liveKeyframeBurstFrames || age < liveKeyframeBurstMs
}

func newLiveOutput(logger *log.Logger) *liveOutput {
	if logger == nil {
		logger = log.Default()
	}
	o := &liveOutput{
		log:                 logger,
		now:                 time.Now,
		encoderAvailable:    decode.H264EncoderAvailable,
		hardwareUnavailable: decode.H264HardwareEncoderUnavailable,
		newAAC: func() (liveAACEncoder, error) {
			return decode.NewAACEncoder(decode.AACEncoderOptions{
				SampleRate: 48000,
				Channels:   2,
				BitRate:    liveAudioBitRate,
			})
		},
		openEncoder: func(width, height int, format int32, quality, gop int) (liveVideoEncoder, *record.VideoConfig, error) {
			enc, cfg, err := openH264Encoder(width, height, format, quality, gop)
			if err != nil {
				return nil, nil, err
			}
			return enc, cfg, nil
		},
	}
	o.audioW = newLiveAudioWorker(o)
	return o
}

// SetURL records the endpoint announced to the UI.
func (o *liveOutput) SetURL(url string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.url = url
	o.mu.Unlock()
}

// URL reports the localhost FLV endpoint, or "" when the listener failed.
func (o *liveOutput) URL() string {
	if o == nil {
		return ""
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.url
}

// Clients reports how many OBS/FLV consumers are connected. The SRT relay's
// own connection to the live stream is not an OBS client: it is reported as an
// SRT caller (srtOutput.Status).
func (o *liveOutput) Clients() int {
	if o == nil {
		return 0
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for sub := range o.subs {
		if !sub.srt {
			n++
		}
	}
	return n
}

// SetMaxSubs caps simultaneous live consumers; 0 removes the limit. A
// connection that arrives while the limit is reached is refused and does not
// start the tap.
func (o *liveOutput) SetMaxSubs(n int) {
	if o == nil {
		return
	}
	if n < 0 {
		n = 0
	}
	o.mu.Lock()
	o.maxSubs = n
	o.mu.Unlock()
}

// SetSource announces which source owns the display and its stream shape.
// It is called when a session goes live.
func (o *liveOutput) SetSource(source string, audioOnly, withAudio bool) {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.source = source
	o.audioOnly = audioOnly
	o.withAudio = withAudio || audioOnly
	o.audioTrack = true
	o.aacFailed = false
	var openDone chan struct{}
	if len(o.subs) > 0 {
		if o.base.IsZero() {
			o.startTapLocked()
		}
		// A tap that started while the source was still unknown, or an
		// AirPlay stream whose opening keyframe already passed, needs the right
		// mode now: a waiting consumer of such a stream is served by the
		// encoder.
		if o.airPlayPastOpeningLocked() && o.encoderAvailable != nil && o.encoderAvailable() && !o.encFailed {
			for sub := range o.subs {
				if !sub.started {
					sub.encoded = true
				}
			}
		}
		o.recomputeEncodeLocked()
		o.maybeRequestAndroidKeyframeLocked(o.tapTSLocked())
		// Open the AAC encoder ahead of the first picture so the opening
		// burst can carry the audio sequence header without waiting.
		openDone = o.requestAudioOpenLocked()
	}
	o.mu.Unlock()
	if openDone != nil {
		<-openDone
	}
}

// SourceEnded announces that source no longer owns the display. A stream that
// belongs to another source (an AirPlay idle event while Android mirrors) is
// ignored.
func (o *liveOutput) SourceEnded(source string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.source != source {
		return
	}
	o.source = ""
	o.audioOnly = false
	o.withAudio = false
	o.resetStreamLocked()
}

// ResetStream runs at a media ownership boundary, serialized with the frame
// sink: the stream configuration and the encoders belong to the old stream.
// Connected subscribers stay connected and receive the new stream's sequence
// header and keyframe; their timestamps keep running from the tap's base.
func (o *liveOutput) ResetStream() {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.resetStreamLocked()
	o.mu.Unlock()
}

// resetStreamLocked drops the per-stream state. The caller holds o.mu.
func (o *liveOutput) resetStreamLocked() {
	o.invalidateEncoderOpenLocked()
	o.retireEncoderLocked()
	o.encode = false
	o.warm = false
	o.warmTried = false
	o.warmSince = time.Time{}
	o.videoStarted = false
	o.lastKeyTS = 0
	o.encFailed = false
	o.encErrors = 0
	o.streamSPS, o.streamPPS, o.streamCfg = nil, nil, nil
	o.streamPictures = 0
	o.openingSample = nil
	o.resetKeyframeRequestsLocked()
	origin := o.timelineSamplesLocked()
	o.resetAudioLocked(origin)
	for sub := range o.subs {
		sub.started = false
		sub.metaSent = false
		sub.avcSent = false
		sub.avc = nil
		sub.aacSent = false
		sub.aac = nil
		sub.encoded = false
		sub.burstTS = 0
		sub.burstFrames = 0
	}
}

// timelineSamplesLocked is the current wall-clock position in the tap's audio
// sample timeline. The caller holds o.mu.
func (o *liveOutput) timelineSamplesLocked() int64 {
	if o.base.IsZero() {
		return 0
	}
	ts := o.now().Sub(o.base).Milliseconds()
	if ts < 0 {
		ts = 0
	}
	return ts * (48000 / 1000)
}

// enqueueAudioLocked queues one ordered audio work item for the audio worker
// under the current stream generation. The caller holds o.mu.
func (o *liveOutput) enqueueAudioLocked(item liveAudioItem) {
	o.audioSeq++
	item.seq = o.audioSeq
	item.gen = o.audioGen
	if o.audioW == nil {
		return
	}
	o.audioW.enqueue(item)
}

// resetAudioLocked moves the audio timeline to origin samples and closes the
// AAC encoder (on the audio worker, in order with any queued work). The
// caller holds o.mu.
func (o *liveOutput) resetAudioLocked(origin int64) {
	o.audioGen++
	o.audioSeq++
	o.aac = nil
	o.audioASC = nil
	o.audioStarted = false
	o.audioNext = origin
	o.audioBaseSamples = 0
	o.audioPadding = 0
	o.lastAudioTS = 0
	o.lastAudioAt = time.Time{}
	if o.audioW != nil {
		o.audioW.enqueue(liveAudioItem{op: liveAudioReset, gen: o.audioGen, seq: o.audioSeq, target: origin})
	}
}

// waitAudio blocks until the audio worker has encoded and queued every item
// produced so far. Tests use it; producers and the frame path never wait.
func (o *liveOutput) waitAudio() {
	if o != nil && o.audioW != nil {
		o.audioW.waitIdle()
	}
}

// startTapLocked begins tapping the stream for the first subscriber. The
// caller holds o.mu and has just added that subscriber.
func (o *liveOutput) startTapLocked() {
	o.base = o.now()
	o.lastVideoTS = 0
	o.lastKeyTS = 0
	o.lastAudioTS = 0
	o.videoStarted = false
	o.audioTrack = true
	o.aacFailed = false
	o.encFailed = false
	o.encErrors = 0
	o.resetKeyframeRequestsLocked()
	o.resetAudioLocked(0)
	if o.warm {
		// The encoder was pre-opened for this stream in the background (or its
		// open is still running) and has not encoded a picture yet, so the
		// consumer's first encoded picture is its opening IDR.
		o.recomputeEncodeLocked()
		return
	}
	o.invalidateEncoderOpenLocked()
	o.retireEncoderLocked()
	o.recomputeEncodeLocked()
}

// airPlayPastOpeningLocked reports whether an AirPlay video stream cannot be
// passed through to a consumer that still waits for its first keyframe: the
// opening keyframe was followed by other pictures, or the tap started after
// it. The caller holds o.mu.
func (o *liveOutput) airPlayPastOpeningLocked() bool {
	if o.source != recordSourceAirPlay || o.audioOnly {
		return false
	}
	return o.streamPictures > 1 || (o.streamPictures == 1 && len(o.openingSample) == 0)
}

// maybePreopenLocked starts the background encoder open for an AirPlay video
// stream so a consumer that joins after the opening keyframe — and must be
// served by the encoder — gets its first picture without the encoder's
// half-second open. It runs once per stream; an encoder that expires after
// liveWarmGrace without consumers is not reopened until the stream resets.
// The caller holds o.mu.
func (o *liveOutput) maybePreopenLocked() {
	if o.warmTried || o.encFailed || o.encode || o.source != recordSourceAirPlay || o.audioOnly {
		return
	}
	if o.encoderAvailable == nil || !o.encoderAvailable() {
		return
	}
	// Past the opening keyframe always; at the opening keyframe only while a
	// consumer is watching, so a later reconnect is served at once too.
	if o.streamPictures == 0 || (o.streamPictures == 1 && len(o.subs) == 0) {
		return
	}
	o.warmTried = true
	o.warm = true
	o.warmSince = o.now()
}

// recomputeEncodeLocked sets encode from the consumers that receive the
// re-encoded stream. An encoder that is open (or opening) is kept across the
// change: it becomes the warm encoder when the last encoded consumer leaves,
// and is adopted when a later consumer needs it. The caller holds o.mu.
func (o *liveOutput) recomputeEncodeLocked() bool {
	anyEncoded := false
	for sub := range o.subs {
		if sub.encoded {
			anyEncoded = true
			break
		}
	}
	want := o.source == recordSourceAirPlay && !o.audioOnly && anyEncoded && !o.encFailed &&
		o.encoderAvailable != nil && o.encoderAvailable()
	if want == o.encode {
		return false
	}
	o.encode = want
	return true
}

// retireEncoderLocked detaches the encoder worker; the worker finishes the
// picture in flight, closes the native encoder and exits. The caller holds
// o.mu.
func (o *liveOutput) retireEncoderLocked() {
	if o.enc != nil {
		o.enc.stop()
		o.enc = nil
	}
	o.picW, o.picH = 0, 0
	o.keyPending = false
}

// stopTapLocked ends tapping after the last subscriber left. The caller holds
// o.mu. An open encoder stays warm for liveWarmGrace so a consumer that
// reconnects does not wait for the encoder's open again; the tap's clock keeps
// running with it so timestamps stay monotonic for the encoder.
func (o *liveOutput) stopTapLocked() {
	o.resetKeyframeRequestsLocked()
	o.encode = false
	if o.enc != nil && o.source != "" {
		o.warm = true
		o.warmTried = true
		o.warmSince = o.now()
		o.videoStarted = false
		o.resetAudioLocked(o.timelineSamplesLocked())
		return
	}
	o.invalidateEncoderOpenLocked()
	o.retireEncoderLocked()
	o.warm = false
	o.warmSince = time.Time{}
	o.resetAudioLocked(0)
	o.base = time.Time{}
	o.lastVideoTS = 0
	o.lastKeyTS = 0
	o.videoStarted = false
}

// expireWarmLocked closes an encoder kept warm after the last subscriber left
// once liveWarmGrace has passed. The caller holds o.mu.
func (o *liveOutput) expireWarmLocked() {
	if !o.warm || o.enc == nil || len(o.subs) > 0 {
		return
	}
	if o.now().Sub(o.warmSince) <= liveWarmGrace {
		return
	}
	o.invalidateEncoderOpenLocked()
	o.retireEncoderLocked()
	o.encode = false
	o.warm = false
	o.warmSince = time.Time{}
	o.resetKeyframeRequestsLocked()
	o.resetAudioLocked(0)
	o.base = time.Time{}
	o.lastVideoTS = 0
	o.lastKeyTS = 0
	o.videoStarted = false
}

// askKeyframe requests a fresh keyframe from the Android session outside the
// lock.
func (o *liveOutput) askKeyframe() {
	if o.requestKeyframe == nil {
		return
	}
	go o.requestKeyframe()
}

// resetKeyframeRequestsLocked clears the Android keyframe request state. The
// caller holds o.mu.
func (o *liveOutput) resetKeyframeRequestsLocked() {
	o.keyReqPending = false
	o.lastKeyReqAt = time.Time{}
}

// tapTSLocked is the current position on the tap's millisecond timeline. The
// caller holds o.mu.
func (o *liveOutput) tapTSLocked() int64 {
	if o.base.IsZero() {
		return 0
	}
	ts := o.now().Sub(o.base).Milliseconds()
	if ts < 0 {
		return 0
	}
	return ts
}

// encodedSubscriberWaitingLocked reports whether a consumer of the re-encoded
// stream has not received its first keyframe yet. The caller holds o.mu.
func (o *liveOutput) encodedSubscriberWaitingLocked() bool {
	for sub := range o.subs {
		if sub.encoded && !sub.started {
			return true
		}
	}
	return false
}

// encodedSubscriberInBurstLocked reports whether a consumer of the re-encoded
// stream is inside its opening keyframe burst at tap time ts. The caller holds
// o.mu.
func (o *liveOutput) encodedSubscriberInBurstLocked(ts int64) bool {
	for sub := range o.subs {
		if sub.encoded && sub.inBurst(ts) {
			return true
		}
	}
	return false
}

// maybeRequestAndroidKeyframeLocked asks the Android session for a fresh
// keyframe when a consumer is waiting for its first picture or is inside its
// keyframe window, and the pacing allows it. Every request restarts the
// phone's video encoder (scrcpy's ResetVideo), so inside the burst the next
// request goes out as soon as the previous keyframe arrived, and after the
// burst requests are spaced liveKeyframeReqGap apart until the window closes.
// The caller holds o.mu.
func (o *liveOutput) maybeRequestAndroidKeyframeLocked(ts int64) {
	if o.requestKeyframe == nil || o.source != recordSourceAndroid || o.audioOnly || o.encode {
		return
	}
	waiting, inBurst, inWindow := false, false, false
	for sub := range o.subs {
		if !sub.started {
			waiting = true
			continue
		}
		if sub.inBurst(ts) {
			inBurst = true
		}
		if ts-sub.burstTS < liveKeyframeWindowMs {
			inWindow = true
		}
	}
	if !waiting && !inBurst && !inWindow {
		return
	}
	if !o.lastKeyReqAt.IsZero() {
		elapsed := o.now().Sub(o.lastKeyReqAt)
		if o.keyReqPending {
			if elapsed < liveKeyframeReqTimeout {
				return
			}
		} else if !waiting && !inBurst && elapsed < liveKeyframeReqGap {
			return
		}
	}
	o.lastKeyReqAt = o.now()
	o.keyReqPending = true
	o.askKeyframe()
}

// accessUnitFlags reports whether an access unit contains a coded slice (a
// picture), the same test AVCCSample applies, and whether any of its slices is
// an IDR picture (keyframe).
func accessUnitFlags(nals [][]byte) (picture, keyframe bool) {
	for _, nal := range nals {
		if len(nal) == 0 {
			continue
		}
		t := nal[0] & 0x1f
		if t == 5 {
			return true, true
		}
		if t >= 1 && t <= 4 {
			picture = true
		}
	}
	return picture, false
}

// WriteVideo feeds one H.264 access unit from the frame sink, mirroring the
// screen recorder's tap. The picture count and parameter sets are tracked even
// while nobody is watching, so a tap started mid-stream knows it must encode
// and a passthrough fallback (no H.264 encoder available) can start a consumer
// that connects later.
func (o *liveOutput) WriteVideo(data []byte, valid bool) {
	if o == nil || !valid || len(data) == 0 {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return
	}
	o.expireWarmLocked()
	// The header scan reads only the parameter sets and the first coded
	// slice, so a tap with no subscriber does not walk the slice body.
	sps, pps, picture, keyframe := record.ScanAnnexBHead(data)
	if picture && o.streamPictures < 1<<30 {
		o.streamPictures++
	}
	// Parameter sets are cached even while nobody is watching: an AirPlay tap
	// that has to fall back to passthrough (no H.264 encoder available) needs
	// the stream configuration the moment a consumer connects.
	if len(sps) > 0 || len(pps) > 0 {
		o.rememberParameterSetsLocked(sps, pps)
	}
	// The opening keyframe of an AirPlay stream is kept so a consumer that
	// connects while the stream is still at that keyframe can be started from
	// copies of it (see broadcastOpeningLocked).
	opening := o.source == recordSourceAirPlay && !o.audioOnly && o.streamPictures == 1
	if opening && keyframe && picture && o.streamCfg != nil {
		nals := record.SplitAnnexBInto(o.nals, data)
		o.nals = nals
		if sample, key, has := record.AVCCSample(nals); key && has && len(sample) > 0 {
			o.openingSample = sample
		}
	}
	// An AirPlay stream past its opening keyframe needs the encoder for any
	// consumer that joins later; pre-open it in the background so that
	// consumer's first picture does not wait for the encoder's half-second
	// open. One picture is requested from the sink to learn the decoder's
	// picture layout.
	o.maybePreopenLocked()
	if len(o.subs) == 0 || o.audioOnly || o.source == "" || !picture {
		return
	}
	cfg := o.streamCfg
	if cfg == nil {
		return // wait for a complete decoder configuration
	}
	ts := o.videoTSLocked()
	if opening && keyframe && len(o.openingSample) > 0 {
		o.broadcastOpeningLocked(ts, o.openingSample, cfg)
		return
	}
	nals := record.SplitAnnexBInto(o.nals, data)
	o.nals = nals
	o.broadcastVideoLocked(ts, keyframe, nals, cfg, false)
}

// broadcastOpeningLocked starts every waiting consumer of an AirPlay
// passthrough stream on the stream's opening keyframe, sent liveOpeningCopies
// times with timestamps one millisecond apart. A player that probes the stream
// (OBS's Media Source) reads about 40 video frames (FFmpeg's FLV probe) and
// discards them; with the opening keyframe repeated, the first frame after the
// probe is again the opening IDR, so playback starts at once with the picture
// the phone sent, without waiting for the encoder. The copies are identical,
// so the phone's later inter frames — which reference that picture — decode
// correctly after any of them. The caller holds o.mu.
func (o *liveOutput) broadcastOpeningLocked(ts int64, sample []byte, cfg *record.VideoConfig) {
	if cfg == nil || len(cfg.AvcC) == 0 || len(sample) == 0 {
		return
	}
	o.prepareAudioLocked(ts)
	// The burst's copies and silence fill are ordered together on the audio
	// worker: its AAC frames must stay interleaved with the copies because a
	// player's FLV probe finishes on the copies once it has the audio
	// parameters and a first audio frame. Encoding runs on the worker, off
	// o.mu and off the frame path; sendOpening queues the prepared tags in the
	// same order the synchronous path used.
	o.enqueueAudioLocked(liveAudioItem{
		op:     liveAudioOpening,
		ts:     ts,
		sample: append([]byte(nil), sample...),
		cfg:    cfg,
	})
}

// sendOpening queues the opening burst's metadata, sequence headers, repeated
// keyframe copies and the pre-encoded silence packets in their stream order.
// Called on the audio worker; takes o.mu to queue tags.
func (o *liveOutput) sendOpening(gen, seq uint64, ts int64, sample []byte, cfg *record.VideoConfig, asc []byte, base, padding int64, steps map[int][]decode.EncodedPacket, finalPackets []decode.EncodedPacket) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || gen != o.audioGen {
		return
	}
	// The tags are built once and shared by every waiting subscriber: they are
	// immutable once queued.
	var metaTag, cfgTag []byte
	var openingTags [][]byte
	last := ts
	for sub := range o.subs {
		if sub.encoded || sub.started {
			continue
		}
		if !sub.metaSent {
			if metaTag == nil {
				metaTag = record.FLVMetadataTag(o.metadataLocked(cfg))
			}
			if metaTag == nil || !o.sendToLocked(sub, metaTag) {
				continue
			}
			sub.metaSent = true
		}
		if cfgTag == nil {
			cfgTag = record.FLVVideoConfigTag(uint32(ts), cfg.AvcC)
		}
		if cfgTag == nil || !o.sendToLocked(sub, cfgTag) {
			continue
		}
		sub.avcSent = true
		sub.avc = cfg.AvcC
		sub.started = true
		sub.burstTS = ts
		sub.burstFrames = 0
		// Audio items enqueued after this opening burst carry higher sequence
		// numbers and reach this subscriber; pre-burst audio does not.
		sub.audioSeq = seq - 1
		o.videoStarted = true
		if openingTags == nil {
			openingTags = make([][]byte, liveOpeningCopies)
			for i := range openingTags {
				openingTags[i] = record.FLVVideoTag(uint32(ts+int64(i)), true, sample, 0)
			}
		}
		for i := 0; i < liveOpeningCopies; i++ {
			tag := openingTags[i]
			if tag == nil || !o.sendToLocked(sub, tag) {
				break
			}
			sub.burstFrames++
			if i == 0 && len(asc) > 0 && !sub.aacSent {
				if !o.sendToLocked(sub, record.FLVAudioConfigTag(uint32(ts), asc)) {
					break
				}
				sub.aacSent = true
				sub.aac = asc
			}
			// Interleave the pre-encoded silence fill at the same points the
			// picture-clock ticks used to encode it: the first AAC frame
			// lands during the copies, so a probe that waits for audio as well
			// as its 40 video frames still finishes on the copies.
			if pkts := steps[i]; len(pkts) > 0 {
				o.sendPreparedAudioLocked(gen, seq, asc, base, padding, pkts)
			}
		}
		if sub.burstFrames > 0 {
			if end := ts + int64(sub.burstFrames) - 1; end > last {
				last = end
			}
		}
	}
	if last > o.lastVideoTS {
		o.lastVideoTS = last
	}
	if o.videoStarted && len(finalPackets) > 0 {
		o.sendPreparedAudioLocked(gen, seq, asc, base, padding, finalPackets)
	}
}

// rememberParameterSetsLocked updates the cached stream configuration from
// the parameter sets of one access unit. It reports whether that produced a
// complete, valid configuration different from the one already cached.
func (o *liveOutput) rememberParameterSetsLocked(sps, pps [][]byte) bool {
	if len(sps) > 0 {
		o.streamSPS = cloneNALs(sps)
	}
	if len(pps) > 0 {
		o.streamPPS = cloneNALs(pps)
	}
	if len(o.streamSPS) == 0 || len(o.streamPPS) == 0 {
		return false
	}
	cfg, err := record.ConfigFromSPSPPS(o.streamSPS, o.streamPPS)
	if err != nil {
		return false
	}
	if o.streamCfg != nil && bytes.Equal(o.streamCfg.AvcC, cfg.AvcC) {
		return false
	}
	o.streamCfg = cfg
	return true
}

// videoTSLocked is the wall-clock timestamp of the current picture.
func (o *liveOutput) videoTSLocked() int64 {
	ts := o.now().Sub(o.base).Milliseconds()
	if ts < 0 {
		ts = 0
	}
	if ts < o.lastVideoTS {
		ts = o.lastVideoTS
	}
	o.lastVideoTS = ts
	return ts
}

// WantsPictures reports whether the frame sink should hand the current
// decoded picture to WritePicture: every picture while the encoder serves a
// consumer, and one picture to open a pre-opened encoder in the background
// (or to reopen it at a new picture size) while passthrough continues.
func (o *liveOutput) WantsPictures() bool {
	if o == nil {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || (!o.encode && !o.warm) {
		return false
	}
	if o.encOpening {
		return false // the encoder opens in the background; no picture needed yet
	}
	if o.encode && len(o.subs) > 0 {
		return true
	}
	return o.warm && o.enc == nil
}

// WritePicture feeds one decoded picture to an encoding tap. It never waits
// for the encoder: the picture is copied into the worker's queue picture and
// handed to the encoder worker, which encodes the newest picture and skips any
// it could not keep up with. The full-frame copy runs outside o.mu so the
// consumers, the audio path and the stop/reset paths never wait for it. The
// first picture (and the first after a size change) starts opening a fresh
// H.264 encoder in the background; its IDR opens the stream for the consumers
// of the re-encoded stream. A picture is marked for an IDR when such a
// consumer is waiting for a keyframe, is inside its opening burst, or the
// wall-clock keyframe interval has passed.
func (o *liveOutput) WritePicture(frame decode.SystemFrame) {
	if o == nil {
		return
	}
	o.mu.Lock()
	if o.closed || (!o.encode && !o.warm) || frame.Width <= 0 || frame.Height <= 0 {
		o.mu.Unlock()
		return
	}
	if o.enc == nil || frame.Width != o.picW || frame.Height != o.picH {
		if o.enc != nil {
			o.retireEncoderLocked()
		}
		if !o.encOpening || frame.Width != o.openW || frame.Height != o.openH || frame.Format != o.openFormat {
			// Only a consumer that is waiting justifies a software encoder; a
			// pre-open for no consumer (warmOnly) is skipped where the hardware
			// encoder is unavailable.
			o.startEncoderOpenLocked(frame.Width, frame.Height, frame.Format, !o.encode)
		}
		o.mu.Unlock()
		return
	}
	if !o.encode || len(o.subs) == 0 {
		o.mu.Unlock()
		return // passthrough is being served; the encoder is only kept warm
	}
	le := o.enc
	p := le.takePicture()
	if p == nil {
		o.mu.Unlock()
		return
	}
	ts := o.now().Sub(o.base).Milliseconds()
	if ts < 0 {
		ts = 0
	}
	if ts < o.lastVideoTS {
		ts = o.lastVideoTS
	}
	// One keyframe request at a time: a picture submitted while a forced
	// picture is still inside the encoder needs no request of its own (the IDR
	// in flight opens the stream and starts waiting subscribers), and asking
	// again would double the keyframe or, with a slow encoder, turn every
	// picture into an IDR.
	forceKey := false
	if !o.keyPending {
		if ts-o.lastKeyTS >= o.keyframeIntervalLocked() || o.encodedSubscriberInBurstLocked(ts) || o.encodedSubscriberWaitingLocked() {
			forceKey = true
		}
	}
	if forceKey {
		o.keyPending = true
	}
	o.mu.Unlock()

	fillPicture(p, frame, ts, forceKey)

	o.mu.Lock()
	if !o.closed && o.enc == le {
		le.enqueuePicture(p, ts, forceKey)
		o.mu.Unlock()
		return
	}
	o.mu.Unlock()
	le.discardPicture(p)
}

// keyframeIntervalLocked is the steady keyframe interval for the open encoder:
// the hardware encoder gets the shorter one; the software encoder's lookahead
// would turn a frequent forced keyframe into an all-IDR stream. The caller
// holds o.mu.
func (o *liveOutput) keyframeIntervalLocked() int64 {
	if o.enc != nil && o.enc.hardware() {
		return liveKeyframeIntervalHWMs
	}
	return liveKeyframeIntervalMs
}

// encodedPicture is one encoder output access unit, parsed before o.mu is
// taken so the receive thread waiting on the mutex only has to tag and queue
// it.
type encodedPicture struct {
	pts      int64
	keyframe bool
	nals     [][]byte
}

// onEncoded receives the encoder worker's output. Packets from an encoder
// that was retired or replaced in the meantime are dropped.
func (o *liveOutput) onEncoded(le *liveEncoder, ts int64, forced bool, packets []decode.EncodedPacket, err error) {
	var parsed []encodedPicture
	if err == nil && len(packets) > 0 {
		parsed = make([]encodedPicture, 0, len(packets))
		for _, p := range packets {
			nals := record.SplitAnnexB(p.Data)
			picture, key := accessUnitFlags(nals)
			if !picture {
				continue
			}
			parsed = append(parsed, encodedPicture{pts: p.PTS, keyframe: key || p.Keyframe, nals: nals})
		}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || o.enc != le {
		return
	}
	if err != nil {
		o.noteEncodeErrorLocked(err)
		return
	}
	o.encErrors = 0
	if forced {
		// The forced picture came back. If it carried a keyframe,
		// broadcastEncodedLocked records it; if the encoder ignored the request
		// the flag is cleared here so the next picture asks again.
		o.keyPending = false
	}
	o.broadcastEncodedLocked(le.cfg, parsed)
}

// liveEncodeErrorLimit is how many pictures in a row may fail to encode before
// this tap gives up on re-encoding.
const liveEncodeErrorLimit = 3

// noteEncodeErrorLocked replaces an encoder that failed a picture: one whose
// GPU device was lost fails every later picture too, so the next picture opens
// a fresh one. An encoder that keeps failing after being reopened is given up
// for this tap. The caller holds o.mu.
func (o *liveOutput) noteEncodeErrorLocked(err error) {
	o.encErrors++
	o.log.Printf("live: encode picture (%d of %d): %v", o.encErrors, liveEncodeErrorLimit, err)
	o.retireEncoderLocked()
	if o.encErrors >= liveEncodeErrorLimit {
		o.abandonEncoderLocked()
	}
}

// abandonEncoderLocked stops re-encoding for this tap. Consumers waiting for
// the re-encoded stream fall back to the source bitstream: the phone's next
// keyframe (a rotation) starts them. The caller holds o.mu.
func (o *liveOutput) abandonEncoderLocked() {
	o.encode = false
	o.warm = false
	o.encFailed = true
	for sub := range o.subs {
		sub.encoded = false
	}
}

// invalidateEncoderOpenLocked makes any in-flight encoder open discard its
// result: the open compares its generation before installing the encoder.
// The caller holds o.mu.
func (o *liveOutput) invalidateEncoderOpenLocked() {
	o.encGen++
	o.encOpening = false
	o.openW, o.openH, o.openFormat = 0, 0, 0
}

// startEncoderOpenLocked opens the Media Foundation H.264 encoder for the
// given picture format in the background. warmOnly marks a pre-open for no
// consumer: only a hardware encoder is kept warm then, so the open is skipped
// where the hardware encoder already fell back to the software one (bail out
// and mark warm not wanted, as the recorder's warm pre-open does). When it
// finishes, the encoder is installed under o.mu unless a reset, stop, close or
// size change superseded this open (encGen moved on), in which case it is
// closed. The caller holds o.mu.
func (o *liveOutput) startEncoderOpenLocked(width, height int, format int32, warmOnly bool) {
	o.encGen++
	gen := o.encGen
	o.encOpening = true
	o.openW, o.openH, o.openFormat = width, height, format
	done := make(chan struct{})
	o.encDone = done
	go func() {
		defer close(done)
		if warmOnly && o.hardwareUnavailable != nil && o.hardwareUnavailable(format) {
			o.mu.Lock()
			if o.encGen == gen {
				o.encOpening = false
				o.warm = false
			}
			o.mu.Unlock()
			return
		}
		enc, cfg, err := o.openEncoder(width, height, format, liveQuality, liveGOP)
		o.mu.Lock()
		defer o.mu.Unlock()
		if o.encGen != gen {
			if enc != nil {
				enc.Close()
			}
			return
		}
		o.encOpening = false
		if err != nil {
			o.log.Printf("live: %v", err)
			o.abandonEncoderLocked()
			return
		}
		o.enc = newLiveEncoder(enc, cfg, o.onEncoded)
		o.picW, o.picH = width, height
	}()
}

// waitEncoder blocks until the background encoder open (if any) returns and
// the encoder worker (if any) has no picture in flight. Tests use it; the
// frame path never waits.
func (o *liveOutput) waitEncoder() {
	for {
		o.mu.Lock()
		opening := o.encOpening
		le := o.enc
		done := o.encDone
		o.mu.Unlock()
		if opening {
			if done == nil {
				return
			}
			<-done
			continue
		}
		if le != nil {
			le.waitIdle()
		}
		return
	}
}

// broadcastEncodedLocked sends the encoder's parsed pictures as FLV video
// tags. The caller holds o.mu.
func (o *liveOutput) broadcastEncodedLocked(cfg *record.VideoConfig, pictures []encodedPicture) {
	for _, p := range pictures {
		ts := p.pts
		if ts < o.lastVideoTS {
			ts = o.lastVideoTS
		}
		o.lastVideoTS = ts
		if p.keyframe {
			o.lastKeyTS = ts
			o.keyPending = false
		}
		o.broadcastVideoLocked(ts, p.keyframe, p.nals, cfg, true)
	}
}

// broadcastVideoLocked sends one access unit to the subscribers of one stream
// kind: the source bitstream (encoded false) or the re-encoded stream (encoded
// true). A subscriber that has not started yet receives nothing until the next
// keyframe, then the metadata, the AVC sequence header and the keyframe; a
// configuration change mid-stream sends a new sequence header before the
// keyframe that belongs to it. The caller holds o.mu.
func (o *liveOutput) broadcastVideoLocked(ts int64, keyframe bool, nals [][]byte, cfg *record.VideoConfig, encoded bool) {
	if cfg == nil || len(cfg.AvcC) == 0 {
		return
	}
	// A frame that no subscriber of this stream kind receives is not tagged at
	// all: when every consumer takes the re-encoded stream, the source frames
	// only advance the picture count.
	any := false
	for sub := range o.subs {
		if sub.encoded == encoded {
			any = true
			break
		}
	}
	if !any {
		return
	}
	if keyframe {
		// Open the audio track (or turn it off, if its encoder cannot be
		// opened) before the metadata that announces it is written.
		o.prepareAudioLocked(ts)
	}
	ut := uint32(ts)
	videoTag := record.FLVVideoTagNALS(ut, keyframe, nals, 0)
	if videoTag == nil {
		return // no picture data or payload does not fit a 24-bit FLV tag size
	}
	// The sequence header is built only when a subscriber actually needs it,
	// and shared by all that do.
	var cfgTag []byte
	sent := false
	for sub := range o.subs {
		if sub.encoded != encoded {
			continue
		}
		if !sub.started {
			if !keyframe {
				continue
			}
			if !sub.metaSent {
				if !o.sendToLocked(sub, record.FLVMetadataTag(o.metadataLocked(cfg))) {
					continue
				}
				sub.metaSent = true
			}
			if cfgTag == nil {
				cfgTag = record.FLVVideoConfigTag(ut, cfg.AvcC)
			}
			if cfgTag == nil || !o.sendToLocked(sub, cfgTag) {
				continue
			}
			sub.avcSent = true
			sub.avc = cfg.AvcC
			sub.started = true
			sub.burstTS = ts
			sub.burstFrames = 0
			sub.audioSeq = o.audioSeq
		} else if !sub.avcSent || !bytes.Equal(sub.avc, cfg.AvcC) {
			if !keyframe {
				continue // wait for the keyframe the new configuration opens
			}
			if cfgTag == nil {
				cfgTag = record.FLVVideoConfigTag(ut, cfg.AvcC)
			}
			if cfgTag == nil || !o.sendToLocked(sub, cfgTag) {
				continue
			}
			sub.avcSent = true
			sub.avc = cfg.AvcC
		}
		if o.sendToLocked(sub, videoTag) {
			sub.burstFrames++
			o.videoStarted = true
			sent = true
		}
	}
	// Audio only advances with a picture that reached a subscriber of this
	// stream kind: a source frame that was skipped because every consumer
	// receives the re-encoded stream must not move the audio timeline (or
	// emit audio tags the encoder's packets do not account for).
	if sent {
		o.audioTickLocked(ts)
	}
	if o.source == recordSourceAndroid && !o.audioOnly && !o.encode {
		if keyframe {
			// The phone answered with a keyframe: another request may go out
			// (inside the burst, right away).
			o.keyReqPending = false
		}
		o.maybeRequestAndroidKeyframeLocked(ts)
	}
}

// metadataLocked describes the stream for the onMetaData tag.
func (o *liveOutput) metadataLocked(cfg *record.VideoConfig) record.FLVMetadata {
	meta := record.FLVMetadata{
		HasVideo:        !o.audioOnly,
		HasAudio:        o.audioTrack,
		AudioSampleRate: 48000,
		AudioChannels:   2,
	}
	if cfg != nil {
		meta.Width, meta.Height = cfg.Width, cfg.Height
	}
	return meta
}

// prepareAudioLocked asks the audio worker to open the stream's audio track
// at the given picture timestamp (the track is turned off on the worker when
// the encoder cannot be opened). The opening itself runs off o.mu and off the
// video producer thread. The caller holds o.mu.
func (o *liveOutput) prepareAudioLocked(ts int64) {
	if o.audioOnly || !o.audioTrack || o.source == "" {
		return
	}
	if o.aac != nil && o.audioStarted {
		return
	}
	o.enqueueAudioLocked(liveAudioItem{op: liveAudioPrepare, ts: ts, target: ts * (48000 / 1000)})
}

// requestAudioOpenLocked queues an encoder pre-open for a consumer that just
// connected (or a source that just went live with consumers attached) and
// returns a channel closed when the attempt has finished, or nil when nothing
// was queued. The caller releases o.mu before waiting so the open never runs
// under the lock or on the frame path.
func (o *liveOutput) requestAudioOpenLocked() chan struct{} {
	if !o.audioTrack || o.aacFailed || o.aac != nil || o.source == "" || o.audioW == nil {
		return nil
	}
	o.audioSeq++
	done := make(chan struct{})
	o.audioW.enqueue(liveAudioItem{op: liveAudioOpen, gen: o.audioGen, seq: o.audioSeq, done: done})
	return done
}

// audioTickLocked keeps the stream's audio track moving with the picture
// clock while the source sends no audio (before AirPlay's audio stream
// starts, or for a video-only source): the audio worker encodes silence up to
// the picture's timestamp, in order with the rest of the audio work. While
// real audio is arriving (within liveAudioHold) WriteAudio owns the timeline
// and nothing is injected here, so real samples are never replaced by
// silence. The caller holds o.mu.
func (o *liveOutput) audioTickLocked(ts int64) {
	if o.audioOnly || !o.audioTrack || !o.videoStarted || o.source == "" || len(o.subs) == 0 {
		return
	}
	if !o.lastAudioAt.IsZero() && o.now().Sub(o.lastAudioAt) < liveAudioHold {
		return
	}
	o.enqueueAudioLocked(liveAudioItem{op: liveAudioTick, ts: ts, target: ts * (48000 / 1000)})
}

// WriteAudio feeds decoded 48 kHz stereo PCM (interleaved signed 16-bit) to
// the tap. The chunk is queued (copied) for the audio worker, which places it
// on a continuous sample timeline by its wall clock: leading and inter-chunk
// gaps are filled with silence so the AAC track stays in step with the
// picture, and long pauses restart the timeline. A chunk shorter than two
// samples is ignored.
func (o *liveOutput) WriteAudio(samples []int16, sampleRate, channels int) {
	if o == nil || len(samples) < 2 || len(samples)%2 != 0 || sampleRate != 48000 || channels != 2 {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return
	}
	o.expireWarmLocked()
	if len(o.subs) == 0 || !o.withAudio || o.source == "" {
		return
	}
	ts := o.now().Sub(o.base).Milliseconds()
	if ts < 0 {
		ts = 0
	}
	if ts < o.lastAudioTS {
		ts = o.lastAudioTS
	}
	o.lastAudioTS = ts
	o.lastAudioAt = o.now()
	pcm := append([]int16(nil), samples...)
	o.enqueueAudioLocked(liveAudioItem{op: liveAudioPCM, ts: ts, target: ts * (48000 / 1000), pcm: pcm})
}

// liveSilencePCM is the 100 ms digital-silence block the audio worker feeds
// the AAC encoder. It is read-only and shared: Encode copies its input.
var liveSilencePCM = make([]int16, 4800*2)

// broadcastAudio sends AAC frames produced from the audio work item seq on
// stream generation gen to the subscribers, building each FLV tag once. A
// video stream's subscribers receive audio only once their picture has
// started and only for work enqueued after that; an audio-only session starts
// them on its first audio frame. It runs on the audio worker and takes o.mu
// to queue tags.
func (o *liveOutput) broadcastAudio(gen, seq uint64, asc []byte, base, padding int64, packets []decode.EncodedPacket) {
	if len(packets) == 0 || len(asc) == 0 {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || gen != o.audioGen || o.aac == nil {
		return
	}
	o.sendPreparedAudioLocked(gen, seq, asc, base, padding, packets)
}

// sendPreparedAudioLocked builds the FLV audio tags for packets once and
// queues them for every started subscriber whose audio sequence allows it. A
// video stream's subscribers receive audio only once their picture has started
// and only for work enqueued after that; an audio-only session starts them on
// its first audio frame. gen must still be the current audio generation. The
// caller holds o.mu.
func (o *liveOutput) sendPreparedAudioLocked(gen, seq uint64, asc []byte, base, padding int64, packets []decode.EncodedPacket) {
	if len(packets) == 0 || len(asc) == 0 || o.closed || gen != o.audioGen || o.aac == nil {
		return
	}
	pts := func(p decode.EncodedPacket) uint32 {
		sample := base + p.PTS + padding
		if sample < 0 {
			sample = 0
		}
		return uint32(sample * 1000 / 48000)
	}
	// Each tag is built once per packet and shared by every subscriber: the
	// bytes are immutable once queued.
	tags := make([][]byte, 0, len(packets))
	for _, p := range packets {
		if tag := record.FLVAudioTag(pts(p), p.Data); tag != nil {
			tags = append(tags, tag)
		}
	}
	var cfgTag []byte
	for sub := range o.subs {
		if !sub.started {
			if !o.audioOnly {
				continue
			}
			if !sub.metaSent {
				if !o.sendToLocked(sub, record.FLVMetadataTag(o.metadataLocked(nil))) {
					continue
				}
				sub.metaSent = true
			}
			sub.started = true
			sub.audioSeq = seq - 1
		}
		if seq <= sub.audioSeq {
			continue // work enqueued before the subscriber started
		}
		if !sub.aacSent || !bytes.Equal(sub.aac, asc) {
			if cfgTag == nil {
				cfgTag = record.FLVAudioConfigTag(pts(packets[0]), asc)
			}
			if cfgTag == nil || !o.sendToLocked(sub, cfgTag) {
				continue
			}
			sub.aacSent = true
			sub.aac = asc
		}
		for _, tag := range tags {
			if !o.sendToLocked(sub, tag) {
				break
			}
		}
	}
}

// sendToLocked queues one FLV tag for sub, dropping a consumer that has
// fallen more than liveSubscriberBuffer tags behind. It reports whether the
// tag was queued; a dropped subscriber's channel is closed, so callers must
// not send again after false. The caller holds o.mu.
func (o *liveOutput) sendToLocked(sub *liveSubscriber, tag []byte) bool {
	if _, ok := o.subs[sub]; !ok {
		return false
	}
	select {
	case sub.ch <- tag:
		return true
	default:
		o.dropSubLocked(sub)
		return false
	}
}

// dropSubLocked disconnects a consumer whose queue is full. The caller holds
// o.mu.
func (o *liveOutput) dropSubLocked(sub *liveSubscriber) {
	if _, ok := o.subs[sub]; !ok {
		return
	}
	delete(o.subs, sub)
	close(sub.ch)
	o.log.Printf("live: slow consumer dropped (%d left)", len(o.subs))
	if len(o.subs) == 0 {
		o.stopTapLocked()
	} else {
		o.recomputeEncodeLocked()
	}
}

// addSub registers one HTTP consumer, starting the tap for the first one.
func (o *liveOutput) addSub() (*liveSubscriber, bool) {
	return o.addSubTagged(false)
}

// addSubTagged registers one HTTP consumer. srt marks the connection opened
// by the SRT relay (?consumer=srt): it is a subscriber like any other for the
// tap, but Clients and state do not count it as an OBS client.
func (o *liveOutput) addSubTagged(srt bool) (*liveSubscriber, bool) {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return nil, false
	}
	if o.maxSubs > 0 && len(o.subs) >= o.maxSubs {
		o.mu.Unlock()
		o.log.Printf("live: consumer refused (limit of %d reached)", o.maxSubs)
		return nil, false
	}
	o.expireWarmLocked()
	if o.subs == nil {
		o.subs = make(map[*liveSubscriber]struct{})
	}
	sub := &liveSubscriber{ch: make(chan []byte, liveSubscriberBuffer), srt: srt}
	// An AirPlay stream that cannot be passed through to a waiting consumer
	// (it is past its opening keyframe, or the tap started after it) serves the
	// consumer with the re-encoded stream; the encoder is pre-opened for it.
	if o.airPlayPastOpeningLocked() && o.encoderAvailable != nil && o.encoderAvailable() && !o.encFailed {
		sub.encoded = true
	}
	o.subs[sub] = struct{}{}
	if len(o.subs) == 1 && o.base.IsZero() {
		o.startTapLocked()
	}
	o.recomputeEncodeLocked()
	// A consumer that connects while an AirPlay stream is still at its opening
	// keyframe is started from copies of that keyframe. Its audio sequence
	// header is queued right after the first copy, so the AAC encoder is asked
	// to open first; the wait happens outside o.mu and off the frame path.
	opening := !sub.encoded && o.source == recordSourceAirPlay && !o.audioOnly && o.streamPictures == 1 &&
		len(o.openingSample) > 0 && o.streamCfg != nil
	openDone := o.requestAudioOpenLocked()
	if !opening {
		o.maybeRequestAndroidKeyframeLocked(o.tapTSLocked())
		n := len(o.subs)
		o.mu.Unlock()
		if openDone != nil {
			<-openDone
		}
		o.log.Printf("live: consumer connected (%d total)", n)
		return sub, true
	}
	o.mu.Unlock()
	if openDone != nil {
		<-openDone
	}
	o.mu.Lock()
	if _, ok := o.subs[sub]; ok {
		o.broadcastOpeningLocked(o.videoTSLocked(), o.openingSample, o.streamCfg)
		o.maybeRequestAndroidKeyframeLocked(o.tapTSLocked())
	}
	n := len(o.subs)
	o.mu.Unlock()
	o.log.Printf("live: consumer connected (%d total)", n)
	return sub, true
}

// removeSub unregisters a consumer and stops the tap once none remain.
func (o *liveOutput) removeSub(sub *liveSubscriber) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, ok := o.subs[sub]; !ok {
		return
	}
	delete(o.subs, sub)
	close(sub.ch)
	if len(o.subs) == 0 {
		o.stopTapLocked()
	} else {
		o.recomputeEncodeLocked()
	}
	o.log.Printf("live: consumer disconnected (%d left)", len(o.subs))
}

// ServeHTTP streams the live FLV feed. It is mounted on the dedicated
// localhost listener; OBS uses it as a Media Source URL.
func (o *liveOutput) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/live.flv" && r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	sub, ok := o.addSubTagged(r.URL.Query().Get("consumer") == "srt")
	if !ok {
		http.Error(w, "live output is closed or at its consumer limit", http.StatusServiceUnavailable)
		return
	}
	defer o.removeSub(sub)

	hasAudio, hasVideo := o.headerFlags()
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(liveWriteTimeout))
	w.Header().Set("Content-Type", "video/x-flv")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(record.FLVFileHeader(hasAudio, hasVideo)); err != nil {
		return
	}
	flusher.Flush()

	ctx := r.Context()
	for {
		var tag []byte
		var open bool
		select {
		case <-ctx.Done():
			return
		case tag, open = <-sub.ch:
			if !open {
				return
			}
		}
		_ = rc.SetWriteDeadline(time.Now().Add(liveWriteTimeout))
		if _, err := w.Write(tag); err != nil {
			return
		}
		// Coalesce the tags already queued behind this one before flushing: a
		// joining consumer's opening burst and a slow consumer's backlog then
		// cost one flush instead of one per tag, while a live stream with at
		// most one tag waiting still flushes every tag at once.
		for drained := 1; drained < liveFlushBatch; drained++ {
			if ctx.Err() != nil {
				break
			}
			select {
			case next, ok := <-sub.ch:
				if !ok {
					flusher.Flush()
					return
				}
				if _, err := w.Write(next); err != nil {
					return
				}
				continue
			default:
			}
			break
		}
		flusher.Flush()
	}
}

// headerFlags reports whether the stream currently carries audio and video,
// for the FLV file header. A connection that arrives before the source is
// known advertises both.
func (o *liveOutput) headerFlags() (hasAudio, hasVideo bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.source == "" {
		return true, true
	}
	return o.audioTrack, !o.audioOnly
}

// Close ends every consumer's stream and releases the encoders.
func (o *liveOutput) Close() {
	if o == nil {
		return
	}
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return
	}
	o.closed = true
	o.audioGen++
	o.invalidateEncoderOpenLocked()
	for sub := range o.subs {
		delete(o.subs, sub)
		close(sub.ch)
	}
	o.retireEncoderLocked()
	o.aac = nil
	o.audioASC = nil
	o.encode = false
	o.warm = false
	o.mu.Unlock()
	// The audio worker may be encoding an item that takes o.mu to broadcast;
	// wait for it after releasing the lock.
	if o.audioW != nil {
		o.audioW.close()
	}
}

// listenLive binds the live stream's loopback listener. It prefers the
// requested port so the OBS URL stays stable across launches and falls back
// to any free loopback port when that one is taken. A port of 0 always picks
// a free one.
func listenLive(port int) (net.Listener, error) {
	if port > 0 {
		if ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port))); err == nil {
			return ln, nil
		}
	}
	return net.Listen("tcp", "127.0.0.1:0")
}

// liveLoopbackOnly rejects requests whose Host header is not a loopback name
// and browser requests that come from another site, so a web page cannot
// embed the mirrored picture (and a DNS-rebinding page cannot read it). The
// stream carries no CORS header either. OBS and ffmpeg send neither an Origin
// nor a Sec-Fetch-Site header.
func liveLoopbackOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackLiveHost(r.Host) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if origins := r.Header.Values("Origin"); len(origins) > 0 {
			if len(origins) > 1 || !isLoopbackLiveOrigin(origins[0]) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
