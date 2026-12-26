package record

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"sync/atomic"
)

// Matroska element IDs, as they appear on disk (including marker bits).
var (
	idEBML               = []byte{0x1a, 0x45, 0xdf, 0xa3}
	idEBMLVersion        = []byte{0x42, 0x86}
	idEBMLReadVersion    = []byte{0x42, 0xf7}
	idEBMLMaxIDLength    = []byte{0x42, 0xf2}
	idEBMLMaxSizeLength  = []byte{0x42, 0xf3}
	idDocType            = []byte{0x42, 0x82}
	idDocTypeVersion     = []byte{0x42, 0x87}
	idDocTypeReadVersion = []byte{0x42, 0x85}

	idSegment  = []byte{0x18, 0x53, 0x80, 0x67}
	idSeekHead = []byte{0x11, 0x4d, 0x9b, 0x74}
	idSeek     = []byte{0x4d, 0xbb}
	idSeekID   = []byte{0x53, 0xab}
	idSeekPos  = []byte{0x53, 0xac}

	idInfo       = []byte{0x15, 0x49, 0xa9, 0x66}
	idTimeScale  = []byte{0x2a, 0xd7, 0xb1}
	idMuxingApp  = []byte{0x4d, 0x80}
	idWritingApp = []byte{0x57, 0x41}
	idDuration   = []byte{0x44, 0x89}

	idTracks          = []byte{0x16, 0x54, 0xae, 0x6b}
	idTrackEntry      = []byte{0xae}
	idTrackNumber     = []byte{0xd7}
	idTrackUID        = []byte{0x73, 0xc5}
	idTrackType       = []byte{0x83}
	idFlagLacing      = []byte{0x9c}
	idCodecID         = []byte{0x86}
	idCodecPriv       = []byte{0x63, 0xa2}
	idVideo           = []byte{0xe0}
	idPixelWidth      = []byte{0xb0}
	idPixelHeight     = []byte{0xba}
	idAudio           = []byte{0xe1}
	idSampleRate      = []byte{0xb5}
	idChannels        = []byte{0x9f}
	idBitDepth        = []byte{0x62, 0x64}
	idCodecDelay      = []byte{0x56, 0xaa}
	idDefaultDuration = []byte{0x23, 0xe3, 0x83}

	idCluster        = []byte{0x1f, 0x43, 0xb6, 0x75}
	idTimestamp      = []byte{0xe7}
	idSimpleBlock    = []byte{0xa3}
	idBlockGroup     = []byte{0xa0}
	idBlock          = []byte{0xa1}
	idBlockDuration  = []byte{0x9b}
	idDiscardPadding = []byte{0x75, 0xa2}

	idCues          = []byte{0x1c, 0x53, 0xbb, 0x6b}
	idCuePoint      = []byte{0xbb}
	idCueTime       = []byte{0xb3}
	idCueTrackPos   = []byte{0xb7}
	idCueTrack      = []byte{0xf7}
	idCueClusterPos = []byte{0xf1}
	idVoid          = []byte{0xec}
)

// Matroska timecodes are milliseconds (TimestampScale = 1,000,000 ns).
const (
	timestampScale = 1000000

	// Blocks wait until the timeline has advanced this far before they are
	// written, so audio and video interleave by timestamp rather than by
	// arrival order. Small enough that a hard kill loses little.
	interleaveWindowMs = 200
	// A cluster is bounded so a complete cluster reaches the file regularly:
	// the recording stays valid even when the process is killed without Close,
	// and seeking cues land close to where the user seeks.
	maxClusterMs    = 2000
	maxClusterBytes = 2 << 20
)

// VideoSpec is the H.264 stream the recorded video track carries.
type VideoSpec struct {
	Width, Height int
	AvcC          []byte
}

// AudioCodec selects the audio track format of a Matroska recording.
type AudioCodec uint8

const (
	// AudioPCM is 48 kHz stereo 16-bit little-endian PCM: the lossless
	// soundtrack of an MKV recording and the fallback work-file format of an
	// MP4 recording.
	AudioPCM AudioCodec = iota
	// AudioAAC is an AAC-LC stream stored as raw access units (A_AAC): the
	// work-file format of an MP4 recording when the AAC encoder is available,
	// so the MP4 conversion remuxes the frames instead of re-encoding PCM.
	AudioAAC
)

