package airplayd

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

// Recording sources. A recording belongs to the stream that started it, so
// the stop paths of the other source (AirPlay idle events while Android
// mirrors, an Android disconnect while AirPlay mirrors) never end it.
const (
	recordSourceAirPlay = "airplay"
	recordSourceAndroid = "android"
)

// recordTickInterval is how often an open recording's writer is told the wall
// clock moved, so queued blocks and the current cluster reach the file even
// when the source sends nothing.
const recordTickInterval = 500 * time.Millisecond

// apiRecording is the recording half of /api/state. While a recording runs,
// Path, ElapsedMs and Bytes describe the open file. After it ends they
// describe the file that was saved, Note explains anything short of a clean
// save, and Seq counts finished recordings so the UI announces each ending
// exactly once.
type apiRecording struct {
	Active    bool   `json:"active"`
	Path      string `json:"path,omitempty"`
	ElapsedMs int64  `json:"elapsedMs,omitempty"`
	Bytes     uint64 `json:"bytes,omitempty"`
	Note      string `json:"note,omitempty"`
	Seq       uint64 `json:"seq,omitempty"`
}

type recordOptions struct {
	source    string
	audioOnly bool
	withAudio bool
	// dir is the destination folder chosen in the settings; empty uses the
	// default recordings folder beside the program.
	dir string
}

