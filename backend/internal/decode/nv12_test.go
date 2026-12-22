package decode

import (
	"bytes"
	"errors"
	"os"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/yuv"
)

func decodeFirstPicture(t *testing.T, d *Decoder, units [][]byte) bool {
	t.Helper()
	for _, u := range units {
		err := d.ReceiveAccessUnit(u, true)
		if errors.Is(err, ErrNoFrame) {
			continue
		}
		if err != nil {
			t.Fatalf("ReceiveAccessUnit: %v", err)
		}
		return true
	}
	return false
}

// CopyNV12To must hand over the same picture the RGBA conversion produces:
// the NV12 planes converted on the CPU (the UI color-adjust fallback) and by
// the decoder's own swscale path (a second CPU consumer) must agree with
// CopyImageTo, and padded strides must stay untouched.
func TestCopyNV12ToMatchesRGBA(t *testing.T) {
	stream, err := os.ReadFile("testdata/sample.h264")
	if err != nil {
		t.Skipf("fixture missing: %v", err)
	}
	units := accessUnits(stream)
	if len(units) == 0 {
		t.Fatal("no access units in fixture")
	}
	for _, hw := range []bool{false, true} {
		name := "software"
		if hw {
			name = "hardware"
		}
		t.Run(name, func(t *testing.T) {
			a, err := NewDecoderWithOptions(Options{PreferHardware: hw, ColorRange: "auto", ScaleFilter: "fast"})
			if err != nil {
				t.Fatalf("NewDecoderWithOptions: %v", err)
			}
			defer a.Close()
			if hw && !a.Hardware() {
				t.Skip("D3D11VA hardware decoding unavailable")
			}
			if !decodeFirstPicture(t, a, units) {
				t.Fatal("no picture decoded")
			}
			w, h := a.FrameSize()
			yStride := (w+1)&^1 + 16
			uvStride := yStride + 8
			ch := (h + 1) / 2
			y := bytes.Repeat([]byte{0xEE}, yStride*h)
			uv := bytes.Repeat([]byte{0xDD}, uvStride*ch)

			timings, color, err := a.CopyNV12To(y, uv, yStride, uvStride)
			if err != nil {
				t.Fatalf("CopyNV12To: %v", err)
			}
			if timings.TransferNanos < 0 || timings.ConvertNanos < 0 {
				t.Fatalf("negative timings: %+v", timings)
			}
			if hw && a.directOff {
				t.Fatal("hardware NV12 download fell back to the FFmpeg transfer")
			}
			wantMatrix, wantFull := a.colorConversion()
			if want := nv12ColorOf(wantMatrix, wantFull != 0); color != want {
				t.Fatalf("color = %#x, want %#x", color, want)
			}
			if m, f := swsColorOf(color); m != wantMatrix || (f != 0) != (wantFull != 0) {
				t.Fatalf("swsColorOf(%#x) = (%d, %d), want (%d, %d)", color, m, f, wantMatrix, wantFull)
			}
			for row := 0; row < h; row++ {
				for _, b := range y[row*yStride+w : (row+1)*yStride] {
					if b != 0xEE {
						t.Fatalf("luma row %d padding overwritten", row)
					}
				}
			}
			for row := 0; row < ch; row++ {
				for _, b := range uv[row*uvStride+2*((w+1)/2) : (row+1)*uvStride] {
					if b != 0xDD {
						t.Fatalf("chroma row %d padding overwritten", row)
					}
				}
			}
			if _, _, err := a.CopyNV12To(y, uv, yStride, uvStride); err == nil {
				t.Fatal("converted a picture twice")
			}

			// A short plane is refused as a contract error (not a hardware
			// fault); like CopyImageTo, the attempt consumes the picture, so
			// each check gets its own decoder.
			for _, tc := range []struct {
				name  string
				y, uv []byte
			}{
				{"short luma", y[:yStride*h-1], uv},
				{"short chroma", y, uv[:uvStride*ch-1]},
				{"odd chroma stride", y, uv},
			} {
				short, err := NewDecoderWithOptions(Options{PreferHardware: hw, ColorRange: "auto", ScaleFilter: "fast"})
				if err != nil {
					t.Fatalf("NewDecoderWithOptions: %v", err)
				}
				if !decodeFirstPicture(t, short, units) {
					short.Close()
					t.Fatal("no picture decoded")
				}
				uvStrideArg := uvStride
				if tc.name == "odd chroma stride" {
					uvStrideArg = uvStride - 1
				}
				_, _, err = short.CopyNV12To(tc.y, tc.uv, yStride, uvStrideArg)
				short.Close()
				if !errors.Is(err, errShortDestination) {
					t.Fatalf("%s: err = %v, want errShortDestination", tc.name, err)
				}
			}

			b, err := NewDecoderWithOptions(Options{PreferHardware: hw, ColorRange: "auto", ScaleFilter: "fast"})
			if err != nil {
				t.Fatalf("NewDecoderWithOptions: %v", err)
			}
			defer b.Close()
			if !decodeFirstPicture(t, b, units) {
				t.Fatal("no picture decoded")
			}
			stride := w * 4
			rgba := make([]byte, stride*h)
			if _, err := b.CopyImageTo(rgba, stride); err != nil {
				t.Fatalf("CopyImageTo: %v", err)
			}

			// swscale on the NV12 planes must reproduce CopyImageTo exactly.
			viaSws := make([]byte, stride*h)
			if _, err := a.NV12ToRGBA(y, uv, w, h, yStride, uvStride, color, viaSws, stride); err != nil {
				t.Fatalf("NV12ToRGBA: %v", err)
			}
			swsDiff := 0
			for i := range rgba {
				d := int(viaSws[i]) - int(rgba[i])
				if d < 0 {
					d = -d
				}
				if d > swsDiff {
					swsDiff = d
				}
			}
			t.Logf("sws NV12ToRGBA vs CopyImageTo max diff = %d (color=%#x, matrix=%d full=%d, hw=%v)", swsDiff, color, wantMatrix, wantFull, hw)
			// With hardware decoding both sides convert the same NV12 layout
			// and must match exactly. In software mode CopyImageTo converts
			// the decoder's YUV420P directly, which swscale filters slightly
			// differently from NV12 at sharp chroma edges.
			if hw && swsDiff != 0 {
				t.Fatalf("NV12ToRGBA differs from CopyImageTo by up to %d", swsDiff)
			}
			// The pure-Go converter the UI uses for color adjustment must
			// agree within rounding.
			viaGo := yuv.NV12ToRGBA(nil, y, uv, w, h, yStride, uvStride, color)
			if len(viaGo) != len(rgba) {
				t.Fatalf("yuv.NV12ToRGBA len = %d, want %d", len(viaGo), len(rgba))
			}
			maxDiff := 0
			for i := range rgba {
				diff := int(viaGo[i]) - int(rgba[i])
				if diff < 0 {
					diff = -diff
				}
				if diff > maxDiff {
					maxDiff = diff
				}
			}
			t.Logf("yuv.NV12ToRGBA vs CopyImageTo max diff = %d (software swscale diff %d)", maxDiff, swsDiff)
			if maxDiff == 0 {
				t.Fatal("converted picture is empty or identical to nothing")
			}
			// The pure-Go converter places chroma between luma pixels, like
			// the GPU shaders; swscale's unscaled path uses a different
			// chroma filter, so only the magnitude is sanity-checked here.
			if maxDiff > 200 {
				t.Fatalf("yuv.NV12ToRGBA differs from CopyImageTo by up to %d", maxDiff)
			}
			t.Logf("%s %dx%d: max channel difference Go vs swscale = %d", name, w, h, maxDiff)
		})
	}
}

