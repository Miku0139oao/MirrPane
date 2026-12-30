package decode

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"unsafe"
)

// The Media Foundation H.264 encoder (FFmpeg's h264_mf) is the one encoder the
// Windows runtime carries. It exists for recording: AirPlay sends a keyframe
// only when mirroring starts or the picture format changes, so a recording
// armed mid-stream cannot start from the passthrough H.264 stream and is
// re-encoded from the decoded pictures instead.

// Picture layouts SystemFrame and H264Encoder work with.
const (
	PixelYUV420P = pixelYUV420P
	PixelNV12    = pixelNV12
)

// H264EncoderOptions configures a Media Foundation H.264 encoder.
type H264EncoderOptions struct {
	// Width and Height are the source picture size. An odd dimension is
	// rounded down to even, as 4:2:0 needs even sizes.
	Width, Height int
	// Format is the input picture layout: pixelNV12 or pixelYUV420P, the two
	// layouts the decoder's SystemFrame produces and h264_mf accepts.
	Format int32
	// FrameRate is the nominal rate written into the stream headers and used
	// to size the GOP. Frame timestamps come from each call to Encode, so a
	// variable-rate source is not forced to this rate.
	FrameRate int
	// Quality is the Media Foundation quality target (0-100); 0 leaves the
	// encoder default.
	Quality int
	// GOP is the longest distance between keyframes in frames; 0 picks two
	// seconds.
	GOP int
	// Hardware asks for the Media Foundation hardware encoder (the GPU's
	// H.264 encoder). It is far lighter than the software encoder — about
	// 20 MB instead of several hundred megabytes at portrait phone sizes —
	// and has no lookahead delay. When no hardware encoder is available or
	// it refuses the stream, the software encoder is used instead.
	Hardware bool
}

// EncodedPacket is one H.264 access unit produced by H264Encoder, in Annex-B
// form.
type EncodedPacket struct {
	Data     []byte
	PTS      int64 // in the encoder's time base (milliseconds)
	Keyframe bool
}

// H264Encoder encodes decoded pictures with the Windows Media Foundation
// H.264 encoder. It is not safe for concurrent use; the screen recorder calls
// it under its own lock.
type H264Encoder struct {
	ff      *ffmpegAPI
	ctx     *codecContext
	frame   *avFrame
	packet  *avPacket
	srcW    int
	srcH    int
	width   int
	height  int
	format  int32
	fps     int
	extra   []byte
	closed  bool
	flushed bool
	// forceKey makes the next Encode call emit an IDR picture (see
	// RequestKeyframe).
	forceKey bool
	// hardware reports that the open encoder is the Media Foundation hardware
	// encoder rather than the software fallback (see Hardware).
	hardware bool
	// counted reports that this encoder is included in encoderOpen.live.
	counted bool
}

// encoderAttempt is one way of opening the Media Foundation H.264 encoder:
// hardware or software at a profile.
type encoderAttempt struct {
	hardware bool
	profile  int32
}

type encoderOpenKey struct {
	hardware bool
	format   int32
}

// encoderOpen remembers which attempt last opened the encoder, per requested
// hardware preference and picture format, and counts the encoders currently
// open.
//
// FFmpeg's h264_mf tears Media Foundation down twice when an open attempt
// finds no MFT for the media type: ff_instantiate_mf uninitializes COM and
// Media Foundation on its error path, and the codec close that follows the
// failed avcodec_open2 does so again. MFStartup/MFShutdown are process-wide,
// so on a machine without a hardware H.264 encoder every hardware attempt
// drops the reference count one too many; once it reaches zero while another
// encoder is open (a warm live encoder, a recording, or an old encoder
// closing while a new one opens) that encoder crashes inside the torn-down
// Media Foundation. Trying the remembered attempt first keeps every open
// after the first to a single, balanced attempt, and a combination not yet
// seen is tried software-first while another encoder is open so the failing
// hardware cascade only runs when nothing else is alive.
var encoderOpen struct {
	mu    sync.Mutex
	known map[encoderOpenKey]encoderAttempt
	// hwFailed records, per picture format, that a hardware attempt failed
	// and the open fell back to the software encoder.
	hwFailed map[int32]bool
	live     int
}

