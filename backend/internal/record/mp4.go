package record

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
)

// MP4 (ISO base media file format) writer for one H.264 video track and one
// AAC audio track — the layout a recording is converted to for playback on
// phones, browsers and editors that do not open Matroska. The video track
// carries the same length-prefixed AVC samples the Matroska writer stores;
// the audio track carries AAC frames (the PCM soundtrack encoded to AAC).
//
// The file is written as ftyp, one mdat holding the interleaved samples in
// arrival order, and a moov written at Close with the sample tables and chunk
// offsets. Samples are buffered for a short interleave window so audio and
// video alternate in half-second chunks rather than per frame.

const (
	mp4VideoTimescale = 90000
	mp4MovieTimescale = 1000
	// mp4InterleaveWindowMs is how far ahead of the oldest queued sample the
	// writer waits before flushing, so video and audio interleave in chunks.
	mp4InterleaveWindowMs = 500
	// mp4DefaultFrameTicks is the last video sample's duration when no earlier
	// frame interval says otherwise (33 ms at 90 kHz).
	mp4DefaultFrameTicks = 33 * (mp4VideoTimescale / 1000)
	mp4MaxLastFrameTicks = 100 * (mp4VideoTimescale / 1000)
)

// MP4VideoSpec is the H.264 video track of an MP4 file.
type MP4VideoSpec struct {
	Width, Height int
	AvcC          []byte
}

// MP4AudioSpec is the AAC audio track of an MP4 file.
type MP4AudioSpec struct {
	SampleRate          int
	Channels            int
	AudioSpecificConfig []byte
	// EncoderDelay is the number of priming samples at the start of the AAC
	// media. An edit list skips them so the presented audio starts at sample 0
	// of the recording timeline.
	EncoderDelay int
}

type mp4Block struct {
	track int // 0 video, 1 audio
	tsMs  int64
	pts   int64 // video: ticks at 90 kHz; audio: samples at the track rate
	dur   int64 // audio: decoded sample count of the frame
	key   bool
	data  []byte
}

type mp4Chunk struct {
	offset int64
	count  uint32
}

type mp4Track struct {
	video     *MP4VideoSpec
	audio     *MP4AudioSpec
	pts       []int64
	dur       []int64 // audio durations (samples); video derives from pts
	sizes     []uint32
	keys      []uint32 // video: 1-based sample numbers of sync samples
	chunks    []mp4Chunk
	totalData uint64
}

// MP4Writer muxes H.264 samples and AAC frames into an MP4 file. It is not
// safe for concurrent use; callers serialise access.
//
// The file is only playable once Close has written the moov: a process killed
// mid-write leaves an unplayable partial file. The recorder therefore records
// to Matroska and converts the finished recording through this writer.
//
// With faststart (NewMP4WriterFastStart) Close moves the moov ahead of the mdat
// and patches every chunk offset, so the index is at the front of the file for
// progressive playback. The default layout writes ftyp, mdat, moov.
type MP4Writer struct {
	f   *os.File
	bw  *bufio.Writer
	pos int64 // logical file position: bytes handed to bw

	faststart   bool
	mdatSizePos int64 // offset of the 8-byte largesize field in the mdat header
	mdatStart   int64 // offset of the first payload byte
	video       *mp4Track
	audio       *mp4Track

	pending          []mp4Block
	maxSeen          int64
	endHintMs        int64
	nextAudioPTS     int64 // sample index the next queued AAC frame must start at
	blocks           int
	lastTrackWritten int // track of the block written last (-1 none)
	err              error
	closed           bool
}

// NewMP4Writer creates path and writes the ftyp and mdat headers. video may be
// nil for an audio-only file; audio may be nil for a video-only file.
func NewMP4Writer(path string, video *MP4VideoSpec, audio *MP4AudioSpec) (*MP4Writer, error) {
	return newMP4Writer(path, video, audio, false)
}

// NewMP4WriterFastStart is NewMP4Writer with the moov placed ahead of the mdat
// ("fast start"): the sample tables sit at the front of the file, so a player
// can start from a partially downloaded or progressively streamed file. Close
// moves the mdat behind the moov and adds the moov size to every chunk offset,
// switching stco to co64 when a shifted offset passes 4 GiB.
func NewMP4WriterFastStart(path string, video *MP4VideoSpec, audio *MP4AudioSpec) (*MP4Writer, error) {
	return newMP4Writer(path, video, audio, true)
}

