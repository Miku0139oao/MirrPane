package decode

import (
	"errors"
	"fmt"
	"runtime"
	"unsafe"
)

// The Media Foundation H.264 encoder (FFmpeg's h264_mf) is the one encoder the
// Windows runtime carries. It exists for recording: AirPlay sends a keyframe
// only when mirroring starts or the picture format changes, so a recording
// armed mid-stream cannot start from the passthrough H.264 stream and is
// re-encoded from the decoded pictures instead.

// H264EncoderOptions configures a Media Foundation H.264 encoder.
type H264EncoderOptions struct {
	// Width and Height are the source picture size. An odd dimension is
	// rounded down to even, as 4:2:0 needs even sizes.
	Width, Height int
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
	scaler  uintptr
	width   int
	height  int
	fps     int
	extra   []byte
	closed  bool
	flushed bool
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

// NewH264Encoder opens a Media Foundation H.264 encoder for width×height RGBA
// pictures. ExtraData returns the SPS/PPS it announces, which the recorder
// needs for the Matroska track before the first frame arrives.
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
	width, height := opts.Width&^1, opts.Height&^1
	if width < 16 || height < 16 || width > 8192 || height > 8192 {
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

	e := &H264Encoder{ff: f, width: width, height: height, fps: fps}
	// Prefer High profile (CABAC, 8x8 transform) for sharper screen text; fall
	// back to Main then Baseline for encoders that refuse it.
	var lastErr error
	for _, profile := range []int32{profileHigh, profileMain, profileBaseline} {
		ctx, err := e.open(codec, profile, int32(gop), opts.Quality)
		if err == nil {
			e.ctx = ctx
			break
		}
		lastErr = err
	}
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
	e.frame.Format = pixelNV12
	if ret := f.frameGetBuffer(e.frame, 32); ret < 0 {
		e.Close()
		return nil, f.error("allocate picture buffer", ret)
	}
	e.scaler = f.scaleContext(0, int32(width), int32(height), pixelRGBA, int32(width), int32(height), pixelNV12, scaleBilinear, 0, 0, 0)
	if e.scaler == 0 {
		e.Close()
		return nil, errors.New("encode: allocate color converter")
	}
	coeff := f.scaleCoefficients(matrixBT709)
	if ret := f.scaleColorspace(e.scaler, coeff, 1, coeff, 0, 0, 1<<16, 1<<16); ret < 0 {
		e.Close()
		return nil, f.error("set color range", ret)
	}
	return e, nil
}

// open allocates and opens one encoder context with the given H.264 profile.
func (e *H264Encoder) open(codec uintptr, profile, gop int32, quality int) (*codecContext, error) {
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
	ctx.PixFmt = pixelNV12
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

// Encode converts one RGBA picture (stride bytes per row) to NV12 and feeds it
// to the encoder, returning whatever access units the encoder produced.
// ptsMs is the picture's timestamp in milliseconds.
func (e *H264Encoder) Encode(pixels []byte, stride, width, height int, ptsMs int64) ([]EncodedPacket, error) {
	if e.closed || e.ctx == nil {
		return nil, errors.New("encode: encoder is closed")
	}
	if e.flushed {
		return nil, errors.New("encode: encoder is already flushed")
	}
	if width != e.width || height != e.height {
		return nil, fmt.Errorf("encode: picture is %dx%d, encoder is %dx%d", width, height, e.width, e.height)
	}
	if stride < width*4 || len(pixels) < (height-1)*stride+width*4 {
		return nil, errors.New("encode: picture buffer is too small")
	}
	src := [4]*byte{&pixels[0]}
	srcLines := [4]int32{int32(stride)}
	rows := e.ff.scale(e.scaler, &src[0], &srcLines[0], 0, int32(height), &e.frame.Data[0], &e.frame.LineSize[0])
	runtime.KeepAlive(pixels)
	if rows != int32(height) {
		return nil, fmt.Errorf("encode: converted %d rows, want %d", rows, height)
	}
	e.frame.PTS = ptsMs
	e.frame.Duration = int64(max(1, 1000/e.fps))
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
			packets, err := e.drain(false)
			out = append(out, packets...)
			if err != nil {
				return out, err
			}
			continue
		}
		if ret < 0 && ret != errorEOF {
			return out, f.error("send picture to H.264 encoder", ret)
		}
		packets, err := e.drain(e.flushed)
		out = append(out, packets...)
		return out, err
	}
}

// drain receives every ready packet. In final mode it reads until the encoder
// reports EOF, which happens after a flush; otherwise it stops at EAGAIN.
func (e *H264Encoder) drain(final bool) ([]EncodedPacket, error) {
	f := e.ff
	var out []EncodedPacket
	for {
		ret := f.receivePacket(e.ctx, e.packet)
		if ret == errorAgain {
			return out, nil
		}
		if ret == errorEOF {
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
	f := e.ff
	if f == nil {
		return
	}
	if e.scaler != 0 {
		f.scaleFree(e.scaler)
		e.scaler = 0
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
