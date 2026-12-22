package yuv

import (
	"bytes"
	"testing"
)

func solidNV12(w, h int, yv, cb, cr byte) (y, uv []byte, yStride, uvStride int) {
	ch := (h + 1) / 2
	yStride = (w + 1) &^ 1
	uvStride = yStride
	y = make([]byte, yStride*h)
	for i := range y {
		y[i] = yv
	}
	uv = make([]byte, uvStride*ch)
	for i := 0; i < len(uv); i += 2 {
		uv[i], uv[i+1] = cb, cr
	}
	return
}

func TestNV12ToRGBAKnownColors(t *testing.T) {
	cases := []struct {
		name      string
		y, cb, cr byte
		color     Color
		wantR     byte
		wantG     byte
		wantB     byte
	}{
		{"limited black", 16, 128, 128, BT601, 0, 0, 0},
		{"limited white", 235, 128, 128, BT709, 255, 255, 255},
		{"full black", 0, 128, 128, BT709 | FullRange, 0, 0, 0},
		{"full white", 255, 128, 128, BT709 | FullRange, 255, 255, 255},
		{"limited gray 126", 126, 128, 128, BT601, 128, 128, 128},
		{"limited red-ish 601", 126, 128, 240, BT601, 255, 37, 128},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			y, uv, ys, uvs := solidNV12(8, 6, tc.y, tc.cb, tc.cr)
			dst := NV12ToRGBA(nil, y, uv, 8, 6, ys, uvs, tc.color)
			if len(dst) != 8*6*4 {
				t.Fatalf("len(dst) = %d, want %d", len(dst), 8*6*4)
			}
			for i := 0; i < len(dst); i += 4 {
				if dst[i+3] != 255 {
					t.Fatalf("alpha = %d, want 255", dst[i+3])
				}
				if absDiff(dst[i], tc.wantR) > 1 || absDiff(dst[i+1], tc.wantG) > 1 || absDiff(dst[i+2], tc.wantB) > 1 {
					t.Fatalf("pixel %d = (%d,%d,%d), want (%d,%d,%d)", i/4, dst[i], dst[i+1], dst[i+2], tc.wantR, tc.wantG, tc.wantB)
				}
			}
		})
	}
}

func absDiff(a, b byte) int {
	if a > b {
		return int(a - b)
	}
	return int(b - a)
}

// TestNV12ToRGBAStridesAndPadding verifies that the converter honours padded
// plane strides and leaves the padding between rows untouched.
func TestNV12ToRGBAStridesAndPadding(t *testing.T) {
	const w, h, pad = 7, 5, 5
	cw, ch := (w+1)/2, (h+1)/2
	yStride := w + pad
	uvStride := 2*cw + pad
	if uvStride%2 == 0 {
		uvStride++ // odd UV stride is legal for the converter
	}
	y := make([]byte, yStride*h)
	uv := make([]byte, uvStride*ch)
	for row := 0; row < h; row++ {
		for x := 0; x < w; x++ {
			y[row*yStride+x] = byte(40 + row*17 + x*9)
		}
		for x := w; x < yStride; x++ {
			y[row*yStride+x] = 0xEE
		}
	}
	for row := 0; row < ch; row++ {
		for x := 0; x < 2*cw; x++ {
			uv[row*uvStride+x] = byte(90 + row*31 + x*13)
		}
		for x := 2 * cw; x < uvStride; x++ {
			uv[row*uvStride+x] = 0xDD
		}
	}
	// Tight planes with the same visible samples must convert identically.
	ty := make([]byte, w*h)
	tuv := make([]byte, 2*cw*ch)
	for row := 0; row < h; row++ {
		copy(ty[row*w:], y[row*yStride:row*yStride+w])
	}
	for row := 0; row < ch; row++ {
		copy(tuv[row*2*cw:], uv[row*uvStride:row*uvStride+2*cw])
	}
	got := NV12ToRGBA(nil, y, uv, w, h, yStride, uvStride, BT709)
	want := NV12ToRGBA(nil, ty, tuv, w, h, w, 2*cw, BT709)
	if !bytes.Equal(got, want) {
		t.Fatal("padded planes converted differently from tight planes")
	}
	for row := 0; row < h; row++ {
		for x := w; x < yStride; x++ {
			if y[row*yStride+x] != 0xEE {
				t.Fatalf("luma padding overwritten at row %d", row)
			}
		}
	}
	for row := 0; row < ch; row++ {
		for x := 2 * cw; x < uvStride; x++ {
			if uv[row*uvStride+x] != 0xDD {
				t.Fatalf("chroma padding overwritten at row %d", row)
			}
		}
	}
}

// TestNV12ToRGBAParallelMatchesSerial checks that the parallel band path on a
// large picture produces exactly the pixels of a row-by-row conversion.
func TestNV12ToRGBAParallelMatchesSerial(t *testing.T) {
	const w, h = 640, 360 // 230k pixels: above the parallel threshold
	y, uv, ys, uvs := solidNV12(w, h, 0, 128, 128)
	for row := 0; row < h; row++ {
		for x := 0; x < w; x++ {
			y[row*ys+x] = byte((row*3 + x*5) % 256)
		}
	}
	for i := 0; i < len(uv); i += 2 {
		uv[i] = byte((i * 7) % 256)
		uv[i+1] = byte((i * 13) % 256)
	}
	got := NV12ToRGBA(nil, y, uv, w, h, ys, uvs, BT709)
	serial := make([]byte, 4*w*h)
	c := newNV12Converter(w, h, ys, uvs, BT709)
	c.convertRows(serial, y, uv, 0, h)
	if !bytes.Equal(got, serial) {
		t.Fatal("parallel conversion differs from serial")
	}
	// Reusing a caller buffer must overwrite it completely.
	reuse := make([]byte, 4*w*h)
	for i := range reuse {
		reuse[i] = 0xAB
	}
	again := NV12ToRGBA(reuse, y, uv, w, h, ys, uvs, BT709)
	if &again[0] != &reuse[0] || !bytes.Equal(again, serial) {
		t.Fatal("reused destination was not filled in place")
	}
}

func BenchmarkNV12ToRGBA4K(b *testing.B) {
	const w, h = 3840, 1768
	y, uv, ys, uvs := solidNV12(w, h, 100, 140, 120)
	dst := make([]byte, 4*w*h)
	b.SetBytes(int64(len(dst)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		NV12ToRGBA(dst, y, uv, w, h, ys, uvs, BT709)
	}
}
