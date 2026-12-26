package scrcpy

import (
	"strings"
	"testing"
)

func TestNormalizeOptions(t *testing.T) {
	tests := []struct {
		name string
		in   Options
		want Options
	}{
		{
			name: "zero and unset values stay unset",
			in:   Options{Serial: "SER", Audio: true, KeepActive: true, ClipboardSync: true},
			want: Options{Serial: "SER", Audio: true, KeepActive: true, ClipboardSync: true},
		},
		{
			name: "negative values fold to unset",
			in:   Options{MaxSize: -1, MaxFPS: -5, BitRate: -100},
			want: Options{},
		},
		{
			name: "below minimums are clamped up",
			in:   Options{MaxSize: 1, MaxFPS: 1, BitRate: 1},
			want: Options{MaxSize: minMaxSize, MaxFPS: minMaxFPS, BitRate: minBitRate},
		},
		{
			name: "above maximums are clamped down",
			in:   Options{MaxSize: 99999, MaxFPS: 1000, BitRate: 1 << 40},
			want: Options{MaxSize: maxMaxSize, MaxFPS: maxMaxFPS, BitRate: maxBitRate},
		},
		{
			name: "valid values pass through",
			in:   Options{MaxSize: 1920, MaxFPS: 60, BitRate: 4_000_000},
			want: Options{MaxSize: 1920, MaxFPS: 60, BitRate: 4_000_000},
		},
		{
			name: "boundary values pass through",
			in:   Options{MaxSize: minMaxSize, MaxFPS: maxMaxFPS, BitRate: minBitRate},
			want: Options{MaxSize: minMaxSize, MaxFPS: maxMaxFPS, BitRate: minBitRate},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizeOptions(tc.in)
			if got.Serial != tc.want.Serial || got.Audio != tc.want.Audio ||
				got.KeepActive != tc.want.KeepActive || got.ClipboardSync != tc.want.ClipboardSync ||
				got.MaxSize != tc.want.MaxSize || got.MaxFPS != tc.want.MaxFPS || got.BitRate != tc.want.BitRate {
				t.Fatalf("NormalizeOptions(%+v) = %+v, want %+v", tc.in, got, tc.want)
			}
		})
	}
}

func TestServerArgsUseNormalizedQuality(t *testing.T) {
	args := strings.Join(buildServerArgs(NormalizeOptions(Options{MaxSize: 99999, MaxFPS: 1000, BitRate: 1 << 40}), "ab12cd34", "info"), " ")
	for _, want := range []string{"max_size=4096", "max_fps=120", "video_bit_rate=50000000"} {
		if !strings.Contains(args, want) {
			t.Errorf("clamped args missing %q: %s", want, args)
		}
	}

	args = strings.Join(buildServerArgs(NormalizeOptions(Options{MaxSize: 1, MaxFPS: -1, BitRate: 1}), "ab12cd34", "info"), " ")
	for _, want := range []string{"max_size=144", "video_bit_rate=100000"} {
		if !strings.Contains(args, want) {
			t.Errorf("lower-clamped args missing %q: %s", want, args)
		}
	}
	if strings.Contains(args, "max_fps=") {
		t.Errorf("negative MaxFPS should be omitted, got: %s", args)
	}

	args = strings.Join(buildServerArgs(NormalizeOptions(Options{}), "ab12cd34", "info"), " ")
	for _, unwanted := range []string{"max_size=", "max_fps=", "video_bit_rate="} {
		if strings.Contains(args, unwanted) {
			t.Errorf("unset options emitted %q: %s", unwanted, args)
		}
	}
}