func newMP4Writer(path string, video *MP4VideoSpec, audio *MP4AudioSpec, faststart bool) (*MP4Writer, error) {
	if video == nil && audio == nil {
		return nil, errors.New("record: nothing to write")
	}
	if video != nil {
		if video.Width <= 0 || video.Height <= 0 || video.Width > 0xffff || video.Height > 0xffff || len(video.AvcC) == 0 {
			return nil, errors.New("record: invalid MP4 video configuration")
		}
	}
	if audio != nil {
		if audio.SampleRate <= 0 || audio.Channels <= 0 || audio.Channels > 0xffff || len(audio.AudioSpecificConfig) == 0 || audio.EncoderDelay < 0 {
			return nil, errors.New("record: invalid MP4 audio configuration")
		}
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, err
	}
	w := &MP4Writer{f: f, bw: bufio.NewWriterSize(f, 256*1024), lastTrackWritten: -1, faststart: faststart}
	if video != nil {
		w.video = &mp4Track{video: video}
	}
	if audio != nil {
		w.audio = &mp4Track{audio: audio}
	}
	// ftyp: major isom, minor 512, compatible isom/iso2/avc1/mp41 (as FFmpeg
	// writes for H.264 + AAC).
	ftyp := make([]byte, 0, 32)
	ftyp = binary.BigEndian.AppendUint32(ftyp, 32)
	ftyp = append(ftyp, "ftypisom"...)
	ftyp = binary.BigEndian.AppendUint32(ftyp, 512)
	ftyp = append(ftyp, "isomiso2avc1mp41"...)
	w.write(ftyp)
	// mdat with a 64-bit largesize so the payload can exceed 4 GiB; the size
	// is patched at Close.
	w.mdatSizePos = w.pos + 8
	w.write([]byte{0, 0, 0, 1, 'm', 'd', 'a', 't', 0, 0, 0, 0, 0, 0, 0, 0})
	w.mdatStart = w.pos
	if w.err == nil {
		w.err = w.bw.Flush()
	}
	if w.err != nil {
		f.Close()
		return nil, w.err
	}
	return w, nil
}

// AddVideo queues one length-prefixed AVC sample at tsMs on the recording
// timeline (milliseconds, non-decreasing). keyframe marks an IDR sample. The
// sample is copied, so the caller may reuse it after the call.
func (w *MP4Writer) AddVideo(tsMs int64, keyframe bool, sample []byte) error {
	return w.addVideo(tsMs, keyframe, sample, true)
}

// AddVideoOwned is AddVideo for a caller that hands the sample over: the
// writer queues the slice as is instead of copying it, so the caller must
// not modify or reuse sample after the call.
func (w *MP4Writer) AddVideoOwned(tsMs int64, keyframe bool, sample []byte) error {
	return w.addVideo(tsMs, keyframe, sample, false)
}

func (w *MP4Writer) addVideo(tsMs int64, keyframe bool, sample []byte, copySample bool) error {
	if w.closed {
		return errors.New("record: writer is closed")
	}
	if w.video == nil {
		return errors.New("record: writer has no video track")
	}
	if len(sample) == 0 {
		return nil
	}
	if uint64(len(sample)) > math.MaxUint32 {
		return errors.New("record: video sample too large")
	}
	if w.err != nil {
		return w.err
	}
	if tsMs < 0 {
		tsMs = 0
	}
	data := sample
	if copySample {
		data = append([]byte(nil), sample...)
	}
	w.pending = append(w.pending, mp4Block{
		track: 0, tsMs: tsMs, pts: tsMs * (mp4VideoTimescale / 1000), key: keyframe,
		data: data,
	})
	if tsMs > w.maxSeen {
		w.maxSeen = tsMs
	}
	w.settle()
	return w.err
}

// AddAudio queues one AAC frame whose decoded samples cover
// [ptsSamples, ptsSamples+durationSamples) on the audio timeline (samples at
// the track's sample rate). Frames must be contiguous and start at sample 0.
func (w *MP4Writer) AddAudio(ptsSamples int64, durationSamples int, frame []byte) error {
	if w.closed {
		return errors.New("record: writer is closed")
	}
	if w.audio == nil {
		return errors.New("record: writer has no audio track")
	}
	if len(frame) == 0 {
		return nil
	}
	if durationSamples <= 0 {
		return errors.New("record: invalid AAC frame duration")
	}
	if uint64(len(frame)) > math.MaxUint32 {
		return errors.New("record: audio frame too large")
	}
	if w.err != nil {
		return w.err
	}
	if ptsSamples < 0 {
		return errors.New("record: negative audio timestamp")
	}
	if ptsSamples != w.nextAudioPTS {
		return fmt.Errorf("record: audio frame starts at sample %d, want %d", ptsSamples, w.nextAudioPTS)
	}
	w.nextAudioPTS = ptsSamples + int64(durationSamples)
	tsMs := ptsSamples * 1000 / int64(w.audio.audio.SampleRate)
	w.pending = append(w.pending, mp4Block{
		track: 1, tsMs: tsMs, pts: ptsSamples, dur: int64(durationSamples),
		data: append([]byte(nil), frame...),
	})
	if tsMs > w.maxSeen {
		w.maxSeen = tsMs
	}
	w.settle()
	return w.err
}

