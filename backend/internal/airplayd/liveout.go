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
// AirPlay without an H.264 encoder pass the source bitstream through unchanged;
// an AirPlay stream with a consumer connected is re-encoded from decoded
// pictures with the Media Foundation encoder (the opening keyframe itself is
// still passed through), because the iPhone sends no keyframe after the first
// until the device rotates and consumers need one on demand. Audio is the
// decoded 48 kHz stereo PCM re-encoded to AAC-LC by the FFmpeg runtime.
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
// Nothing is encoded while no subscriber is connected, apart from opening the
// encoder for the stream's first picture.
type liveOutput struct {
	log *log.Logger
	now func() time.Time

	// requestKeyframe asks the Android session for a fresh keyframe (which
	// restarts the phone's video encoder). Nil outside Android sessions.
	requestKeyframe func()
	// encoderAvailable reports whether the FFmpeg runtime carries h264_mf.
	encoderAvailable func() bool
	// newAAC opens the AAC encoder; tests replace it with a fake.
	newAAC func() (liveAACEncoder, error)
	// openEncoder opens the H.264 encoder for the live stream; tests replace it
	// with a fake. The software Media Foundation encoder (used where no
	// hardware encoder exists) holds back about 16 pictures before its first
	// output; the hardware encoder returns one packet per picture.
	openEncoder func(width, height int, format int32, quality, gop int) (liveVideoEncoder, *record.VideoConfig, error)

	mu sync.Mutex

	// url is the localhost FLV endpoint, announced in /api/state.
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
	// streamPictures counts picture access units since the last stream reset:
	// once non-zero an AirPlay tap started now must encode decoded pictures.
	streamPictures int

	// Active tap, while at least one subscriber is connected.
	subs        map[*liveSubscriber]struct{}
	base        time.Time // wall-clock origin of the tap's timestamps
	encode      bool      // re-encode decoded pictures (AirPlay mid-stream)
	enc         *liveEncoder
	picW, picH  int
	lastVideoTS int64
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
	encOpening bool
	encFailed  bool
	encGen     uint64
	openW      int
	openH      int
	openFormat int32
	encDone    chan struct{}

	// warm keeps an open encoder (and the tap's clock) after the last
	// subscriber leaves, and pre-opens it for an AirPlay stream that is
	// already past its opening keyframe, so a consumer that connects later
	// gets its first picture without the encoder's half-second open. warmTried
	// stops a failed or expired warm-up from repeating until the stream
	// resets.
	warm      bool
	warmTried bool
	warmSince time.Time

	// Audio timeline in 48 kHz stereo samples, counted from the tap's base.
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
	// liveKeyframeBurstMs is how long after a consumer receives its first
	// keyframe every picture is forced to be a keyframe (re-encoded streams)
	// and the Android session is asked for fresh keyframes as fast as it
	// delivers them (passthrough). A consumer that does not buffer the frames
	// FFmpeg reads while probing the stream (OBS's Media Source with network
	// buffering 0 sets AVFMT_FLAG_NOBUFFER) discards the IDR it read while
	// probing and starts at the first keyframe after the probe. Sending an IDR
	// for every picture during the burst means one arrives within a frame of
	// the probe finishing instead of at the next periodic keyframe. The burst
	// starts when the consumer receives its first keyframe, not when it
	// connects, so a consumer that connects before the stream starts is
	// covered as well.
	liveKeyframeBurstMs = 500
	// liveKeyframeWindowMs is how long after a consumer's first keyframe an
	// Android passthrough stream keeps asking the phone for keyframes. OBS
	// probes about 40 frames (0.7 s at 60 fps, 1.2 s at 34 fps) unless
	// fpsprobesize=0 is set, and scrcpy's encoder only makes a keyframe every
	// 10 s on its own; without the window a consumer that probed would wait
	// for the phone's next natural keyframe.
	liveKeyframeWindowMs = 2000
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
	// burstTS is the tap's millisecond timeline when the consumer received its
	// first keyframe; pictures within liveKeyframeBurstMs of it are forced to
	// be keyframes (or, on Android passthrough, trigger fresh keyframe
	// requests).
	burstTS int64
}

