package main

import (
	"bytes"
	"image"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/yuv"
	"github.com/egoist/mygo/ui"
)

func solidNV12Frame(w, h int, yv, cb, cr byte, color yuv.Color) *NV12Frame {
	yStride := (w + 1) &^ 1
	ch := (h + 1) / 2
	y := make([]byte, yStride*h)
	for i := range y {
		y[i] = yv
	}
	uv := make([]byte, yStride*ch)
	for i := 0; i < len(uv); i += 2 {
		uv[i], uv[i+1] = cb, cr
	}
	return &NV12Frame{
		Width: w, Height: h,
		Y: y, UV: uv,
		YStride: yStride, UVStride: yStride,
		Color: color,
	}
}

func nearByte(got, want byte, tol int) bool {
	d := int(got) - int(want)
	if d < 0 {
		d = -d
	}
	return d <= tol
}

// TestPresentVideoNV12DefaultColorAndSharp verifies the NV12 presentation
// path: the bitmap takes the planes through UpdateYUV (so the GPU converts
// them while sampling), mygo rasterises them to the colour the pure-Go
// conversion predicts, sharp sampling rebuilds the bitmap from the held
// YUV picture, and leaving sharp keeps showing the picture.
func TestPresentVideoNV12DefaultColorAndSharp(t *testing.T) {
	a := newVideoTestApp("medium")
	f := solidNV12Frame(64, 32, 126, 128, 240, yuv.BT601)
	a.presentVideoNV12(f)
	if a.videoYUV == nil {
		t.Fatal("NV12 frame was not presented as a YUV picture")
	}
	if a.videoPicture != nil {
		t.Fatal("NV12 frame also set an RGBA picture")
	}
	if w, h := a.bitmap.Size(); w != 64 || h != 32 {
		t.Fatalf("bitmap size = %dx%d, want 64x32", w, h)
	}
	if got := a.videoYUV; got.Format != ui.NV12 || got.Width != 64 || got.Height != 32 || got.Matrix != ui.BT601 || got.FullRange {
		t.Fatalf("YUVImage = %+v", got)
	}
	if &a.videoYUV.Planes[0][0] != &f.Y[0] || &a.videoYUV.Planes[1][0] != &f.UV[0] {
		t.Fatal("bitmap does not share the frame's planes zero-copy")
	}

	want := yuv.NV12ToRGBA(nil, f.Y, f.UV, f.Width, f.Height, f.YStride, f.UVStride, f.Color)
	render := func() *image.RGBA {
		view := ui.NewTester(func(c *ui.Context) {
			ui.Box(c).Fill().Draw(func(p *ui.Painter, r ui.Rect) {
				p.ImageRegion(a.bitmap, ui.Rect{}, r, ui.ImageOptions{})
			})
		}, 64, 32)
		return view.Image()
	}
	checkPixel := func(stage string) {
		t.Helper()
		got := render().RGBAAt(32, 16)
		off := (16*64 + 32) * 4
		if !nearByte(got.R, want[off], 2) || !nearByte(got.G, want[off+1], 2) || !nearByte(got.B, want[off+2], 2) || got.A != 255 {
			t.Fatalf("%s: center pixel = %v, want RGBA(%d,%d,%d,255)", stage, got, want[off], want[off+1], want[off+2])
		}
	}
	checkPixel("smooth")

	// Switching to sharp rebuilds the bitmap from the held YUV picture.
	a.prefs.FilterQuality = "none"
	if !a.applySamplingMode() {
		t.Fatal("switching to sharp did not replace the bitmap")
	}
	if !a.videoSharp || a.videoYUV == nil {
		t.Fatal("sharp mode lost the YUV picture")
	}
	if w, h := a.bitmap.Size(); w != 64 || h != 32 {
		t.Fatalf("sharp bitmap size = %dx%d, want 64x32", w, h)
	}
	checkPixel("sharp")

	// And back to smooth.
	a.prefs.FilterQuality = "high"
	if !a.applySamplingMode() {
		t.Fatal("switching back to smooth did not replace the bitmap")
	}
	if a.videoSharp || a.videoYUV == nil {
		t.Fatal("smooth mode lost the YUV picture")
	}
	checkPixel("smooth again")

	// A later NV12 frame replaces the picture on the same bitmap.
	next := solidNV12Frame(64, 32, 235, 128, 128, yuv.BT601)
	a.presentVideoNV12(next)
	if a.videoYUV.Planes[0][0] != 235 {
		t.Fatal("new NV12 frame was not adopted")
	}
	if got := render().RGBAAt(32, 16); got.R < 253 || got.G < 253 || got.B < 253 {
		t.Fatalf("white frame center = %v", got)
	}
}

