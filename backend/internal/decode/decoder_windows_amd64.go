// Package decode turns AirPlay H.264 and AAC access units into pictures and PCM.
// FFmpeg's shared libraries are called through the Windows ABI without cgo.
package decode

import (
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"log"
	"runtime"
	"time"
	"unsafe"

	"github.com/Miku0139oao/MirrPane/backend/internal/yuv"
)

var ErrNoFrame = errors.New("decode: no frame ready")

// errShortDestination means the caller's buffer cannot hold the picture. It is
// a contract error, not a decode failure, so it must not trip hardware recovery.
var errShortDestination = errors.New("decode: destination too small")

// DecodeTimings is where one picture's time went, in nanoseconds. Both fields
// are measured with QueryPerformanceCounter.
type DecodeTimings struct {
	// TransferNanos is av_hwframe_transfer_data, the GPU→system-memory
	// download. It is zero in software mode.
	TransferNanos int64
	// ConvertNanos includes swscale setup/conversion for RGBA, or the video
	// processor conversion and its GPU completion wait for a shared texture.
	ConvertNanos int64
}

// Image is one decoded picture. Pixels is reused by the next Decode call.
type Image struct {
	Width, Height int
	Stride        int
	Pixels        []byte
	Timings       DecodeTimings
}

func (i *Image) Bounds() image.Rectangle { return image.Rect(0, 0, i.Width, i.Height) }

type Options struct {
	PreferHardware bool
	ColorRange     string // auto | full | limited
	ScaleFilter    string // fast (point, 1:1) | bilinear | bicubic
}

// Decoder owns FFmpeg-allocated native objects. Calls must be serialized with
// Close; frameSink provides this for the receiver and snapshot endpoint.
//
// DecodeAccessUnit may rebuild the native state in place when D3D11VA keeps
// failing mid-stream (driver reset/TDR, dGPU power transition, session switch).
// The rebuild runs synchronously inside that call, so it is covered by the same
// serialization as every other use and never frees state under another call.
type Decoder struct {
	ff                     *ffmpegAPI
	ctx                    *codecContext
	frame, software        *avFrame
	packet                 *avPacket
	parser, scaler, device uintptr
	hardwareFormat         int32
	options                Options
	img                    Image
	ready                  bool
	decoded                bool // a picture has been produced by the current codec context
	frameReady             bool // d.frame holds a picture waiting for CopyImageTo
	downloaded             bool // d.software holds this picture's hardware download
	pending                []byte
	encScaler              uintptr // sws context for EncoderFrame's fallback conversion
	encBuf                 []byte
	vcamScaler             uintptr      // sws context for ScaleNV12To's scale + letterbox
	vcamBuf                []byte       // tightly packed scratch for the scaled NV12 picture
	bands                  *bandScalers // per-band contexts for parallel RGBA conversion
	forceBands             int          // test hook: band count; 0 picks it from the picture size

	health       hwFailureTracker
	reason       string // why the decoder is in software mode; "" while D3D11VA is configured
	params       []byte // last SPS/PPS seen, replayed into a rebuilt decoder
	replayParams bool

	gpu           *d3d11Pool
	gpuRetryAt    time.Time
	gpuRetryDelay time.Duration

	packets packetPool
	// download copies D3D11VA NV12 surfaces straight into the destination
	// planes; directOff disables it after a failure so the FFmpeg transfer
	// path takes over until the decoder is rebuilt.
	download  d3d11Downloader
	directOff bool
}

func NewDecoder() (*Decoder, error) {
	return NewDecoderWithOptions(Options{PreferHardware: true, ColorRange: "auto", ScaleFilter: "fast"})
}