// AudioSpec describes the audio track of a Matroska recording.
type AudioSpec struct {
	Codec      AudioCodec
	SampleRate int
	Channels   int
	// BitDepth is the PCM sample width in bits (16); zero for AAC.
	BitDepth int
	// AudioSpecificConfig is the AAC decoder configuration carried as
	// CodecPrivate; it is empty for PCM.
	AudioSpecificConfig []byte
	// EncoderDelay is the AAC encoder's priming in samples (CodecDelay): a
	// player discards these leading samples.
	EncoderDelay int
	// FrameSamples is the number of samples a full AAC frame decodes to
	// (DefaultDuration), 1024 for AAC-LC; zero for PCM.
	FrameSamples int
}

// Stats summarizes a finished recording.
type Stats struct {
	DurationMs int64
	Bytes      uint64
	// Blocks counts the media blocks written. A writer closed before any block
	// arrived still leaves a header-only file on disk; callers use this to
	// discard it instead of reporting an empty recording as saved.
	Blocks int
}

type block struct {
	ts    int64
	track byte // 1 = video, 2 = audio
	key   bool
	data  []byte
	// discardNs is a positive DiscardPadding for an AAC frame shorter than a
	// full frame: the block is written as a BlockGroup carrying it so the
	// trailing padding is trimmed and the exact frame duration survives.
	discardNs int64
}

type cue struct {
	time int64
	pos  int64 // Cluster position relative to the Segment data start
}

// Writer muxes pass-through H.264 samples and one audio track into a Matroska
// file: either the lossless 48 kHz stereo 16-bit PCM track or an AAC-LC track
// whose frames are added with AddAACFrame. It is not safe for concurrent use;
// callers serialise access.
//
// The header, Info and Tracks are written up front with a valid SeekHead that
// names Info and Tracks (the space for the Cues entry is a Void element until
// then), the Segment declares unknown size, and each completed cluster is
// flushed to the file. Close writes the single Cues element at the end,
// rewrites the SeekHead to point at it and patches Duration and the Segment
// size — so a file whose process was killed before Close is still playable,
// losing at most the pending window. Tick lets a quiet source reach disk when
// no new block arrives to drive the flush.
type Writer struct {
	f   *os.File
	bw  *bufio.Writer
	pos int64 // logical file position: bytes handed to bw or queued for it

	// Completed clusters are written to the file on a dedicated goroutine so
	// a slow disk write does not stall the caller (the frame receive thread).
	// writeCh carries cluster buffers in order, ownership transferred; the
	// goroutine flushes each one to the OS and hands the buffer back through
	// spareCh for reuse. The first write error is kept in writeErr and
	// reported by the caller's next operation or Close.
	writeCh   chan []byte
	spareCh   chan []byte
	writeDone chan struct{}
	writeErr  atomic.Pointer[error]

	hasVideo bool
	hasAudio bool
	audio    *AudioSpec

	segmentSizePos   int64
	segmentDataStart int64
	seekHeadPos      int64
	seekHeadLen      int
	infoPos          int64
	tracksPos        int64
	durationPos      int64

	pending      []block
	maxSeen      int64
	haveVideo    bool
	lastVideoTS  int64
	lastVideoDur int64
	audioEnd     int64
	endHint      int64

	clusterActive bool
	clusterTS     int64
	clusterBuf    []byte
	clusterRelPos int64
	clusterHasKey bool
	clusterKeyTS  int64

	cues   []cue
	blocks int
	err    error
	closed bool
}

// NewWriter creates path and writes the Matroska header. video may be nil for
// an audio-only recording; withAudio adds the 48 kHz stereo 16-bit PCM audio
// track (the lossless format of an MKV recording).
func NewWriter(path string, video *VideoSpec, withAudio bool) (*Writer, error) {
	var audio *AudioSpec
	if withAudio {
		audio = &AudioSpec{Codec: AudioPCM, SampleRate: 48000, Channels: 2, BitDepth: 16}
	}
	return NewWriterWithAudio(path, video, audio)
}

