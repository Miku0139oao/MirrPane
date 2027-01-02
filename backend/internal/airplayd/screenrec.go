package airplayd

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/recname"
	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

// Recording sources. A recording belongs to the stream that started it, so
// the stop paths of the other source (AirPlay idle events while Android
// mirrors, an Android disconnect while AirPlay mirrors) never end it.
const (
	recordSourceAirPlay = "airplay"
	recordSourceAndroid = "android"
)

// Recording formats. A recording is always captured to Matroska first (the
// writer is crash-safe). With the MP4 format and the AAC encoder available,
// the captured audio is encoded to AAC-LC on the recording worker, so the work
// file already carries an A_AAC track; the finished file is converted to MP4
// by remuxing those frames (H.264 copied unchanged) and the Matroska file is
// removed. An MKV recording keeps the lossless PCM soundtrack, and an MP4
// recording without the AAC encoder falls back to the same PCM work file that
// the conversion encodes to AAC after the fact. An empty format means MP4.
const (
	recordFormatMP4 = "mp4"
	recordFormatMKV = "mkv"
)

// Recording quality levels for recordings the receiver re-encodes (an AirPlay
// recording started mid-stream; passthrough recordings copy the source stream
// unchanged and ignore this). Each maps onto the Media Foundation H.264
// encoder's quality target (0-100).
const (
	recordQualityHigh     = "high"     // 90, the default
	recordQualityStandard = "standard" // 75, the original fixed target
	recordQualitySmall    = "small"    // 50, smaller files
)

// recordQualityTarget maps a quality level name onto the Media Foundation
// encoder's quality target. An empty name picks high, the product default.
func recordQualityTarget(name string) (int, bool) {
	switch name {
	case "", recordQualityHigh:
		return 90, true
	case recordQualityStandard:
		return 75, true
	case recordQualitySmall:
		return 50, true
	}
	return 0, false
}

// recordWorkFileRetryEvery and recordWorkFileRetryFor bound how long a
// converted MP4 recording keeps trying to delete its Matroska work file while
// another program holds the file open.
const (
	recordWorkFileRetryEvery = 500 * time.Millisecond
	recordWorkFileRetryFor   = 2 * time.Minute
)

// recordTickInterval is how often an open recording's writer is told the wall
// clock moved, so queued blocks and the current cluster reach the file even
// when the source sends nothing.
const recordTickInterval = 500 * time.Millisecond

// apiRecording is the recording half of state. While a recording runs,
// Path, ElapsedMs and Bytes describe the open file. After it ends they
// describe the file that was saved, Note explains anything short of a clean
// save, and Seq counts finished recordings so the UI announces each ending
// exactly once.
type apiRecording struct {
	Active bool `json:"active"`
	// Converting is true after an MP4 recording stopped while the Matroska
	// capture is still being converted: Path names the MP4 being written and
	// Seq advances once the conversion finishes.
	Converting bool   `json:"converting,omitempty"`
	Path       string `json:"path,omitempty"`
	ElapsedMs  int64  `json:"elapsedMs,omitempty"`
	Bytes      uint64 `json:"bytes,omitempty"`
	Note       string `json:"note,omitempty"`
	Seq        uint64 `json:"seq,omitempty"`
}

type recordOptions struct {
	source    string
	audioOnly bool
	withAudio bool
	// forceEncode re-encodes decoded pictures through the H.264 encoder at
	// the selected quality even for a session that could be copied through
	// unchanged (Android, or an AirPlay stream at its opening keyframe).
	forceEncode bool
	// dir is the destination folder chosen in the settings; empty uses the
	// default recordings folder beside the program.
	dir string
	// format is recordFormatMP4 (the default when empty) or recordFormatMKV.
	format string
	// quality is recordQualityHigh (the default when empty),
	// recordQualityStandard or recordQualitySmall: the H.264 quality target
	// for recordings the receiver re-encodes.
	quality string
	// nameTemplate is the file name template (see package recname) rendered
	// for this recording; empty uses recname.Default.
	nameTemplate string
}