// AddAACFrame queues one AAC frame at media sample ptsSamples for
// durationSamples samples. It is the aacFrameWriter method the recorder's
// capture-time AAC encoder and the PCM converter drive, shared with the
// Matroska work-file writer.
func (w *MP4Writer) AddAACFrame(ptsSamples int64, durationSamples int, frame []byte) error {
	return w.AddAudio(ptsSamples, durationSamples, frame)
}

// MarkEnd records the wall-clock end of the capture so the last video sample
// is held until then, as the Matroska writer's duration does.
func (w *MP4Writer) MarkEnd(tsMs int64) {
	if tsMs > w.endHintMs {
		w.endHintMs = tsMs
	}
}

// Bytes reports how many bytes have been handed to the file so far.
func (w *MP4Writer) Bytes() uint64 {
	if w == nil {
		return 0
	}
	return uint64(w.pos)
}

// Err reports a failed write. Once it is non-nil, further adds are ignored.
func (w *MP4Writer) Err() error {
	if w == nil {
		return nil
	}
	return w.err
}

func (w *MP4Writer) write(p []byte) {
	if w.err != nil || len(p) == 0 {
		return
	}
	n, err := w.bw.Write(p)
	w.pos += int64(n)
	if err != nil {
		w.err = err
	}
}

func (w *MP4Writer) settle() {
	w.flushPending(w.maxSeen - mp4InterleaveWindowMs)
}

// flushPending writes every queued block at or before limit, oldest first.
func (w *MP4Writer) flushPending(limit int64) {
	if len(w.pending) == 0 || w.err != nil {
		return
	}
	sort.SliceStable(w.pending, func(i, j int) bool {
		return w.pending[i].tsMs < w.pending[j].tsMs
	})
	n := 0
	for n < len(w.pending) && w.pending[n].tsMs <= limit {
		w.writeBlock(w.pending[n])
		n++
	}
	if n == 0 {
		return
	}
	copy(w.pending, w.pending[n:])
	for i := len(w.pending) - n; i < len(w.pending); i++ {
		w.pending[i] = mp4Block{}
	}
	w.pending = w.pending[:len(w.pending)-n]
}

func (w *MP4Writer) writeBlock(b mp4Block) {
	if w.err != nil {
		return
	}
	t := w.video
	if b.track == 1 {
		t = w.audio
	}
	if t == nil {
		w.err = errors.New("record: block for a missing track")
		return
	}
	if b.track == 0 {
		// Durations are differences of PTS; keep the timeline strictly
		// increasing so every sample lasts at least one tick.
		if n := len(t.pts); n > 0 && b.pts <= t.pts[n-1] {
			b.pts = t.pts[n-1] + 1
		}
	} else if n := len(t.pts); n > 0 && b.pts != t.pts[n-1]+t.dur[n-1] {
		w.err = fmt.Errorf("record: audio frame starts at sample %d, want %d", b.pts, t.pts[n-1]+t.dur[n-1])
		return
	}
	offset := w.pos
	w.write(b.data)
	if w.err != nil {
		return
	}
	t.pts = append(t.pts, b.pts)
	t.sizes = append(t.sizes, uint32(len(b.data)))
	t.totalData += uint64(len(b.data))
	if b.track == 0 {
		if b.key {
			t.keys = append(t.keys, uint32(len(t.sizes)))
		}
	} else {
		t.dur = append(t.dur, b.dur)
	}
	// Consecutive samples of one track form a chunk; an intervening sample of
	// the other track starts a new one.
	if n := len(t.chunks); n > 0 && w.lastTrackWritten == b.track {
		t.chunks[n-1].count++
	} else {
		t.chunks = append(t.chunks, mp4Chunk{offset: offset, count: 1})
	}
	w.lastTrackWritten = b.track
	w.blocks++
}

// mp4TrackTiming is the timing a track contributes to the moov.
type mp4TrackTiming struct {
	durations     []int64 // per-sample durations in the track timescale
	mediaDuration uint64  // mdhd duration, track timescale
	presentedMs   uint64  // tkhd duration, movie timescale
	editList      bool
	editMediaTime uint64 // samples of priming skipped at the start
}

func (w *MP4Writer) videoTiming(t *mp4Track) mp4TrackTiming {
	n := len(t.pts)
	timing := mp4TrackTiming{durations: make([]int64, n)}
	if n == 0 {
		return timing
	}
	var last int64 = mp4DefaultFrameTicks
	for i := 0; i < n-1; i++ {
		d := t.pts[i+1] - t.pts[i]
		if d < 1 {
			d = 1
		}
		timing.durations[i] = d
		last = d
	}
	// Like the Matroska writer, a final picture is assumed to last one frame
	// interval, never a long pause between the last two.
	if last < 1 {
		last = 1
	} else if last > mp4MaxLastFrameTicks {
		last = mp4MaxLastFrameTicks
	}
	end := t.pts[n-1] + last
	if hint := w.endHintMs * (mp4VideoTimescale / 1000); hint > end {
		end = hint
	}
	timing.durations[n-1] = end - t.pts[n-1]
	if timing.durations[n-1] < 1 {
		timing.durations[n-1] = 1
	}
	timing.mediaDuration = uint64(t.pts[n-1] + timing.durations[n-1])
	timing.presentedMs = (timing.mediaDuration + (mp4VideoTimescale / 2000)) / (mp4VideoTimescale / 1000)
	return timing
}

