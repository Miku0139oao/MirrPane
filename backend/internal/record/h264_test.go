package record

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

const (
	// Real SPS/PPS pairs produced by x264: a 1080x2400 High-profile stream
	// (cropped from 1088 wide, the shape a portrait phone sends) and a 160x90
	// Baseline stream.
	highSPSHex     = "67640032acd94044012de5f0110000030001000003003c0f183196"
	highPPSHex     = "68ebe3cb22c0"
	baselineSPSHex = "6742c00bd9028df930110000030001000003003c0f142a48"
	baselinePPSHex = "68cb83cb20"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseSPSDimensions(t *testing.T) {
	cases := []struct {
		name string
		hex  string
		w, h int
	}{
		{"high 1080x2400 cropped", highSPSHex, 1080, 2400},
		{"baseline 160x90", baselineSPSHex, 160, 90},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info, err := parseSPS(mustHex(t, tc.hex))
			if err != nil {
				t.Fatalf("parseSPS: %v", err)
			}
			if info.width != tc.w || info.height != tc.h {
				t.Fatalf("dimensions = %dx%d, want %dx%d", info.width, info.height, tc.w, tc.h)
			}
			if info.chromaFormatIDC != 1 || info.bitDepthLumaMinus8 != 0 || info.bitDepthChromaMinus8 != 0 {
				t.Fatalf("chroma/bit depth = %d/%d/%d, want 4:2:0 8-bit",
					info.chromaFormatIDC, info.bitDepthLumaMinus8, info.bitDepthChromaMinus8)
			}
		})
	}
}

func TestParseSPSRejectsGarbage(t *testing.T) {
	for _, bad := range [][]byte{
		nil,
		{0x67},
		{0x67, 0x64, 0x00},
		// High profile truncated before the geometry fields.
		mustHex(t, "67640032acd9"),
	} {
		if _, err := parseSPS(bad); err == nil {
			t.Fatalf("parseSPS accepted %x", bad)
		}
	}
}

func TestConfigFromSPSPPS(t *testing.T) {
	sps := mustHex(t, highSPSHex)
	pps := mustHex(t, highPPSHex)
	cfg, err := ConfigFromSPSPPS([][]byte{sps}, [][]byte{pps})
	if err != nil {
		t.Fatalf("ConfigFromSPSPPS: %v", err)
	}
	if cfg.Width != 1080 || cfg.Height != 2400 {
		t.Fatalf("dimensions = %dx%d, want 1080x2400", cfg.Width, cfg.Height)
	}
	var want []byte
	want = append(want, 1, sps[1], sps[2], sps[3], 0xff, 0xe1)
	want = binary.BigEndian.AppendUint16(want, uint16(len(sps)))
	want = append(want, sps...)
	want = append(want, 1)
	want = binary.BigEndian.AppendUint16(want, uint16(len(pps)))
	want = append(want, pps...)
	// High profile carries the chroma format (4:2:0) and 8-bit depths.
	want = append(want, 0xfd, 0xf8, 0xf8, 0x00)
	if !bytes.Equal(cfg.AvcC, want) {
		t.Fatalf("avcC:\n got %x\nwant %x", cfg.AvcC, want)
	}

	// Baseline has no extension bytes.
	baseSPS := mustHex(t, baselineSPSHex)
	basePPS := mustHex(t, baselinePPSHex)
	cfg, err = ConfigFromSPSPPS([][]byte{baseSPS}, [][]byte{basePPS})
	if err != nil {
		t.Fatalf("ConfigFromSPSPPS baseline: %v", err)
	}
	if got := cfg.AvcC[len(cfg.AvcC)-4:]; bytes.Equal(got, []byte{0xfd, 0xf8, 0xf8, 0x00}) {
		t.Fatalf("baseline avcC unexpectedly has the high-profile extension: %x", cfg.AvcC)
	}

	if _, err := ConfigFromSPSPPS(nil, [][]byte{pps}); err == nil {
		t.Fatal("missing SPS was accepted")
	}
	if _, err := ConfigFromSPSPPS([][]byte{sps}, nil); err == nil {
		t.Fatal("missing PPS was accepted")
	}
}

func TestSplitAnnexB(t *testing.T) {
	data := []byte{
		0x00, 0x00, 0x00, 0x01, 0x67, 0xaa, 0xbb,
		0x00, 0x00, 0x01, 0x68, 0xcc,
		0x00, 0x00, 0x00, 0x01, 0x65, 0xdd, 0x00,
	}
	nals := SplitAnnexB(data)
	want := [][]byte{{0x67, 0xaa, 0xbb}, {0x68, 0xcc}, {0x65, 0xdd}}
	if len(nals) != len(want) {
		t.Fatalf("got %d NALs, want %d: %x", len(nals), len(want), nals)
	}
	for i := range want {
		if !bytes.Equal(nals[i], want[i]) {
			t.Fatalf("NAL %d = %x, want %x", i, nals[i], want[i])
		}
	}
	if got := SplitAnnexB([]byte{0x67, 0xaa}); len(got) != 0 {
		t.Fatalf("data without start codes yielded NALs: %x", got)
	}
}

func TestAVCCSample(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "tiny.h264"))
	if err != nil {
		t.Fatal(err)
	}
	nals := SplitAnnexB(data)
	if len(nals) < 5 {
		t.Fatalf("fixture has %d NALs", len(nals))
	}
	sps, pps := ExtractParameterSets(nals)
	if len(sps) != 1 || len(pps) != 1 {
		t.Fatalf("fixture parameter sets = %d SPS / %d PPS", len(sps), len(pps))
	}
	// SPS + PPS only is a configuration packet, not a picture.
	if sample, key, pic := AVCCSample([][]byte{sps[0], pps[0]}); sample != nil || key || pic {
		t.Fatalf("config-only unit made a sample: %x key=%v picture=%v", sample, key, pic)
	}

	// The fixture starts with SPS, PPS, SEI, IDR, then non-IDR slices.
	sei := nals[2]
	idr := nals[3]
	if sei[0]&0x1f != 6 || idr[0]&0x1f != 5 {
		t.Fatalf("fixture layout unexpected: %x %x", sei[:1], idr[:1])
	}
	sample, key, pic := AVCCSample([][]byte{sps[0], pps[0], sei, idr})
	if !key || !pic {
		t.Fatalf("IDR unit key=%v picture=%v, want both true", key, pic)
	}
	var want []byte
	want = binary.BigEndian.AppendUint32(want, uint32(len(sei)))
	want = append(want, sei...)
	want = binary.BigEndian.AppendUint32(want, uint32(len(idr)))
	want = append(want, idr...)
	if !bytes.Equal(sample, want) {
		t.Fatalf("AVCC sample mismatch:\n got %x\nwant %x", sample, want)
	}

	// A non-IDR slice is a picture but not a keyframe; an AUD is dropped.
	aud := []byte{0x09, 0xf0}
	slice := nals[4]
	sample, key, pic = AVCCSample([][]byte{aud, slice})
	if key || !pic {
		t.Fatalf("P-slice key=%v picture=%v, want false/true", key, pic)
	}
	if len(sample) != 4+len(slice) {
		t.Fatalf("P-slice sample length = %d, want %d", len(sample), 4+len(slice))
	}
}