// screenRecorder captures the mirrored stream into an MKV file. Android
// streams (scrcpy, which restarts its encoder on request) and an AirPlay
// recording armed before the stream starts are written through as the
// already-decrypted H.264 access units the receiver holds — no re-encoding, so
// full source quality. An AirPlay stream only sends a keyframe when mirroring
// starts or the picture format changes, so a recording armed mid-stream
// re-encodes the decoded pictures with the Windows Media Foundation H.264
// encoder instead. Audio is the decoded 48 kHz stereo PCM both sources feed to
// the speaker, captured before mute and volume; an MP4 recording encodes it to
// AAC-LC on the recording worker while capturing (the MKV format keeps the
// lossless PCM). Recording lives in the receiver process, so it continues while
// the UI is minimized and does not depend on the window repainting.
type screenRecorder struct {
	log *log.Logger
	dir string
	now func() time.Time

	mu     sync.Mutex
	active atomic.Bool
	// nals is the SplitAnnexBInto scratch for WriteVideo, reused under mu.
	nals [][]byte
	// worker owns the recording file. Producers only enqueue timestamped
	// items; the worker performs every file write, the flush and the close on
	// its own goroutine, so a slow disk never stalls the frame or audio path
	// or holds r.mu.
	worker *recordWorker
	// finalizeDone is closed when a stopped recording's background encoder
	// flush and file close finish; Start waits on it so two recordings never
	// touch the same recorder state.
	finalizeDone chan struct{}
	// queueMaxItems / queueMaxBytes and the two hooks are test seams: they
	// bound the worker queue and observe or stall the worker's work.
	queueMaxItems int
	queueMaxBytes int
	workerHook    func(recordWork)
	closeHook     func()

	// Stream configuration learned from the live stream. It is kept while no
	// recording runs because AirPlay sends SPS/PPS only when the stream starts
	// or changes format: a recording armed mid-stream must recognize its first
	// IDR with the configuration the stream already announced. ResetStream
	// clears it at media-ownership boundaries.
	streamSPS, streamPPS [][]byte
	streamCfg            *record.VideoConfig
	lastParamsLog        time.Time
	// streamPictures counts picture access units since the last ResetStream:
	// once it is non-zero the stream has passed its opening keyframe and an
	// AirPlay recording can only start by re-encoding decoded pictures.
	streamPictures int
	// encoderAvailable reports whether the FFmpeg runtime carries the H.264
	// encoder; tests replace it to exercise the passthrough fallback.
	encoderAvailable func() bool
	// aacAvailable reports whether the FFmpeg runtime carries the AAC encoder
	// MP4 recordings encode their audio with; tests replace it to exercise
	// the lossless PCM work-file fallback.
	aacAvailable func() bool
	// openAAC opens the AAC encoder on the recording worker; tests replace it
	// with a fake. Nil uses the FFmpeg runtime's native AAC-LC encoder at the
	// MP4 recording bit rate.
	openAAC func() (recordAACEncoder, error)
	// hardwareUnavailable reports whether a hardware encoder open for the
	// picture format already fell back to the software encoder in this process
	// (decode.H264HardwareEncoderUnavailable); tests replace it.
	hardwareUnavailable func(int32) bool
	// openEncoder opens the H.264 encoder for re-encoding and the warm
	// pre-open; tests replace it with a fake. Nil uses openH264Encoder.
	openEncoder func(width, height int, format int32, quality, gop int) (recordVideoEncoder, *record.VideoConfig, error)
	// replay is the instant-replay ring tap fed by WriteVideo/WriteAudio and
	// WritePicture. It is created disabled; main (and replay tests) enable it
	// with SetReplayEnabled.
	replay *replayTap
	// openReplayEncoder opens the H.264 encoder of the replay ring stream;
	// nil uses openH264Encoder. Unlike openEncoder the encoder must support
	// RequestKeyframe (liveVideoEncoder). Tests substitute a deterministic
	// fake.
	openReplayEncoder func(width, height int, format int32, quality, gop int) (liveVideoEncoder, *record.VideoConfig, error)
	// replaySaving is set while a replay save is writing/converting, so a
	// second concurrent save request is rejected instead of interleaving.
	replaySaving atomic.Bool
	// Warm encoder for an AirPlay stream with no recording armed. Opening the
	// GPU H.264 encoder takes about 0.75 s, so once the stream is past its
	// opening keyframe one decoded picture pre-opens it in the background and
	// a recording armed later adopts it instead of waiting. Only a hardware
	// encoder stays warm: the software fallback reserves hundreds of
	// megabytes. warmTried stops a failed or software pre-open from repeating
	// until the stream resets; warmGen invalidates an open that a reset, stop
	// or size change superseded. warmQualityPref is the quality level the UI
	// will ask for when it arms a recording (empty means high), reported by
	// SetQuality before a stream starts and by Start; the warm encoder is
	// pre-opened at its target so a mid-stream recording adopts it. It is the
	// user's setting rather than stream state, so it survives stream resets.
	streamSource    string
	warmWant        bool
	warmTried       bool
	warmOpening     bool
	warmEnc         recordVideoEncoder
	warmCfg         *record.VideoConfig
	warmW, warmH    int
	warmFormat      int32
	warmQuality     int
	warmQualityPref string
	warmGen         uint64
	warmDone        chan struct{}

	path      string // final recording path reported to the user
	workPath  string // where the Matroska writer writes (== path for MKV)
	format    string // recordFormatMP4 or recordFormatMKV
	source    string
	audioOnly bool
	withAudio bool
	// workAAC is true while an armed MP4 recording captures its audio as
	// AAC-LC frames in the work file (A_AAC track) instead of PCM.
	workAAC bool
	encode  bool // recording decoded pictures through the H.264 encoder
	enc     *recordEncoder
	quality int // H.264 quality target (0-100) for the re-encoding path
	picW    int
	picH    int
	// The H.264 encoder and the recording file open in the background — the
	// GPU encoder takes about half a second to initialize — so decoded
	// pictures are skipped until they are ready. encGen invalidates an open
	// that a stop or new Start superseded; encDone closes when the in-flight
	// open returns (tests wait on it).
	encOpening bool
	encGen     uint64
	encDone    chan struct{}
	started    time.Time
	base       time.Time           // timeline origin: the first recorded sample
	cfg        *record.VideoConfig // configuration in force for this recording
	// journalPath is the crash-recovery journal written when the recording is
	// armed and removed once the recording's file is published (or converted).
	journalPath string

	lastVideoTS int64
	lastAudioTS int64

	// tickStop ends the wall-clock ticker started with the writer; tickEvery
	// is zero in tests, which drive tick by hand.
	tickStop  chan struct{}
	tickEvery time.Duration

	// MP4 conversion of a finished Matroska recording runs in the background;
	// Status reports it as Converting until it completes.
	converting       bool
	convertPath      string
	convertElapsedMs int64
	convertBytes     uint64
	convertNote      string
	convertWG        sync.WaitGroup
	// convertFn turns the finished Matroska file into the MP4 file; tests
	// replace it to observe or fail the conversion.
	convertFn func(mkvPath, mp4Path string) (record.Stats, error)
	// Removing the Matroska work file after a successful conversion fails
	// while another program (a player, Explorer's preview pane) still holds
	// it open, so it is retried every workFileRetryEvery for up to
	// workFileRetryFor until the file is released. Tests shorten them.
	workFileRetryEvery time.Duration
	workFileRetryFor   time.Duration
	cleanupWG          sync.WaitGroup

	lastPath      string
	lastElapsedMs int64
	lastBytes     uint64
	lastNote      string
	seq           uint64
}

func newScreenRecorder(logger *log.Logger, dir string) *screenRecorder {
	if logger == nil {
		logger = log.Default()
	}
	r := &screenRecorder{log: logger, dir: dir, now: time.Now, tickEvery: recordTickInterval,
		encoderAvailable: decode.H264EncoderAvailable, hardwareUnavailable: decode.H264HardwareEncoderUnavailable,
		aacAvailable:       decode.AACEncoderAvailable,
		convertFn:          convertRecordingToMP4,
		workFileRetryEvery: recordWorkFileRetryEvery, workFileRetryFor: recordWorkFileRetryFor}
	r.replay = newReplayTap(r)
	// Recover recordings a previous process left behind when it crashed.
	r.recoverOrphans()
	return r
}

// Start arms a recording into a new timestamped file under the recordings
// directory (or opt.dir when the user chose another folder). The file is
// created when the first recordable sample arrives (a video IDR frame, or
// audio for an audio-only session). A passthrough video recording waits for an
// IDR because a Matroska AVC track must open on a keyframe; the stream
// configuration cached from the live stream is carried over, so it does not
// need the sender to repeat its SPS/PPS. An AirPlay recording armed after the
// stream's opening keyframe cannot wait for another one (iOS only sends it on
// rotation) and encodes the decoded pictures instead.
//
// With the MP4 format (the default) Start returns the .mp4 path the recording
// will be saved as; the capture itself is written to a .mkv file of the same
// name and converted when it stops.
func (r *screenRecorder) Start(opt recordOptions) (string, error) {
	for {
		r.mu.Lock()
		// A stopped recording's final flush and close may still be running in
		// the background; wait for it outside the lock before arming the next
		// one so the two never interleave on the recorder's state.
		if done := r.finalizeDone; done != nil {
			r.mu.Unlock()
			<-done
			continue
		}
		path, err := r.startLocked(opt)
		r.mu.Unlock()
		return path, err
	}
}