// NewWriterWithAudio creates path and writes the Matroska header. video may be
// nil for an audio-only recording and audio may be nil for a video-only one.
// audio selects the lossless PCM track (NewWriter's format) or an AAC-LC
// track whose frames are added with AddAACFrame.
func NewWriterWithAudio(path string, video *VideoSpec, audio *AudioSpec) (*Writer, error) {
	if video == nil && audio == nil {
		return nil, errors.New("record: nothing to write")
	}
	if video != nil {
		if video.Width <= 0 || video.Height <= 0 || len(video.AvcC) == 0 {
			return nil, errors.New("record: invalid video configuration")
		}
	}
	var spec *AudioSpec
	if audio != nil {
		switch audio.Codec {
		case AudioPCM:
			// The duration and gap arithmetic assumes 48 kHz stereo 16-bit PCM,
			// the format the recorder captures.
			if audio.SampleRate != 48000 || audio.Channels != 2 || audio.BitDepth != 16 {
				return nil, fmt.Errorf("record: unsupported PCM audio format (%d Hz, %d channels, %d-bit)", audio.SampleRate, audio.Channels, audio.BitDepth)
			}
		case AudioAAC:
			if audio.SampleRate <= 0 || audio.Channels <= 0 || len(audio.AudioSpecificConfig) == 0 || audio.EncoderDelay < 0 || audio.FrameSamples <= 0 {
				return nil, errors.New("record: invalid AAC audio configuration")
			}
		default:
			return nil, errors.New("record: unknown audio codec")
		}
		cp := *audio
		cp.AudioSpecificConfig = append([]byte(nil), audio.AudioSpecificConfig...)
		spec = &cp
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, err
	}

	ebml := buildEBMLHeader()
	seekLen := len(buildSeekHead(0, 0, 0))
	info, durOffset := buildInfo()
	tracks := buildTracks(video, spec)

	infoRel := int64(seekLen)
	tracksRel := infoRel + int64(len(info))
	// The open file's SeekHead names Info and Tracks only and keeps the space
	// for the Cues entry as a Void element. No Cues element exists until Close:
	// an empty placeholder would be a second Cues (Matroska allows one) and
	// FFmpeg treats the first, empty one as final and never seeks to the real
	// index written at the end.
	seek := buildOpenSeekHead(infoRel, tracksRel)
	if len(seek) != seekLen {
		f.Close()
		return nil, errors.New("record: seek head size changed")
	}

	segmentSizePos := int64(len(ebml)) + int64(len(idSegment))
	segmentDataStart := segmentSizePos + 8

	header := make([]byte, 0, int(segmentDataStart)+len(seek)+len(info)+len(tracks))
	header = append(header, ebml...)
	header = append(header, idSegment...)
	// Unknown size until Close; a file cut short stays a valid stream.
	header = append(header, 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff)
	header = append(header, seek...)
	header = append(header, info...)
	header = append(header, tracks...)

	w := &Writer{
		f:                f,
		bw:               bufio.NewWriterSize(f, 256*1024),
		hasVideo:         video != nil,
		hasAudio:         spec != nil,
		audio:            spec,
		segmentSizePos:   segmentSizePos,
		segmentDataStart: segmentDataStart,
		seekHeadPos:      segmentDataStart,
		seekHeadLen:      seekLen,
		infoPos:          segmentDataStart + infoRel,
		tracksPos:        segmentDataStart + tracksRel,
	}
	w.durationPos = w.infoPos + int64(durOffset)
	w.write(header)
	if w.err == nil {
		w.err = w.bw.Flush() // the header must be on disk before any media
	}
	if w.err != nil {
		f.Close()
		return nil, w.err
	}
	w.writeCh = make(chan []byte, 4)
	w.spareCh = make(chan []byte, 2)
	w.writeDone = make(chan struct{})
	go w.writeLoop()
	return w, nil
}

// writeLoop writes completed clusters to the file in the order they were
// queued and flushes each to the OS, so a killed process leaves a playable
// file. It owns bw until Close has drained it.
func (w *Writer) writeLoop() {
	defer close(w.writeDone)
	for buf := range w.writeCh {
		if w.writeErr.Load() == nil {
			if _, err := w.bw.Write(buf); err != nil {
				w.setWriteErr(err)
			} else if err := w.bw.Flush(); err != nil {
				w.setWriteErr(err)
			}
		}
		select {
		case w.spareCh <- buf[:0]:
		default:
		}
	}
}

func (w *Writer) setWriteErr(err error) {
	w.writeErr.CompareAndSwap(nil, &err)
}