func (w *MP4Writer) audioTiming(t *mp4Track) mp4TrackTiming {
	n := len(t.pts)
	timing := mp4TrackTiming{durations: make([]int64, n)}
	if n == 0 {
		return timing
	}
	copy(timing.durations, t.dur)
	timing.mediaDuration = uint64(t.pts[n-1] + t.dur[n-1])
	delay := uint64(t.audio.EncoderDelay)
	if delay >= timing.mediaDuration {
		timing.presentedMs = 0
		return timing
	}
	rate := uint64(t.audio.SampleRate)
	timing.presentedMs = ((timing.mediaDuration-delay)*1000 + rate/2) / rate
	if delay > 0 {
		timing.editList = true
		timing.editMediaTime = delay
	}
	return timing
}

// Close flushes queued blocks, writes the moov and patches the mdat size. It
// is idempotent. A writer closed before any sample arrived leaves no moov and
// reports Blocks == 0, like the Matroska writer.
func (w *MP4Writer) Close() (Stats, error) {
	if w.closed {
		return Stats{}, w.err
	}
	w.closed = true
	w.flushPending(math.MaxInt64)

	var stats Stats
	var mdatSize uint64
	if w.err == nil && w.blocks > 0 {
		if w.faststart {
			stats, _ = w.finishFastStart()
		} else {
			stats, mdatSize = w.finish()
		}
	}
	if err := w.bw.Flush(); err != nil && w.err == nil {
		w.err = err
	}
	if w.err == nil && mdatSize > 0 && !w.faststart {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], mdatSize)
		if _, err := w.f.WriteAt(size[:], w.mdatSizePos); err != nil {
			w.err = err
		}
	}
	if err := w.f.Close(); err != nil && w.err == nil {
		w.err = err
	}
	if w.err != nil {
		return Stats{}, w.err
	}
	return stats, nil
}

// buildMoov writes the movie box with chunk offsets shifted by delta. forceWide
// makes every track use co64 even when its offsets would fit stco.
func (w *MP4Writer) buildMoov(delta int64, forceWide bool) ([]byte, uint64) {
	var videoTiming, audioTiming mp4TrackTiming
	haveVideo := w.video != nil && len(w.video.pts) > 0
	haveAudio := w.audio != nil && len(w.audio.pts) > 0
	if haveVideo {
		videoTiming = w.videoTiming(w.video)
	}
	if haveAudio {
		audioTiming = w.audioTiming(w.audio)
	}
	movieMs := max(videoTiming.presentedMs, audioTiming.presentedMs)

	var tracks []*mp4Track
	var timings []mp4TrackTiming
	if haveVideo {
		tracks = append(tracks, w.video)
		timings = append(timings, videoTiming)
	}
	if haveAudio {
		tracks = append(tracks, w.audio)
		timings = append(timings, audioTiming)
	}

	var moovBody []byte
	moovBody = append(moovBody, mp4Mvhd(movieMs, uint32(len(tracks)+1))...)
	for i, t := range tracks {
		moovBody = append(moovBody, mp4Trak(t, uint32(i+1), timings[i], delta, forceWide)...)
	}
	return mp4Box("moov", moovBody), movieMs
}

// finish writes the moov and reports the stats and the mdat box size (header
// included) the caller patches into the mdat largesize field.
func (w *MP4Writer) finish() (Stats, uint64) {
	mdatEnd := w.pos
	moov, movieMs := w.buildMoov(0, false)
	w.write(moov)
	if w.err != nil {
		return Stats{}, 0
	}
	return Stats{
		DurationMs: int64(movieMs),
		Bytes:      uint64(w.pos),
		Blocks:     w.blocks,
	}, uint64(mdatEnd-w.mdatStart) + 16
}

// chunkOffsetOverflows reports whether moving every chunk by delta would push
// an stco chunk offset past 32 bits, so the moov has to use co64.
func (w *MP4Writer) chunkOffsetOverflows(delta int64) bool {
	for _, t := range []*mp4Track{w.video, w.audio} {
		if t == nil {
			continue
		}
		for _, c := range t.chunks {
			if c.offset+delta > math.MaxUint32 {
				return true
			}
		}
	}
	return false
}

