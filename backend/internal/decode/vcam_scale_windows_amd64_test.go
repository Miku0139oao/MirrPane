package decode

import (
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/obsfeed"
	"github.com/Miku0139oao/MirrPane/backend/internal/yuv"
)

// fillNV12 fills a w x h NV12 plane pair (given strides) with one solid
// studio-range colour.
func fillNV12(y, uv []byte, w, h, yStride, uvStride int, yv, u, v byte) {
	for r := 0; r < h; r++ {
		row := y[r*yStride : r*yStride+w]
		for i := range row {
			row[i] = yv
		}
	}
	for r := 0; r < h/2; r++ {
		row := uv[r*uvStride : r*uvStride+w]
		for i := 0; i < w; i += 2 {
			row[i] = u
			row[i+1] = v
		}
	}
}

func near(t *testing.T, what string, got, want, tol int) {
	t.Helper()
	d := got - want
	if d < 0 {
		d = -d
	}
	if d > tol {
		t.Errorf("%s = %d, want %d (±%d)", what, got, want, tol)
	}
}

// ScaleNV12Planes scales and letterboxes a studio-range BT.709 picture the way
// the virtual camera expects: the 4x4 red source fits 36x36 at x=14 in a
// 64x36 frame, the bars are studio black (Y 16, UV 128) and the picture keeps
// red's BT.709 studio values (Y 63, U 102, V 240).
func TestScaleNV12PlanesLetterbox(t *testing.T) {
	d, err := NewDecoder()
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	defer d.Close()

	const sw, sh = 4, 4
	srcY := make([]byte, sw*sh)
	srcUV := make([]byte, sw*sh/2)
	fillNV12(srcY, srcUV, sw, sh, sw, sw, 63, 102, 240)

	const dw, dh = 64, 36
	dst := make([]byte, dw*dh*3/2)
	fit := obsfeed.FitRect(sw, sh, dw, dh)
	if fit != (obsfeed.Rect{X: 14, Y: 0, W: 36, H: 36}) {
		t.Fatalf("FitRect(4,4 -> 64,36) = %+v", fit)
	}
	if _, err := d.ScaleNV12Planes(dst, dw, dh, fit.X, fit.Y, fit.W, fit.H, srcY, srcUV, sw, sh, sw, sw, yuv.BT709); err != nil {
		t.Fatalf("ScaleNV12Planes: %v", err)
	}
	yv := func(x, y int) int { return int(dst[y*dw+x]) }
	uv := func(x, y int) (int, int) {
		base := dw*dh + (y/2)*dw + (x &^ 1)
		return int(dst[base]), int(dst[base+1])
	}
	near(t, "centre Y", yv(32, 18), 63, 2)
	u, v := uv(32, 18)
	near(t, "centre U", u, 102, 2)
	near(t, "centre V", v, 240, 2)
	for _, p := range [][2]int{{5, 18}, {60, 18}, {5, 0}, {60, 35}} {
		if got := yv(p[0], p[1]); got != 16 {
			t.Errorf("letterbox Y at %v = %d, want 16", p, got)
		}
	}
	for _, p := range [][2]int{{4, 18}, {60, 18}, {0, 0}, {62, 34}} {
		u, v := uv(p[0], p[1])
		if u != 128 || v != 128 {
			t.Errorf("letterbox UV at %v = %d,%d, want 128,128", p, u, v)
		}
	}
	// Every pixel inside the fit rect is red, every chroma pair outside is
	// neutral: the picture really covers the fit rect only.
	for y := 0; y < dh; y++ {
		for x := 0; x < dw; x++ {
			in := x >= fit.X && x < fit.X+fit.W && y >= fit.Y && y < fit.Y+fit.H
			got := yv(x, y)
			if in {
				near(t, "picture Y", got, 63, 2)
			} else if got != 16 {
				t.Fatalf("outside fit rect at %d,%d: Y=%d, want 16", x, y, got)
			}
		}
	}
}

// A BT.709 studio NV12 source at the destination size is copied plane for
// plane, reading the source rows at their padded strides.
func TestScaleNV12PlanesCopy(t *testing.T) {
	d, err := NewDecoder()
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	defer d.Close()
	const w, h = 8, 6
	const yStride, uvStride = 16, 16
	srcY := make([]byte, yStride*h)
	srcUV := make([]byte, uvStride*h/2)
	for i := range srcY {
		srcY[i] = byte(i*7 + 3)
	}
	for i := range srcUV {
		srcUV[i] = byte(i*11 + 5)
	}
	dst := make([]byte, w*h*3/2)
	if _, err := d.ScaleNV12Planes(dst, w, h, 0, 0, w, h, srcY, srcUV, w, h, yStride, uvStride, yuv.BT709); err != nil {
		t.Fatalf("ScaleNV12Planes: %v", err)
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			if dst[y*w+x] != srcY[y*yStride+x] {
				t.Fatalf("luma %d,%d = %d, want %d", x, y, dst[y*w+x], srcY[y*yStride+x])
			}
		}
	}
	for y := 0; y < h/2; y++ {
		for x := 0; x < w; x++ {
			got := dst[w*h+y*w+x]
			want := srcUV[y*uvStride+x]
			if got != want {
				t.Fatalf("chroma %d,%d = %d, want %d", x, y, got, want)
			}
		}
	}
}