// startLocked arms a recording. The caller holds r.mu and has checked that no
// finalize is in flight.
func (r *screenRecorder) startLocked(opt recordOptions) (string, error) {
	if r.active.Load() {
		return "", errors.New("已在錄影中")
	}
	if r.converting {
		return "", errors.New("上一段錄影正在轉換為 MP4，請稍候")
	}
	if opt.source != recordSourceAirPlay && opt.source != recordSourceAndroid {
		return "", errors.New("未知的錄影來源")
	}
	format := opt.format
	if format == "" {
		format = recordFormatMP4
	}
	if format != recordFormatMP4 && format != recordFormatMKV {
		return "", errors.New("未知的錄影格式")
	}
	opt.quality = strings.ToLower(strings.TrimSpace(opt.quality))
	quality, ok := recordQualityTarget(opt.quality)
	if !ok {
		return "", errors.New("未知的錄影品質")
	}
	if opt.audioOnly {
		opt.withAudio = true
	}
	dir := r.dir
	if opt.dir != "" {
		if !filepath.IsAbs(opt.dir) {
			return "", errors.New("錄影資料夾必須是絕對路徑")
		}
		dir = filepath.Clean(opt.dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("無法建立錄影資料夾：%w", err)
	}
	start := r.now()
	stem := recname.Render(opt.nameTemplate, recname.Values{Time: start, Source: opt.source, Format: format})
	path, workPath, err := freeRecordingPath(filepath.Join(dir, stem), format)
	if err != nil {
		return "", err
	}

	r.path = path
	r.workPath = workPath
	r.format = format
	r.source = opt.source
	r.audioOnly = opt.audioOnly
	r.withAudio = opt.withAudio
	// An MP4 recording encodes its audio to AAC-LC while capturing when the
	// encoder is available, so the conversion only remuxes; without it (and
	// for the lossless MKV format) the work file carries PCM.
	r.workAAC = format == recordFormatMP4 && opt.withAudio && r.aacAvailable != nil && r.aacAvailable()
	encAvail := r.encoderAvailable != nil && r.encoderAvailable()
	if opt.forceEncode && !opt.audioOnly && !encAvail {
		r.path, r.workPath, r.format, r.source, r.workAAC = "", "", "", "", false
		return "", errors.New("無法使用重新編碼：H.264 編碼器不可用")
	}
	// Passthrough copies the source stream unchanged. A recording is
	// re-encoded when the caller asks for it (forceEncode: "always use the
	// recording quality") or when an AirPlay stream is past its opening
	// keyframe and a passthrough copy could not start on a keyframe.
	r.encode = !opt.audioOnly && encAvail &&
		(opt.forceEncode || (opt.source == recordSourceAirPlay && r.streamPictures > 0))
	r.enc = nil
	r.encGen++
	r.encOpening = false
	r.quality = quality
	r.picW, r.picH = 0, 0
	r.started = start
	r.base = time.Time{}
	r.worker = nil
	r.cfg = r.streamCfg
	r.journalPath = ""
	r.lastVideoTS = 0
	r.lastAudioTS = 0
	// The quality this recording asks for is also the preference for the next
	// warm encoder: a recording stopped on a still-live stream re-opens it at
	// the same target. A warm encoder opened at another target is closed here,
	// so adoptWarmLocked below only adopts a matching one.
	r.setQualityPrefLocked(opt.quality, quality)
	if r.encode {
		if err := r.adoptWarmLocked(); err != nil {
			r.path, r.workPath, r.format, r.source, r.workAAC = "", "", "", "", false
			r.encode = false
			return "", err
		}
	} else {
		r.clearWarmLocked()
	}
	r.journalPath = r.writeJournalLocked(path, workPath, format, start)
	r.active.Store(true)
	mode := "passthrough"
	if opt.audioOnly {
		mode = "audio-only"
	} else if r.encode {
		mode = fmt.Sprintf("encode q%d", r.quality)
	}
	r.log.Printf("record: armed %s (%s, %s, %s)", path, opt.source, mode, format)
	return path, nil
}

// SetQuality stores the quality level the next recording will request and
// re-arms the warm encoder when it was opened at a different target. name is
// recordQualityHigh, recordQualityStandard or recordQualitySmall; empty means
// high. The preference outlives recordings and stream resets: it is the user's
// setting, not stream state.
func (r *screenRecorder) SetQuality(name string) error {
	if r == nil {
		return errors.New("錄影器不可用")
	}
	name = strings.ToLower(strings.TrimSpace(name))
	target, ok := recordQualityTarget(name)
	if !ok {
		return errors.New("未知的錄影品質")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setQualityPrefLocked(name, target)
	return nil
}

// setQualityPrefLocked stores the preferred recording quality and, when a warm
// encoder is open (or opening) at another target, closes it so the next
// decoded picture pre-opens it at the new one. The caller holds r.mu.
func (r *screenRecorder) setQualityPrefLocked(name string, target int) {
	if r.warmQualityPref == name {
		return
	}
	r.warmQualityPref = name
	if r.warmEnc == nil && !r.warmOpening {
		return
	}
	if r.warmQuality != target {
		// The warm encoder belongs to the old target; closeWarmEncoderLocked
		// keeps the pre-open request, so the next picture reopens it at the
		// new quality.
		r.closeWarmEncoderLocked()
	}
}

// freeRecordingPath picks the first free file name for a recording with the
// given stem. An MP4 recording also needs its Matroska work file free, so
// neither name collides with an existing file.
func freeRecordingPath(stem, format string) (path, workPath string, err error) {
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
		pathFree, err := recordingPathFree(path)
		if err != nil {
			return "", "", err
		}
		if !pathFree {
			continue
		}
		if workPath != path {
			workFree, err := recordingPathFree(workPath)
			if err != nil {
				return "", "", err
			}
			if !workFree {
				continue
			}
		}
		return path, workPath, nil
	}
	return "", "", errors.New("無法建立錄影檔：同名檔案過多")
}

// recordingPathFree reports whether path does not exist yet. Anything but
// "free name" (a permission error, a directory with the file's name, an
// invalid path) will not clear by retrying and is returned as an error.
func recordingPathFree(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return false, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	return false, fmt.Errorf("無法檢查錄影檔：%w", err)
}

// Status reports the current or most recently finished recording.
func (r *screenRecorder) Status() apiRecording {
	if r == nil {
		return apiRecording{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active.Load() {
		elapsed := r.now().Sub(r.started).Milliseconds()
		var written uint64
		note := ""
		if wk := r.worker; wk != nil {
			written = wk.activeBytes()
			// Starts that could not keep up with the disk are reported while
			// the recording is still open and repeated in the final note.
			note = wk.warning()
		}
		return apiRecording{Active: true, Path: r.path, ElapsedMs: elapsed, Bytes: written, Note: note, Seq: r.seq}
	}
	if r.converting {
		return apiRecording{
			Converting: true,
			Path:       r.convertPath,
			ElapsedMs:  r.convertElapsedMs,
			Bytes:      r.convertBytes,
			Seq:        r.seq,
		}
	}
	return apiRecording{
		Path:      r.lastPath,
		ElapsedMs: r.lastElapsedMs,
		Bytes:     r.lastBytes,
		Note:      r.lastNote,
		Seq:       r.seq,
	}
}

// WriteVideo feeds one access unit from the frame sink. Every unit is passed
// through, including configuration packets and units that do not produce a
// picture, because the recorder may be waiting for its first IDR. While no
// recording runs the parameter sets are still cached for the next Start.
func (r *screenRecorder) WriteVideo(data []byte, valid bool) {
	if r == nil || !valid || len(data) == 0 {
		return
	}
	r.mu.Lock()

	// The header scan reads only the parameter sets and the first coded
	// slice: an inactive tap (or one waiting for its first IDR) never walks
	// the slice body.
	sps, pps, picture, keyframe := record.ScanAnnexBHead(data)
	if picture && r.streamPictures < 1<<30 {
		r.streamPictures++
	}
	changed := false
	if len(sps) > 0 || len(pps) > 0 {
		changed = r.rememberParameterSets(sps, pps)
		if r.active.Load() && !r.audioOnly {
			if r.worker == nil {
				// Armed and waiting for its first keyframe: the newest
				// configuration is the one the coming IDR belongs to.
				r.cfg = r.streamCfg
			} else if changed {
				// A new SPS/PPS mid-stream (rotation or resize) cannot be
				// expressed as a changed track in the open file: end the
				// recording here with the reason, so the user can start a
				// fresh file. The replay ring resets its anchor to the new
				// configuration first.
				r.feedReplayVideo(data, picture, keyframe, changed)
				fin := r.stopLocked("畫面格式變更，已自動結束錄影")
				r.mu.Unlock()
				fin.wait()
				return
			}
		} else if changed && !r.active.Load() {
			r.warmFormatChangedLocked()
		}
	}
	// The replay ring taps every live access unit whether or not a recording
	// is armed.
	r.feedReplayVideo(data, picture, keyframe, changed)
	if !r.active.Load() {
		if picture {
			r.maybePreopenLocked()
		}
		r.mu.Unlock()
		return
	}
	if r.audioOnly || !picture || r.encode {
		r.mu.Unlock()
		return
	}
	if r.worker == nil && (!keyframe || r.cfg == nil) {
		r.mu.Unlock()
		return // wait for an IDR with a complete decoder configuration
	}
	// Only a unit that is actually written is split into NAL units and
	// repacked into an AVC sample.
	nals := record.SplitAnnexBInto(r.nals, data)
	r.nals = nals
	sample, _, has := record.AVCCSample(nals)
	if !has || len(sample) == 0 {
		r.mu.Unlock()
		return
	}

	if r.worker == nil {
		wk := r.startWorkerLocked(&record.VideoSpec{
			Width:  r.cfg.Width,
			Height: r.cfg.Height,
			AvcC:   append([]byte(nil), r.cfg.AvcC...),
		}, r.withAudio)
		r.base = r.now()
		r.lastVideoTS = 0
		r.lastAudioTS = 0
		r.startTickerLocked()
		wk.enqueue(recordWork{kind: recordWorkVideo, ts: 0, keyframe: true, data: sample})
		r.mu.Unlock()
		return
	}

	ts := r.now().Sub(r.base).Milliseconds()
	if ts < r.lastVideoTS {
		ts = r.lastVideoTS
	}
	r.lastVideoTS = ts
	r.worker.enqueue(recordWork{kind: recordWorkVideo, ts: ts, keyframe: keyframe, data: sample})
	r.mu.Unlock()
}

// startWorkerLocked starts a recording worker for the armed recording and
// installs it as r.worker. video is nil for an audio-only recording. The
// caller holds r.mu; the worker opens the file on its own goroutine.
func (r *screenRecorder) startWorkerLocked(video *record.VideoSpec, withAudio bool) *recordWorker {
	var wk *recordWorker
	wk = newRecordWorker(r.workPath, video, recordAudioOptions{
		withAudio: withAudio,
		aac:       withAudio && r.workAAC,
		openAAC:   r.openAAC,
	}, r.queueMaxItems, r.queueMaxBytes,
		r.workerHook, r.closeHook, func(note string) {
			// The worker can fail before newRecordWorker returns. The caller
			// holds r.mu until wk is assigned, so reading it under r.mu never
			// sees a nil worker and loses the one error report.
			r.mu.Lock()
			w := wk
			r.mu.Unlock()
			r.stopFromWorker(w, note)
		})
	r.worker = wk
	return wk
}

// stopFromWorker ends an active recording when its recording worker failed
// to open or write the file while the frame path was not calling in.
func (r *screenRecorder) stopFromWorker(wk *recordWorker, note string) {
	r.mu.Lock()
	if !r.active.Load() || r.worker != wk {
		r.mu.Unlock()
		return
	}
	fin := r.stopLocked(note)
	r.mu.Unlock()
	fin.wait()
}

// rememberParameterSets updates the cached stream configuration from the
// parameter sets in one access unit. It reports whether that produced a
// complete, valid configuration different from the one already cached.
func (r *screenRecorder) rememberParameterSets(sps, pps [][]byte) bool {
	if len(sps) > 0 {
		r.streamSPS = cloneNALs(sps)
	}
	if len(pps) > 0 {
		r.streamPPS = cloneNALs(pps)
	}
	if len(r.streamSPS) == 0 || len(r.streamPPS) == 0 {
		return false
	}
	cfg, err := record.ConfigFromSPSPPS(r.streamSPS, r.streamPPS)
	if err != nil {
		// A malformed parameter set can repeat on every access unit; log it
		// once in a while instead of at frame rate.
		if now := r.now(); now.Sub(r.lastParamsLog) >= 5*time.Second {
			r.lastParamsLog = now
			r.log.Printf("record: ignoring H.264 parameter sets: %v", err)
		}
		return false
	}
	if r.streamCfg != nil && bytes.Equal(r.streamCfg.AvcC, cfg.AvcC) {
		return false
	}
	r.streamCfg = cfg
	return true
}

func cloneNALs(in [][]byte) [][]byte {
	out := make([][]byte, len(in))
	for i := range in {
		out[i] = append([]byte(nil), in[i]...)
	}
	return out
}

// WantsPictures reports whether the frame sink should hand the current
// decoded picture to WritePicture: every picture while an encoding recording
// runs (the first one starts opening the encoder), and one picture to open
// the warm encoder of an AirPlay stream with no recording armed. No picture
// is needed while an encoder open is in flight.
func (r *screenRecorder) WantsPictures() bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	wantReplay := r.replay != nil && r.replay.WantsPictures()
	if r.active.Load() {
		return wantReplay || (r.encode && !r.encOpening)
	}
	return wantReplay || (r.warmWant && r.warmEnc == nil && !r.warmOpening)
}

// WritePicture feeds one decoded picture to an encoding recording, or starts
// the warm encoder of an idle AirPlay stream. For a recording the first
// picture starts opening the H.264 encoder and the Matroska file in the
// background; pictures that arrive while the encoder is still opening are
// skipped. Afterwards each picture is copied into an encoder worker's queue
// picture (the full-frame copy runs outside r.mu so the stop, audio and tick
// paths never wait for it), and the worker encodes it and writes the packets
// as video blocks on the recording's wall clock without blocking the frame
// sink.
func (r *screenRecorder) WritePicture(frame decode.SystemFrame) {
	if r == nil || frame.Width <= 0 || frame.Height <= 0 {
		return
	}
	// The replay encoder is independent of any recording: an AirPlay stream
	// with replay enabled re-encodes pictures even while no recording runs,
	// and both encoders may consume the picture while a recording is armed.
	if r.replay != nil && r.replay.enabled.Load() {
		r.replay.WritePicture(frame, r.now())
	}
	r.mu.Lock()
	if !r.active.Load() {
		r.warmPictureLocked(frame)
		r.mu.Unlock()
		return
	}
	if !r.encode {
		r.mu.Unlock()
		return
	}
	if r.enc == nil {
		if !r.encOpening || frame.Width != r.picW || frame.Height != r.picH {
			r.startEncoderOpenLocked(frame.Width, frame.Height, frame.Format)
		}
		r.mu.Unlock()
		return
	}
	if frame.Width != r.picW || frame.Height != r.picH {
		// The phone rotated or the stream resized: one Matroska track cannot
		// change its picture size, so end here and let the user start again.
		fin := r.stopLocked("畫面格式變更，已自動結束錄影")
		r.mu.Unlock()
		fin.wait()
		return
	}
	enc := r.enc
	p := enc.takePicture()
	if p == nil {
		r.mu.Unlock()
		return
	}
	now := r.now()
	if r.base.IsZero() {
		// The timeline starts with the first encoded picture, after the
		// background open finished.
		r.base = now
	}
	ts := now.Sub(r.base).Milliseconds()
	if ts < r.lastVideoTS {
		ts = r.lastVideoTS
	}
	r.mu.Unlock()

	// Copy the decoder's reusable plane buffers while r.mu is free. The
	// timestamp is committed below only if this encoder is still the active
	// recording's encoder.
	fillPicture(p, frame, ts, false)

	r.mu.Lock()
	if r.active.Load() && r.enc == enc {
		if ts < r.lastVideoTS {
			ts = r.lastVideoTS
		}
		r.lastVideoTS = ts
		enc.enqueuePicture(p, ts)
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	// The recording stopped or restarted during the copy: return the buffer.
	enc.discardPicture(p)
}

// newRecordEncoder wraps enc in the worker that encodes this recording's
// pictures and queues their samples to the recording worker. It never touches
// the file itself, so neither the encode worker nor a stop waits on the disk.
// The caller holds r.mu.
func (r *screenRecorder) newRecordEncoder(enc recordVideoEncoder, wk *recordWorker) *recordEncoder {
	var lastTS int64
	write := func(samples []recordSample) error {
		for _, s := range samples {
			ts := s.ts
			if ts < lastTS {
				ts = lastTS
			}
			lastTS = ts
			// s.data is a fresh AVCCSample buffer from convertRecordPackets.
			wk.enqueue(recordWork{kind: recordWorkVideo, ts: ts, keyframe: s.keyframe, data: s.data})
		}
		return nil
	}
	var re *recordEncoder
	re = newRecordEncoder(enc, write, func(err error) {
		// As in startWorkerLocked: the caller holds r.mu until re is assigned.
		r.mu.Lock()
		w := re
		r.mu.Unlock()
		r.stopFromEncoder(w, err)
	})
	return re
}

// stopFromEncoder ends an active recording when the encoder worker failed
// while the frame path was not calling in.
func (r *screenRecorder) stopFromEncoder(w *recordEncoder, err error) {
	r.mu.Lock()
	if !r.active.Load() || r.enc != w {
		r.mu.Unlock()
		return
	}
	fin := r.stopLocked("寫入錄影檔失敗：" + err.Error())
	r.mu.Unlock()
	fin.wait()
}

// startEncoderOpenLocked opens the H.264 encoder and the recording worker in
// the background. When the open finishes, the encoder, the worker and the
// timeline origin are installed under r.mu unless the recording was stopped
// or restarted in the meantime (encGen moved on). The caller holds r.mu.
func (r *screenRecorder) startEncoderOpenLocked(width, height int, format int32) {
	r.encGen++
	gen := r.encGen
	quality := r.quality
	r.encOpening = true
	r.picW, r.picH = width, height
	done := make(chan struct{})
	r.encDone = done
	go func() {
		defer close(done)
		enc, cfg, err := r.openH264(width, height, format, quality, 0)
		r.mu.Lock()
		if r.encGen != gen {
			r.mu.Unlock()
			if enc != nil {
				enc.Close()
			}
			return
		}
		r.encOpening = false
		if err != nil {
			fin := r.stopLocked(err.Error())
			r.mu.Unlock()
			fin.wait()
			return
		}
		wk := r.startWorkerLocked(&record.VideoSpec{
			Width:  cfg.Width,
			Height: cfg.Height,
			AvcC:   append([]byte(nil), cfg.AvcC...),
		}, r.withAudio)
		r.enc = r.newRecordEncoder(enc, wk)
		r.base = time.Time{}
		r.lastVideoTS = 0
		r.lastAudioTS = 0
		r.startTickerLocked()
		r.mu.Unlock()
	}()
}

// waitEncoder blocks until the background encoder open started by WritePicture
// finishes, the encoder worker has no picture waiting or in flight and the
// recording worker has applied every queued item. Tests use it; the frame
// path never waits.
func (r *screenRecorder) waitEncoder() {
	for {
		r.mu.Lock()
		opening := r.encOpening
		done := r.encDone
		enc := r.enc
		wk := r.worker
		r.mu.Unlock()
		if opening {
			if done == nil {
				return
			}
			<-done
			continue
		}
		if enc != nil {
			enc.waitIdle()
		}
		r.mu.Lock()
		sameEnc := r.enc == enc
		r.mu.Unlock()
		if !sameEnc {
			continue
		}
		if wk != nil {
			wk.waitIdle()
		}
		return
	}
}

// waitRecording blocks until the open recording's worker has opened the file
// and applied everything queued so far (or the recording closed). Tests use
// it to observe the open file; producers never wait.
func (r *screenRecorder) waitRecording() {
	if r == nil {
		return
	}
	for {
		r.mu.Lock()
		wk := r.worker
		enc := r.enc
		opening := r.encOpening
		done := r.encDone
		r.mu.Unlock()
		if opening {
			if done != nil {
				<-done
			}
			continue
		}
		if enc != nil {
			enc.waitIdle()
		}
		if wk != nil {
			wk.waitIdle()
		}
		r.mu.Lock()
		changed := r.worker != wk || r.enc != enc
		r.mu.Unlock()
		if changed {
			continue
		}
		return
	}
}

// SetSource announces which source owns the display when a session goes live,
// so the recorder knows whether a recording armed later would re-encode and
// can pre-open the encoder. A source change drops any warm encoder.
func (r *screenRecorder) SetSource(source string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.streamSource == source {
		return
	}
	r.streamSource = source
	r.clearWarmLocked()
	if r.replay != nil {
		r.replay.SetSource(source)
	}
}

// maybePreopenLocked marks an AirPlay video stream that is past its opening
// keyframe for a warm encoder: the next decoded picture starts the open, so a
// recording armed mid-stream adopts the encoder instead of waiting about
// 0.75 s for it. The caller holds r.mu.
func (r *screenRecorder) maybePreopenLocked() {
	if r.warmTried || r.warmWant || r.streamSource != recordSourceAirPlay || r.streamPictures <= 1 {
		return
	}
	if r.encoderAvailable == nil || !r.encoderAvailable() {
		return
	}
	r.warmTried = true
	r.warmWant = true
}

// warmFormatChangedLocked drops a warm encoder opened for the previous picture
// size after the stream announced new SPS/PPS (rotation or resize); the next
// picture reopens it at the new size. The caller holds r.mu.
func (r *screenRecorder) warmFormatChangedLocked() {
	if r.streamCfg == nil || (r.warmEnc == nil && !r.warmOpening) {
		return
	}
	if r.streamCfg.Width != r.warmW || r.streamCfg.Height != r.warmH {
		r.closeWarmEncoderLocked()
	}
}

// warmPictureLocked drives the warm encoder while no recording runs: it
// starts the background open once for the stream's picture size, or reopens
// it when the size or pixel format changed. The caller holds r.mu.
func (r *screenRecorder) warmPictureLocked(frame decode.SystemFrame) {
	if !r.warmWant {
		return
	}
	if r.warmEnc != nil {
		if frame.Width == r.warmW && frame.Height == r.warmH && frame.Format == r.warmFormat {
			return
		}
		r.closeWarmEncoderLocked()
	}
	if r.warmOpening {
		if frame.Width == r.warmW && frame.Height == r.warmH && frame.Format == r.warmFormat {
			return
		}
		r.closeWarmEncoderLocked()
	}
	r.startWarmOpenLocked(frame.Width, frame.Height, frame.Format)
}

// startWarmOpenLocked opens a hardware H.264 encoder in the background for a
// future mid-stream recording, at the quality level the UI will request. The
// caller holds r.mu.
func (r *screenRecorder) startWarmOpenLocked(width, height int, format int32) {
	r.warmGen++
	gen := r.warmGen
	r.warmOpening = true
	r.warmW, r.warmH, r.warmFormat = width, height, format
	r.warmQuality, _ = recordQualityTarget(r.warmQualityPref)
	quality := r.warmQuality
	done := make(chan struct{})
	r.warmDone = done
	go func() {
		defer close(done)
		if r.hardwareUnavailable != nil && r.hardwareUnavailable(format) {
			r.mu.Lock()
			if r.warmGen == gen {
				r.warmOpening = false
				r.warmWant = false
			}
			r.mu.Unlock()
			return
		}
		enc, cfg, err := r.openH264(width, height, format, quality, 0)
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.warmGen != gen {
			if enc != nil {
				enc.Close()
			}
			return
		}
		r.warmOpening = false
		// Only a hardware encoder stays warm; a failed open or the software
		// fallback is closed and not retried until the stream resets.
		if err != nil || enc == nil || !enc.Hardware() {
			if enc != nil {
				enc.Close()
			}
			r.warmWant = false
			return
		}
		r.warmEnc = enc
		r.warmCfg = cfg
	}()
}

// openH264 opens the H.264 encoder for re-encoding or the warm pre-open; the
// openEncoder seam lets tests substitute a fake.
func (r *screenRecorder) openH264(width, height int, format int32, quality, gop int) (recordVideoEncoder, *record.VideoConfig, error) {
	if r.openEncoder != nil {
		enc, cfg, err := r.openEncoder(width, height, format, quality, gop)
		if err != nil {
			if enc != nil {
				enc.Close()
			}
			return nil, cfg, err
		}
		if enc == nil || cfg == nil {
			if enc != nil {
				enc.Close()
			}
			return nil, nil, errors.New("無法建立 H.264 編碼器")
		}
		return enc, cfg, nil
	}
	enc, cfg, err := openH264Encoder(width, height, format, quality, gop)
	if err != nil || enc == nil {
		return nil, cfg, err
	}
	return enc, cfg, nil
}

// adoptWarmLocked hands the pre-opened encoder to the recording Start is
// arming, when its quality matches; the recording worker opens the file at
// once and the first picture starts the timeline. The warm state is consumed
// either way. The caller holds r.mu.
func (r *screenRecorder) adoptWarmLocked() error {
	if r.warmEnc == nil || r.warmCfg == nil || r.warmQuality != r.quality {
		r.clearWarmLocked()
		return nil
	}
	cfg := r.warmCfg
	wk := r.startWorkerLocked(&record.VideoSpec{
		Width:  cfg.Width,
		Height: cfg.Height,
		AvcC:   append([]byte(nil), cfg.AvcC...),
	}, r.withAudio)
	r.enc = r.newRecordEncoder(r.warmEnc, wk)
	r.picW, r.picH = r.warmW, r.warmH
	r.base = time.Time{}
	r.lastVideoTS = 0
	r.lastAudioTS = 0
	r.startTickerLocked()
	r.warmEnc, r.warmCfg = nil, nil
	r.clearWarmLocked()
	r.log.Printf("record: adopted the pre-opened encoder (%dx%d)", r.picW, r.picH)
	return nil
}

// closeWarmEncoderLocked closes the warm encoder and invalidates an open in
// flight, keeping the pre-open request for the next picture. The caller holds
// r.mu.
func (r *screenRecorder) closeWarmEncoderLocked() {
	r.warmGen++
	r.warmOpening = false
	r.warmCfg = nil
	r.warmW, r.warmH, r.warmFormat = 0, 0, 0
	if r.warmEnc != nil {
		r.warmEnc.Close()
		r.warmEnc = nil
	}
}

// clearWarmLocked drops the warm encoder and the pre-open request. The caller
// holds r.mu.
func (r *screenRecorder) clearWarmLocked() {
	r.closeWarmEncoderLocked()
	r.warmWant = false
	r.warmTried = false
}

// waitWarmEncoder blocks until the background pre-open of the idle encoder
// finishes. Tests use it; the frame path never waits.
func (r *screenRecorder) waitWarmEncoder() {
	for {
		r.mu.Lock()
		opening := r.warmOpening
		done := r.warmDone
		r.mu.Unlock()
		if !opening || done == nil {
			return
		}
		<-done
	}
}

// WriteAudio feeds decoded 48 kHz stereo PCM (interleaved signed 16-bit).
// AirPlay and Android both deliver this format to the speaker; tapping it
// here keeps the soundtrack in the file even while the PC is muted.
func (r *screenRecorder) WriteAudio(samples []int16, sampleRate, channels int) {
	if r == nil || len(samples) == 0 || sampleRate != 48000 || channels != 2 {
		return
	}
	// The replay ring taps the live soundtrack even while no recording runs.
	if r.replay != nil && r.replay.enabled.Load() {
		r.replay.WriteAudio(samples, r.now())
	}
	if !r.active.Load() {
		return
	}
	r.mu.Lock()
	if !r.active.Load() || !r.withAudio {
		r.mu.Unlock()
		return
	}
	pcm := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(s))
	}

	if r.audioOnly {
		if r.worker == nil {
			r.startWorkerLocked(nil, true)
			r.base = r.now()
			r.lastAudioTS = 0
			r.startTickerLocked()
		}
	} else if r.worker == nil || r.base.IsZero() {
		r.mu.Unlock()
		return // a video recording starts with its first IDR, not with audio
	}

	// Audio is stamped from the same wall clock as video. Counting samples
	// instead would drift ahead of the picture for good whenever packets are
	// dropped or a gap opens.
	ts := r.now().Sub(r.base).Milliseconds()
	if ts < r.lastAudioTS {
		ts = r.lastAudioTS
	}
	r.lastAudioTS = ts
	r.worker.enqueue(recordWork{kind: recordWorkAudio, ts: ts, data: pcm})
	r.mu.Unlock()
}

// startTickerLocked starts the wall-clock ticker that drives the writer while
// the source is quiet. The caller holds r.mu.
func (r *screenRecorder) startTickerLocked() {
	if r.tickEvery <= 0 || r.tickStop != nil {
		return
	}
	stop := make(chan struct{})
	r.tickStop = stop
	every := r.tickEvery
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				r.tick()
			}
		}
	}()
}