// fastStartMoov builds the moov for the faststart layout and reports the
// distance delta the mdat moves: every chunk offset grows by the moov size.
// When the shifted offsets no longer fit stco, the moov is rebuilt with co64;
// its larger size shifts the offsets further, so the final build uses that
// width's own size.
func (w *MP4Writer) fastStartMoov() (moov []byte, delta int64, movieMs uint64, err error) {
	moov, movieMs = w.buildMoov(0, false)
	delta = int64(len(moov))
	if w.chunkOffsetOverflows(delta) {
		moov, movieMs = w.buildMoov(0, true)
		delta = int64(len(moov))
		moov, movieMs = w.buildMoov(delta, true)
	} else {
		moov, movieMs = w.buildMoov(delta, false)
	}
	if int64(len(moov)) != delta {
		return nil, 0, 0, errors.New("record: MP4 moov size changed while shifting chunk offsets")
	}
	return moov, delta, movieMs, nil
}

// finishFastStart lays the file out as ftyp, moov, mdat. The bytes on disk are
// ftyp followed by the mdat (header and payload); the mdat region is moved right
// by the moov size and the moov is written where it was, ahead of the media.
func (w *MP4Writer) finishFastStart() (Stats, bool) {
	mdatEnd := w.pos
	if w.mdatStart != 32+16 || mdatEnd < w.mdatStart {
		w.err = errors.New("record: unexpected MP4 layout for fast start")
		return Stats{}, false
	}
	moov, delta, movieMs, err := w.fastStartMoov()
	if err != nil {
		w.err = err
		return Stats{}, false
	}
	if err := w.bw.Flush(); err != nil {
		w.err = err
		return Stats{}, false
	}
	// Move ftyp's successors (the mdat header and payload) right by delta, from
	// the end of the file backwards so the in-place move cannot overwrite bytes
	// it has not copied yet.
	if err := shiftFileRight(w.f, 32, mdatEnd, delta); err != nil {
		w.err = err
		return Stats{}, false
	}
	if _, err := w.f.WriteAt(moov, 32); err != nil {
		w.err = err
		return Stats{}, false
	}
	// The mdat header moved to 32+delta; patch its 64-bit largesize.
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(mdatEnd-w.mdatStart)+16)
	if _, err := w.f.WriteAt(size[:], 32+delta+8); err != nil {
		w.err = err
		return Stats{}, false
	}
	return Stats{
		DurationMs: int64(movieMs),
		Bytes:      uint64(mdatEnd + delta),
		Blocks:     w.blocks,
	}, true
}

// shiftFileRight moves the bytes of f in [start, end) right by shift in place,
// copying backwards in chunks so even a multi-gigabyte mdat is moved without
// holding it in memory.
func shiftFileRight(f *os.File, start, end, shift int64) error {
	if shift <= 0 || end <= start {
		return nil
	}
	const chunk = 1 << 20
	buf := make([]byte, min(int64(chunk), end-start))
	for end > start {
		n := min(end-start, int64(len(buf)))
		from := end - n
		read, err := f.ReadAt(buf[:n], from)
		if err != nil && !(errors.Is(err, io.EOF) && int64(read) == n) {
			return err
		}
		if _, err := f.WriteAt(buf[:n], from+shift); err != nil {
			return err
		}
		end = from
	}
	return nil
}

// ---------- moov boxes ----------

func mp4Trak(t *mp4Track, id uint32, timing mp4TrackTiming, offsetDelta int64, forceWide bool) []byte {
	var body []byte
	if timing.editList {
		body = append(body, mp4Edts(timing.presentedMs, timing.editMediaTime)...)
	}
	if t.video != nil {
		body = append(body, mp4Tkhd(id, timing.presentedMs, false, t.video.Width, t.video.Height)...)
	} else {
		body = append(body, mp4Tkhd(id, timing.presentedMs, true, 0, 0)...)
	}
	var mdia []byte
	if t.video != nil {
		mdia = append(mdia, mp4Mdhd(mp4VideoTimescale, timing.mediaDuration)...)
		mdia = append(mdia, mp4Hdlr("vide", "VideoHandler")...)
		var minf []byte
		minf = append(minf, mp4FullBox("vmhd", 0, 1, make([]byte, 8))...)
		minf = append(minf, mp4Dinf()...)
		minf = append(minf, mp4Box("stbl", mp4Stbl(t, timing, offsetDelta, forceWide))...)
		mdia = append(mdia, mp4Box("minf", minf)...)
	} else {
		mdia = append(mdia, mp4Mdhd(uint32(t.audio.SampleRate), timing.mediaDuration)...)
		mdia = append(mdia, mp4Hdlr("soun", "SoundHandler")...)
		var minf []byte
		minf = append(minf, mp4FullBox("smhd", 0, 0, make([]byte, 4))...)
		minf = append(minf, mp4Dinf()...)
		minf = append(minf, mp4Box("stbl", mp4Stbl(t, timing, offsetDelta, forceWide))...)
		mdia = append(mdia, mp4Box("minf", minf)...)
	}
	body = append(body, mp4Box("mdia", mdia)...)
	return mp4Box("trak", body)
}

