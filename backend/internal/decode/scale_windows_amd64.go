package decode

import (
	"runtime"
	"unsafe"

	"github.com/Miku0139oao/MirrPane/backend/internal/yuv"
)

const (
	// parallelScaleMinPixels is the picture size from which RGBA conversion is
	// split into horizontal bands across goroutines. Below it the goroutine
	// hand-off costs more than the single swscale pass.
	parallelScaleMinPixels = 1280 * 720
	// parallelScaleMaxBands caps the band count so the per-band context setup
	// stays negligible next to the conversion.
	parallelScaleMaxBands = 8
)

// bandScalers holds one swscale context per horizontal band of the current
// picture. Each band is a complete small image (the source and destination
// plane pointers offset to the band's first row), so the contexts are
// independent and convert concurrently. Only 1:1 NV12/YUV420P → RGBA
// conversion is split: with no rescaling every output row depends on its own
// source row alone, so the bands produce the same pixels as one full-picture
// pass. A 4K picture converts in about 12 ms single-threaded; across eight
// bands that is a few milliseconds, which keeps the frame sink well inside
// the 29 ms period of a 34 fps landscape stream.
type bandScalers struct {
	width, height int
	bands         int
	format        int32
	flags         int32
	matrix, full  int32
	starts        []int // first source row of each band
	counts        []int // rows in each band
	scalers       []uintptr
	ok            []bool // per-band result of the last conversion, one slot per band
}

// releaseBandScalers frees the cached band contexts. The caller must ensure no
// conversion is running.
func (d *Decoder) releaseBandScalers() {
	if d.bands == nil {
		return
	}
	for _, sc := range d.bands.scalers {
		if sc != 0 {
			d.ff.scaleFree(sc)
		}
	}
	d.bands = nil
}

// bandPlan splits a height into consecutive bands of even row counts (so the
// 4:2:0 chroma planes split cleanly), at most want bands.
func bandPlan(height, want int) (starts, counts []int) {
	if want < 1 {
		want = 1
	}
	rows := (height / want) &^ 1
	if rows < 2 {
		rows = 2
	}
	for y := 0; y < height; y += rows {
		n := rows
		if y+n > height {
			n = height - y
		}
		starts = append(starts, y)
		counts = append(counts, n)
	}
	return starts, counts
}

// scaleBands converts a 1:1 NV12 or YUV420P picture to RGBA in horizontal
// bands across goroutines. It reports whether it handled the picture; false
// leaves it to the single-context path.
func (d *Decoder) scaleBands(src *avFrame, dst []byte, dstStride int, flags, matrix, full int32, coeff *int32) bool {
	return d.scaleBandsPlanes(src.Format,
		[4]*byte{src.Data[0], src.Data[1], src.Data[2], src.Data[3]},
		[4]int32{src.LineSize[0], src.LineSize[1], src.LineSize[2], src.LineSize[3]},
		int(src.Width), int(src.Height), dst, dstStride, flags, matrix, full, coeff)
}

// scaleBandsPlanes is scaleBands over planes given directly as pointers and
// row strides, for pictures in memory that are not in an avFrame (an NV12
// slot converted for a second consumer).
func (d *Decoder) scaleBandsPlanes(format int32, data [4]*byte, lines [4]int32, w, h int, dst []byte, dstStride int, flags, matrix, full int32, coeff *int32) bool {
	if flags != scalePoint {
		return false // bilinear/bicubic scaling keeps the single-context path
	}
	if format != pixelNV12 && format != pixelYUV420P {
		return false
	}
	if w < 16 || h < 4 || w%2 != 0 || h%2 != 0 {
		return false
	}
	bands := d.forceBands
	if bands <= 0 {
		if w*h < parallelScaleMinPixels {
			return false
		}
		bands = runtime.GOMAXPROCS(0)
		if bands > parallelScaleMaxBands {
			bands = parallelScaleMaxBands
		}
	}
	if bands > h/2 {
		bands = h / 2
	}
	if bands < 2 {
		return false
	}
	bs := d.bands
	if bs == nil || bs.width != w || bs.height != h || bs.bands != bands ||
		bs.format != format || bs.flags != flags || bs.matrix != matrix || bs.full != full {
		d.releaseBandScalers()
		bs = &bandScalers{width: w, height: h, bands: bands, format: format, flags: flags, matrix: matrix, full: full}
		bs.starts, bs.counts = bandPlan(h, bands)
		bs.scalers = make([]uintptr, len(bs.starts))
		bs.ok = make([]bool, len(bs.starts))
		for i, rows := range bs.counts {
			sc := d.ff.scaleContext(0, int32(w), int32(rows), format, int32(w), int32(rows), pixelRGBA, flags, 0, 0, 0)
			if sc == 0 {
				d.bands = bs
				d.releaseBandScalers()
				return false
			}
			bs.scalers[i] = sc
			if ret := d.ff.scaleColorspace(sc, coeff, full, coeff, 1, 0, 1<<16, 1<<16); ret < 0 {
				d.bands = bs
				d.releaseBandScalers()
				return false
			}
		}
		d.bands = bs
	}
	// Bands run on yuv's persistent worker pool instead of spawning fresh
	// goroutines for every frame, and the per-band results reuse the slice
	// cached with the scalers.
	yuv.Parallel(len(bs.starts), func(i int) {
		y0, rows := bs.starts[i], bs.counts[i]
		var sp [4]*byte
		sp[0] = (*byte)(unsafe.Add(unsafe.Pointer(data[0]), uintptr(y0)*uintptr(lines[0])))
		sp[1] = (*byte)(unsafe.Add(unsafe.Pointer(data[1]), uintptr(y0/2)*uintptr(lines[1])))
		if format == pixelYUV420P {
			sp[2] = (*byte)(unsafe.Add(unsafe.Pointer(data[2]), uintptr(y0/2)*uintptr(lines[2])))
		}
		sl := lines
		dp := [4]*byte{&dst[y0*dstStride]}
		dl := [4]int32{int32(dstStride)}
		bs.ok[i] = d.ff.scale(bs.scalers[i], &sp[0], &sl[0], 0, int32(rows), &dp[0], &dl[0]) == int32(rows)
	})
	runtime.KeepAlive(dst)
	for _, good := range bs.ok {
		if !good {
			return false
		}
	}
	return true
}