// stopTickerLocked stops the wall-clock ticker. The caller holds r.mu; a tick
// already waiting for the lock returns as soon as it sees the recording is no
// longer active.
func (r *screenRecorder) stopTickerLocked() {
	if r.tickStop != nil {
		close(r.tickStop)
		r.tickStop = nil
	}
}

// tick advances the writer's wall clock while a recording is open: queued
// blocks and the current cluster reach the file even when the source sends
// nothing (a resting phone screen, a video-only capture). The tick is queued
// like any other work, so the ticker never waits on the disk or r.mu.
func (r *screenRecorder) tick() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.active.Load() || r.worker == nil || r.base.IsZero() {
		return
	}
	r.worker.enqueue(recordWork{kind: recordWorkTick, ts: r.now().Sub(r.base).Milliseconds()})
}

// Stop ends a recording at the user's request. The result is reported by
// Status (Seq, Path, ElapsedMs, Bytes, Note).
func (r *screenRecorder) Stop() error {
	if r == nil {
		return errors.New("錄影器不可用")
	}
	r.mu.Lock()
	if !r.active.Load() {
		r.mu.Unlock()
		return errors.New("目前沒有在錄影")
	}
	fin := r.stopLocked("")
	r.mu.Unlock()
	// The flush and file close run on the worker; wait for them outside r.mu
	// so Status and the producers are never blocked behind a slow disk.
	fin.wait()
	return nil
}

