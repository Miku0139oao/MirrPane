package main

import (
	"image"
	"math"
	"math/rand"
	"testing"
)

// referenceColorAdjust is the shader formula in float32, used as the oracle
// for the fixed-point transform.
func referenceColorAdjust(pix []byte, w, h int, brightness, contrast, saturation float32) []byte {
	out := make([]byte, len(pix))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			i := y*w*4 + x*4
			a := float32(pix[i+3]) / 255
			if a <= 0 {
				copy(out[i:i+4], pix[i:i+4])
				continue
			}
			c := [3]float32{
				float32(pix[i]) / 255 / a,
				float32(pix[i+1]) / 255 / a,
				float32(pix[i+2]) / 255 / a,
			}
			l := c[0]*0.2126 + c[1]*0.7152 + c[2]*0.0722
			for k := 0; k < 3; k++ {
				v := l + (c[k]-l)*saturation
				v = (v-0.5)*contrast + 0.5 + brightness
				v = float32(math.Max(float64(v), 0))
				v = float32(math.Min(float64(v), 1))
				out[i+k] = byte(v*a*255 + 0.5)
			}
			out[i+3] = pix[i+3]
		}
	}
	return out
}

func TestColorAdjustIdentityIsExact(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	img := image.NewRGBA(image.Rect(0, 0, 37, 11))
	rng.Read(img.Pix)
	for i := 3; i < len(img.Pix); i += 4 {
		img.Pix[i] = 255 // opaque premultiplied pixels, as video delivers
	}
	out := adjustColorImage(make([]byte, len(img.Pix)), img, newColorCoeffs(0, 1, 1))
	for i := range img.Pix {
		if out.Pix[i] != img.Pix[i] {
			t.Fatalf("identity changed byte %d: %d -> %d", i, img.Pix[i], out.Pix[i])
		}
	}
}

func TestColorAdjustMatchesShaderFormula(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	cases := [][3]float64{
		{0.2, 1.2, 0.8},
		{-0.3, 1.4, 1.5},
		{0.3, 0.7, 0.5},
		{0.0, 1.0, 0.0},
		{-0.15, 0.85, 1.25},
	}
	for _, tc := range cases {
		img := image.NewRGBA(image.Rect(0, 0, 23, 9))
		rng.Read(img.Pix)
		// Make most pixels opaque video, with a few transparent/translucent
		// pixels (premultiplied) to exercise the alpha paths.
		for i := 0; i < len(img.Pix); i += 4 {
			if rng.Intn(5) != 0 {
				a := byte(255)
				if rng.Intn(10) == 0 {
					a = byte(rng.Intn(255))
				}
				img.Pix[i+3] = a
				if a < 255 {
					img.Pix[i] %= a + 1
					img.Pix[i+1] %= a + 1
					img.Pix[i+2] %= a + 1
				}
			}
		}
		want := referenceColorAdjust(img.Pix, 23, 9, float32(tc[0]), float32(tc[1]), float32(tc[2]))
		got := adjustColorImage(make([]byte, len(img.Pix)), img, newColorCoeffs(tc[0], tc[1], tc[2]))
		for i := range want {
			if i%4 == 3 {
				if got.Pix[i] != want[i] {
					t.Fatalf("params %v: alpha byte %d = %d, want %d", tc, i, got.Pix[i], want[i])
				}
				continue
			}
			if d := int(got.Pix[i]) - int(want[i]); d < -1 || d > 1 {
				t.Fatalf("params %v: byte %d = %d, want %d", tc, i, got.Pix[i], want[i])
			}
		}
	}
}

func TestColorAdjustSaturationZeroGivesGray(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 4, 1))
	img.Pix = []byte{
		200, 40, 40, 255,
		40, 200, 40, 255,
		40, 40, 200, 255,
		0, 0, 0, 255,
	}
	out := adjustColorImage(make([]byte, len(img.Pix)), img, newColorCoeffs(0, 1, 0))
	for x := 0; x < 4; x++ {
		i := x * 4
		if out.Pix[i] != out.Pix[i+1] || out.Pix[i+1] != out.Pix[i+2] {
			t.Fatalf("pixel %d is not gray: %v", x, out.Pix[i:i+3])
		}
	}
	// Red 200,40,40: luma = 0.2126*200 + 0.7152*40 + 0.0722*40 = 74.016.
	if got := out.Pix[0]; got < 73 || got > 75 {
		t.Fatalf("gray red = %d, want about 74", got)
	}
}