// TestPresentVideoNV12ColorAdjustFallback checks that an adjusted brightness,
// contrast or saturation converts the NV12 frame to RGBA and adjusts it, and
// that returning to default settings presents the planes zero-copy again.
func TestPresentVideoNV12ColorAdjustFallback(t *testing.T) {
	a := newVideoTestApp("medium")
	f := solidNV12Frame(16, 8, 126, 128, 128, yuv.BT601)
	base := yuv.NV12ToRGBA(nil, f.Y, f.UV, f.Width, f.Height, f.YStride, f.UVStride, f.Color)

	a.prefs.Brightness = 0.2
	a.presentVideoNV12(f)
	if a.videoYUV != nil {
		t.Fatal("adjusted frame stayed on the zero-copy YUV path")
	}
	adjusted, ok := a.videoPicture.(*image.RGBA)
	if !ok || adjusted == nil {
		t.Fatal("adjusted NV12 frame did not become an RGBA picture")
	}
	if len(a.colorBuf) == 0 {
		t.Fatal("scratch buffer was not kept for the adjusted frame")
	}
	// The fused conversion must match converting to RGBA and adjusting it.
	want := adjustColorImage(make([]byte, len(base)), &image.RGBA{Pix: base, Stride: f.Width * 4, Rect: image.Rect(0, 0, f.Width, f.Height)}, newColorCoeffs(0.2, 1, 1))
	if !bytes.Equal(adjusted.Pix, want.Pix) {
		t.Fatal("fused NV12 colour adjustment differs from the two-pass result")
	}
	if adjusted.Pix[0] <= base[0] || adjusted.Pix[0] > base[0]+52 {
		t.Fatalf("brightness +0.2: red = %d, base = %d, want about %d", adjusted.Pix[0], base[0], base[0]+51)
	}
	if w, h := a.bitmap.Size(); w != 16 || h != 8 {
		t.Fatalf("bitmap size = %dx%d, want 16x8", w, h)
	}

	// Back to default: zero-copy planes again, scratch buffers released.
	a.prefs.Brightness = 0
	a.presentVideoNV12(f)
	if a.videoYUV == nil || a.videoPicture != nil {
		t.Fatal("returning to default prefs did not present the NV12 planes")
	}
	if a.colorBuf != nil {
		t.Fatal("colour scratch buffer kept after returning to default prefs")
	}

	// Clearing forgets both kinds of picture and the scratch buffers.
	a.prefs.Brightness = 0.2
	a.presentVideoNV12(f)
	a.clearVideoPicture()
	if a.videoYUV != nil || a.videoPicture != nil || a.colorBuf != nil {
		t.Fatal("clearVideoPicture kept picture state")
	}
}

func TestYUVMatrixOf(t *testing.T) {
	cases := []struct {
		in   yuv.Color
		want ui.YUVMatrix
		full bool
	}{
		{yuv.BT601, ui.BT601, false},
		{yuv.BT709, ui.BT709, false},
		{yuv.BT2020 | yuv.FullRange, ui.BT2020, true},
		{yuv.BT709 | yuv.FullRange, ui.BT709, true},
		{yuv.Color(0x7f), ui.BT709, false}, // unknown matrix falls back to BT.709
	}
	for _, tc := range cases {
		m, full := yuvMatrixOf(tc.in)
		if m != tc.want || full != tc.full {
			t.Errorf("yuvMatrixOf(%#x) = (%d, %v), want (%d, %v)", tc.in, m, full, tc.want, tc.full)
		}
	}
}
