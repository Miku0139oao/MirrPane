// Package yuv converts planar Y′CbCr video pictures to RGBA on the CPU.
//
// The GPU renderers convert the same planes while sampling, in mygo's shaders
// and in D3D11's video processor; this package is the CPU fallback for paths
// that need the pixels in memory, such as screenshots and color adjustment,
// and applies the same coefficients, range and chroma placement so both agree.
package yuv

import (
	"math"
	"runtime"
)

// Color packs how a picture's Y′CbCr samples convert to RGB: the matrix in
// the low byte and FullRange when the samples use 0..255 instead of video's
// 16..235 luma and 16..240 chroma. It is stored in the shared-memory slot
// metadata, so the encoding is part of the cross-process layout.
type Color uint32

const (
	// BT601 is standard definition video's matrix and swscale's default.
	BT601 Color = 0
	// BT709 is HD video's matrix.
	BT709 Color = 1
	// BT2020 is UHD video's matrix; only the matrix applies, SDR transfer.
	BT2020 Color = 2
	// FullRange marks samples that take the full 0..255 range.
	FullRange Color = 1 << 8
	// MatrixMask extracts the matrix bits from a Color.
	MatrixMask Color = 0xff
)

// matrix returns the standard as 0 (BT.601), 1 (BT.709) or 2 (BT.2020). An
// unknown matrix falls back to BT.709, as mygo's renderers do.
func (c Color) matrix() int {
	m := int(c & MatrixMask)
	if m > int(BT2020) {
		return int(BT709)
	}
	return m
}

// full reports whether the samples take the full range.
func (c Color) full() bool { return c&FullRange != 0 }

// nv12Converter holds the 16.16 fixed-point coefficients and per-column chroma
// interpolation weights shared by all rows of one conversion.
type nv12Converter struct {
	w, h     int
	yStride  int
	uvStride int
	// yScale multiplies (Y - 16), or Y in full range, to the 0..255 scale;
	// crR and cbB are the Cr→R and Cb→B gains; crG and cbG subtract the Cr
	// and Cb contributions from G.
	yScale, crR, cbB, crG, cbG int32
	full                       bool
	// col0 and col1 are the byte offsets of the two chroma samples whose
	// pair interpolates a pixel, tx the weight of col1 in 0..256.
	col0, col1, tx, omtx []int32
}

func newNV12Converter(w, h, yStride, uvStride int, color Color) *nv12Converter {
	var kr, kb float64
	switch color.matrix() {
	case int(BT601):
		kr, kb = 0.299, 0.114
	case int(BT2020):
		kr, kb = 0.2627, 0.0593
	default:
		kr, kb = 0.2126, 0.0722
	}
	kg := 1 - kr - kb
	full := color.full()
	yScale, cScale := 255.0/219.0, 255.0/224.0
	if full {
		yScale, cScale = 1, 1
	}
	fixed := func(v float64) int32 { return int32(math.Round(v * 65536)) }
	c := &nv12Converter{
		w: w, h: h, yStride: yStride, uvStride: uvStride,
		yScale: fixed(yScale),
		crR:    fixed(2 * (1 - kr) * cScale),
		cbB:    fixed(2 * (1 - kb) * cScale),
		crG:    fixed(2 * kr * (1 - kr) / kg * cScale),
		cbG:    fixed(2 * kb * (1 - kb) / kg * cScale),
		full:   full,
		col0:   make([]int32, w),
		col1:   make([]int32, w),
		tx:     make([]int32, w),
		omtx:   make([]int32, w),
	}
	cw := (w + 1) / 2
	for x := range w {
		// The chroma sample's center is at (2i+1)/2 in luma pixels.
		fx := (float64(x)+0.5)/2 - 0.5
		i := int(math.Floor(fx))
		t := int32(math.Round((fx - float64(i)) * 256))
		c.col0[x] = int32(2 * clampIndex(i, cw))
		c.col1[x] = int32(2 * clampIndex(i+1, cw))
		c.tx[x] = t
		c.omtx[x] = 256 - t
	}
	return c
}