// StopSource ends an active recording only when it belongs to source. AirPlay
// state events fire while an Android session records (trust resets,
// pair-verify closes) and Android stop paths run while AirPlay records, so
// each source may only end its own recording.
func (r *screenRecorder) StopSource(source, note string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.streamSource == source {
		r.streamSource = ""
		r.clearWarmLocked()
		if r.replay != nil {
			r.replay.SourceEnded(source)
		}
	}
	if !r.active.Load() || r.source != source {
		r.mu.Unlock()
		return
	}
	fin := r.stopLocked(note)
	r.mu.Unlock()
	fin.wait()
}

// StopAuto ends an active recording whatever its source. It does nothing when
// no recording is active.
func (r *screenRecorder) StopAuto(note string) {
	if r == nil || !r.active.Load() {
		return
	}
	r.mu.Lock()
	if !r.active.Load() {
		r.mu.Unlock()
		return
	}
	fin := r.stopLocked(note)
	r.mu.Unlock()
	fin.wait()
}

// ResetStream runs at a media-ownership boundary: the open recording (if any)
// belongs to the old stream and ends, and the cached SPS/PPS are forgotten
// because the next stream owner announces its own.
func (r *screenRecorder) ResetStream() {
	if r == nil {
		return
	}
	r.mu.Lock()
	var fin *recordFinalize
	if r.active.Load() {
		fin = r.stopLocked("")
	}
	r.streamSPS, r.streamPPS, r.streamCfg = nil, nil, nil
	r.streamPictures = 0
	r.streamSource = ""
	r.clearWarmLocked()
	if r.replay != nil {
		r.replay.Reset()
	}
	r.mu.Unlock()
	fin.wait()
}