func mp4Mvhd(durationMs uint64, nextTrack uint32) []byte {
	var b []byte
	version := byte(0)
	if durationMs > math.MaxUint32 {
		version = 1
		b = binary.BigEndian.AppendUint64(b, 0)
		b = binary.BigEndian.AppendUint64(b, 0)
		b = binary.BigEndian.AppendUint32(b, mp4MovieTimescale)
		b = binary.BigEndian.AppendUint64(b, durationMs)
	} else {
		b = binary.BigEndian.AppendUint32(b, 0)
		b = binary.BigEndian.AppendUint32(b, 0)
		b = binary.BigEndian.AppendUint32(b, mp4MovieTimescale)
		b = binary.BigEndian.AppendUint32(b, uint32(durationMs))
	}
	b = binary.BigEndian.AppendUint32(b, 0x00010000) // rate 1.0
	b = binary.BigEndian.AppendUint16(b, 0x0100)     // volume 1.0
	b = append(b, 0, 0)                              // reserved
	b = append(b, make([]byte, 8)...)                // reserved[2]
	b = append(b, mp4Matrix()...)
	b = append(b, make([]byte, 24)...) // pre_defined[6]
	b = binary.BigEndian.AppendUint32(b, nextTrack)
	return mp4FullBox("mvhd", version, 0, b)
}

func mp4Tkhd(id uint32, durationMs uint64, audio bool, width, height int) []byte {
	var b []byte
	version := byte(0)
	if durationMs > math.MaxUint32 {
		version = 1
		b = binary.BigEndian.AppendUint64(b, 0)
		b = binary.BigEndian.AppendUint64(b, 0)
		b = binary.BigEndian.AppendUint32(b, id)
		b = binary.BigEndian.AppendUint32(b, 0)
		b = binary.BigEndian.AppendUint64(b, durationMs)
	} else {
		b = binary.BigEndian.AppendUint32(b, 0)
		b = binary.BigEndian.AppendUint32(b, 0)
		b = binary.BigEndian.AppendUint32(b, id)
		b = binary.BigEndian.AppendUint32(b, 0)
		b = binary.BigEndian.AppendUint32(b, uint32(durationMs))
	}
	b = append(b, make([]byte, 8)...) // reserved[2]
	b = append(b, 0, 0)               // layer
	b = append(b, 0, 0)               // alternate_group
	if audio {
		b = binary.BigEndian.AppendUint16(b, 0x0100)
	} else {
		b = binary.BigEndian.AppendUint16(b, 0)
	}
	b = append(b, 0, 0) // reserved
	b = append(b, mp4Matrix()...)
	if audio {
		b = append(b, make([]byte, 8)...)
	} else {
		b = binary.BigEndian.AppendUint32(b, uint32(width)<<16)
		b = binary.BigEndian.AppendUint32(b, uint32(height)<<16)
	}
	// enabled | in movie | in preview
	return mp4FullBox("tkhd", version, 0x000007, b)
}

func mp4Matrix() []byte {
	matrix := [9]uint32{0x00010000, 0, 0, 0, 0x00010000, 0, 0, 0, 0x40000000}
	var b []byte
	for _, m := range matrix {
		b = binary.BigEndian.AppendUint32(b, m)
	}
	return b
}

func mp4Mdhd(timescale uint32, duration uint64) []byte {
	var b []byte
	version := byte(0)
	if duration > math.MaxUint32 {
		version = 1
		b = binary.BigEndian.AppendUint64(b, 0)
		b = binary.BigEndian.AppendUint64(b, 0)
		b = binary.BigEndian.AppendUint32(b, timescale)
		b = binary.BigEndian.AppendUint64(b, duration)
	} else {
		b = binary.BigEndian.AppendUint32(b, 0)
		b = binary.BigEndian.AppendUint32(b, 0)
		b = binary.BigEndian.AppendUint32(b, timescale)
		b = binary.BigEndian.AppendUint32(b, uint32(duration))
	}
	b = binary.BigEndian.AppendUint16(b, 0x55c4) // language "und"
	b = binary.BigEndian.AppendUint16(b, 0)
	return mp4FullBox("mdhd", version, 0, b)
}

func mp4Hdlr(handler, name string) []byte {
	var b []byte
	b = binary.BigEndian.AppendUint32(b, 0)
	b = append(b, handler...)
	b = append(b, make([]byte, 12)...)
	b = append(b, name...)
	b = append(b, 0)
	return mp4FullBox("hdlr", 0, 0, b)
}

func mp4Dinf() []byte {
	url := mp4FullBox("url ", 0, 1, nil) // self-contained
	body := binary.BigEndian.AppendUint32(nil, 1)
	body = append(body, url...)
	// The entry count and the url entry share one dref box: the box size must
	// cover both. Media Foundation rejects a file whose dref box ends before
	// its entry with MF_E_UNSUPPORTED_BYTESTREAM_TYPE.
	return mp4Box("dinf", mp4FullBox("dref", 0, 0, body))
}

