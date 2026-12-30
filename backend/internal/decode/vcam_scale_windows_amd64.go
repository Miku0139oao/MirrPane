package decode

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"unsafe"

	"github.com/Miku0139oao/MirrPane/backend/internal/yuv"
)

// ScaleNV12To scales the received picture into dst as tightly packed NV12 of
// dstW x dstH with an aspect-preserving bilinear fit: the picture is scaled
// into the even-aligned rectangle fitX,fitY fitW×fitH (in destination
// coordinates, as obsfeed.FitRect computes it) and the rest of dst is filled
// with studio-range black (Y 16, UV 128). The output is always BT.709 studio
// range, the colour space the virtual camera reads. dst must hold
// dstW*dstH*3/2 bytes. Like CopyNV12To it consumes the picture: a D3D11VA
// picture is downloaded once and shared with the other conversions of the
// same picture.
func (d *Decoder) ScaleNV12To(dst []byte, dstW, dstH, fitX, fitY, fitW, fitH int) (DecodeTimings, error) {
	var timings DecodeTimings
	if d.ctx == nil {
		return timings, errors.New("decode: decoder is closed")
	}
	if !d.frameReady || d.frame == nil {
		return timings, errors.New("decode: no received picture")
	}
	hardware := d.hardwareFormat != pixelNone
	timings, err := d.scaleFrameNV12To(dst, dstW, dstH, fitX, fitY, fitW, fitH)
	d.frameReady = false
	if err != nil {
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

func (d *Decoder) scaleFrameNV12To(dst []byte, dstW, dstH, fitX, fitY, fitW, fitH int) (DecodeTimings, error) {
	var timings DecodeTimings
	src, transferNanos, err := d.systemFrame()
	timings.TransferNanos = transferNanos
	if err != nil {
		return timings, err
	}
	w, h := int(src.Width), int(src.Height)
	matrix, full := d.colorConversion()
	color := nv12ColorOf(matrix, full != 0)
	switch src.Format {
	case pixelNV12, pixelYUV420P, pixelYUVJ420P:
		// Planar 4:2:0 layouts are scaled straight from the decoder's planes;
		// the colour matrix and range come from the frame metadata, so a
		// full-range YUVJ420P source is converted to studio range by swscale
		// in one step rather than through convertToNV12 first.
		data := [4]*byte{src.Data[0], src.Data[1], src.Data[2], src.Data[3]}
		lines := [4]int32{src.LineSize[0], src.LineSize[1], src.LineSize[2], src.LineSize[3]}
		timings.ConvertNanos, err = d.scaleNV12Planes(dst, dstW, dstH, fitX, fitY, fitW, fitH, src.Format, data, lines, w, h, color)
		return timings, err
	}
	// Any other layout the software decoder picks (4:2:2, 4:4:4, ...): let
	// swscale produce NV12 in the decoder's buffer first, then scale those
	// planes.
	buf, stride, err := d.convertToNV12(src)
	if err != nil {
		return timings, err
	}
	data := [4]*byte{&buf[0], &buf[stride*h]}
	lines := [4]int32{int32(stride), int32(stride)}
	timings.ConvertNanos, err = d.scaleNV12Planes(dst, dstW, dstH, fitX, fitY, fitW, fitH, pixelNV12, data, lines, w, h, color)
	return timings, err
}

// ScaleNV12Planes is ScaleNV12To for NV12 planes already in system memory, for
// example the UI slot's planes while the window is visible: the picture was
// downloaded once for the UI and the virtual camera's picture is scaled from
// the same planes. srcY/srcUV hold the planes with the given strides; color
// names their matrix and range. dst, the fit rectangle and the output colour
// space are the same as ScaleNV12To.
func (d *Decoder) ScaleNV12Planes(dst []byte, dstW, dstH, fitX, fitY, fitW, fitH int, srcY, srcUV []byte, srcW, srcH, srcYStride, srcUVStride int, color yuv.Color) (DecodeTimings, error) {
	var timings DecodeTimings
	if d.ff == nil {
		return timings, errors.New("decode: decoder is closed")
	}
	if srcW <= 0 || srcH <= 0 || srcW%2 != 0 || srcH%2 != 0 || srcYStride < srcW || srcUVStride < srcW ||
		len(srcY) < srcYStride*srcH || len(srcUV) < srcUVStride*(srcH/2) {
		return timings, fmt.Errorf("%w: NV12 planes too small for %dx%d", errShortDestination, srcW, srcH)
	}
	data := [4]*byte{&srcY[0], &srcUV[0]}
	lines := [4]int32{int32(srcYStride), int32(srcUVStride)}
	var err error
	timings.ConvertNanos, err = d.scaleNV12Planes(dst, dstW, dstH, fitX, fitY, fitW, fitH, pixelNV12, data, lines, srcW, srcH, color)
	runtime.KeepAlive(srcY)
	runtime.KeepAlive(srcUV)
	return timings, err
}

// scaleNV12Planes is the shared implementation: srcFormat is pixelNV12 or
// pixelYUV420P, data/lines are its planes, and the result is tightly packed
// BT.709 studio NV12 in dst with black outside the fit rectangle.
func (d *Decoder) scaleNV12Planes(dst []byte, dstW, dstH, fitX, fitY, fitW, fitH int, srcFormat int32, data [4]*byte, lines [4]int32, srcW, srcH int, color yuv.Color) (int64, error) {
	if dstW < 2 || dstH < 2 || dstW%2 != 0 || dstH%2 != 0 {
		return 0, fmt.Errorf("decode: NV12 destination %dx%d must be even and at least 2x2", dstW, dstH)
	}
	luma := dstW * dstH
	need := luma + luma/2
	if len(dst) < need {
		return 0, fmt.Errorf("%w: NV12 buffer is %d bytes, need %d", errShortDestination, len(dst), need)
	}
	if srcW <= 0 || srcH <= 0 || srcW > 8192 || srcH > 8192 || srcW%2 != 0 || srcH%2 != 0 {
		return 0, fmt.Errorf("decode: invalid NV12 source size %dx%d", srcW, srcH)
	}
	if fitX < 0 || fitY < 0 || fitW < 2 || fitH < 2 || fitX%2 != 0 || fitY%2 != 0 || fitW%2 != 0 || fitH%2 != 0 ||
		fitX+fitW > dstW || fitY+fitH > dstH {
		return 0, fmt.Errorf("decode: invalid NV12 fit rect %d,%d %dx%d in %dx%d", fitX, fitY, fitW, fitH, dstW, dstH)
	}
	if srcFormat != pixelNV12 && srcFormat != pixelYUV420P && srcFormat != pixelYUVJ420P {
		return 0, fmt.Errorf("decode: unsupported NV12 source format %d", srcFormat)
	}
	start := qpcNow()
	full := fitX == 0 && fitY == 0 && fitW == dstW && fitH == dstH
	if !full {
		// Studio-range black (Y 16, CbCr 128) only outside the fitted picture:
		// the destination is reused every frame, so the bars are repainted but
		// the fitted region is overwritten by the scaler right after.
		fillNV12Letterbox(dst, dstW, dstH, fitX, fitY, fitW, fitH)
	}
	// A source that is already BT.709 studio NV12 at the destination size
	// needs no conversion: copy the planes row by row.
	if srcFormat == pixelNV12 && full && srcW == dstW && srcH == dstH &&
		color&yuv.MatrixMask == yuv.BT709 && color&yuv.FullRange == 0 &&
		data[0] != nil && data[1] != nil &&
		int(lines[0]) >= srcW && int(lines[1]) >= srcW {
		srcY := unsafe.Slice(data[0], int(lines[0])*srcH)
		srcUV := unsafe.Slice(data[1], int(lines[1])*(srcH/2))
		copyPlane(dst[:luma], dstW, srcY, int(lines[0]), dstW, dstH)
		copyPlane(dst[luma:need], dstW, srcUV, int(lines[1]), dstW, srcH/2)
		return qpcElapsedNanos(start), nil
	}
	srcMatrix, srcFull := swsColorOf(color)
	srcCoeff := d.ff.scaleCoefficients(srcMatrix)
	dstCoeff := d.ff.scaleCoefficients(matrixBT709)
	// swscale may write a few padding bytes past the picture width in its
	// last SIMD store, so it renders the fitted picture into a tightly packed
	// scratch buffer of exactly fitW x fitH and the rows are then copied into
	// the letterboxed destination. That keeps the padding away from the black
	// bars and the chroma plane.
	fitLuma := fitW * fitH
	fitNeed := fitLuma + fitLuma/2
	if cap(d.vcamBuf) < fitNeed {
		d.vcamBuf = make([]byte, fitNeed)
	}
	scratch := d.vcamBuf[:fitNeed]
	// sws_getCachedContext frees the old context when the parameters change
	// before allocating the new one, so a failure returns 0 and leaves the
	// old pointer dangling: store the result first, like the other scalers.
	sc := d.ff.scaleContext(d.vcamScaler, int32(srcW), int32(srcH), srcFormat, int32(fitW), int32(fitH), pixelNV12, scaleBilinear, 0, 0, 0)
	d.vcamScaler = sc
	if sc == 0 {
		return 0, errors.New("decode: allocate NV12 scaler")
	}
	// srcRange/dstRange: 0 = studio (limited), 1 = full. The destination is
	// always BT.709 studio, matching MIRRPANE_NV12_COLOR_BT709_STUDIO.
	if ret := d.ff.scaleColorspace(sc, srcCoeff, srcFull, dstCoeff, 0, 0, 1<<16, 1<<16); ret < 0 {
		return 0, d.ff.error("set NV12 scale colour range", ret)
	}
	dstData := [4]*byte{&scratch[0], &scratch[fitLuma]}
	dstLines := [4]int32{int32(fitW), int32(fitW)}
	rows := d.ff.scale(sc, &data[0], &lines[0], 0, int32(srcH), &dstData[0], &dstLines[0])
	runtime.KeepAlive(scratch)
	if rows != int32(fitH) {
		return 0, fmt.Errorf("decode: scaled %d rows, want %d", rows, fitH)
	}
	copyPlane(dst[fitY*dstW+fitX:], dstW, scratch[:fitLuma], fitW, fitW, fitH)
	copyPlane(dst[luma+(fitY/2)*dstW+fitX:], dstW, scratch[fitLuma:fitNeed], fitW, fitW, fitH/2)
	runtime.KeepAlive(dst)
	return qpcElapsedNanos(start), nil
}

// nv12BlackRow and nv12NeutralRow are the fill patterns for studio-range
// letterbox bars: limited-range black luma (16) and neutral chroma (128). They
// are read-only and shared; the runtime initialises them once.
var (
	nv12BlackRow   = bytes.Repeat([]byte{16}, 8192)
	nv12NeutralRow = bytes.Repeat([]byte{128}, 8192)
)

// fillNV12Bytes sets every byte of dst to v (16 or 128), copying from the
// matching prebuilt row so the compiler emits memmove instead of a byte loop.
func fillNV12Bytes(dst []byte, v byte) {
	seed := nv12BlackRow
	if v == 128 {
		seed = nv12NeutralRow
	}
	for len(dst) > 0 {
		dst = dst[copy(dst, seed):]
	}
}

// fillNV12Letterbox paints the studio-range black bars around the fitted
// picture rect of an NV12 destination: Y 16 in the luma plane, UV 128 in the
// chroma plane. Only the area outside the fit rect is written, so a
// letterboxed frame does not rewrite the whole destination every time.
// dstW and dstH are even and the fit rect is even-aligned, so the chroma plane
// gets the same bar layout at half height.
func fillNV12Letterbox(dst []byte, dstW, dstH, fitX, fitY, fitW, fitH int) {
	luma := dstW * dstH
	// Luma: full rows above and below the fitted picture.
	for y := 0; y < fitY; y++ {
		fillNV12Bytes(dst[y*dstW:(y+1)*dstW], 16)
	}
	for y := fitY + fitH; y < dstH; y++ {
		fillNV12Bytes(dst[y*dstW:(y+1)*dstW], 16)
	}
	// Luma: left and right bars beside the fitted picture.
	for y := fitY; y < fitY+fitH; y++ {
		row := dst[y*dstW : (y+1)*dstW]
		if fitX > 0 {
			fillNV12Bytes(row[:fitX], 16)
		}
		if fitX+fitW < dstW {
			fillNV12Bytes(row[fitX+fitW:], 16)
		}
	}
	// Chroma plane (interleaved UV at half height, full row width).
	chroma := dst[luma : luma+luma/2]
	cy0, cy1 := fitY/2, (fitY+fitH)/2
	for y := 0; y < cy0; y++ {
		fillNV12Bytes(chroma[y*dstW:(y+1)*dstW], 128)
	}
	for y := cy1; y < dstH/2; y++ {
		fillNV12Bytes(chroma[y*dstW:(y+1)*dstW], 128)
	}
	for y := cy0; y < cy1; y++ {
		row := chroma[y*dstW : (y+1)*dstW]
		if fitX > 0 {
			fillNV12Bytes(row[:fitX], 128)
		}
		if fitX+fitW < dstW {
			fillNV12Bytes(row[fitX+fitW:], 128)
		}
	}
}