// asyncErr folds a write error from the writer goroutine into w.err so the
// caller's next operation reports it.
func (w *Writer) asyncErr() error {
	if w.err == nil {
		if p := w.writeErr.Load(); p != nil {
			w.err = *p
		}
	}
	return w.err
}

// AddVideo queues one length-prefixed AVC sample at tsMs. timestamps must be
// milliseconds on the recording timeline; non-increasing values are clamped.
// keyframe marks an IDR sample so players can seek to it. The sample is
// copied, so the caller may reuse it after the call.
func (w *Writer) AddVideo(tsMs int64, keyframe bool, sample []byte) error {
	return w.addVideo(tsMs, keyframe, sample, true)
}

// AddVideoOwned is AddVideo for a caller that hands the sample over: the
// writer queues the slice as is instead of copying it, so the caller must not
// modify or reuse sample after the call.
func (w *Writer) AddVideoOwned(tsMs int64, keyframe bool, sample []byte) error {
	return w.addVideo(tsMs, keyframe, sample, false)
}

func (w *Writer) addVideo(tsMs int64, keyframe bool, sample []byte, copySample bool) error {
	if w.closed {
		return errors.New("record: writer is closed")
	}
	if !w.hasVideo {
		return errors.New("record: writer has no video track")
	}
	if len(sample) == 0 {
		return nil
	}
	if w.asyncErr() != nil {
		return w.err
	}
	if tsMs < 0 {
		tsMs = 0
	}
	if w.haveVideo {
		if tsMs > w.lastVideoTS {
			if d := tsMs - w.lastVideoTS; d > 0 {
				w.lastVideoDur = d
			}
			w.lastVideoTS = tsMs
		}
		tsMs = w.lastVideoTS
	} else {
		w.haveVideo = true
		w.lastVideoTS = tsMs
		w.lastVideoDur = 33
	}
	data := sample
	if copySample {
		data = append([]byte(nil), sample...)
	}
	w.pending = append(w.pending, block{ts: tsMs, track: 1, key: keyframe, data: data})
	if tsMs > w.maxSeen {
		w.maxSeen = tsMs
	}
	w.settle()
	return w.err
}

// AddAudio queues one chunk of interleaved 16-bit little-endian 48 kHz stereo
// PCM at tsMs. A chunk is treated as continuous audio for its own duration.
// It requires the PCM audio track of NewWriter.
func (w *Writer) AddAudio(tsMs int64, pcm []byte) error {
	if w.closed {
		return errors.New("record: writer is closed")
	}
	if !w.hasAudio {
		return errors.New("record: writer has no audio track")
	}
	if w.audio.Codec != AudioPCM {
		return errors.New("record: writer's audio track is not PCM")
	}
	if len(pcm) == 0 {
		return nil
	}
	if w.asyncErr() != nil {
		return w.err
	}
	if tsMs < 0 {
		tsMs = 0
	}
	data := append([]byte(nil), pcm...)
	w.pending = append(w.pending, block{ts: tsMs, track: 2, data: data})
	if tsMs > w.maxSeen {
		w.maxSeen = tsMs
	}
	// 48000 frames/s * 2 channels * 2 bytes = 192000 bytes/s = 192 bytes/ms.
	if end := tsMs + int64(len(pcm))/192; end > w.audioEnd {
		w.audioEnd = end
	}
	w.settle()
	return w.err
}