// Close finalizes an active recording during orderly process shutdown and
// waits for an MP4 conversion already under way (or an orphan recovery
// conversion) so the file is complete.
func (r *screenRecorder) Close() {
	r.StopAuto("")
	for {
		r.mu.Lock()
		done := r.finalizeDone
		r.clearWarmLocked()
		r.mu.Unlock()
		if done == nil {
			break
		}
		<-done
	}
	r.convertWG.Wait()
	if r.replay != nil {
		r.replay.Close()
	}
}

// recordFinalize carries everything a stopped recording needs to flush its
// encoder, close its file and publish the result without holding r.mu. The
// goroutine started by stopLocked closes done when the result is published.
type recordFinalize struct {
	r         *screenRecorder
	enc       *recordEncoder
	worker    *recordWorker
	note      string
	elapsedMs int64
	endMs     int64
	hasEnd    bool
	format    string
	finalPath string
	workPath  string
	journal   string
	done      chan struct{}
}

func (f *recordFinalize) wait() {
	if f != nil && f.done != nil {
		<-f.done
	}
}

// stopLocked detaches the open recording and starts its background
// finalization. It returns a handle whose wait waits for the result to be
// published; the caller must release r.mu before waiting. The caller holds
// r.mu.
func (r *screenRecorder) stopLocked(note string) *recordFinalize {
	if !r.active.Load() {
		return nil
	}
	r.active.Store(false)
	r.stopTickerLocked()
	r.encGen++
	r.encOpening = false

	fin := &recordFinalize{
		r:         r,
		enc:       r.enc,
		worker:    r.worker,
		note:      note,
		elapsedMs: r.now().Sub(r.started).Milliseconds(),
		format:    r.format,
		finalPath: r.path,
		workPath:  r.workPath,
		journal:   r.journalPath,
		done:      make(chan struct{}),
	}
	if !r.base.IsZero() {
		fin.endMs = r.now().Sub(r.base).Milliseconds()
		fin.hasEnd = true
	}
	r.enc = nil
	r.worker = nil
	// Drop the per-recording state so nothing leaks into the next one. The
	// cached stream configuration stays: the stream that fed this recording
	// is still live and the next recording reuses it.
	r.path = ""
	r.workPath = ""
	r.format = ""
	r.source = ""
	r.audioOnly = false
	r.withAudio = false
	r.workAAC = false
	r.encode = false
	r.quality = 0
	r.picW, r.picH = 0, 0
	r.started = time.Time{}
	r.base = time.Time{}
	r.cfg = nil
	r.journalPath = ""
	r.lastVideoTS = 0
	r.lastAudioTS = 0
	// A stream that stays live after a recording ends pre-opens the encoder
	// again for the next recording.
	r.clearWarmLocked()
	r.finalizeDone = fin.done
	go r.finalizeRecording(fin)
	return fin
}