// Scaling down keeps the colour and fills only the fit rect: a 64x36 red
// picture into 16x8 fits 14x8 at x=0, leaving a two-pixel black column.
func TestScaleNV12PlanesDownscale(t *testing.T) {
	d, err := NewDecoder()
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	defer d.Close()
	const sw, sh = 64, 36
	srcY := make([]byte, sw*sh)
	srcUV := make([]byte, sw*sh/2)
	fillNV12(srcY, srcUV, sw, sh, sw, sw, 63, 102, 240)
	const dw, dh = 16, 8
	fit := obsfeed.FitRect(sw, sh, dw, dh)
	if fit != (obsfeed.Rect{X: 0, Y: 0, W: 14, H: 8}) {
		t.Fatalf("FitRect(64,36 -> 16,8) = %+v", fit)
	}
	dst := make([]byte, dw*dh*3/2)
	if _, err := d.ScaleNV12Planes(dst, dw, dh, fit.X, fit.Y, fit.W, fit.H, srcY, srcUV, sw, sh, sw, sw, yuv.BT709); err != nil {
		t.Fatalf("ScaleNV12Planes: %v", err)
	}
	for y := 0; y < dh; y++ {
		for x := 0; x < fit.W; x++ {
			near(t, "picture Y", int(dst[y*dw+x]), 63, 2)
		}
		for x := fit.W; x < dw; x++ {
			if got := dst[y*dw+x]; got != 16 {
				t.Fatalf("bar at %d,%d: Y=%d, want 16", x, y, got)
			}
		}
	}
	base := dw * dh
	for y := 0; y < dh/2; y++ {
		for x := 0; x < fit.W; x += 2 {
			near(t, "picture U", int(dst[base+y*dw+x]), 102, 2)
			near(t, "picture V", int(dst[base+y*dw+x+1]), 240, 2)
		}
		// The last chroma pair (x=14) is entirely outside the fit rect.
		if dst[base+y*dw+14] != 128 || dst[base+y*dw+15] != 128 {
			t.Fatalf("chroma bar row %d = %d,%d, want 128,128", y, dst[base+y*dw+14], dst[base+y*dw+15])
		}
	}
}

// The output is always BT.709 studio range: a BT.601 studio source and a
// full-range source are converted, not copied.
func TestScaleNV12PlanesColorSpace(t *testing.T) {
	d, err := NewDecoder()
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	defer d.Close()

	// BT.601 studio red is Y 81, U 90, V 240; BT.709 studio red is 63, 102, 240.
	const w, h = 16, 16
	srcY := make([]byte, w*h)
	srcUV := make([]byte, w*h/2)
	fillNV12(srcY, srcUV, w, h, w, w, 81, 90, 240)
	dst := make([]byte, w*h*3/2)
	if _, err := d.ScaleNV12Planes(dst, w, h, 0, 0, w, h, srcY, srcUV, w, h, w, w, yuv.BT601); err != nil {
		t.Fatalf("ScaleNV12Planes BT.601: %v", err)
	}
	near(t, "BT.601 red -> BT.709 Y", int(dst[0]), 63, 3)
	near(t, "BT.601 red -> BT.709 U", int(dst[w*h]), 102, 3)
	near(t, "BT.601 red -> BT.709 V", int(dst[w*h+1]), 240, 3)

	// Full-range neutral grey 128 is studio-range grey ~126 with neutral chroma.
	fillNV12(srcY, srcUV, w, h, w, w, 128, 128, 128)
	if _, err := d.ScaleNV12Planes(dst, w, h, 0, 0, w, h, srcY, srcUV, w, h, w, w, yuv.BT709|yuv.FullRange); err != nil {
		t.Fatalf("ScaleNV12Planes full range: %v", err)
	}
	near(t, "full-range grey -> studio Y", int(dst[0]), 126, 3)
	near(t, "full-range grey -> studio U", int(dst[w*h]), 128, 2)
	near(t, "full-range grey -> studio V", int(dst[w*h+1]), 128, 2)

	// A full-range planar YUVJ420P source (the software decoder's layout for
	// JPEG-range streams) goes straight to swscale: neutral grey 128 becomes
	// studio ~126 in one conversion, not two.
	planeY := make([]byte, w*h)
	planeU := make([]byte, w*h/4)
	planeV := make([]byte, w*h/4)
	for i := range planeY {
		planeY[i] = 128
	}
	for i := range planeU {
		planeU[i] = 128
		planeV[i] = 128
	}
	data := [4]*byte{&planeY[0], &planeU[0], &planeV[0], nil}
	lines := [4]int32{w, w / 2, w / 2, 0}
	if _, err := d.scaleNV12Planes(dst, w, h, 0, 0, w, h, pixelYUVJ420P, data, lines, w, h, yuv.BT709|yuv.FullRange); err != nil {
		t.Fatalf("scaleNV12Planes YUVJ420P: %v", err)
	}
	near(t, "YUVJ420P full-range grey -> studio Y", int(dst[0]), 126, 3)
	near(t, "YUVJ420P full-range grey -> studio U", int(dst[w*h]), 128, 2)
	near(t, "YUVJ420P full-range grey -> studio V", int(dst[w*h+1]), 128, 2)
}