// AddAACFrame queues one AAC frame that covers [ptsSamples, ptsSamples+durationSamples)
// on the audio media timeline, in decoded samples at the track's sample rate.
// Sample 0 is the first frame the encoder emits (the priming frame that the
// track's CodecDelay announces); frames are contiguous. A duration shorter
// than a full frame (AudioSpec.FrameSamples) is stored as the block's
// DiscardPadding, so the trailing encoder padding is trimmed and the exact
// decoded length survives the round trip. The frame is copied.
func (w *Writer) AddAACFrame(ptsSamples int64, durationSamples int, frame []byte) error {
	if w.closed {
		return errors.New("record: writer is closed")
	}
	if !w.hasAudio {
		return errors.New("record: writer has no audio track")
	}
	if w.audio.Codec != AudioAAC {
		return errors.New("record: writer's audio track is not AAC")
	}
	if len(frame) == 0 {
		return nil
	}
	if w.asyncErr() != nil {
		return w.err
	}
	if ptsSamples < 0 {
		return errors.New("record: negative audio timestamp")
	}
	frameSamples := w.audio.FrameSamples
	if durationSamples <= 0 {
		durationSamples = frameSamples
	}
	if durationSamples > frameSamples {
		return fmt.Errorf("record: AAC frame duration %d exceeds the frame size %d", durationSamples, frameSamples)
	}
	rate := int64(w.audio.SampleRate)
	tsMs := ptsSamples * 1000 / rate
	b := block{ts: tsMs, track: 2, data: append([]byte(nil), frame...)}
	if durationSamples < frameSamples {
		// Padding at the end of the block, in nanoseconds (DiscardPadding).
		b.discardNs = int64(math.Round(float64(frameSamples-durationSamples) * 1e9 / float64(rate)))
	}
	w.pending = append(w.pending, b)
	if tsMs > w.maxSeen {
		w.maxSeen = tsMs
	}
	// The track's presented end is the media end minus the priming delay.
	presented := ptsSamples + int64(durationSamples) - int64(w.audio.EncoderDelay)
	if presented < 0 {
		presented = 0
	}
	if end := (presented*1000 + rate/2) / rate; end > w.audioEnd {
		w.audioEnd = end
	}
	w.settle()
	return w.err
}

// MarkEnd records the wall-clock end of the capture (same timeline as the
// block timestamps) so a video-only recording reports its true duration even
// when the last picture arrived long before the user stopped.
func (w *Writer) MarkEnd(tsMs int64) {
	if tsMs > w.endHint {
		w.endHint = tsMs
	}
}

// Tick advances the wall clock without a new block. The interleave window and
// the cluster span are otherwise measured only when a block arrives, so a
// quiet source (a resting phone screen, a video-only capture) would leave its
// last blocks and cluster buffered in memory indefinitely and lose them to a
// hard kill. Tick writes queued blocks older than the interleave window and
// flushes a cluster that has spanned maxClusterMs.
func (w *Writer) Tick(nowMs int64) error {
	if w.closed {
		return w.err
	}
	if w.asyncErr() != nil {
		return w.err
	}
	w.flushPending(nowMs - interleaveWindowMs)
	if w.clusterActive && nowMs-w.clusterTS >= maxClusterMs {
		w.flushCluster()
	}
	return w.err
}

// Bytes reports how many bytes have been handed to the file so far.
func (w *Writer) Bytes() uint64 {
	if w == nil {
		return 0
	}
	return uint64(w.pos)
}

// Err reports a failed write. Once it is non-nil, further adds are ignored.
func (w *Writer) Err() error {
	if w == nil {
		return nil
	}
	return w.err
}

func (w *Writer) write(p []byte) {
	if w.err != nil || len(p) == 0 {
		return
	}
	n, err := w.bw.Write(p)
	w.pos += int64(n)
	if err != nil {
		w.err = err
	}
}

func (w *Writer) settle() {
	w.flushPending(w.maxSeen - interleaveWindowMs)
}

// flushPending writes every queued block at or before limit, oldest first.
func (w *Writer) flushPending(limit int64) {
	if len(w.pending) == 0 || w.err != nil {
		return
	}
	sort.SliceStable(w.pending, func(i, j int) bool {
		return w.pending[i].ts < w.pending[j].ts
	})
	n := 0
	for n < len(w.pending) && w.pending[n].ts <= limit {
		w.writeBlock(w.pending[n])
		n++
	}
	if n == 0 {
		return
	}
	copy(w.pending, w.pending[n:])
	for i := len(w.pending) - n; i < len(w.pending); i++ {
		w.pending[i] = block{}
	}
	w.pending = w.pending[:len(w.pending)-n]
}

func (w *Writer) startCluster(ts int64) {
	w.clusterActive = true
	w.clusterTS = ts
	// The cluster element is built in place: ID, eight-byte size placeholder
	// (patched when the cluster is flushed) and its Timestamp element.
	w.clusterBuf = append(w.clusterBuf[:0], idCluster...)
	w.clusterBuf = appendSize8(w.clusterBuf, 0)
	w.clusterBuf = appendUint(w.clusterBuf, idTimestamp, uint64(ts))
	w.clusterRelPos = w.pos - w.segmentDataStart
	w.clusterHasKey = false
	w.clusterKeyTS = 0
}

