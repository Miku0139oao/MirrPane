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
// It taps the same H.264 access units the screen recorder sees. Android and an
// AirPlay stream that has not sent its first picture yet pass the source
// bitstream through unchanged; an AirPlay stream already past its opening
// keyframe is re-encoded from decoded pictures with the Media Foundation
// encoder, exactly like a mid-stream recording. Audio is the decoded 48 kHz
// stereo PCM re-encoded to AAC-LC by the FFmpeg runtime.
//
// Nothing runs while no subscriber is connected: the H.264 encoder, the AAC
// encoder and the FLV tags are only produced for connected consumers.
type liveOutput struct {
	log *log.Logger
	now func() time.Time

	// requestKeyframe asks the Android session for a keyframe when a
	// subscriber joins a passthrough stream. Nil outside Android sessions.
	requestKeyframe func()
	// encoderAvailable reports whether the FFmpeg runtime carries h264_mf.
	encoderAvailable func() bool
	// newAAC opens the AAC encoder; tests replace it with a fake.
	newAAC func() (liveAACEncoder, error)

	mu sync.Mutex

	// url is the localhost FLV endpoint, announced in /api/state.
	url string

	// Stream ownership, set by SetSource at media boundaries.
	source    string
	audioOnly bool
	withAudio bool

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
	enc         *decode.H264Encoder
	picW, picH  int
	cfg         *record.VideoConfig // configuration of the encoder-driven stream
	lastVideoTS int64
	// The H.264 encoder opens in the background — the GPU encoder takes about
	// half a second to initialize — so pictures are skipped until it is
	// ready. encGen invalidates an open that a reset, stop or size change
	// superseded; encDone closes when the in-flight open returns (tests wait
	// on it).
	encOpening bool
	encGen     uint64
	openW      int
	openH      int
	openFormat int32
	encDone    chan struct{}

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
	// liveGOP is the longest distance between keyframes of the re-encoded
	// live stream, in frames: half a second at the encoder's 60 fps. A
	// consumer that does not buffer the frames FFmpeg reads while probing
	// the stream (OBS's Media Source with network buffering 0 sets
	// AVFMT_FLAG_NOBUFFER) starts at the next keyframe, so a short GOP bounds
	// the wait for the first picture; it also shortens recovery after a
	// dropped connection.
	liveGOP = 30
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
	request := false
	if len(o.subs) > 0 {
		if o.base.IsZero() {
			o.startTapLocked()
		}
		// A tap that started while the source was still unknown, or an
		// AirPlay stream whose first picture already passed, needs the right
		// mode now.
		o.recomputeEncodeLocked()
		if source == recordSourceAndroid && !o.audioOnly && !o.encode {
			request = true
		}
	}
	o.mu.Unlock()
	if request {
		o.askKeyframe()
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
	if o.enc != nil {
		o.enc.Close()
		o.enc = nil
	}
	o.encode = false
	o.picW, o.picH = 0, 0
	o.cfg = nil
	o.streamSPS, o.streamPPS, o.streamCfg = nil, nil, nil
	o.streamPictures = 0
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
}

// startTapLocked begins tapping the stream for the first subscriber. The
// caller holds o.mu and has just added that subscriber.
func (o *liveOutput) startTapLocked() {
	o.base = o.now()
	o.lastVideoTS = 0
	o.lastAudioTS = 0
	o.invalidateEncoderOpenLocked()
	if o.enc != nil {
		o.enc.Close()
	}
	o.enc = nil
	o.picW, o.picH = 0, 0
	o.cfg = nil
	o.resetAudioLocked(0)
	o.recomputeEncodeLocked()
}

// recomputeEncodeLocked decides whether the active tap re-encodes decoded
// pictures: only an AirPlay video stream already past its opening keyframe
// needs it. It reports whether the mode changed. The caller holds o.mu.
func (o *liveOutput) recomputeEncodeLocked() bool {
	want := o.source == recordSourceAirPlay && !o.audioOnly && o.streamPictures > 0 &&
		o.encoderAvailable != nil && o.encoderAvailable()
	if want == o.encode {
		return false
	}
	o.invalidateEncoderOpenLocked()
	if o.enc != nil {
		o.enc.Close()
		o.enc = nil
	}
	o.encode = want
	return true
}

// stopTapLocked ends tapping after the last subscriber left. The caller holds
// o.mu.
func (o *liveOutput) stopTapLocked() {
	o.invalidateEncoderOpenLocked()
	if o.enc != nil {
		o.enc.Close()
		o.enc = nil
	}
	o.encode = false
	o.picW, o.picH = 0, 0
	o.cfg = nil
	o.resetAudioLocked(0)
	o.base = time.Time{}
	o.lastVideoTS = 0
}

// askKeyframe requests a fresh keyframe from the Android session outside the
// lock.
func (o *liveOutput) askKeyframe() {
	if o.requestKeyframe == nil {
		return
	}
	go o.requestKeyframe()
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

// WantsPictures reports whether an encoding tap needs the decoded pictures:
// the frame sink then hands every decoded frame to WritePicture.
func (o *liveOutput) WantsPictures() bool {
	if o == nil {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return !o.closed && o.encode && len(o.subs) > 0
}

// WritePicture feeds one decoded picture to an encoding tap. The first
// picture (and the first after a size change) starts opening a fresh H.264
// encoder in the background; its IDR opens the stream for subscribers.
// Pictures that arrive while the encoder is still opening are skipped.
func (o *liveOutput) WritePicture(frame decode.SystemFrame) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || !o.encode || len(o.subs) == 0 || frame.Width <= 0 || frame.Height <= 0 {
		return
	}
	if o.enc == nil || frame.Width != o.picW || frame.Height != o.picH {
		if o.enc != nil {
			o.enc.Close()
			o.enc = nil
		}
		if !o.encOpening || frame.Width != o.openW || frame.Height != o.openH || frame.Format != o.openFormat {
			o.startEncoderOpenLocked(frame.Width, frame.Height, frame.Format)
		}
		return
	}
	ts := o.now().Sub(o.base).Milliseconds()
	if ts < 0 {
		ts = 0
	}
	if ts < o.lastVideoTS {
		ts = o.lastVideoTS
	}
	packets, err := o.enc.Encode(frame, ts)
	if err != nil {
		o.log.Printf("live: encode picture: %v", err)
		return
	}
	o.broadcastEncodedLocked(packets)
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
		enc, cfg, err := openH264Encoder(width, height, format, liveQuality, liveGOP)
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
			return
		}
		o.enc = enc
		o.picW, o.picH = width, height
		o.cfg = cfg
	}()
}