// A reused destination still has the previous frame's pixels in its bars; the
// letterbox fill must repaint every bar (left/right in a wide destination,
// top/bottom in a tall one; luma and chroma) with studio black.
func TestScaleNV12PlanesRepaintsDirtyLetterbox(t *testing.T) {
	d, err := NewDecoder()
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	defer d.Close()
	const sw, sh = 4, 4
	srcY := make([]byte, sw*sh)
	srcUV := make([]byte, sw*sh/2)
	fillNV12(srcY, srcUV, sw, sh, sw, sw, 63, 102, 240)
	check := func(name string, got, want byte) {
		t.Helper()
		if got != want {
			t.Fatalf("%s = %d, want %d", name, got, want)
		}
	}

	// Wide destination: 4x4 -> 64x36 fits 36x36 at x=14, so the bars sit left
	// and right of the picture.
	const wideW, wideH = 64, 36
	wide := make([]byte, wideW*wideH*3/2)
	for i := range wide {
		wide[i] = 0xAA
	}
	wideFit := obsfeed.FitRect(sw, sh, wideW, wideH)
	if wideFit != (obsfeed.Rect{X: 14, Y: 0, W: 36, H: 36}) {
		t.Fatalf("FitRect(4,4 -> 64,36) = %+v", wideFit)
	}
	if _, err := d.ScaleNV12Planes(wide, wideW, wideH, wideFit.X, wideFit.Y, wideFit.W, wideFit.H, srcY, srcUV, sw, sh, sw, sw, yuv.BT709); err != nil {
		t.Fatalf("ScaleNV12Planes wide: %v", err)
	}
	check("wide left luma bar", wide[10*wideW+0], 16)
	check("wide right luma bar", wide[10*wideW+wideW-1], 16)
	near(t, "wide picture Y", int(wide[18*wideW+32]), 63, 3)
	wideBase := wideW * wideH
	check("wide left chroma bar", wide[wideBase+5*wideW+0], 128)
	check("wide right chroma bar", wide[wideBase+5*wideW+wideW-1], 128)

	// Tall destination: 4x4 -> 32x64 fits 32x32 at y=16, so the bars sit
	// above and below the picture.
	const tallW, tallH = 32, 64
	tall := make([]byte, tallW*tallH*3/2)
	for i := range tall {
		tall[i] = 0xAA
	}
	tallFit := obsfeed.FitRect(sw, sh, tallW, tallH)
	if tallFit != (obsfeed.Rect{X: 0, Y: 16, W: 32, H: 32}) {
		t.Fatalf("FitRect(4,4 -> 32,64) = %+v", tallFit)
	}
	if _, err := d.ScaleNV12Planes(tall, tallW, tallH, tallFit.X, tallFit.Y, tallFit.W, tallFit.H, srcY, srcUV, sw, sh, sw, sw, yuv.BT709); err != nil {
		t.Fatalf("ScaleNV12Planes tall: %v", err)
	}
	check("tall top luma bar", tall[2*tallW+10], 16)
	check("tall bottom luma bar", tall[62*tallW+10], 16)
	near(t, "tall picture Y", int(tall[32*tallW+16]), 63, 3)
	tallBase := tallW * tallH
	check("tall top chroma bar", tall[tallBase+3*tallW+3], 128)
	check("tall bottom chroma bar", tall[tallBase+31*tallW+3], 128)
}

// Invalid requests are contract errors, not hardware faults.
func TestScaleNV12PlanesRejectsBadArguments(t *testing.T) {
	d, err := NewDecoder()
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	defer d.Close()
	srcY := make([]byte, 8*8)
	srcUV := make([]byte, 8*4)
	dst := make([]byte, 8*8*3/2)
	if _, err := d.ScaleNV12Planes(dst[:10], 8, 8, 0, 0, 8, 8, srcY, srcUV, 8, 8, 8, 8, yuv.BT709); err == nil {
		t.Error("short destination accepted")
	}
	if _, err := d.ScaleNV12Planes(dst, 7, 8, 0, 0, 6, 8, srcY, srcUV, 8, 8, 8, 8, yuv.BT709); err == nil {
		t.Error("odd destination width accepted")
	}
	if _, err := d.ScaleNV12Planes(dst, 8, 8, 2, 0, 8, 8, srcY, srcUV, 8, 8, 8, 8, yuv.BT709); err == nil {
		t.Error("fit rect past the destination accepted")
	}
	if _, err := d.ScaleNV12Planes(dst, 8, 8, 0, 0, 8, 8, srcY, srcUV[:24], 8, 8, 8, 8, yuv.BT709); err == nil {
		t.Error("short source planes accepted")
	}
	if _, err := d.ScaleNV12Planes(dst, 8, 8, 1, 0, 6, 8, srcY, srcUV, 8, 8, 8, 8, yuv.BT709); err == nil {
		t.Error("odd fit x accepted")
	}
}