func (w *Writer) writeBlock(b block) {
	if w.err != nil {
		return
	}
	needNew := !w.clusterActive ||
		(b.track == 1 && b.key) ||
		b.ts-w.clusterTS > maxClusterMs ||
		len(w.clusterBuf) >= maxClusterBytes
	if needNew {
		w.flushCluster()
		w.startCluster(b.ts)
	}
	rel := b.ts - w.clusterTS
	if rel < -32768 || rel > 32767 {
		// A timestamp jump larger than a SimpleBlock can express starts a new
		// cluster with this block as its base.
		w.flushCluster()
		w.startCluster(b.ts)
		rel = 0
	}
	var header [4]byte
	header[0] = 0x80 | b.track
	binary.BigEndian.PutUint16(header[1:3], uint16(int16(rel)))
	if b.discardNs > 0 {
		// A BlockGroup carries the DiscardPadding of a short final AAC frame,
		// which a SimpleBlock cannot express. The Block inside the group has
		// no keyframe flag: its flags byte is zero.
		var elem []byte
		elem = append(elem, header[:]...)
		elem = append(elem, b.data...)
		var group []byte
		group = appendElem(group, idBlock, elem)
		group = appendElem(group, idDiscardPadding, sintBytes(b.discardNs))
		w.clusterBuf = appendElem(w.clusterBuf, idBlockGroup, group)
	} else {
		if b.track == 1 && b.key {
			header[3] = 0x80
		}
		w.clusterBuf = append(w.clusterBuf, idSimpleBlock...)
		w.clusterBuf = appendSize8(w.clusterBuf, uint64(4+len(b.data)))
		w.clusterBuf = append(w.clusterBuf, header[:]...)
		w.clusterBuf = append(w.clusterBuf, b.data...)
	}
	w.blocks++
	if b.track == 1 && b.key && !w.clusterHasKey {
		w.clusterHasKey = true
		w.clusterKeyTS = b.ts
	}
}

func (w *Writer) flushCluster() {
	if !w.clusterActive {
		return
	}
	// Patch the Cluster element size into the eight-byte VINT placeholder:
	// marker 0x01 in the top byte, then the payload size in the low 56 bits.
	size := uint64(len(w.clusterBuf) - len(idCluster) - 8)
	binary.BigEndian.PutUint64(w.clusterBuf[len(idCluster):len(idCluster)+8], uint64(1)<<56|size)
	buf := w.clusterBuf
	// Take back a buffer the writer goroutine finished with, or start a
	// fresh one, so the cluster just completed can be handed over as is.
	select {
	case w.clusterBuf = <-w.spareCh:
	default:
		w.clusterBuf = nil
	}
	if w.clusterHasKey {
		w.cues = append(w.cues, cue{time: w.clusterKeyTS, pos: w.clusterRelPos})
	}
	w.clusterActive = false
	if w.err == nil && w.writeErr.Load() == nil {
		// Hand the completed cluster to the writer goroutine, which writes it
		// to the OS at once so a killed process leaves a playable file.
		w.pos += int64(len(buf))
		w.writeCh <- buf
	}
}