// encoderAttempts lists the ways to open the encoder for key in the order to
// try them. The caller holds encoderOpen.mu.
func encoderAttempts(key encoderOpenKey) (attempts []encoderAttempt, cached bool) {
	hw := []encoderAttempt{{true, profileHigh}, {true, profileMain}, {true, profileBaseline}}
	sw := []encoderAttempt{{false, profileHigh}, {false, profileMain}, {false, profileBaseline}}
	var all []encoderAttempt
	if key.hardware {
		all = append(all, hw...)
	}
	all = append(all, sw...)
	if c, ok := encoderOpen.known[key]; ok {
		out := []encoderAttempt{c}
		for _, a := range all {
			if a != c {
				out = append(out, a)
			}
		}
		return out, true
	}
	if key.hardware && encoderOpen.live > 0 {
		out := append([]encoderAttempt{}, sw...)
		return append(out, hw...), false
	}
	return all, false
}

// H264HardwareEncoderUnavailable reports whether a hardware encoder open for
// format already failed in this process and fell back to the software one. It
// is a hint for callers that only want to keep a hardware encoder warm (see
// Hardware): they can skip an open that would only produce a software encoder.
func H264HardwareEncoderUnavailable(format int32) bool {
	encoderOpen.mu.Lock()
	defer encoderOpen.mu.Unlock()
	return encoderOpen.hwFailed[format]
}

// H264EncoderAvailable reports whether the loaded FFmpeg runtime carries the
// Media Foundation H.264 encoder. A runtime built without it can still decode
// and record Android streams through the passthrough path.
func H264EncoderAvailable() bool {
	f, err := loadFFmpeg()
	if err != nil || f.findEncoder == nil {
		return false
	}
	return f.findEncoder("h264_mf") != 0
}

// NewH264Encoder opens a Media Foundation H.264 encoder for the given source
// picture format. ExtraData returns the SPS/PPS it announces, which the
// recorder needs for the Matroska track before the first frame arrives.
func NewH264Encoder(opts H264EncoderOptions) (*H264Encoder, error) {
	f, err := loadFFmpeg()
	if err != nil {
		return nil, err
	}
	if f.findEncoder == nil || f.sendFrame == nil || f.receivePacket == nil || f.optSet == nil || f.optSetInt == nil || f.frameGetBuffer == nil {
		return nil, errors.New("encode: this FFmpeg runtime has no H.264 encoder")
	}
	codec := f.findEncoder("h264_mf")
	if codec == 0 {
		return nil, errors.New("encode: the Media Foundation H.264 encoder is not available")
	}
	if opts.Format != pixelNV12 && opts.Format != pixelYUV420P {
		return nil, fmt.Errorf("encode: unsupported picture format %d", opts.Format)
	}
	width, height := opts.Width&^1, opts.Height&^1
	if opts.Width < 16 || opts.Height < 16 || width > 8192 || height > 8192 {
		return nil, fmt.Errorf("encode: unsupported picture size %dx%d", opts.Width, opts.Height)
	}
	fps := opts.FrameRate
	if fps <= 0 {
		fps = 60
	}
	fps = min(max(fps, 1), 240)
	gop := opts.GOP
	if gop <= 0 {
		gop = 2 * fps
	}

	e := &H264Encoder{ff: f, srcW: opts.Width, srcH: opts.Height, width: width, height: height, format: opts.Format, fps: fps}
	// Prefer the hardware encoder when asked; fall back to the software one
	// on any open failure. Within each, prefer High profile (CABAC, 8x8
	// transform) for sharper screen text, then Main, then Baseline for
	// encoders that refuse it. The attempt that worked last time goes first
	// (see encoderOpen).
	key := encoderOpenKey{hardware: opts.Hardware, format: opts.Format}
	encoderOpen.mu.Lock()
	if encoderOpen.known == nil {
		encoderOpen.known = make(map[encoderOpenKey]encoderAttempt)
	}
	attempts, cached := encoderAttempts(key)
	var lastErr error
	for i, a := range attempts {
		ctx, err := e.open(codec, a.profile, int32(gop), opts.Quality, a.hardware)
		if err == nil {
			e.ctx = ctx
			e.hardware = a.hardware
			e.counted = true
			encoderOpen.known[key] = a
			if a.hardware {
				delete(encoderOpen.hwFailed, opts.Format)
			}
			encoderOpen.live++
			break
		}
		if a.hardware {
			if encoderOpen.hwFailed == nil {
				encoderOpen.hwFailed = make(map[int32]bool)
			}
			encoderOpen.hwFailed[opts.Format] = true
		}
		lastErr = err
		if i == 0 && cached && encoderOpen.live > 0 {
			// The remembered attempt failed; trying the rest could tear Media
			// Foundation down under an encoder that is already open.
			break
		}
	}
	encoderOpen.mu.Unlock()
	if e.ctx == nil {
		return nil, lastErr
	}
	if e.ctx.ExtraData != nil && e.ctx.ExtraDataSize > 0 {
		e.extra = append([]byte(nil), unsafe.Slice(e.ctx.ExtraData, int(e.ctx.ExtraDataSize))...)
	}

	e.frame = f.frameAlloc()
	e.packet = f.packetAlloc()
	if e.frame == nil || e.packet == nil {
		e.Close()
		return nil, errors.New("encode: allocate frame")
	}
	e.frame.Width = int32(width)
	e.frame.Height = int32(height)
	e.frame.Format = opts.Format
	if ret := f.frameGetBuffer(e.frame, 32); ret < 0 {
		e.Close()
		return nil, f.error("allocate picture buffer", ret)
	}
	return e, nil
}