// mp4Edts writes an edit list with one entry: the media is presented from
// mediaTime for segmentDurationMs, skipping the AAC encoder's priming samples.
func mp4Edts(segmentDurationMs, mediaTime uint64) []byte {
	version := byte(0)
	if segmentDurationMs > math.MaxUint32 || mediaTime > math.MaxUint32 {
		version = 1
	}
	b := binary.BigEndian.AppendUint32(nil, 1) // entry_count
	if version == 1 {
		b = binary.BigEndian.AppendUint64(b, segmentDurationMs)
		b = binary.BigEndian.AppendUint64(b, mediaTime)
	} else {
		b = binary.BigEndian.AppendUint32(b, uint32(segmentDurationMs))
		b = binary.BigEndian.AppendUint32(b, uint32(mediaTime))
	}
	b = binary.BigEndian.AppendUint16(b, 1) // media_rate_integer
	b = binary.BigEndian.AppendUint16(b, 0) // media_rate_fraction
	return mp4Box("edts", mp4FullBox("elst", version, 0, b))
}

// mp4Stbl builds the sample table: stsd, stts, stss (video), stsc, stsz and
// stco or co64.
func mp4Stbl(t *mp4Track, timing mp4TrackTiming, offsetDelta int64, forceWide bool) []byte {
	var stbl []byte
	if t.video != nil {
		stbl = append(stbl, mp4Stsd(mp4Avc1(t.video))...)
	} else {
		var total uint64
		var maxSample uint32
		for _, s := range t.sizes {
			total += uint64(s)
			if s > maxSample {
				maxSample = s
			}
		}
		var avg, peak uint32
		if timing.presentedMs > 0 {
			avg = uint32(total * 8 * 1000 / timing.presentedMs)
		}
		rate := uint64(t.audio.SampleRate)
		peak = uint32(uint64(maxSample) * 8 * rate / 1024)
		stbl = append(stbl, mp4Stsd(mp4Mp4a(t.audio, peak, avg))...)
	}
	stbl = append(stbl, mp4Stts(timing.durations)...)
	if t.video != nil && len(t.keys) > 0 {
		stbl = append(stbl, mp4Stss(t.keys)...)
	}
	stbl = append(stbl, mp4Stsc(t.chunks)...)
	stbl = append(stbl, mp4Stsz(t.sizes)...)
	stbl = append(stbl, mp4ChunkOffsets(t.chunks, offsetDelta, forceWide)...)
	return stbl
}

func mp4Stsd(entry []byte) []byte {
	body := binary.BigEndian.AppendUint32(nil, 1)
	body = append(body, entry...)
	return mp4FullBox("stsd", 0, 0, body)
}

func mp4Avc1(v *MP4VideoSpec) []byte {
	var b []byte
	b = append(b, make([]byte, 6)...)       // reserved
	b = binary.BigEndian.AppendUint16(b, 1) // data_reference_index
	b = append(b, make([]byte, 16)...)      // pre_defined, reserved, pre_defined[3]
	b = binary.BigEndian.AppendUint16(b, uint16(v.Width))
	b = binary.BigEndian.AppendUint16(b, uint16(v.Height))
	b = binary.BigEndian.AppendUint32(b, 0x00480000) // 72 dpi
	b = binary.BigEndian.AppendUint32(b, 0x00480000)
	b = binary.BigEndian.AppendUint32(b, 0)
	b = binary.BigEndian.AppendUint16(b, 1) // frame_count
	b = append(b, make([]byte, 32)...)      // compressorname
	b = binary.BigEndian.AppendUint16(b, 0x0018)
	b = binary.BigEndian.AppendUint16(b, 0xffff)
	b = append(b, mp4Box("avcC", v.AvcC)...)
	return mp4Box("avc1", b)
}

func mp4Mp4a(a *MP4AudioSpec, maxBitrate, avgBitrate uint32) []byte {
	var b []byte
	b = append(b, make([]byte, 6)...) // reserved
	b = binary.BigEndian.AppendUint16(b, 1)
	b = append(b, make([]byte, 8)...)
	b = binary.BigEndian.AppendUint16(b, uint16(a.Channels))
	b = binary.BigEndian.AppendUint16(b, 16) // samplesize
	b = binary.BigEndian.AppendUint16(b, 0)
	b = binary.BigEndian.AppendUint16(b, 0)
	b = binary.BigEndian.AppendUint32(b, uint32(a.SampleRate)<<16)
	b = append(b, mp4FullBox("esds", 0, 0, mp4EsdsPayload(a, maxBitrate, avgBitrate))...)
	return mp4Box("mp4a", b)
}