// waitEncoder blocks until the background encoder open (if any) returns.
// Tests use it; the frame path never waits.
func (o *liveOutput) waitEncoder() {
	for {
		o.mu.Lock()
		if !o.encOpening {
			o.mu.Unlock()
			return
		}
		done := o.encDone
		o.mu.Unlock()
		if done == nil {
			return
		}
		<-done
	}
}

// broadcastEncodedLocked turns encoder packets (Annex-B) into FLV video tags.
// The caller holds o.mu.
func (o *liveOutput) broadcastEncodedLocked(packets []decode.EncodedPacket) {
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
		o.broadcastVideoLocked(ts, key || p.Keyframe, sample, o.cfg)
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
		o.sendToLocked(sub, videoTag)
	}
}

// metadataLocked describes the stream for the onMetaData tag.
func (o *liveOutput) metadataLocked(cfg *record.VideoConfig) record.FLVMetadata {
	meta := record.FLVMetadata{
		HasVideo:        !o.audioOnly,
		HasAudio:        o.withAudio,
		AudioSampleRate: 48000,
		AudioChannels:   2,
	}
	if cfg != nil {
		meta.Width, meta.Height = cfg.Width, cfg.Height
	}
	return meta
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
	if o.closed || len(o.subs) == 0 || !o.withAudio || o.source == "" {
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
	target := ts * (48000 / 1000)
	// A pause longer than liveAudioMaxGapSamples restarts the audio timeline
	// at the current wall clock instead of encoding seconds of silence in one
	// burst; shorter gaps (and a late first block) are filled with silence so
	// the AAC timeline stays in step with the picture.
	if target > o.audioNext+liveAudioMaxGapSamples {
		o.resetAudioLocked(target)
	}
	if o.aac == nil {
		enc, err := o.newAAC()
		if err != nil {
			o.log.Printf("live: AAC encoder: %v", err)
			o.withAudio = false
			return
		}
		o.aac = enc
		o.audioPadding = int64(enc.InitialPadding())
		o.audioBaseSamples = o.audioNext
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
	if o.subs == nil {
		o.subs = make(map[*liveSubscriber]struct{})
	}
	sub := &liveSubscriber{ch: make(chan []byte, liveSubscriberBuffer)}
	o.subs[sub] = struct{}{}
	if len(o.subs) == 1 {
		o.startTapLocked()
	} else {
		// A late subscriber on a passthrough AirPlay tap that is already past
		// its first picture would otherwise wait for the device's next
		// keyframe (rotation only); switch the tap to re-encoding so the
		// encoder's IDR starts it at once.
		o.recomputeEncodeLocked()
	}
	request := o.source == recordSourceAndroid && !o.audioOnly && !o.encode && o.requestKeyframe != nil
	n := len(o.subs)
	o.mu.Unlock()
	if request {
		o.askKeyframe()
	}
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
	return o.withAudio, !o.audioOnly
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
	if o.enc != nil {
		o.enc.Close()
		o.enc = nil
	}
	if o.aac != nil {
		o.aac.Close()
		o.aac = nil
	}
	o.encode = false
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