func clampIndex(i, n int) int {
	if i < 0 {
		return 0
	}
	if i >= n {
		return n - 1
	}
	return i
}

// convertRows converts the luma rows [y0, y1) into dst (row stride 4*w).
func (c *nv12Converter) convertRows(dst, y, uv []byte, y0, y1 int) {
	ch := (c.h + 1) / 2
	w := c.w
	rowBytes := 4 * w
	yBias := int32(0)
	if !c.full {
		yBias = 16
	}
	for row := y0; row < y1; row++ {
		// The chroma sample's center is at (2i+1)/2 in luma pixels.
		fy := (float64(row)+0.5)/2 - 0.5
		cy0 := int(math.Floor(fy))
		ty := int32(math.Round((fy - float64(cy0)) * 256))
		omty := 256 - ty
		uv0 := uv[clampIndex(cy0, ch)*c.uvStride:]
		uv1 := uv[clampIndex(cy0+1, ch)*c.uvStride:]
		ys := y[row*c.yStride:]
		out := dst[row*rowBytes : row*rowBytes+rowBytes]
		for x := 0; x < w; x++ {
			o0, o1 := c.col0[x], c.col1[x]
			tx, omtx := c.tx[x], c.omtx[x]
			cbLo := int32(uv0[o0])*omtx + int32(uv0[o1])*tx
			crLo := int32(uv0[o0+1])*omtx + int32(uv0[o1+1])*tx
			cbHi := int32(uv1[o0])*omtx + int32(uv1[o1])*tx
			crHi := int32(uv1[o0+1])*omtx + int32(uv1[o1+1])*tx
			cb := (cbLo*omty+cbHi*ty+32768)>>16 - 128
			cr := (crLo*omty+crHi*ty+32768)>>16 - 128
			yy := int32(ys[x]) - yBias
			base := c.yScale * yy
			r := (base + c.crR*cr + 32768) >> 16
			g := (base - c.crG*cr - c.cbG*cb + 32768) >> 16
			b := (base + c.cbB*cb + 32768) >> 16
			o := out[4*x:]
			o[0] = clamp8(r)
			o[1] = clamp8(g)
			o[2] = clamp8(b)
			o[3] = 255
		}
	}
}

// clamp8 converts a 0..255 channel to a byte, clamped.
func clamp8(v int32) byte {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return byte(v)
}

// NV12ToRGBA converts a w×h NV12 picture into opaque RGBA in dst (row stride
// 4*w), growing it when it lacks room, and returns it. y holds the luma plane
// (h rows of yStride bytes, w used) and uv the CbCr plane (ceil(h/2) rows of
// uvStride bytes, 2*ceil(w/2) used). Chroma is interpolated bilinearly
// between samples centered between luma pixels and clamped at the edges, the
// same conversion the renderers' shaders run. Large pictures are converted in
// parallel row bands.
func NV12ToRGBA(dst, y, uv []byte, w, h, yStride, uvStride int, color Color) []byte {
	if w <= 0 || h <= 0 {
		return dst[:0]
	}
	need := 4 * w * h
	if cap(dst) < need {
		dst = make([]byte, need)
	}
	dst = dst[:need]
	c := newNV12Converter(w, h, yStride, uvStride, color)
	workers := runtime.GOMAXPROCS(0)
	if w*h < 128*1024 || workers <= 1 {
		c.convertRows(dst, y, uv, 0, h)
		return dst
	}
	if workers > h {
		workers = h
	}
	per := (h + workers - 1) / workers
	done := make(chan struct{}, workers)
	n := 0
	for y0 := 0; y0 < h; y0 += per {
		y1 := min(y0+per, h)
		n++
		go func(y0, y1 int) {
			c.convertRows(dst, y, uv, y0, y1)
			done <- struct{}{}
		}(y0, y1)
	}
	for range n {
		<-done
	}
	return dst
}