// screenRecorder captures the mirrored stream into an MKV file. Android
// streams (scrcpy, which restarts its encoder on request) and an AirPlay
// recording armed before the stream starts are written through as the
// already-decrypted H.264 access units the receiver holds — no re-encoding, so
// full source quality. An AirPlay stream only sends a keyframe when mirroring
// starts or the picture format changes, so a recording armed mid-stream
// re-encodes the decoded pictures with the Windows Media Foundation H.264
// encoder instead. Audio is the decoded 48 kHz stereo PCM both sources feed to
// the speaker, captured before mute and volume. Recording lives in the
// receiver process, so it continues while the UI is minimized and does not
// depend on the window repainting.
type screenRecorder struct {
	log *log.Logger
	dir string
	now func() time.Time

	mu     sync.Mutex
	active atomic.Bool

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

	path      string
	source    string
	audioOnly bool
	withAudio bool
	encode    bool // recording decoded pictures through the H.264 encoder
	enc       *decode.H264Encoder
	picW      int
	picH      int
	started   time.Time
	base      time.Time // timeline origin: the first recorded sample
	writer    *record.Writer
	cfg       *record.VideoConfig // configuration in force for this recording

	lastVideoTS int64
	lastAudioTS int64

	// tickStop ends the wall-clock ticker started with the writer; tickEvery
	// is zero in tests, which drive tick by hand.
	tickStop  chan struct{}
	tickEvery time.Duration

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
	return &screenRecorder{log: logger, dir: dir, now: time.Now, tickEvery: recordTickInterval, encoderAvailable: decode.H264EncoderAvailable}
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
func (r *screenRecorder) Start(opt recordOptions) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active.Load() {
		return "", errors.New("已在錄影中")
	}
	if opt.source != recordSourceAirPlay && opt.source != recordSourceAndroid {
		return "", errors.New("未知的錄影來源")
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
	stamp := start.Format("20060102-150405")
	stem := filepath.Join(dir, "MirrPane-"+stamp)
	path := stem + ".mkv"
	for i := 2; ; i++ {
		_, err := os.Stat(path)
		if err == nil {
			if i > 9999 {
				return "", errors.New("無法建立錄影檔：同名檔案過多")
			}
			path = fmt.Sprintf("%s-%d.mkv", stem, i)
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			// Anything but "free name" (a permission error, a directory with
			// the file's name, an invalid path) will not clear by retrying.
			return "", fmt.Errorf("無法檢查錄影檔：%w", err)
		}
		break
	}

	r.path = path
	r.source = opt.source
	r.audioOnly = opt.audioOnly
	r.withAudio = opt.withAudio
	r.encode = !opt.audioOnly && opt.source == recordSourceAirPlay && r.streamPictures > 0 &&
		r.encoderAvailable != nil && r.encoderAvailable()
	r.enc = nil
	r.picW, r.picH = 0, 0
	r.started = start
	r.base = time.Time{}
	r.writer = nil
	r.cfg = r.streamCfg
	r.lastVideoTS = 0
	r.lastAudioTS = 0
	r.active.Store(true)
	mode := "passthrough"
	if opt.audioOnly {
		mode = "audio-only"
	} else if r.encode {
		mode = "encode"
	}
	r.log.Printf("record: armed %s (%s, %s)", path, opt.source, mode)
	return path, nil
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
		if r.writer != nil {
			written = r.writer.Bytes()
		}
		return apiRecording{Active: true, Path: r.path, ElapsedMs: elapsed, Bytes: written, Seq: r.seq}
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
	defer r.mu.Unlock()

	nals := record.SplitAnnexB(data)
	sps, pps := record.ExtractParameterSets(nals)
	if len(sps) > 0 || len(pps) > 0 {
		changed := r.rememberParameterSets(sps, pps)
		if r.active.Load() && !r.audioOnly {
			if r.writer == nil {
				// Armed and waiting for its first keyframe: the newest
				// configuration is the one the coming IDR belongs to.
				r.cfg = r.streamCfg
			} else if changed {
				// A new SPS/PPS mid-stream (rotation or resize) cannot be
				// expressed as a changed track in the open file: end the
				// recording here with the reason, so the user can start a
				// fresh file.
				r.stopLocked("畫面格式變更，已自動結束錄影")
				return
			}
		}
	}
	sample, keyframe, picture := record.AVCCSample(nals)
	if picture && r.streamPictures < 1<<30 {
		r.streamPictures++
	}
	if !r.active.Load() || r.audioOnly {
		return
	}
	if !picture || len(sample) == 0 {
		return // parameter sets or delimiters only
	}
	if r.encode {
		return // decoded pictures arrive through WritePicture
	}

	if r.writer == nil {
		if !keyframe || r.cfg == nil {
			return // wait for an IDR with a complete decoder configuration
		}
		writer, err := record.NewWriter(r.path, &record.VideoSpec{
			Width:  r.cfg.Width,
			Height: r.cfg.Height,
			AvcC:   r.cfg.AvcC,
		}, r.withAudio)
		if err != nil {
			r.stopLocked("無法建立錄影檔：" + err.Error())
			return
		}
		r.writer = writer
		r.base = r.now()
		r.lastVideoTS = 0
		r.lastAudioTS = 0
		r.startTickerLocked()
		if err := writer.AddVideo(0, true, sample); err != nil {
			r.stopLocked("寫入錄影檔失敗：" + err.Error())
		}
		return
	}

	ts := r.now().Sub(r.base).Milliseconds()
	if ts < r.lastVideoTS {
		ts = r.lastVideoTS
	}
	r.lastVideoTS = ts
	if err := r.writer.AddVideo(ts, keyframe, sample); err != nil {
		r.stopLocked("寫入錄影檔失敗：" + err.Error())
	}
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

// WantsPictures reports whether an encoding recording needs the decoded
// pictures: the sink then hands every decoded frame to WritePicture.
func (r *screenRecorder) WantsPictures() bool {
	if r == nil || !r.active.Load() {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active.Load() && r.encode
}

// WritePicture feeds one decoded picture to an encoding recording. The first
// picture opens the H.264 encoder and the Matroska file; every encoder packet
// then becomes a video block on the recording's wall clock.
func (r *screenRecorder) WritePicture(frame decode.SystemFrame) {
	if r == nil || !r.active.Load() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.active.Load() || !r.encode || frame.Width <= 0 || frame.Height <= 0 {
		return
	}
	now := r.now()
	if r.writer == nil {
		enc, err := decode.NewH264Encoder(decode.H264EncoderOptions{
			Width:     frame.Width,
			Height:    frame.Height,
			Format:    frame.Format,
			FrameRate: 60,
			Quality:   75,
		})
		if err != nil {
			r.stopLocked("無法建立 H.264 編碼器：" + err.Error())
			return
		}
		extra := enc.ExtraData()
		sps, pps := record.ExtractParameterSets(record.SplitAnnexB(extra))
		cfg, err := record.ConfigFromSPSPPS(sps, pps)
		if err != nil {
			enc.Close()
			r.stopLocked("無法讀取 H.264 編碼器設定：" + err.Error())
			return
		}
		writer, err := record.NewWriter(r.path, &record.VideoSpec{
			Width:  cfg.Width,
			Height: cfg.Height,
			AvcC:   cfg.AvcC,
		}, r.withAudio)
		if err != nil {
			enc.Close()
			r.stopLocked("無法建立錄影檔：" + err.Error())
			return
		}
		r.enc = enc
		r.picW, r.picH = frame.Width, frame.Height
		r.writer = writer
		r.base = now
		r.lastVideoTS = 0
		r.lastAudioTS = 0
		r.startTickerLocked()
	} else if frame.Width != r.picW || frame.Height != r.picH {
		// The phone rotated or the stream resized: one Matroska track cannot
		// change its picture size, so end here and let the user start again.
		r.stopLocked("畫面格式變更，已自動結束錄影")
		return
	}
	ts := now.Sub(r.base).Milliseconds()
	if ts < r.lastVideoTS {
		ts = r.lastVideoTS
	}
	packets, err := r.enc.Encode(frame, ts)
	if err != nil {
		r.stopLocked("寫入錄影檔失敗：" + err.Error())
		return
	}
	if err := r.appendEncodedLocked(packets); err != nil {
		r.stopLocked("寫入錄影檔失敗：" + err.Error())
	}
}

// appendEncodedLocked converts encoder packets (Annex-B access units) into
// Matroska blocks. The caller holds r.mu.
func (r *screenRecorder) appendEncodedLocked(packets []decode.EncodedPacket) error {
	for _, p := range packets {
		sample, key, picture := record.AVCCSample(record.SplitAnnexB(p.Data))
		if !picture || len(sample) == 0 {
			continue
		}
		ts := p.PTS
		if ts < r.lastVideoTS {
			ts = r.lastVideoTS
		}
		r.lastVideoTS = ts
		if err := r.writer.AddVideo(ts, key || p.Keyframe, sample); err != nil {
			return err
		}
	}
	return nil
}

// WriteAudio feeds decoded 48 kHz stereo PCM (interleaved signed 16-bit).
// AirPlay and Android both deliver this format to the speaker; tapping it
// here keeps the soundtrack in the file even while the PC is muted.
func (r *screenRecorder) WriteAudio(samples []int16, sampleRate, channels int) {
	if r == nil || len(samples) == 0 || sampleRate != 48000 || channels != 2 || !r.active.Load() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.active.Load() || !r.withAudio {
		return
	}
	pcm := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(s))
	}

	if r.audioOnly {
		if r.writer == nil {
			writer, err := record.NewWriter(r.path, nil, true)
			if err != nil {
				r.stopLocked("無法建立錄影檔：" + err.Error())
				return
			}
			r.writer = writer
			r.base = r.now()
			r.lastAudioTS = 0
			r.startTickerLocked()
		}
	} else if r.writer == nil {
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
	if err := r.writer.AddAudio(ts, pcm); err != nil {
		r.stopLocked("寫入錄影檔失敗：" + err.Error())
	}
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
// nothing (a resting phone screen, a video-only capture).
func (r *screenRecorder) tick() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.active.Load() || r.writer == nil || r.base.IsZero() {
		return
	}
	if err := r.writer.Tick(r.now().Sub(r.base).Milliseconds()); err != nil {
		r.stopLocked("寫入錄影檔失敗：" + err.Error())
	}
}

// Stop ends a recording at the user's request. The result is reported by
// Status (Seq, Path, ElapsedMs, Bytes, Note).
func (r *screenRecorder) Stop() error {
	if r == nil {
		return errors.New("錄影器不可用")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.active.Load() {
		return errors.New("目前沒有在錄影")
	}
	r.stopLocked("")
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
	defer r.mu.Unlock()
	if !r.active.Load() || r.source != source {
		return
	}
	r.stopLocked(note)
}

// StopAuto ends an active recording whatever its source. It does nothing when
// no recording is active.
func (r *screenRecorder) StopAuto(note string) {
	if r == nil || !r.active.Load() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.active.Load() {
		return
	}
	r.stopLocked(note)
}

// ResetStream runs at a media-ownership boundary: the open recording (if any)
// belongs to the old stream and ends, and the cached SPS/PPS are forgotten
// because the next stream owner announces its own.
func (r *screenRecorder) ResetStream() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active.Load() {
		r.stopLocked("")
	}
	r.streamSPS, r.streamPPS, r.streamCfg = nil, nil, nil
	r.streamPictures = 0
}

// Close finalizes an active recording during orderly process shutdown.
func (r *screenRecorder) Close() {
	r.StopAuto("")
}

// stopLocked finalizes the open file, records the outcome and disarms. The
// caller holds r.mu.
func (r *screenRecorder) stopLocked(note string) {
	if !r.active.Load() {
		return
	}
	r.active.Store(false)
	r.stopTickerLocked()

	if enc := r.enc; enc != nil {
		packets, flushErr := enc.Flush()
		enc.Close()
		r.enc = nil
		if flushErr != nil && note == "" {
			note = "寫入錄影檔失敗：" + flushErr.Error()
		}
		if r.writer != nil {
			if err := r.appendEncodedLocked(packets); err != nil && note == "" {
				note = "寫入錄影檔失敗：" + err.Error()
			}
		}
	}

	elapsed := r.now().Sub(r.started).Milliseconds()
	savedPath := ""
	var savedBytes uint64

	if writer := r.writer; writer != nil {
		if !r.base.IsZero() {
			writer.MarkEnd(r.now().Sub(r.base).Milliseconds())
		}
		stats, err := writer.Close()
		r.writer = nil
		if err != nil {
			if note == "" {
				note = "寫入錄影檔失敗：" + err.Error()
			} else {
				note += "；" + err.Error()
			}
		}
		if stats.Blocks > 0 {
			savedPath = r.path
			savedBytes = stats.Bytes
			if info, statErr := os.Stat(r.path); statErr == nil {
				savedBytes = uint64(info.Size())
			}
			if stats.DurationMs > 0 {
				elapsed = stats.DurationMs
			}
		} else {
			// No block ever reached the file: do not leave a header-only stub.
			_ = os.Remove(r.path)
		}
	}
	if savedPath == "" && note == "" {
		note = "沒有收到可錄製的內容"
	}

	r.lastPath = savedPath
	r.lastBytes = savedBytes
	r.lastElapsedMs = elapsed
	r.lastNote = note
	r.seq++
	if savedPath != "" {
		r.log.Printf("record: saved %s (%d ms, %d bytes)", savedPath, elapsed, savedBytes)
	} else {
		r.log.Printf("record: ended without a file (%s)", note)
	}

	// Drop the per-recording state so nothing leaks into the next one. The
	// cached stream configuration stays: the stream that fed this recording
	// is still live and the next recording reuses it.
	r.path = ""
	r.source = ""
	r.audioOnly = false
	r.withAudio = false
	r.encode = false
	r.picW, r.picH = 0, 0
	r.started = time.Time{}
	r.base = time.Time{}
	r.cfg = nil
	r.lastVideoTS = 0
	r.lastAudioTS = 0
}