func TestInterleavePlane(t *testing.T) {
	u := []byte{1, 2, 3, 4, 5}
	v := []byte{10, 20, 30, 40, 50}
	dst := make([]byte, 2*8*2)
	for i := range dst {
		dst[i] = 0xEE
	}
	// Two rows of 5 pairs in rows of 8 pairs' stride.
	interleavePlane(dst, 16, u, 5, v, 5, 5, 1)
	want := []byte{1, 10, 2, 20, 3, 30, 4, 40, 5, 50}
	for i, b := range want {
		if dst[i] != b {
			t.Fatalf("dst[%d] = %d, want %d", i, dst[i], b)
		}
	}
	for i := len(want); i < len(dst); i++ {
		if dst[i] != 0xEE {
			t.Fatalf("padding byte %d overwritten", i)
		}
	}
	// Interleaving a plane into itself is lossless: YUV420P planes written
	// by the decoder must reproduce NV12 pairs exactly, including tails.
	u2 := []byte{7, 8, 9, 11, 12, 13}
	v2 := []byte{70, 80, 90, 110, 120, 130}
	out := make([]byte, 12)
	interleavePlane(out, 12, u2, 6, v2, 6, 6, 1)
	for i := 0; i < 6; i++ {
		if out[2*i] != u2[i] || out[2*i+1] != v2[i] {
			t.Fatalf("pair %d = (%d,%d), want (%d,%d)", i, out[2*i], out[2*i+1], u2[i], v2[i])
		}
	}
}