// finalizeRecording drains the encoder, closes the recording file on its
// worker and publishes the outcome. It runs off r.mu; an MP4 recording hands
// the finished Matroska file to a background conversion and Seq advances once
// the conversion finishes.
func (r *screenRecorder) finalizeRecording(f *recordFinalize) {
	defer close(f.done)
	note := f.note
	if f.enc != nil {
		// The encoder worker drains its queued pictures, flushes the encoder
		// and queues the remaining samples before returning.
		if err := f.enc.finish(); err != nil && note == "" {
			note = "寫入錄影檔失敗：" + err.Error()
		}
	}
	elapsed := f.elapsedMs
	savedPath := ""
	var savedBytes uint64
	if wk := f.worker; wk != nil {
		wk.requestClose(f.endMs, f.hasEnd)
		wk.wait()
		stats, openErr, writeErr, closeErr := wk.result()
		err := writeErr
		if err == nil {
			err = closeErr
		}
		switch {
		case openErr != nil:
			if note == "" {
				note = "無法建立錄影檔：" + openErr.Error()
			} else {
				note += "；" + openErr.Error()
			}
		case err != nil:
			if note == "" {
				note = "寫入錄影檔失敗：" + err.Error()
			} else {
				note += "；" + err.Error()
			}
		}
		if openErr == nil && stats.Blocks > 0 {
			savedPath = f.workPath
			savedBytes = stats.Bytes
			if info, statErr := os.Stat(f.workPath); statErr == nil {
				savedBytes = uint64(info.Size())
			}
			if stats.DurationMs > 0 {
				elapsed = stats.DurationMs
			}
		} else if openErr == nil {
			// No block ever reached the file: do not leave a header-only stub.
			_ = os.Remove(f.workPath)
		}
		if warn := wk.warning(); warn != "" {
			if note == "" {
				note = warn
			} else {
				note += "；" + warn
			}
		}
	}

	format, finalPath := f.format, f.finalPath
	convert := savedPath != "" && format == recordFormatMP4
	if !convert {
		if savedPath == "" && note == "" {
			note = "沒有收到可錄製的內容"
		}
		// The recording is final (or empty): its journal is no longer needed.
		r.removeJournal(f.journal)
	}

	r.mu.Lock()
	if convert {
		r.converting = true
		r.convertPath = finalPath
		r.convertElapsedMs = elapsed
		r.convertBytes = savedBytes
		r.convertNote = note
		r.convertWG.Add(1)
		go r.convertRecording(savedPath, finalPath, savedBytes, elapsed, note, f.journal)
		r.log.Printf("record: converting %s to MP4", finalPath)
	} else {
		r.recordSavedLocked(savedPath, savedBytes, elapsed, note)
	}
	if r.finalizeDone == f.done {
		r.finalizeDone = nil
	}
	r.mu.Unlock()
}