// open allocates and opens one encoder context with the given H.264 profile.
// hardware selects the Media Foundation hardware encoder (h264_mf's
// hw_encoding option) instead of the software one.
func (e *H264Encoder) open(codec uintptr, profile, gop int32, quality int, hardware bool) (*codecContext, error) {
	f := e.ff
	ctx := f.allocContext(codec)
	if ctx == nil {
		return nil, errors.New("encode: allocate encoder context")
	}
	fail := func(err error) (*codecContext, error) {
		f.freeContext(&ctx)
		return nil, err
	}
	ctx.Width = int32(e.width)
	ctx.Height = int32(e.height)
	ctx.PixFmt = e.format
	ctx.TimeBase = rational{Num: 1, Den: 1000} // timestamps are milliseconds
	ctx.FrameRate = rational{Num: int32(e.fps), Den: 1}
	ctx.GopSize = gop
	ctx.MaxBFrames = 0
	ctx.Flags |= flagLowDelay
	ctx.Profile = profile
	ctx.ColorSpace = spaceBT709
	ctx.ColorRange = 1 // AVCOL_RANGE_MPEG: limited range, as H.264 players expect
	// Best effort tuning: the encoder's private options.
	if ctx.PrivData != 0 {
		if hardware {
			_ = f.optSetInt(ctx.PrivData, "hw_encoding", 1, 0)
		}
		_ = f.optSet(ctx.PrivData, "rate_control", "quality", 0)
		if quality > 0 {
			_ = f.optSetInt(ctx.PrivData, "quality", int64(quality), 0)
		}
	}
	if ret := f.openCodec(ctx, codec, 0); ret < 0 {
		return fail(f.error("open H.264 encoder", ret))
	}
	return ctx, nil
}

// ExtraData returns the Annex-B SPS/PPS the encoder announced when it opened.
func (e *H264Encoder) ExtraData() []byte {
	return append([]byte(nil), e.extra...)
}

// Dimensions reports the encoded size, which rounds odd source dimensions down
// to even.
func (e *H264Encoder) Dimensions() (width, height int) {
	return e.width, e.height
}

// Hardware reports whether the open encoder is the Media Foundation hardware
// encoder. The software fallback (used where no hardware encoder exists, or
// while another encoder is open) holds back about 16 pictures before its
// first output, so callers keep its keyframe cadence coarser.
func (e *H264Encoder) Hardware() bool {
	return e.ctx != nil && e.hardware
}

// RequestKeyframe makes the next picture encoded an IDR, so a consumer that
// joins mid-stream can start at once instead of waiting for the encoder's next
// periodic keyframe. The request applies to the next Encode call only; the
// encoder's own GOP schedule is unchanged. It is a no-op on a closed encoder.
func (e *H264Encoder) RequestKeyframe() {
	if e.closed || e.ctx == nil {
		return
	}
	e.forceKey = true
}