// Close flushes queued blocks, writes the Cues and patches Duration, the
// SeekHead and the Segment size. It is idempotent.
func (w *Writer) Close() (Stats, error) {
	if w.closed {
		return Stats{}, w.err
	}
	w.closed = true
	w.asyncErr()
	w.flushPending(math.MaxInt64)
	w.flushCluster()
	// Drain the writer goroutine: every queued cluster must reach the file
	// before the Cues are appended and the header fields patched in place.
	close(w.writeCh)
	<-w.writeDone
	w.asyncErr()

	duration := int64(0)
	if w.audioEnd > duration {
		duration = w.audioEnd
	}
	if w.haveVideo {
		// A final picture is on screen until the next one; without an end hint
		// assume a typical frame, never a long pause between the last two.
		frame := w.lastVideoDur
		if frame < 1 {
			frame = 1
		} else if frame > 100 {
			frame = 100
		}
		if d := w.lastVideoTS + frame; d > duration {
			duration = d
		}
		if duration <= w.lastVideoTS {
			duration = w.lastVideoTS + 1
		}
	}
	if w.endHint > duration {
		duration = w.endHint
	}

	var cuesBody []byte
	for _, c := range w.cues {
		var point []byte
		point = appendUint(point, idCueTime, uint64(c.time))
		var track []byte
		track = appendUint(track, idCueTrack, 1)
		track = appendUint(track, idCueClusterPos, uint64(c.pos))
		point = appendElem(point, idCueTrackPos, track)
		cuesBody = appendElem(cuesBody, idCuePoint, point)
	}
	cuesRel := w.pos - w.segmentDataStart
	w.write(appendElem(nil, idCues, cuesBody))
	endPos := w.pos

	if err := w.bw.Flush(); err != nil && w.err == nil {
		w.err = err
	}
	if w.err == nil {
		var dur [8]byte
		binary.BigEndian.PutUint64(dur[:], math.Float64bits(float64(duration)))
		if _, err := w.f.WriteAt(dur[:], w.durationPos); err != nil {
			w.err = err
		}
	}
	if w.err == nil {
		seek := buildSeekHead(
			w.infoPos-w.segmentDataStart,
			w.tracksPos-w.segmentDataStart,
			cuesRel,
		)
		if len(seek) != w.seekHeadLen {
			w.err = errors.New("record: seek head size changed")
		} else if _, err := w.f.WriteAt(seek, w.seekHeadPos); err != nil {
			w.err = err
		}
	}
	if w.err == nil {
		var size [8]byte
		var v uint64
		if endPos > w.segmentDataStart {
			v = uint64(endPos - w.segmentDataStart)
		}
		size[0] = 0x01
		size[1] = byte(v >> 48)
		size[2] = byte(v >> 40)
		size[3] = byte(v >> 32)
		size[4] = byte(v >> 24)
		size[5] = byte(v >> 16)
		size[6] = byte(v >> 8)
		size[7] = byte(v)
		if _, err := w.f.WriteAt(size[:], w.segmentSizePos); err != nil {
			w.err = err
		}
	}
	if err := w.f.Close(); err != nil && w.err == nil {
		w.err = err
	}
	return Stats{DurationMs: duration, Bytes: uint64(endPos), Blocks: w.blocks}, w.err
}

// ---------- element builders ----------

func buildEBMLHeader() []byte {
	var body []byte
	body = appendUint(body, idEBMLVersion, 1)
	body = appendUint(body, idEBMLReadVersion, 1)
	body = appendUint(body, idEBMLMaxIDLength, 4)
	body = appendUint(body, idEBMLMaxSizeLength, 8)
	body = appendString(body, idDocType, "matroska")
	body = appendUint(body, idDocTypeVersion, 4)
	body = appendUint(body, idDocTypeReadVersion, 2)
	return appendElem(nil, idEBML, body)
}

// buildInfo returns the Info element and the offset of its Duration payload
// inside that element, so Close can patch it in place.
func buildInfo() (elem []byte, durationOffset int) {
	var body []byte
	body = appendUint(body, idTimeScale, timestampScale)
	body = appendString(body, idMuxingApp, "MirrPane")
	body = appendString(body, idWritingApp, "MirrPane")
	var placeholder [8]byte
	body = append(body, idDuration...)
	body = appendSize8(body, 8)
	at := len(body)
	body = append(body, placeholder[:]...)
	elem = appendElem(nil, idInfo, body)
	return elem, len(idInfo) + 8 + at
}

func buildTracks(video *VideoSpec, audio *AudioSpec) []byte {
	var body []byte
	if video != nil {
		var t []byte
		t = appendUint(t, idTrackNumber, 1)
		t = appendUint(t, idTrackUID, 1)
		t = appendUint(t, idTrackType, 1)
		t = appendUint(t, idFlagLacing, 0)
		t = appendString(t, idCodecID, "V_MPEG4/ISO/AVC")
		t = appendElem(t, idCodecPriv, video.AvcC)
		var v []byte
		v = appendUint(v, idPixelWidth, uint64(video.Width))
		v = appendUint(v, idPixelHeight, uint64(video.Height))
		t = appendElem(t, idVideo, v)
		body = appendElem(body, idTrackEntry, t)
	}
	if audio != nil {
		var t []byte
		t = appendUint(t, idTrackNumber, 2)
		t = appendUint(t, idTrackUID, 2)
		t = appendUint(t, idTrackType, 2)
		t = appendUint(t, idFlagLacing, 0)
		if audio.Codec == AudioAAC {
			t = appendString(t, idCodecID, "A_AAC")
			t = appendElem(t, idCodecPriv, audio.AudioSpecificConfig)
			if audio.EncoderDelay > 0 {
				t = appendUint(t, idCodecDelay, nsFromSamples(audio.EncoderDelay, audio.SampleRate))
			}
			t = appendUint(t, idDefaultDuration, nsFromSamples(audio.FrameSamples, audio.SampleRate))
		} else {
			t = appendString(t, idCodecID, "A_PCM/INT/LIT")
		}
		var a []byte
		a = appendFloat(a, idSampleRate, float64(audio.SampleRate))
		a = appendUint(a, idChannels, uint64(audio.Channels))
		if audio.Codec == AudioPCM {
			a = appendUint(a, idBitDepth, uint64(audio.BitDepth))
		}
		t = appendElem(t, idAudio, a)
		body = appendElem(body, idTrackEntry, t)
	}
	return appendElem(nil, idTracks, body)
}