// convertRecording runs the background MP4 conversion of a finished
// Matroska recording and publishes the result. journalPath, when non-empty,
// is the recording's recovery journal, removed once the result is published.
func (r *screenRecorder) convertRecording(mkvPath, mp4Path string, mkvBytes uint64, mkvElapsedMs int64, note, journalPath string) {
	defer r.convertWG.Done()
	convert := r.convertFn
	if convert == nil {
		convert = convertRecordingToMP4
	}
	stats, err := convert(mkvPath, mp4Path)

	if err != nil {
		// Keep the Matroska recording: the user still gets a playable file.
		r.removeJournal(journalPath)
		r.mu.Lock()
		r.converting = false
		if note != "" {
			note += "；"
		}
		r.recordSavedLocked(mkvPath, mkvBytes, mkvElapsedMs, note+"無法轉換為 MP4："+err.Error())
		r.mu.Unlock()
		return
	}
	if removeErr := os.Remove(mkvPath); removeErr != nil {
		// A player or Explorer's preview pane may still have the Matroska file
		// open. Keep the MP4 as the result and remove the work file as soon as
		// the other program lets go of it.
		r.log.Printf("record: could not remove %s after conversion yet (%v); retrying", mkvPath, removeErr)
		r.removeWorkFileLater(mkvPath, removeErr)
	}
	r.removeJournal(journalPath)
	r.mu.Lock()
	r.converting = false
	r.recordSavedLocked(mp4Path, stats.Bytes, stats.DurationMs, note)
	r.mu.Unlock()
}

// removeWorkFileLater deletes a converted recording's Matroska work file once
// the program holding it lets go, retrying for a bounded time.
func (r *screenRecorder) removeWorkFileLater(mkvPath string, firstErr error) {
	every, total := r.workFileRetryEvery, r.workFileRetryFor
	if every <= 0 || total <= 0 {
		return
	}
	r.cleanupWG.Add(1)
	go func() {
		defer r.cleanupWG.Done()
		deadline := time.Now().Add(total)
		lastErr := firstErr
		for time.Now().Before(deadline) {
			time.Sleep(every)
			err := os.Remove(mkvPath)
			if err == nil {
				r.log.Printf("record: removed %s after it was released", mkvPath)
				return
			}
			if errors.Is(err, os.ErrNotExist) {
				return
			}
			lastErr = err
		}
		r.log.Printf("record: could not remove %s after conversion: %v", mkvPath, lastErr)
	}()
}

// recordSavedLocked publishes a finished recording: the file the user gets,
// its size and duration, any note, and the sequence number that makes the UI
// announce it once. The caller holds r.mu.
func (r *screenRecorder) recordSavedLocked(path string, bytes uint64, elapsedMs int64, note string) {
	r.lastPath = path
	r.lastBytes = bytes
	r.lastElapsedMs = elapsedMs
	r.lastNote = note
	r.seq++
	if path != "" {
		r.log.Printf("record: saved %s (%d ms, %d bytes)", path, elapsedMs, bytes)
	} else {
		r.log.Printf("record: ended without a file (%s)", note)
	}
}