// Encode feeds one decoded picture to the encoder and returns whatever access
// units it produced. ptsMs is the picture's timestamp in milliseconds.
func (e *H264Encoder) Encode(frame SystemFrame, ptsMs int64) ([]EncodedPacket, error) {
	if e.closed || e.ctx == nil {
		return nil, errors.New("encode: encoder is closed")
	}
	if e.flushed {
		return nil, errors.New("encode: encoder is already flushed")
	}
	if frame.Format != e.format {
		return nil, fmt.Errorf("encode: picture format %d, encoder expects %d", frame.Format, e.format)
	}
	if frame.Width != e.srcW || frame.Height != e.srcH {
		return nil, fmt.Errorf("encode: picture is %dx%d, encoder is %dx%d", frame.Width, frame.Height, e.srcW, e.srcH)
	}
	planes := 2
	if e.format == pixelYUV420P {
		planes = 3
	}
	chromaRows := (e.srcH + 1) / 2
	for i := 0; i < planes; i++ {
		rows := e.srcH
		srcRowBytes := e.srcW
		if i > 0 {
			rows = chromaRows
			if e.format == pixelNV12 {
				srcRowBytes = e.srcW // interleaved U/V: two bytes per chroma sample pair
			} else {
				srcRowBytes = (e.srcW + 1) / 2
			}
		}
		dstRowBytes := int(e.frame.LineSize[i])
		if i == 0 {
			dstRowBytes = e.width
		} else if e.format == pixelNV12 {
			dstRowBytes = e.width
		} else {
			dstRowBytes = e.width / 2
		}
		if frame.LineSize[i] < srcRowBytes {
			return nil, errors.New("encode: picture plane stride is too small")
		}
		if len(frame.Data[i]) < frame.LineSize[i]*(rows-1)+srcRowBytes {
			return nil, errors.New("encode: picture plane is too small")
		}
		// Only the even part of the source is kept when a dimension was odd.
		copyRows := e.height
		if i > 0 {
			copyRows = e.height / 2
		}
		copyBytes := min(srcRowBytes, dstRowBytes)
		for row := 0; row < copyRows; row++ {
			src := unsafe.Slice(&frame.Data[i][row*frame.LineSize[i]], copyBytes)
			dst := unsafe.Slice((*byte)(unsafe.Add(unsafe.Pointer(e.frame.Data[i]), row*int(e.frame.LineSize[i]))), copyBytes)
			copy(dst, src)
		}
	}
	runtime.KeepAlive(frame)
	e.frame.PTS = ptsMs
	e.frame.Duration = int64(max(1, 1000/e.fps))
	// h264_mf forces a keyframe when the frame is marked as an I picture;
	// every other frame carries no picture type.
	e.frame.PictType = 0
	if e.forceKey {
		e.frame.PictType = pictureTypeI
		e.forceKey = false
	}
	return e.send()
}

// Flush drains the frames the encoder still holds. Call it once when the
// recording ends; the encoder cannot be used after.
func (e *H264Encoder) Flush() ([]EncodedPacket, error) {
	if e.closed || e.ctx == nil {
		return nil, errors.New("encode: encoder is closed")
	}
	if e.flushed {
		return nil, nil
	}
	e.flushed = true
	return e.send()
}

// send hands the current frame (or nil to flush) to the encoder and collects
// the packets it returns. When the encoder's input queue is full the queued
// packets are drained first and the frame is retried.
func (e *H264Encoder) send() ([]EncodedPacket, error) {
	f := e.ff
	var frame *avFrame
	if !e.flushed {
		frame = e.frame
	}
	var out []EncodedPacket
	for {
		ret := f.sendFrame(e.ctx, frame)
		if ret == errorAgain {
			packets, err := e.drain()
			out = append(out, packets...)
			if err != nil {
				return out, err
			}
			continue
		}
		if ret < 0 && ret != errorEOF {
			return out, f.error("send picture to H.264 encoder", ret)
		}
		packets, err := e.drain()
		out = append(out, packets...)
		return out, err
	}
}

// drain receives every ready packet, stopping at EAGAIN or at EOF after a
// flush.
func (e *H264Encoder) drain() ([]EncodedPacket, error) {
	f := e.ff
	var out []EncodedPacket
	for {
		ret := f.receivePacket(e.ctx, e.packet)
		if ret == errorAgain || ret == errorEOF {
			return out, nil
		}
		if ret < 0 {
			return out, f.error("read H.264 packet from encoder", ret)
		}
		var data []byte
		if e.packet.Data != nil && e.packet.Size > 0 {
			data = append([]byte(nil), unsafe.Slice(e.packet.Data, int(e.packet.Size))...)
		}
		pts := e.packet.PTS
		key := e.packet.Flags&packetFlagKey != 0
		f.packetUnref(e.packet)
		if len(data) > 0 {
			out = append(out, EncodedPacket{Data: data, PTS: pts, Keyframe: key})
		}
	}
}

// Close releases the native encoder. It is safe to call more than once.
func (e *H264Encoder) Close() {
	if e == nil || e.closed {
		return
	}
	e.closed = true
	if e.counted {
		e.counted = false
		encoderOpen.mu.Lock()
		encoderOpen.live--
		encoderOpen.mu.Unlock()
	}
	f := e.ff
	if f == nil {
		return
	}
	if e.frame != nil {
		f.frameFree(&e.frame)
	}
	if e.packet != nil {
		f.packetFree(&e.packet)
	}
	if e.ctx != nil {
		f.freeContext(&e.ctx)
	}
}