// mp4EsdsPayload is the MPEG-4 ES descriptor for an AAC-LC stream: the
// AudioSpecificConfig travels as the DecoderSpecificInfo.
func mp4EsdsPayload(a *MP4AudioSpec, maxBitrate, avgBitrate uint32) []byte {
	dsi := mp4Descriptor(0x05, a.AudioSpecificConfig)
	var dcd []byte
	dcd = append(dcd, 0x40) // MPEG-4 Audio
	dcd = append(dcd, 0x15) // audio stream, reserved bit set
	dcd = append(dcd, 0, 0, 0)
	dcd = binary.BigEndian.AppendUint32(dcd, maxBitrate)
	dcd = binary.BigEndian.AppendUint32(dcd, avgBitrate)
	dcd = append(dcd, dsi...)
	sl := mp4Descriptor(0x06, []byte{0x02}) // predefined MP4
	var es []byte
	es = binary.BigEndian.AppendUint16(es, 0) // ES_ID
	es = append(es, 0)                        // flags
	es = append(es, mp4Descriptor(0x04, dcd)...)
	es = append(es, sl...)
	return mp4Descriptor(0x03, es)
}

// mp4Descriptor encodes one MPEG-4 descriptor with its size field.
func mp4Descriptor(tag byte, payload []byte) []byte {
	var size []byte
	n := len(payload)
	if n < 0x80 {
		size = []byte{byte(n)}
	} else {
		var tmp [4]byte
		i := len(tmp)
		for {
			i--
			tmp[i] = byte(n & 0x7f)
			n >>= 7
			if n == 0 {
				break
			}
		}
		for j := i; j < len(tmp)-1; j++ {
			tmp[j] |= 0x80
		}
		size = tmp[i:]
	}
	out := make([]byte, 0, 1+len(size)+len(payload))
	out = append(out, tag)
	out = append(out, size...)
	return append(out, payload...)
}

func mp4Stts(durations []int64) []byte {
	var body []byte
	var count uint32
	var delta uint32
	var entries uint32
	flush := func() {
		if count == 0 {
			return
		}
		body = binary.BigEndian.AppendUint32(body, count)
		body = binary.BigEndian.AppendUint32(body, delta)
		entries++
		count = 0
	}
	for _, d := range durations {
		if d < 0 {
			d = 0
		}
		if d > math.MaxUint32 {
			d = math.MaxUint32
		}
		if count > 0 && uint32(d) == delta {
			count++
			continue
		}
		flush()
		delta = uint32(d)
		count = 1
	}
	flush()
	head := binary.BigEndian.AppendUint32(nil, entries)
	return mp4FullBox("stts", 0, 0, append(head, body...))
}

func mp4Stss(keys []uint32) []byte {
	body := binary.BigEndian.AppendUint32(nil, uint32(len(keys)))
	for _, k := range keys {
		body = binary.BigEndian.AppendUint32(body, k)
	}
	return mp4FullBox("stss", 0, 0, body)
}

func mp4Stsc(chunks []mp4Chunk) []byte {
	var body []byte
	var entries uint32
	var prev uint32
	for i, c := range chunks {
		if i > 0 && c.count == prev {
			continue
		}
		body = binary.BigEndian.AppendUint32(body, uint32(i+1))
		body = binary.BigEndian.AppendUint32(body, c.count)
		body = binary.BigEndian.AppendUint32(body, 1)
		entries++
		prev = c.count
	}
	head := binary.BigEndian.AppendUint32(nil, entries)
	return mp4FullBox("stsc", 0, 0, append(head, body...))
}

func mp4Stsz(sizes []uint32) []byte {
	body := binary.BigEndian.AppendUint32(nil, 0) // variable sample sizes
	body = binary.BigEndian.AppendUint32(body, uint32(len(sizes)))
	for _, s := range sizes {
		body = binary.BigEndian.AppendUint32(body, s)
	}
	return mp4FullBox("stsz", 0, 0, body)
}

func mp4ChunkOffsets(chunks []mp4Chunk, offsetDelta int64, forceWide bool) []byte {
	wide := forceWide
	if !wide {
		for _, c := range chunks {
			if c.offset+offsetDelta > math.MaxUint32 {
				wide = true
				break
			}
		}
	}
	body := binary.BigEndian.AppendUint32(nil, uint32(len(chunks)))
	if wide {
		for _, c := range chunks {
			body = binary.BigEndian.AppendUint64(body, uint64(c.offset+offsetDelta))
		}
		return mp4FullBox("co64", 0, 0, body)
	}
	for _, c := range chunks {
		body = binary.BigEndian.AppendUint32(body, uint32(c.offset+offsetDelta))
	}
	return mp4FullBox("stco", 0, 0, body)
}

// ---------- box helpers ----------

func mp4Box(typ string, payload []byte) []byte {
	out := make([]byte, 0, 8+len(payload))
	out = binary.BigEndian.AppendUint32(out, uint32(8+len(payload)))
	out = append(out, typ...)
	return append(out, payload...)
}

func mp4FullBox(typ string, version byte, flags uint32, payload []byte) []byte {
	body := make([]byte, 0, 4+len(payload))
	body = append(body, version, byte(flags>>16), byte(flags>>8), byte(flags))
	body = append(body, payload...)
	return mp4Box(typ, body)
}