func TestColorAdjustRespectsStrideAndAlpha(t *testing.T) {
	// Padded source stride: only the visible width is transformed.
	img := image.NewRGBA(image.Rect(0, 0, 3, 2))
	img.Stride = 16 // 3 pixels + 1 padding pixel per row
	img.Pix = make([]byte, img.Stride*2)
	for y := 0; y < 2; y++ {
		row := img.Pix[y*img.Stride:]
		copy(row, []byte{100, 100, 100, 255, 0, 0, 0, 0, 120, 100, 50, 128})
		row[12], row[13], row[14], row[15] = 9, 9, 9, 9
	}
	out := adjustColorImage(make([]byte, 3*2*4), img, newColorCoeffs(0.1, 1, 1))
	if out.Stride != 12 || out.Rect.Dx() != 3 || out.Rect.Dy() != 2 {
		t.Fatalf("output geometry = stride %d rect %v", out.Stride, out.Rect)
	}
	if got := out.Pix[0]; got < 125 || got > 126 {
		t.Fatalf("brightness on opaque gray = %d, want about 126", got)
	}
	// Transparent pixel stays as it was.
	if !(out.Pix[4] == 0 && out.Pix[5] == 0 && out.Pix[6] == 0 && out.Pix[7] == 0) {
		t.Fatalf("transparent pixel changed: %v", out.Pix[4:8])
	}
	// Translucent pixel: premultiplied output never exceeds alpha.
	if a := out.Pix[11]; a != 128 {
		t.Fatalf("alpha = %d, want 128", a)
	}
	for k := 0; k < 3; k++ {
		if out.Pix[8+k] > 128 {
			t.Fatalf("premultiplied channel %d = %d exceeds alpha", k, out.Pix[8+k])
		}
	}
}

func TestPresentVideoFrameAppliesColorOnlyWhenAdjusted(t *testing.T) {
	a := newVideoTestApp("medium")
	raw := solidRGBA(8, 4, 0x80)
	for i := 3; i < len(raw.Pix); i += 4 {
		raw.Pix[i] = 255
	}
	a.presentVideoFrame(raw)
	if a.videoPicture != raw {
		t.Fatal("default color prefs did not present the raw picture zero-copy")
	}

	a.prefs.Brightness = 0.2
	a.presentVideoFrame(raw)
	adjusted, ok := a.videoPicture.(*image.RGBA)
	if !ok || adjusted == raw {
		t.Fatal("adjusted color prefs did not present an adjusted copy")
	}
	if got := adjusted.Pix[0]; got < 0x80+50 || got > 0x80+52 {
		t.Fatalf("brightness +0.2: red = %d, want about 179", got)
	}
	if raw.Pix[0] != 0x80 {
		t.Fatal("the source picture was modified")
	}
	buf := a.colorBuf
	if len(buf) == 0 {
		t.Fatal("no scratch buffer kept for the adjusted picture")
	}

	// Back to default: the raw picture again and the scratch buffer released.
	a.prefs.Brightness = 0
	a.presentVideoFrame(raw)
	if a.videoPicture != raw {
		t.Fatal("returning to default prefs did not present the raw picture")
	}
	if a.colorBuf != nil {
		t.Fatal("scratch buffer kept after returning to default prefs")
	}
}

func BenchmarkAdjustColorImage1440p(b *testing.B) {
	img := image.NewRGBA(image.Rect(0, 0, 2560, 1440))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = byte(i), byte(i>>3), byte(i>>5), 255
	}
	dst := make([]byte, len(img.Pix))
	cc := newColorCoeffs(0.1, 1.2, 1.3)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		adjustColorImage(dst, img, cc)
	}
}