func NewDecoderWithOptions(opts Options) (*Decoder, error) {
	f, err := loadFFmpeg()
	if err != nil {
		return nil, err
	}
	d := &Decoder{ff: f, options: opts, hardwareFormat: pixelNone, health: newHWFailureTracker()}
	d.packets.ff = f
	if !opts.PreferHardware {
		d.reason = "hardware decoding not requested"
		d.health.forceSoftware()
	}
	if err := d.openBest(opts.PreferHardware); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

// Decode parses an Annex-B byte stream. The receiver uses DecodeAccessUnit to
// avoid the parser's one-frame buffering, including when the screen is static.
func (d *Decoder) Decode(data []byte) (*Image, error) {
	if d.ctx == nil {
		return nil, errors.New("decode: decoder is closed")
	}
	if len(data) == 0 {
		return nil, ErrNoFrame
	}
	if len(d.pending)+len(data) > 16<<20 {
		d.pending = nil
		return nil, errors.New("decode: bitstream exceeds 16 MiB")
	}
	d.pending = append(d.pending, data...)
	// The parser may read AV_INPUT_BUFFER_PADDING_SIZE bytes past input.
	input := make([]byte, len(d.pending)+inputPadding)
	copy(input, d.pending)
	consumed := 0
	for consumed < len(d.pending) {
		var parsed *byte
		var size int32
		n := d.ff.parserParse(d.parser, d.ctx, &parsed, &size, &input[consumed], int32(len(d.pending)-consumed), noPTS, noPTS, 0)
		if n < 0 {
			return nil, d.ff.error("parse H.264", n)
		}
		consumed += int(n)
		if size > 0 {
			// Copy parser output into a padded, reference-counted native packet.
			img, err := d.DecodeAccessUnit(unsafe.Slice(parsed, int(size)))
			runtime.KeepAlive(input)
			if !errors.Is(err, ErrNoFrame) {
				d.pending = append(d.pending[:0], d.pending[consumed:]...)
				return img, err
			}
		}
		if n == 0 {
			break
		}
	}
	d.pending = append(d.pending[:0], d.pending[consumed:]...)
	runtime.KeepAlive(input)
	return nil, ErrNoFrame
}

// DecodeAccessUnit decodes one access unit and converts it into the decoder's
// own reused buffer. Callers that can render straight into their destination
// (the frame sink renders into the shared-memory slot) use ReceiveAccessUnit
// followed by CopyImageTo instead and skip that copy entirely.
func (d *Decoder) DecodeAccessUnit(data []byte) (*Image, error) {
	if err := d.ReceiveAccessUnit(data, true); err != nil {
		return nil, err
	}
	w, h := d.FrameSize()
	if w <= 0 || h <= 0 {
		// Surface the conversion path's own error (invalid size, or a failed
		// hardware download before it) so hardware recovery still sees it.
		_, err := d.CopyImageTo(nil, 0)
		return nil, err
	}
	stride := w * 4
	need := stride * h
	if cap(d.img.Pixels) < need {
		d.img.Pixels = make([]byte, need)
	}
	d.img = Image{Width: w, Height: h, Stride: stride, Pixels: d.img.Pixels[:need]}
	timings, err := d.CopyImageTo(d.img.Pixels, stride)
	if err != nil {
		return nil, err
	}
	d.img.Timings = timings
	d.ready = true
	return &d.img, nil
}

// ReceiveAccessUnit decodes one access unit and leaves the picture in the
// decoder for CopyImageTo. It never touches the GPU→system-memory download or
// the colour converter: that work is deferred so a producer with no consumer
// can skip it without skipping the decode itself (P/B frames are references,
// so every access unit must still be fed to FFmpeg).
//
// convert tells the decoder whether the caller will follow with CopyImageTo.
// When it is false the access unit is accounted for as a healthy decode at
// once, so a deliberately skipped conversion is not mistaken for a hardware
// failure by the recovery tracker.
func (d *Decoder) ReceiveAccessUnit(data []byte, convert bool) error {
	if d.ctx == nil {
		return errors.New("decode: decoder is closed")
	}
	if len(data) == 0 {
		return ErrNoFrame
	}
	// AirPlay sends SPS/PPS once, ahead of the first frame. Keep a copy so a
	// rebuilt decoder can be primed without waiting for the sender.
	if ps := annexBParameterSets(data); len(ps) > 0 {
		d.params = mergeParameterSets(d.params, ps)
	}
	hardware := d.hardwareFormat != pixelNone
	err := d.receiveAccessUnit(data)
	if hardware {
		switch {
		case err == nil:
			if !convert {
				d.health.success()
			}
			if d.frame.Format != d.hardwareFormat && d.reason == "" {
				d.reason = "FFmpeg declined D3D11VA for this stream"
				log.Printf("decode: hardware decoding requested but %s; using software decoding", d.reason)
			}
		case !errors.Is(err, ErrNoFrame):
			// May rebuild the native state; data and the frame are not used after.
			d.recordHardwareFailure(err)
		}
	}
	return err
}

// FrameSize reports the size of the picture ReceiveAccessUnit left waiting for
// CopyImageTo, or zero when there is none.
func (d *Decoder) FrameSize() (width, height int) {
	if d.frame == nil || !d.frameReady {
		return 0, 0
	}
	return int(d.frame.Width), int(d.frame.Height)
}

// CanRenderGPU reports whether the received picture currently waiting in the
// decoder is a D3D11VA hardware surface eligible for zero-copy GPU conversion.
func (d *Decoder) CanRenderGPU() bool {
	return d.ctx != nil &&
		d.frameReady &&
		d.frame != nil &&
		d.hardwareFormat != pixelNone &&
		d.frame.Format == d.hardwareFormat &&
		d.options.ScaleFilter != "bilinear" &&
		d.options.ScaleFilter != "bicubic" &&
		(d.gpuRetryAt.IsZero() || !time.Now().Before(d.gpuRetryAt))
}

const (
	// gpuMinBackoff and gpuMaxBackoff bound the RenderFrameGPU pause after a
	// hard error (HRESULT failure, unsupported conversion).
	gpuMinBackoff = time.Second
	gpuMaxBackoff = time.Minute
	// gpuTimeoutBackoff is the short pause after a GPU completion timeout: the
	// GPU is busy rather than broken, so zero-copy resumes quickly without
	// paying a failed attempt on every frame.
	gpuTimeoutBackoff = 200 * time.Millisecond
)

// gpuBackoffDelay returns how long RenderFrameGPU stays off after a failure.
// prev is the previous hard-error delay, zero after a success. A completion
// timeout is transient and returns a short fixed delay; any other error doubles
// the delay from one second up to one minute so hardware that cannot render GPU
// frames stops paying a failed attempt every frame.
func gpuBackoffDelay(prev time.Duration, timeout bool) time.Duration {
	if timeout {
		return gpuTimeoutBackoff
	}
	return min(gpuMaxBackoff, max(gpuMinBackoff, 2*prev))
}

// RenderFrameGPU converts the received D3D11VA NV12 picture on the GPU via
// ID3D11VideoProcessor into slotIndex's DXGI shared B8G8R8A8_TYPELESS texture and
// waits for GPU completion. slotIndex is a pool slot in 0..gpuSlotCount-1; the
// two picture rings use separate ranges of GPURingSlots pool slots each. On
// failure d.frameReady stays true so the caller can fall back to CopyImageTo
// without losing the decoded picture.
func (d *Decoder) RenderFrameGPU(slotIndex int) (GPUSurface, error) {
	if d.ctx == nil {
		return GPUSurface{}, errors.New("decode: decoder is closed")
	}
	if !d.frameReady || d.frame == nil {
		return GPUSurface{}, errors.New("decode: no received picture")
	}
	if slotIndex < 0 || slotIndex >= gpuSlotCount {
		return GPUSurface{}, fmt.Errorf("decode: invalid GPU slot index %d", slotIndex)
	}
	if !d.CanRenderGPU() {
		return GPUSurface{}, errors.New("decode: GPU zero-copy unavailable for current picture")
	}
	if d.gpu == nil {
		d.gpu = newD3D11Pool()
	}
	matrix, full := d.colorConversion()
	surf, err := d.gpu.renderFrame(d3d11Picture{
		texture:    (*comObject)(unsafe.Pointer(d.frame.Data[0])),
		arraySlice: *(*uintptr)(unsafe.Pointer(&d.frame.Data[1])), // FFmpeg stores an integer, not a pointer.
		width:      d.frame.Width,
		height:     d.frame.Height,
		matrix:     matrix,
		fullRange:  full,
	}, slotIndex)
	if err != nil {
		// A late completion query or device reset can recover. Keep publishing
		// RGBA in the meantime and bound the cost on unsupported hardware. A
		// completion timeout is transient (GPU contention, fullscreen switch,
		// driver pipeline setup), so it only pauses zero-copy briefly and does
		// not escalate the hard-error backoff.
		timeout := errors.Is(err, errGPUSyncTimeout)
		delay := gpuBackoffDelay(d.gpuRetryDelay, timeout)
		if !timeout {
			d.gpuRetryDelay = delay
		}
		d.gpuRetryAt = time.Now().Add(delay)
		return GPUSurface{}, err
	}
	d.gpuRetryAt = time.Time{}
	d.gpuRetryDelay = 0
	// The picture stays available for a following CPU download: the sink
	// publishes the same decoded picture to the OBS plugin as a GPU shared
	// texture and to the UI window as NV12 planes. The next access unit or a
	// download consumes it.
	d.health.success()
	return surf, nil
}

// ReadbackSlotGPU reads back the specified GPU shared slot texture (or the most
// recently rendered GPU slot when slotIndex < 0) into a CPU RGBA Image for
// on-demand screenshots (the snapshot method).
func (d *Decoder) ReadbackSlotGPU(slotIndex int) (Image, error) {
	if d.gpu == nil {
		return Image{}, errors.New("decode: no active GPU surface pool")
	}
	return d.gpu.readbackSlotRGBA(slotIndex)
}

// ReleaseGPUSlot drops the producer's reference once a CPU picture replaces
// this mailbox slot. Other slots can still belong to readers on the old device.
func (d *Decoder) ReleaseGPUSlot(index int) {
	if d.gpu == nil || index < 0 || index >= gpuSlotCount {
		return
	}
	d.gpu.releaseSlot(index)
	if !d.gpu.empty() {
		return
	}
	d.gpu.close()
	d.gpu = nil
}

// HasGPUPool reports whether the decoder still holds GPU shared textures (the
// zero-copy pool, UI and OBS rings) that can be freed with ReleaseGPUSlots.
func (d *Decoder) HasGPUPool() bool {
	return d.gpu != nil
}

// ReleaseGPUSlots releases every cached shared texture of both picture rings
// and closes the GPU pool. The frame sink calls it a grace period after the
// stream that used the pool ended, once the consumers have let go of the
// shared handles; a later stream allocates a fresh pool on demand.
func (d *Decoder) ReleaseGPUSlots() {
	if d.gpu == nil {
		return
	}
	for i := 0; i < gpuSlotCount; i++ {
		d.gpu.releaseSlot(i)
	}
	d.gpu.close()
	d.gpu = nil
}

func (d *Decoder) receiveAccessUnit(data []byte) error {
	d.frameReady = false
	d.downloaded = false
	if d.replayParams {
		// Prepend the complete cache even if this packet supplies only SPS or
		// PPS. Repeating a parameter set is valid H.264 and keeps both present.
		primed := make([]byte, 0, len(d.params)+len(data))
		data = append(append(primed, d.params...), data...)
	}
	if used, err := d.packets.fill(d.packet, data); err != nil {
		return err
	} else if !used {
		if err := d.ff.packet(d.packet, data); err != nil {
			return err
		}
	}
	ret := d.ff.sendPacket(d.ctx, d.packet)
	d.ff.packetUnref(d.packet)
	if ret < 0 {
		return d.ff.error("send H.264 packet", ret)
	}
	d.replayParams = false
	ret = d.ff.receiveFrame(d.ctx, d.frame)
	if ret == errorAgain || ret == errorEOF {
		return ErrNoFrame
	}
	if ret < 0 {
		return d.ff.error("receive H.264 frame", ret)
	}
	d.frameReady = true
	d.decoded = true
	return nil
}

// CopyImageTo downloads the received picture from the GPU when needed and runs
// sws_scale into dst, which must hold height rows of dstStride bytes with at
// least width*4 bytes used per row. It reports where the time went. The
// picture is consumed: the next conversion needs another ReceiveAccessUnit.
func (d *Decoder) CopyImageTo(dst []byte, dstStride int) (DecodeTimings, error) {
	if d.ctx == nil {
		return DecodeTimings{}, errors.New("decode: decoder is closed")
	}
	if !d.frameReady || d.frame == nil {
		return DecodeTimings{}, errors.New("decode: no received picture")
	}
	hardware := d.hardwareFormat != pixelNone
	timings, err := d.copyImageTo(dst, dstStride)
	d.frameReady = false
	if err != nil {
		// A short destination is the caller's mistake, not a hardware fault.
		if hardware && !errors.Is(err, errShortDestination) {
			d.recordHardwareFailure(err)
		}
		return timings, err
	}
	if hardware {
		d.health.success()
	}
	return timings, nil
}

func (d *Decoder) copyImageTo(dst []byte, dstStride int) (DecodeTimings, error) {
	var timings DecodeTimings
	src, transferNanos, err := d.systemFrame()
	timings.TransferNanos = transferNanos
	if err != nil {
		return timings, err
	}
	w, h := int(src.Width), int(src.Height)
	if w <= 0 || h <= 0 || w > 8192 || h > 8192 {
		return timings, fmt.Errorf("decode: invalid frame size %dx%d", w, h)
	}
	rowBytes := w * 4
	if dstStride < rowBytes {
		return timings, fmt.Errorf("%w: stride %d shorter than a row (%d)", errShortDestination, dstStride, rowBytes)
	}
	if need := (h-1)*dstStride + rowBytes; len(dst) < need {
		return timings, fmt.Errorf("%w: buffer is %d bytes, need %d", errShortDestination, len(dst), need)
	}
	convertStart := qpcNow()
	// The frame is never rescaled (source and destination are the same size),
	// so point sampling is exact for luma and avoids swscale's filter cost:
	// measured ~1.5x faster than fast bilinear at 1080p and ~1.4x at 1440p.
	flags := int32(scalePoint)
	switch d.options.ScaleFilter {
	case "bilinear":
		flags = scaleBilinear
	case "bicubic":
		flags = scaleBicubic
	}
	matrix, full := d.colorConversion()
	coeff := d.ff.scaleCoefficients(matrix)
	// Large 1:1 pictures are converted in horizontal bands across goroutines;
	// a single swscale context is single-threaded and costs about 12 ms at 4K.
	if d.scaleBands(src, dst, dstStride, flags, matrix, full, coeff) {
		timings.ConvertNanos = qpcElapsedNanos(convertStart)
		return timings, nil
	}
	d.scaler = d.ff.scaleContext(d.scaler, src.Width, src.Height, src.Format, src.Width, src.Height, pixelRGBA, flags, 0, 0, 0)
	if d.scaler == 0 {
		return timings, errors.New("decode: allocate color converter")
	}
	if ret := d.ff.scaleColorspace(d.scaler, coeff, full, coeff, 1, 0, 1<<16, 1<<16); ret < 0 {
		return timings, d.ff.error("set color range", ret)
	}
	output := [4]*byte{&dst[0]}
	lines := [4]int32{int32(dstStride)}
	rows := d.ff.scale(d.scaler, &src.Data[0], &src.LineSize[0], 0, src.Height, &output[0], &lines[0])
	runtime.KeepAlive(dst)
	timings.ConvertNanos = qpcElapsedNanos(convertStart)
	if rows != src.Height {
		return timings, fmt.Errorf("decode: converted %d rows, want %d", rows, src.Height)
	}
	return timings, nil
}

// CopyNV12To copies the received picture into y and uv as NV12, without a
// colour conversion: y receives height rows of yStride bytes (width used) and
// uv ceil(height/2) rows of uvStride bytes (2*ceil(width/2) used, Cb and Cr
// interleaved). Both strides must hold whole rows: len(y) >= yStride*height
// and len(uv) >= uvStride*ceil(height/2), and uvStride must be even. It
// reports where the time went and the colour conversion the samples need
// (a yuv.Color: the matrix and whether they are full range), which the GPU
// renderer uses to convert them while sampling. Like CopyImageTo it consumes
// the picture; a D3D11VA picture is downloaded once and shared with
// CopyImageTo and EncoderFrame for the same picture.
func (d *Decoder) CopyNV12To(y, uv []byte, yStride, uvStride int) (DecodeTimings, yuv.Color, error) {
	var timings DecodeTimings
	if d.ctx == nil {
		return timings, 0, errors.New("decode: decoder is closed")
	}
	if !d.frameReady || d.frame == nil {
		return timings, 0, errors.New("decode: no received picture")
	}
	hardware := d.hardwareFormat != pixelNone
	timings, color, err := d.copyNV12To(y, uv, yStride, uvStride)
	d.frameReady = false
	if err != nil {
		if hardware && !errors.Is(err, errShortDestination) {
			d.recordHardwareFailure(err)
		}
		return timings, color, err
	}
	if hardware {
		d.health.success()
	}
	return timings, color, nil
}

func (d *Decoder) copyNV12To(y, uv []byte, yStride, uvStride int) (DecodeTimings, yuv.Color, error) {
	var timings DecodeTimings
	w, h := int(d.frame.Width), int(d.frame.Height)
	if w <= 0 || h <= 0 || w > 8192 || h > 8192 {
		return timings, 0, fmt.Errorf("decode: invalid frame size %dx%d", w, h)
	}
	cw, ch := (w+1)/2, (h+1)/2
	if yStride < w {
		return timings, 0, fmt.Errorf("%w: luma stride %d shorter than a row (%d)", errShortDestination, yStride, w)
	}
	if uvStride < 2*cw || uvStride%2 != 0 {
		return timings, 0, fmt.Errorf("%w: chroma stride %d cannot hold a row of %d bytes", errShortDestination, uvStride, 2*cw)
	}
	if len(y) < yStride*h {
		return timings, 0, fmt.Errorf("%w: luma buffer is %d bytes, need %d", errShortDestination, len(y), yStride*h)
	}
	if len(uv) < uvStride*ch {
		return timings, 0, fmt.Errorf("%w: chroma buffer is %d bytes, need %d", errShortDestination, len(uv), uvStride*ch)
	}
	matrix, full := d.colorConversion()
	color := nv12ColorOf(matrix, full != 0)
	// A D3D11VA picture that was not already downloaded for an encoder is
	// copied straight from a staging texture into the destination planes: one
	// GPU copy and one row copy, with no intermediate AVFrame. If the direct
	// path is unavailable (other pixel format, driver refusal), the FFmpeg
	// transfer below takes over for the rest of this decoder's life.
	if d.hardwareFormat != pixelNone && d.frame.Format == d.hardwareFormat && !d.downloaded && !d.directOff {
		transfer, convert, derr := d.download.downloadNV12(d3d11Picture{
			texture:    (*comObject)(unsafe.Pointer(d.frame.Data[0])),
			arraySlice: *(*uintptr)(unsafe.Pointer(&d.frame.Data[1])),
			width:      int32(w),
			height:     int32(h),
		}, y, uv, yStride, uvStride)
		if derr == nil {
			timings.TransferNanos = transfer
			timings.ConvertNanos = convert
			return timings, color, nil
		}
		d.directOff = true
		log.Printf("decode: direct D3D11 download unavailable (%v); using FFmpeg transfer", derr)
	}
	src, transferNanos, err := d.systemFrame()
	timings.TransferNanos = transferNanos
	if err != nil {
		return timings, 0, err
	}
	w, h = int(src.Width), int(src.Height)
	if w <= 0 || h <= 0 || w > 8192 || h > 8192 {
		return timings, 0, fmt.Errorf("decode: invalid frame size %dx%d", w, h)
	}
	cw, ch = (w+1)/2, (h+1)/2
	if yStride < w {
		return timings, 0, fmt.Errorf("%w: luma stride %d shorter than a row (%d)", errShortDestination, yStride, w)
	}
	if uvStride < 2*cw || uvStride%2 != 0 {
		return timings, 0, fmt.Errorf("%w: chroma stride %d cannot hold a row of %d bytes", errShortDestination, uvStride, 2*cw)
	}
	if len(y) < yStride*h {
		return timings, 0, fmt.Errorf("%w: luma buffer is %d bytes, need %d", errShortDestination, len(y), yStride*h)
	}
	if len(uv) < uvStride*ch {
		return timings, 0, fmt.Errorf("%w: chroma buffer is %d bytes, need %d", errShortDestination, len(uv), uvStride*ch)
	}
	convertStart := qpcNow()
	switch src.Format {
	case pixelNV12, pixelYUV420P, pixelYUVJ420P:
		if src.LineSize[0] < 0 || src.LineSize[1] < 0 || (src.Format == pixelYUV420P || src.Format == pixelYUVJ420P) && src.LineSize[2] < 0 {
			break // flipped planes take the general conversion below
		}
		copyPlane(y, yStride, unsafe.Slice(src.Data[0], int(src.LineSize[0])*h), int(src.LineSize[0]), w, h)
		if src.Format == pixelNV12 {
			copyPlane(uv, uvStride, unsafe.Slice(src.Data[1], int(src.LineSize[1])*ch), int(src.LineSize[1]), 2*cw, ch)
		} else {
			interleavePlane(uv, uvStride,
				unsafe.Slice(src.Data[1], int(src.LineSize[1])*ch), int(src.LineSize[1]),
				unsafe.Slice(src.Data[2], int(src.LineSize[2])*ch), int(src.LineSize[2]), cw, ch)
		}
		timings.ConvertNanos = qpcElapsedNanos(convertStart)
		return timings, color, nil
	}
	// Any other layout the software decoder picks (full-range JPEG YUV,
	// 4:2:2, ...): let swscale produce NV12 in the decoder's buffer first.
	buf, stride, err := d.convertToNV12(src)
	if err != nil {
		return timings, color, err
	}
	copyPlane(y, yStride, buf[:stride*h], stride, w, h)
	copyPlane(uv, uvStride, buf[stride*h:], stride, 2*cw, ch)
	timings.ConvertNanos = qpcElapsedNanos(convertStart)
	return timings, color, nil
}

// copyPlane copies rows rows of rowBytes bytes from src (srcStride) to dst
// (dstStride). Both planes hold whole rows.
func copyPlane(dst []byte, dstStride int, src []byte, srcStride, rowBytes, rows int) {
	if dstStride == srcStride {
		copy(dst[:srcStride*rows], src[:srcStride*rows])
		return
	}
	for r := 0; r < rows; r++ {
		copy(dst[r*dstStride:r*dstStride+rowBytes], src[r*srcStride:r*srcStride+rowBytes])
	}
}

// interleavePlane writes u and v into dst as interleaved pairs, pairs per
// row for rows rows, as NV12's chroma plane holds them.
func interleavePlane(dst []byte, dstStride int, u []byte, uStride int, v []byte, vStride int, pairs, rows int) {
	for r := 0; r < rows; r++ {
		ur := u[r*uStride : r*uStride+pairs]
		vr := v[r*vStride : r*vStride+pairs]
		out := dst[r*dstStride : r*dstStride+2*pairs]
		x := 0
		for ; x+4 <= pairs; x += 4 {
			binary.LittleEndian.PutUint64(out[2*x:], uint64(ur[x])|uint64(vr[x])<<8|
				uint64(ur[x+1])<<16|uint64(vr[x+1])<<24|
				uint64(ur[x+2])<<32|uint64(vr[x+2])<<40|
				uint64(ur[x+3])<<48|uint64(vr[x+3])<<56)
		}
		for ; x < pairs; x++ {
			out[2*x], out[2*x+1] = ur[x], vr[x]
		}
	}
}

// nv12ColorOf maps FFmpeg's swscale matrix constants and range flag to the
// yuv.Color the renderers take.
func nv12ColorOf(matrix int32, full bool) yuv.Color {
	c := yuv.BT601
	switch matrix {
	case matrixBT709:
		c = yuv.BT709
	case matrixBT2020:
		c = yuv.BT2020
	}
	if full {
		c |= yuv.FullRange
	}
	return c
}

// swsColorOf is the inverse of nv12ColorOf: the swscale matrix constant and
// range flag for a yuv.Color.
func swsColorOf(color yuv.Color) (matrix, full int32) {
	switch color & yuv.MatrixMask {
	case yuv.BT709:
		matrix = matrixBT709
	case yuv.BT2020:
		matrix = matrixBT2020
	default:
		matrix = matrixBT601
	}
	if color&yuv.FullRange != 0 {
		full = 1
	}
	return matrix, full
}

// NV12ToRGBA converts an NV12 picture in system memory (planes as CopyNV12To
// fills them, for example a published shared-memory slot) into RGBA in dst
// with swscale, using the matrix and range color names. dst must hold height
// rows of dstStride bytes with at least width*4 bytes used per row. Large
// pictures are converted in parallel row bands. It is the path for a second
// CPU consumer that needs RGBA while the UI shows the NV12 planes directly.
func (d *Decoder) NV12ToRGBA(y, uv []byte, w, h, yStride, uvStride int, color yuv.Color, dst []byte, dstStride int) (DecodeTimings, error) {
	var timings DecodeTimings
	if d.ff == nil {
		return timings, errors.New("decode: decoder is closed")
	}
	if w <= 0 || h <= 0 || w > 8192 || h > 8192 {
		return timings, fmt.Errorf("decode: invalid frame size %dx%d", w, h)
	}
	cw, ch := (w+1)/2, (h+1)/2
	rowBytes := w * 4
	if dstStride < rowBytes {
		return timings, fmt.Errorf("%w: stride %d shorter than a row (%d)", errShortDestination, dstStride, rowBytes)
	}
	if len(dst) < (h-1)*dstStride+rowBytes {
		return timings, fmt.Errorf("%w: buffer is %d bytes, need %d", errShortDestination, len(dst), (h-1)*dstStride+rowBytes)
	}
	if yStride < w || len(y) < yStride*h || uvStride < 2*cw || uvStride%2 != 0 || len(uv) < uvStride*ch {
		return timings, fmt.Errorf("%w: NV12 planes too small for %dx%d", errShortDestination, w, h)
	}
	matrix, full := swsColorOf(color)
	coeff := d.ff.scaleCoefficients(matrix)
	convertStart := qpcNow()
	data := [4]*byte{&y[0], &uv[0]}
	lines := [4]int32{int32(yStride), int32(uvStride)}
	if d.scaleBandsPlanes(pixelNV12, data, lines, w, h, dst, dstStride, scalePoint, matrix, full, coeff) {
		runtime.KeepAlive(y)
		runtime.KeepAlive(uv)
		runtime.KeepAlive(dst)
		timings.ConvertNanos = qpcElapsedNanos(convertStart)
		return timings, nil
	}
	d.scaler = d.ff.scaleContext(d.scaler, int32(w), int32(h), pixelNV12, int32(w), int32(h), pixelRGBA, scalePoint, 0, 0, 0)
	if d.scaler == 0 {
		return timings, errors.New("decode: allocate color converter")
	}
	if ret := d.ff.scaleColorspace(d.scaler, coeff, full, coeff, 1, 0, 1<<16, 1<<16); ret < 0 {
		return timings, d.ff.error("set color range", ret)
	}
	output := [4]*byte{&dst[0]}
	outLines := [4]int32{int32(dstStride)}
	rows := d.ff.scale(d.scaler, &data[0], &lines[0], 0, int32(h), &output[0], &outLines[0])
	runtime.KeepAlive(y)
	runtime.KeepAlive(uv)
	runtime.KeepAlive(dst)
	timings.ConvertNanos = qpcElapsedNanos(convertStart)
	if rows != int32(h) {
		return timings, fmt.Errorf("decode: converted %d rows, want %d", rows, h)
	}
	return timings, nil
}

// systemFrame returns the received picture in system memory, downloading a
// D3D11VA surface into the decoder's software frame the first time it is asked
// for. Later calls for the same picture reuse the download, so feeding the
// recorder and publishing the picture share one transfer. The frame stays
// valid until the next access unit.
func (d *Decoder) systemFrame() (src *avFrame, transferNanos int64, err error) {
	f := d.frame
	if d.hardwareFormat == pixelNone || f.Format != d.hardwareFormat {
		return f, 0, nil
	}
	if d.software == nil {
		d.software = d.ff.frameAlloc()
		if d.software == nil {
			return nil, 0, errors.New("decode: allocate hardware transfer frame")
		}
	}
	if d.downloaded {
		return d.software, 0, nil
	}
	// Keep the download buffer across pictures while the size and layout
	// match: av_hwframe_transfer_data fills an existing frame in place (the
	// D3D11VA staging texture is cached too), whereas an unref'd frame is
	// allocated anew on every call — about 3 MB per picture at 994x2160, 60
	// times a second. Only a new size or pixel format gets fresh buffers.
	if d.software.Format == pixelNone || d.software.Width != f.Width || d.software.Height != f.Height {
		d.ff.frameUnref(d.software)
	}
	start := qpcNow()
	ret := d.ff.hwFrameTransfer(d.software, f, 0)
	transferNanos = qpcElapsedNanos(start)
	if ret < 0 {
		return nil, transferNanos, d.ff.error("download hardware frame", ret)
	}
	d.downloaded = true
	return d.software, transferNanos, nil
}

// SystemFrame is one decoded picture in system memory, laid out as planes an
// encoder consumes directly: NV12 after a hardware download (two planes) or
// the software decoder's YUV420P (three planes). The slices are views of
// decoder-owned buffers and stay valid until the next ReceiveAccessUnit,
// ResetStream or Close call.
type SystemFrame struct {
	Width, Height int
	Format        int32 // pixelNV12 or pixelYUV420P
	Data          [3][]byte
	LineSize      [3]int
}

// EncoderFrame returns the current picture in system memory for re-encoding.
// A D3D11VA picture is downloaded once and shared with a following
// CopyImageTo call, so publishing the same frame does not download it twice.
func (d *Decoder) EncoderFrame() (SystemFrame, error) {
	var out SystemFrame
	if d.ctx == nil {
		return out, errors.New("decode: decoder is closed")
	}
	if !d.frameReady || d.frame == nil {
		return out, errors.New("decode: no received picture")
	}
	src, _, err := d.systemFrame()
	if err != nil {
		return out, err
	}
	w, h := int(src.Width), int(src.Height)
	if w <= 0 || h <= 0 || w > 8192 || h > 8192 {
		return out, fmt.Errorf("decode: invalid frame size %dx%d", w, h)
	}
	chromaRows := (h + 1) / 2
	out.Width, out.Height = w, h
	switch src.Format {
	case pixelNV12:
		if src.Data[0] != nil && src.Data[1] != nil &&
			int(src.LineSize[0]) >= w && int(src.LineSize[1]) >= 2*((w+1)/2) {
			out.Format = pixelNV12
			out.Data[0] = unsafe.Slice(src.Data[0], int(src.LineSize[0])*h)
			out.Data[1] = unsafe.Slice(src.Data[1], int(src.LineSize[1])*chromaRows)
			out.LineSize[0] = int(src.LineSize[0])
			out.LineSize[1] = int(src.LineSize[1])
			return out, nil
		}
	case pixelYUV420P:
		chromaWidth := (w + 1) / 2
		if src.Data[0] != nil && src.Data[1] != nil && src.Data[2] != nil &&
			int(src.LineSize[0]) >= w && int(src.LineSize[1]) >= chromaWidth && int(src.LineSize[2]) >= chromaWidth {
			out.Format = pixelYUV420P
			for i := 0; i < 3; i++ {
				rows := h
				if i > 0 {
					rows = chromaRows
				}
				out.Data[i] = unsafe.Slice(src.Data[i], int(src.LineSize[i])*rows)
				out.LineSize[i] = int(src.LineSize[i])
			}
			return out, nil
		}
	}
	// Full-range JPEG YUV and any other layout the software decoder picks:
	// convert once into a decoder-owned NV12 buffer.
	buf, stride, err := d.convertToNV12(src)
	if err != nil {
		return out, err
	}
	out.Format = pixelNV12
	out.Data[0] = buf[:stride*h]
	out.Data[1] = buf[stride*h:]
	out.LineSize[0], out.LineSize[1] = stride, stride
	return out, nil
}

// convertToNV12 converts a system frame in a layout other than NV12 or
// YUV420P into the decoder's packed NV12 buffer (row stride width) with
// swscale and returns the buffer and its stride.
func (d *Decoder) convertToNV12(src *avFrame) (buf []byte, stride int, err error) {
	d.encScaler = d.ff.scaleContext(d.encScaler, src.Width, src.Height, src.Format, src.Width, src.Height, pixelNV12, scaleBilinear, 0, 0, 0)
	if d.encScaler == 0 {
		return nil, 0, errors.New("decode: allocate encoder color converter")
	}
	w, h := int(src.Width), int(src.Height)
	if w <= 0 || h <= 0 || w > 8192 || h > 8192 {
		return nil, 0, fmt.Errorf("decode: invalid frame size %dx%d", w, h)
	}
	stride = (w + 1) &^ 1
	need := stride * (h + (h+1)/2)
	if cap(d.encBuf) < need {
		d.encBuf = make([]byte, need)
	}
	buf = d.encBuf[:need]
	dst := [4]*byte{&buf[0], &buf[stride*h]}
	dstLines := [4]int32{int32(stride), int32(stride)}
	srcData := [4]*byte{src.Data[0], src.Data[1], src.Data[2]}
	srcLines := [4]int32{src.LineSize[0], src.LineSize[1], src.LineSize[2]}
	rows := d.ff.scale(d.encScaler, &srcData[0], &srcLines[0], 0, src.Height, &dst[0], &dstLines[0])
	if rows != src.Height {
		return nil, 0, fmt.Errorf("decode: converted %d rows, want %d", rows, src.Height)
	}
	return buf, stride, nil
}

// colorConversion uses the frame metadata and the same defaults in both
// conversion paths so a CPU fallback preserves the user's color settings.
func (d *Decoder) colorConversion() (matrix, full int32) {
	f := d.frame
	if d.options.ColorRange == "full" || (d.options.ColorRange != "limited" && (f.ColorRange == colorFull || f.Format == pixelYUVJ420P)) {
		full = 1
	}
	matrix = matrixDefault
	switch f.ColorSpace {
	case spaceBT709:
		matrix = matrixBT709
	case spaceBT2020NCL, spaceBT2020CL:
		matrix = matrixBT2020
	case spaceSMPTE170M, spaceBT470BG:
		matrix = matrixBT601
	}
	return matrix, full
}

// annexBParameterSets returns copies of the H.264 SPS and PPS NAL units (each
// with a 4-byte start code) that precede the first slice of an Annex-B access
// unit, or nil. Scanning stops at the first slice, so a frame without
// parameter sets costs only a start-code search over its leading bytes.
func annexBParameterSets(au []byte) []byte {
	var out []byte
	_, i := findStartCode(au, 0)
	for i >= 0 && i < len(au) {
		nalType := au[i] & 0x1f
		if nalType >= 1 && nalType <= 5 {
			break
		}
		end, next := findStartCode(au, i)
		if end < 0 {
			end = len(au)
		}
		if nalType == 7 || nalType == 8 {
			out = append(out, 0, 0, 0, 1)
			out = append(out, au[i:end]...)
		}
		i = next
	}
	return out
}

// mergeParameterSets replaces each parameter-set type supplied by updates,
// retaining the other type when SPS and PPS arrive in separate packets.
func mergeParameterSets(previous, updates []byte) []byte {
	var out []byte
	for _, typ := range []byte{7, 8} {
		var replacement []byte
		for _, sets := range [][]byte{previous, updates} {
			var selected []byte
			start, payload := findStartCode(sets, 0)
			for payload >= 0 && payload < len(sets) {
				end, next := findStartCode(sets, payload)
				if end < 0 {
					end = len(sets)
				}
				if sets[payload]&0x1f == typ {
					selected = append(selected, sets[start:end]...)
				}
				start, payload = end, next
			}
			if len(selected) > 0 {
				replacement = selected
			}
		}
		out = append(out, replacement...)
	}
	return out
}

// findStartCode locates the first 00 00 01 at or after from. It returns the
// index where the start code begins (including a leading zero of a 4-byte
// code) and the index of the NAL payload, or -1, -1.
func findStartCode(b []byte, from int) (start, payload int) {
	for i := from; i+2 < len(b); i++ {
		if b[i] == 0 && b[i+1] == 0 && b[i+2] == 1 {
			start = i
			if start > from && b[start-1] == 0 {
				start--
			}
			return start, i + 3
		}
	}
	return -1, -1
}

// Version reports the loaded runtime, or the concrete loader error.
func Version() string {
	f, err := loadFFmpeg()
	if err != nil {
		return "unavailable: " + err.Error()
	}
	return f.versionInfo()
}