// nsFromSamples converts a sample count at rate into nanoseconds, rounded to
// the nearest nanosecond, for Matroska's nanosecond fields (CodecDelay,
// DefaultDuration, DiscardPadding).
func nsFromSamples(samples, rate int) uint64 {
	return uint64(math.Round(float64(samples) * 1e9 / float64(rate)))
}

// buildSeekHead is the finished SeekHead: Info, Tracks and the Cues written at
// the end of the file. Its length is the fixed slot size Close rewrites.
func buildSeekHead(infoPos, tracksPos, cuesPos int64) []byte {
	var body []byte
	body = append(body, seekEntry(idInfo, infoPos)...)
	body = append(body, seekEntry(idTracks, tracksPos)...)
	body = append(body, seekEntry(idCues, cuesPos)...)
	return appendElem(nil, idSeekHead, body)
}

// buildOpenSeekHead is the SeekHead of a file that is still being written: it
// names Info and Tracks and fills the reserved Cues slot with a Void element
// so the finished SeekHead can replace it byte for byte. Until Close the file
// therefore has no Cues element at all.
func buildOpenSeekHead(infoPos, tracksPos int64) []byte {
	var body []byte
	body = append(body, seekEntry(idInfo, infoPos)...)
	body = append(body, seekEntry(idTracks, tracksPos)...)
	slot := len(seekEntry(idCues, 0))
	if payload := slot - len(idVoid) - 8; payload >= 0 {
		body = append(body, idVoid...)
		body = appendSize8(body, uint64(payload))
		body = append(body, make([]byte, payload)...)
	}
	return appendElem(nil, idSeekHead, body)
}

func seekEntry(id []byte, pos int64) []byte {
	var seek []byte
	seek = appendElem(seek, idSeekID, id)
	seek = appendFixedUint(seek, idSeekPos, uint64(pos))
	return appendElem(nil, idSeek, seek)
}

func appendElem(dst, id, payload []byte) []byte {
	dst = append(dst, id...)
	dst = appendSize8(dst, uint64(len(payload)))
	return append(dst, payload...)
}

// appendSize8 encodes an EBML size in the eight-byte width (marker 0x01 plus
// seven value bytes). Sizes are always eight bytes so element offsets never
// depend on their values and headers can be rewritten in place.
func appendSize8(dst []byte, size uint64) []byte {
	return append(dst, 0x01,
		byte(size>>48), byte(size>>40), byte(size>>32),
		byte(size>>24), byte(size>>16), byte(size>>8), byte(size))
}

func appendUint(dst, id []byte, v uint64) []byte {
	return appendElem(dst, id, uintBytes(v))
}

func appendFixedUint(dst, id []byte, v uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	return appendElem(dst, id, b[:])
}

// sintBytes encodes v as a signed integer in the minimal two's-complement
// width EBML allows for signed elements (DiscardPadding).
func sintBytes(v int64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(v))
	i := 0
	for i < 7 && ((b[i] == 0x00 && b[i+1]&0x80 == 0) || (b[i] == 0xff && b[i+1]&0x80 != 0)) {
		i++
	}
	return b[i:]
}

func appendString(dst, id []byte, s string) []byte {
	return appendElem(dst, id, []byte(s))
}

func appendFloat(dst, id []byte, v float64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], math.Float64bits(v))
	return appendElem(dst, id, b[:])
}

func uintBytes(v uint64) []byte {
	var b [8]byte
	i := 7
	b[i] = byte(v)
	for v >>= 8; v != 0; v >>= 8 {
		i--
		b[i] = byte(v)
	}
	return b[i:]
}