func newLiveOutput(logger *log.Logger) *liveOutput {
	if logger == nil {
		logger = log.Default()
	}
	return &liveOutput{
		log:              logger,
		now:              time.Now,
		encoderAvailable: decode.H264EncoderAvailable,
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

// Clients reports how many consumers are connected.
func (o *liveOutput) Clients() int {
	if o == nil {
		return 0
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.subs)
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
	if len(o.subs) > 0 {
		if o.base.IsZero() {
			o.startTapLocked()
		}
		// A tap that started while the source was still unknown, or an
		// AirPlay stream whose first picture already passed, needs the right
		// mode now.
		o.recomputeEncodeLocked()
		o.maybeRequestAndroidKeyframeLocked(o.tapTSLocked())
	}
	o.mu.Unlock()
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
	o.streamSPS, o.streamPPS, o.streamCfg = nil, nil, nil
	o.streamPictures = 0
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

// resetAudioLocked drops the AAC encoder and restarts the audio timeline at
// origin samples. The caller holds o.mu.
func (o *liveOutput) resetAudioLocked(origin int64) {
	if o.aac != nil {
		o.aac.Close()
		o.aac = nil
	}
	o.audioStarted = false
	o.audioNext = origin
	o.audioBaseSamples = 0
	o.audioPadding = 0
	o.lastAudioTS = 0
	o.lastAudioAt = time.Time{}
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
	o.resetKeyframeRequestsLocked()
	o.resetAudioLocked(0)
	if o.warm && o.encode {
		// The encoder was pre-opened for this very stream and has not encoded
		// a picture yet, so the subscriber's first picture is its opening IDR.
		o.warm = false
		o.warmSince = time.Time{}
		o.recomputeEncodeLocked()
		return
	}
	o.invalidateEncoderOpenLocked()
	o.retireEncoderLocked()
	o.recomputeEncodeLocked()
}

// recomputeEncodeLocked decides whether the active tap re-encodes decoded
// pictures: an AirPlay video stream past its opening keyframe does, because
// the iPhone sends no further keyframe until the device rotates, so a consumer
// that joined mid-stream (or that probed the opening keyframe and discarded
// it) could otherwise not be started. It reports whether the mode changed. The
// caller holds o.mu.
func (o *liveOutput) recomputeEncodeLocked() bool {
	want := o.source == recordSourceAirPlay && !o.audioOnly && o.streamPictures > 0 && !o.encFailed &&
		o.encoderAvailable != nil && o.encoderAvailable()
	if want == o.encode {
		return false
	}
	o.invalidateEncoderOpenLocked()
	o.retireEncoderLocked()
	o.encode = want
	if !want {
		o.warm = false
		o.warmSince = time.Time{}
	}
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
	if o.encode && o.enc != nil && o.source != "" {
		o.warm = true
		o.warmTried = true
		o.warmSince = o.now()
		o.videoStarted = false
		o.resetAudioLocked(o.timelineSamplesLocked())
		return
	}
	o.invalidateEncoderOpenLocked()
	o.retireEncoderLocked()
	o.encode = false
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

// subscriberWaitingLocked reports whether a consumer has not received its
// first keyframe yet. The caller holds o.mu.
func (o *liveOutput) subscriberWaitingLocked() bool {
	for sub := range o.subs {
		if !sub.started {
			return true
		}
	}
	return false
}

// subscriberInBurstLocked reports whether a consumer received its first
// keyframe less than liveKeyframeBurstMs ago on the tap's timeline. The caller
// holds o.mu.
func (o *liveOutput) subscriberInBurstLocked(ts int64) bool {
	for sub := range o.subs {
		if sub.started && ts-sub.burstTS < liveKeyframeBurstMs {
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
		age := ts - sub.burstTS
		if age < liveKeyframeBurstMs {
			inBurst = true
		}
		if age < liveKeyframeWindowMs {
			inWindow = true
		}
	}
	if !waiting && !inWindow {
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

// accessUnitHasPicture reports whether an access unit contains a coded slice
// (a picture), the same test AVCCSample applies.
func accessUnitHasPicture(nals [][]byte) bool {
	for _, nal := range nals {
		if len(nal) == 0 {
			continue
		}
		t := nal[0] & 0x1f
		if t >= 1 && t <= 5 {
			return true
		}
	}
	return false
}

// WriteVideo feeds one H.264 access unit from the frame sink, mirroring the
// screen recorder's tap. While no subscriber is connected only the picture
// count is kept, so a tap started mid-stream knows it must encode; parameter
// sets are remembered only while someone is watching.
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
	nals := record.SplitAnnexB(data)
	picture := accessUnitHasPicture(nals)
	if picture && o.streamPictures < 1<<30 {
		o.streamPictures++
	}
	// Parameter sets are cached even while nobody is watching: an AirPlay tap
	// that has to fall back to passthrough (no H.264 encoder available) needs
	// the stream configuration the moment a consumer connects.
	sps, pps := record.ExtractParameterSets(nals)
	if len(sps) > 0 || len(pps) > 0 {
		o.rememberParameterSetsLocked(sps, pps)
	}
	// An AirPlay stream already past its opening keyframe cannot be passed
	// through to a consumer that connects later; pre-open the encoder now so
	// that consumer's first picture does not wait for the encoder's half-
	// second open. One picture is requested from the sink to learn the
	// decoder's picture layout.
	if len(o.subs) == 0 && o.source == recordSourceAirPlay && !o.audioOnly && o.streamPictures > 1 &&
		!o.encode && !o.warmTried && o.encoderAvailable != nil && o.encoderAvailable() {
		o.warmTried = true
		o.warm = true
		o.warmSince = o.now()
		o.recomputeEncodeLocked()
	}
	if len(o.subs) == 0 || o.audioOnly || o.source == "" {
		return
	}
	if o.encode || !picture {
		return // decoded pictures arrive through WritePicture
	}
	sample, keyframe, hasPicture := record.AVCCSample(nals)
	if !hasPicture || len(sample) == 0 {
		return
	}
	cfg := o.streamCfg
	if cfg == nil {
		return // wait for a complete decoder configuration
	}
	o.broadcastVideoLocked(o.videoTSLocked(), keyframe, sample, cfg)
	// An AirPlay stream that starts while a consumer is already connected
	// passes its opening keyframe through, then re-encodes: the consumer may
	// have probed the stream with that keyframe and discarded it (OBS with
	// network buffering 0 does), and the iPhone sends no further keyframe
	// until the device rotates. The encoder opens in the background on the
	// next decoded picture and its IDR starts the consumer.
	if o.source == recordSourceAirPlay {
		o.recomputeEncodeLocked()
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
// decoded picture to WritePicture: while an encoding tap has subscribers, and
// for one picture to start the encoder's warm-up when nobody is watching.
func (o *liveOutput) WantsPictures() bool {
	if o == nil {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || !o.encode {
		return false
	}
	if o.encOpening {
		return false // the encoder opens in the background; no picture needed yet
	}
	if len(o.subs) > 0 {
		return true
	}
	return o.warm && o.enc == nil
}

// WritePicture feeds one decoded picture to an encoding tap. It never waits
// for the encoder: the picture is copied and handed to the encoder worker,
// which encodes the newest picture and skips any it could not keep up with.
// The first picture (and the first after a size change) starts opening a fresh
// H.264 encoder in the background; its IDR opens the stream for subscribers.
// A picture is marked for an IDR when a subscriber is waiting for a keyframe
// or the wall-clock keyframe interval has passed.
func (o *liveOutput) WritePicture(frame decode.SystemFrame) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || !o.encode || frame.Width <= 0 || frame.Height <= 0 {
		return
	}
	if len(o.subs) == 0 && o.enc != nil {
		return // warm encoder already open: nothing to encode without consumers
	}
	if o.enc == nil || frame.Width != o.picW || frame.Height != o.picH {
		if o.enc != nil {
			o.retireEncoderLocked()
		}
		if !o.encOpening || frame.Width != o.openW || frame.Height != o.openH || frame.Format != o.openFormat {
			o.startEncoderOpenLocked(frame.Width, frame.Height, frame.Format)
		}
		return
	}
	if len(o.subs) == 0 {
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
		if ts-o.lastKeyTS >= o.keyframeIntervalLocked() || o.subscriberInBurstLocked(ts) || o.subscriberWaitingLocked() {
			forceKey = true
		}
	}
	if forceKey {
		o.keyPending = true
	}
	o.enc.submit(frame, ts, forceKey)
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

// onEncoded receives the encoder worker's output. Packets from an encoder
// that was retired or replaced in the meantime are dropped.
func (o *liveOutput) onEncoded(le *liveEncoder, ts int64, forced bool, packets []decode.EncodedPacket, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || o.enc != le {
		return
	}
	if err != nil {
		o.log.Printf("live: encode picture: %v", err)
		if forced {
			o.keyPending = false
		}
		return
	}
	if forced {
		// The forced picture came back. If it carried a keyframe,
		// broadcastEncodedLocked records it; if the encoder ignored the request
		// the flag is cleared here so the next picture asks again.
		o.keyPending = false
	}
	o.broadcastEncodedLocked(le.cfg, packets)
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
// given picture format in the background. When it finishes, the encoder is
// installed under o.mu unless a reset, stop, close or size change superseded
// this open (encGen moved on), in which case it is closed. The caller holds
// o.mu.
func (o *liveOutput) startEncoderOpenLocked(width, height int, format int32) {
	o.encGen++
	gen := o.encGen
	o.encOpening = true
	o.openW, o.openH, o.openFormat = width, height, format
	done := make(chan struct{})
	o.encDone = done
	go func() {
		defer close(done)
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
			o.encode = false
			o.warm = false
			o.encFailed = true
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

// broadcastEncodedLocked turns encoder packets (Annex-B) into FLV video tags.
// The caller holds o.mu.
func (o *liveOutput) broadcastEncodedLocked(cfg *record.VideoConfig, packets []decode.EncodedPacket) {
	for _, p := range packets {
		sample, key, picture := record.AVCCSample(record.SplitAnnexB(p.Data))
		if !picture || len(sample) == 0 {
			continue
		}
		ts := p.PTS
		if ts < o.lastVideoTS {
			ts = o.lastVideoTS
		}
		o.lastVideoTS = ts
		if key || p.Keyframe {
			o.lastKeyTS = ts
			o.keyPending = false
		}
		o.broadcastVideoLocked(ts, key || p.Keyframe, sample, cfg)
	}
}

// broadcastVideoLocked sends one access unit to every subscriber. A
// subscriber that has not started yet receives nothing until the next
// keyframe, then the metadata, the AVC sequence header and the keyframe; a
// configuration change mid-stream sends a new sequence header before the
// keyframe that belongs to it. The caller holds o.mu.
func (o *liveOutput) broadcastVideoLocked(ts int64, keyframe bool, sample []byte, cfg *record.VideoConfig) {
	if cfg == nil || len(cfg.AvcC) == 0 {
		return
	}
	if keyframe {
		// Open the audio track (or turn it off, if its encoder cannot be
		// opened) before the metadata that announces it is written.
		o.prepareAudioLocked(ts)
	}
	ut := uint32(ts)
	cfgTag := record.FLVVideoConfigTag(ut, cfg.AvcC)
	videoTag := record.FLVVideoTag(ut, keyframe, sample, 0)
	if cfgTag == nil || videoTag == nil {
		return // payload does not fit a 24-bit FLV tag size
	}
	for sub := range o.subs {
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
			if !o.sendToLocked(sub, cfgTag) {
				continue
			}
			sub.avcSent = true
			sub.avc = cfg.AvcC
			sub.started = true
			sub.burstTS = ts
		} else if !sub.avcSent || !bytes.Equal(sub.avc, cfg.AvcC) {
			if !keyframe {
				continue // wait for the keyframe the new configuration opens
			}
			if !o.sendToLocked(sub, cfgTag) {
				continue
			}
			sub.avcSent = true
			sub.avc = cfg.AvcC
		}
		if o.sendToLocked(sub, videoTag) {
			o.videoStarted = true
		}
	}
	if o.videoStarted {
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

// prepareAudioLocked makes sure the stream's audio track starts at the given
// picture timestamp: the AAC encoder is opened at that point of the timeline
// (or the track is turned off when it cannot be opened). The caller holds
// o.mu.
func (o *liveOutput) prepareAudioLocked(ts int64) {
	if o.audioOnly || !o.audioTrack || o.source == "" {
		return
	}
	if o.aac != nil {
		return
	}
	target := ts * (48000 / 1000)
	if target > o.audioNext {
		o.audioNext = target
	}
	if !o.ensureAACLocked() {
		return
	}
	o.audioStarted = true
}

// ensureAACLocked opens the AAC encoder when the stream carries an audio track
// and none is open. A failure turns the audio track off for the rest of the
// tap instead of retrying on every block. The caller holds o.mu.
func (o *liveOutput) ensureAACLocked() bool {
	if !o.audioTrack || o.aacFailed {
		return false
	}
	if o.aac != nil {
		return true
	}
	enc, err := o.newAAC()
	if err != nil {
		o.log.Printf("live: AAC encoder: %v", err)
		o.withAudio = false
		o.audioTrack = false
		o.aacFailed = true
		return false
	}
	o.aac = enc
	o.audioPadding = int64(enc.InitialPadding())
	o.audioBaseSamples = o.audioNext
	return true
}

// audioTickLocked keeps the stream's audio track moving with the picture
// clock while the source sends no audio (before AirPlay's audio stream
// starts, or for a video-only source): silence is encoded up to the picture's
// timestamp. While real audio is arriving (within liveAudioHold) WriteAudio
// owns the timeline and nothing is injected here, so real samples are never
// replaced by silence. The caller holds o.mu.
func (o *liveOutput) audioTickLocked(ts int64) {
	if o.audioOnly || !o.audioTrack || !o.videoStarted || o.source == "" || len(o.subs) == 0 {
		return
	}
	if !o.lastAudioAt.IsZero() && o.now().Sub(o.lastAudioAt) < liveAudioHold {
		return
	}
	o.prepareAudioLocked(ts)
	if o.aac == nil {
		return
	}
	target := ts * (48000 / 1000)
	if target <= o.audioNext {
		return
	}
	if target-o.audioNext > liveAudioMaxGapSamples {
		// The picture clock jumped far ahead (a stalled source that resumed):
		// restart the timeline at the picture instead of encoding a burst.
		o.resetAudioLocked(target)
		o.prepareAudioLocked(ts)
		return
	}
	if err := o.silenceLocked(target - o.audioNext); err != nil {
		o.log.Printf("live: AAC encode: %v", err)
	}
}

// WriteAudio feeds decoded 48 kHz stereo PCM (interleaved signed 16-bit) to
// the tap. The PCM is placed on a continuous sample timeline by its wall
// clock: leading and inter-chunk gaps are filled with silence so the AAC
// track stays in step with the picture. A chunk shorter than two samples is
// ignored.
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
	target := ts * (48000 / 1000)
	// A pause longer than liveAudioMaxGapSamples restarts the audio timeline
	// at the current wall clock instead of encoding seconds of silence in one
	// burst; shorter gaps (and a late first block) are filled with silence so
	// the AAC timeline stays in step with the picture.
	if target > o.audioNext+liveAudioMaxGapSamples {
		o.resetAudioLocked(target)
	}
	if !o.ensureAACLocked() {
		return
	}
	if !o.audioStarted {
		o.audioStarted = true
		if target > o.audioNext {
			if err := o.silenceLocked(target - o.audioNext); err != nil {
				o.log.Printf("live: AAC encode: %v", err)
				return
			}
		}
	} else if target > o.audioNext+recordAudioGapSamples {
		if err := o.silenceLocked(target - o.audioNext); err != nil {
			o.log.Printf("live: AAC encode: %v", err)
			return
		}
	}
	if o.aac == nil {
		return // the last subscriber was dropped while filling silence
	}
	o.audioNext += int64(len(samples) / 2)
	packets, err := o.aac.Encode(samples)
	if err != nil {
		o.log.Printf("live: AAC encode: %v", err)
		return
	}
	o.broadcastAudioLocked(packets)
}

// silenceLocked feeds n samples of digital silence to the AAC encoder so the
// timeline stays continuous. The caller holds o.mu.
func (o *liveOutput) silenceLocked(n int64) error {
	const chunk = 4800 // 100 ms
	zeros := make([]int16, chunk*2)
	for n > 0 {
		if o.aac == nil {
			return nil // the last subscriber was dropped mid-fill
		}
		c := min(n, int64(chunk))
		o.audioNext += c
		packets, err := o.aac.Encode(zeros[:c*2])
		if err != nil {
			return err
		}
		o.broadcastAudioLocked(packets)
		n -= c
	}
	return nil
}

// broadcastAudioLocked sends AAC frames to the subscribers. A video stream's
// subscribers receive audio only once their picture has started; an
// audio-only session starts them on its first audio frame. The caller holds
// o.mu.
func (o *liveOutput) broadcastAudioLocked(packets []decode.EncodedPacket) {
	if len(packets) == 0 || o.aac == nil {
		return
	}
	asc := append([]byte(nil), o.aac.ExtraData()...)
	base, padding := o.audioBaseSamples, o.audioPadding
	pts := func(p decode.EncodedPacket) uint32 {
		sample := base + p.PTS + padding
		if sample < 0 {
			sample = 0
		}
		return uint32(sample * 1000 / 48000)
	}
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
		}
		if !sub.aacSent || !bytes.Equal(sub.aac, asc) {
			if !o.sendToLocked(sub, record.FLVAudioConfigTag(pts(packets[0]), asc)) {
				continue
			}
			sub.aacSent = true
			sub.aac = asc
		}
		for _, p := range packets {
			tag := record.FLVAudioTag(pts(p), p.Data)
			if tag == nil || !o.sendToLocked(sub, tag) {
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
	}
}

// addSub registers one HTTP consumer, starting the tap for the first one.
func (o *liveOutput) addSub() (*liveSubscriber, bool) {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return nil, false
	}
	o.expireWarmLocked()
	if o.subs == nil {
		o.subs = make(map[*liveSubscriber]struct{})
	}
	sub := &liveSubscriber{ch: make(chan []byte, liveSubscriberBuffer)}
	o.subs[sub] = struct{}{}
	if len(o.subs) == 1 {
		if o.base.IsZero() {
			o.startTapLocked()
		} else {
			// Resuming a tap kept warm for its encoder.
			o.recomputeEncodeLocked()
		}
	} else {
		// A late subscriber on a passthrough AirPlay tap that is already past
		// its first picture would otherwise wait for the device's next
		// keyframe (rotation only); switch the tap to re-encoding so the
		// encoder's IDR starts it at once.
		o.recomputeEncodeLocked()
	}
	o.warm = false
	o.warmSince = time.Time{}
	o.maybeRequestAndroidKeyframeLocked(o.tapTSLocked())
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
	sub, ok := o.addSub()
	if !ok {
		http.Error(w, "live output is closed", http.StatusServiceUnavailable)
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
		select {
		case <-ctx.Done():
			return
		case tag, open := <-sub.ch:
			if !open {
				return
			}
			_ = rc.SetWriteDeadline(time.Now().Add(liveWriteTimeout))
			if _, err := w.Write(tag); err != nil {
				return
			}
			flusher.Flush()
		}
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
	defer o.mu.Unlock()
	if o.closed {
		return
	}
	o.closed = true
	o.invalidateEncoderOpenLocked()
	for sub := range o.subs {
		delete(o.subs, sub)
		close(sub.ch)
	}
	o.retireEncoderLocked()
	if o.aac != nil {
		o.aac.Close()
		o.aac = nil
	}
	o.encode = false
	o.warm = false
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
		if !isAllowedAPIHost(r.Host) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if origins := r.Header.Values("Origin"); len(origins) > 0 {
			if len(origins) > 1 || !isAllowedAPIOrigin(origins[0]) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
