package decode

import (
	"bytes"
	"errors"
	"os"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/yuv"
)

// Parallel band conversion must produce exactly the same pixels as the single
// full-picture swscale pass, for even and uneven band splits.
func TestScaleBandsMatchesSinglePass(t *testing.T) {
	stream, err := os.ReadFile("testdata/sample.h264")
	if err != nil {
		t.Skipf("fixture missing: %v", err)
	}
	units := accessUnits(stream)
	if len(units) == 0 {
		t.Fatal("no access units in fixture")
	}
	convert := func(bands, picture int) []byte {
		d, err := NewDecoderWithOptions(Options{PreferHardware: false, ColorRange: "auto", ScaleFilter: "fast"})
		if err != nil {
			t.Fatalf("NewDecoderWithOptions: %v", err)
		}
		defer d.Close()
		d.forceBands = bands
		seen := 0
		for _, u := range units {
			if err := d.ReceiveAccessUnit(u, true); errors.Is(err, ErrNoFrame) {
				continue
			} else if err != nil {
				t.Fatalf("ReceiveAccessUnit: %v", err)
			}
			w, h := d.FrameSize()
			stride := w * 4
			dst := make([]byte, stride*h)
			if _, err := d.CopyImageTo(dst, stride); err != nil {
				t.Fatalf("CopyImageTo: %v", err)
			}
			if bands > 1 && d.bands == nil {
				t.Fatalf("band conversion was not used for the %dx%d picture", w, h)
			}
			seen++
			if seen == picture {
				return dst
			}
		}
		t.Fatalf("only %d pictures decoded, want %d", seen, picture)
		return nil
	}
	for _, picture := range []int{1, 5} {
		single := convert(0, picture)
		for _, bands := range []int{2, 4, 8} {
			if multi := convert(bands, picture); !bytes.Equal(single, multi) {
				t.Fatalf("picture %d: %d-band conversion differs from the single pass", picture, bands)
			}
		}
	}
}

// The band split must stay within the picture and give every band an even row
// count so the chroma planes divide cleanly.
func TestBandPlan(t *testing.T) {
	for _, tc := range []struct {
		height, want int
	}{
		{240, 8}, {240, 7}, {1768, 8}, {1080, 3}, {6, 8}, {2, 4}, {2160, 16},
	} {
		starts, counts := bandPlan(tc.height, tc.want)
		total := 0
		for i, n := range counts {
			if n <= 0 || n%2 != 0 {
				t.Fatalf("height %d want %d: band %d has %d rows", tc.height, tc.want, i, n)
			}
			if starts[i] != total {
				t.Fatalf("height %d want %d: band %d starts at %d, want %d", tc.height, tc.want, i, starts[i], total)
			}
			total += n
		}
		if total != tc.height {
			t.Fatalf("height %d want %d: bands cover %d rows", tc.height, tc.want, total)
		}
		if len(counts) > tc.want+1 {
			t.Fatalf("height %d want %d: %d bands", tc.height, tc.want, len(counts))
		}
	}
}

// BenchmarkNV12ToRGBABands4K measures Decoder.NV12ToRGBA's swscale band path on
// a 4K NV12 picture, the conversion the OBS CPU fallback and the UI's
// second-consumer path use.
func BenchmarkNV12ToRGBABands4K(b *testing.B) {
	d, err := NewDecoderWithOptions(Options{PreferHardware: false, ColorRange: "auto", ScaleFilter: "fast"})
	if err != nil {
		b.Fatalf("NewDecoderWithOptions: %v", err)
	}
	defer d.Close()
	const w, h = 3840, 1768
	y := make([]byte, w*h)
	for i := range y {
		y[i] = byte(100 + i%64)
	}
	uv := make([]byte, w*h/2)
	for i := range uv {
		uv[i] = byte(90 + i%80)
	}
	dst := make([]byte, 4*w*h)
	b.SetBytes(int64(len(dst)))
	b.ResetTimer()
	for b.Loop() {
		if _, err := d.NV12ToRGBA(y, uv, w, h, w, w, yuv.BT709, dst, 4*w); err != nil {
			b.Fatal(err)
		}
	}
}
