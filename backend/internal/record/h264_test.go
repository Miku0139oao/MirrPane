package record

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"math/bits"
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

func TestParseSPSRejectsCropOverflow(t *testing.T) {
	var w spsBuilder
	w.put(66, 8) // Baseline
	w.put(0, 8)
	w.put(0x32, 8)
	w.ue(0) // seq_parameter_set_id
	w.ue(0) // log2_max_frame_num_minus4
	w.ue(0) // pic_order_cnt_type
	w.ue(0) // log2_max_pic_order_cnt_lsb_minus4
	w.ue(1) // max_num_ref_frames
	w.put(0, 1)
	w.ue(39) // 640 px wide
	w.ue(29) // 480 px tall
	w.put(1, 1)
	w.put(1, 1)
	w.put(1, 1)      // frame_cropping_flag
	w.ue(0x80000000) // cropLeft
	w.ue(0x80000000) // cropRight (uint32 sum wraps to 0)
	w.ue(0)          // cropTop
	w.ue(0)          // cropBottom
	if _, err := parseSPS(w.nal()); err == nil {
		t.Fatal("parseSPS accepted uint32-wrapping crop offsets")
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

// spsBuilder writes an SPS RBSP bit by bit so the parser's profile, scaling
// list, POC and interlacing branches can be exercised with exact inputs.
type spsBuilder struct {
	out []byte
	cur byte
	n   uint
}

func (w *spsBuilder) put(val uint32, n uint) {
	for i := int(n) - 1; i >= 0; i-- {
		w.cur = w.cur<<1 | byte(val>>uint(i)&1)
		w.n++
		if w.n == 8 {
			w.out = append(w.out, w.cur)
			w.cur, w.n = 0, 0
		}
	}
}

func (w *spsBuilder) ue(v uint32) {
	code := v + 1
	n := uint(bits.Len32(code))
	w.put(0, n-1)
	w.put(code, n)
}

func (w *spsBuilder) se(v int32) {
	if v <= 0 {
		w.ue(uint32(-2 * v))
	} else {
		w.ue(uint32(2*v - 1))
	}
}

// nal finishes the RBSP with the stop bit and returns the SPS NAL unit.
func (w *spsBuilder) nal() []byte {
	w.put(1, 1)
	for w.n != 0 {
		w.put(0, 1)
	}
	return append([]byte{0x67}, w.out...)
}

type spsSpec struct {
	profile, chroma uint32
	bitDepth        uint32 // bit_depth_luma_minus8 (chroma uses the same)
	separateColour  bool
	scalingLists    bool // all eight lists present, all deltas zero
	pocType         uint32
	pocCycle        []int32
	frameMbsOnly    uint32
	widthMbs        uint32 // pic_width_in_mbs_minus1 + 1
	heightMapUnits  uint32 // pic_height_in_map_units_minus1 + 1
	cropL, cropR    uint32
	cropT, cropB    uint32
}

func (s spsSpec) build() []byte {
	var w spsBuilder
	w.put(s.profile, 8)
	w.put(0, 8) // constraint flags + reserved
	w.put(0x32, 8)
	w.ue(0) // seq_parameter_set_id
	if isHighProfile(s.profile) {
		w.ue(s.chroma)
		if s.chroma == 3 {
			if s.separateColour {
				w.put(1, 1)
			} else {
				w.put(0, 1)
			}
		}
		w.ue(s.bitDepth)
		w.ue(s.bitDepth)
		w.put(0, 1) // qpprime_y_zero_transform_bypass_flag
		if s.scalingLists {
			w.put(1, 1)
			count := 8
			if s.chroma == 3 {
				count = 12
			}
			for i := 0; i < count; i++ {
				// Present for the first two lists (one of each size); the rest
				// fall back to the default matrix.
				if i < 2 {
					w.put(1, 1)
					size := 16
					if i >= 6 {
						size = 64
					}
					for j := 0; j < size; j++ {
						w.se(0)
					}
				} else {
					w.put(0, 1)
				}
			}
		} else {
			w.put(0, 1)
		}
	}
	w.ue(0) // log2_max_frame_num_minus4
	w.ue(s.pocType)
	switch s.pocType {
	case 0:
		w.ue(0)
	case 1:
		w.put(0, 1) // delta_pic_order_always_zero_flag
		w.se(-1)    // offset_for_non_ref_pic
		w.se(1)     // offset_for_top_to_bottom_field
		w.ue(uint32(len(s.pocCycle)))
		for _, v := range s.pocCycle {
			w.se(v)
		}
	}
	w.ue(1) // max_num_ref_frames
	w.put(0, 1)
	w.ue(s.widthMbs - 1)
	w.ue(s.heightMapUnits - 1)
	w.put(s.frameMbsOnly, 1)
	if s.frameMbsOnly == 0 {
		w.put(1, 1) // mb_adaptive_frame_field_flag
	}
	w.put(1, 1) // direct_8x8_inference_flag
	if s.cropL+s.cropR+s.cropT+s.cropB > 0 {
		w.put(1, 1)
		w.ue(s.cropL)
		w.ue(s.cropR)
		w.ue(s.cropT)
		w.ue(s.cropB)
	} else {
		w.put(0, 1)
	}
	return w.nal()
}

func TestParseSPSCroppingAndProfileBranches(t *testing.T) {
	cases := []struct {
		name       string
		spec       spsSpec
		w, h       int
		chroma, bd int
	}{
		{
			name: "high 4:4:4 10-bit with scaling lists, 1920x1080",
			spec: spsSpec{profile: 244, chroma: 3, bitDepth: 2, scalingLists: true, frameMbsOnly: 1,
				widthMbs: 120, heightMapUnits: 68, cropB: 8},
			w: 1920, h: 1080, chroma: 3, bd: 2,
		},
		{
			name: "high 4:4:4 separate colour plane, 640x480",
			spec: spsSpec{profile: 100, chroma: 3, separateColour: true, bitDepth: 0, frameMbsOnly: 1,
				widthMbs: 40, heightMapUnits: 30},
			w: 640, h: 480, chroma: 3, bd: 0,
		},
		{
			name: "high 4:2:0 interlaced, crop unit 4, 320x312",
			spec: spsSpec{profile: 100, chroma: 1, frameMbsOnly: 0,
				widthMbs: 20, heightMapUnits: 10, cropB: 2},
			w: 320, h: 312, chroma: 1, bd: 0,
		},
		{
			name: "high 4:2:2, crop unit 2x1, 1920x1080",
			spec: spsSpec{profile: 122, chroma: 2, frameMbsOnly: 1,
				widthMbs: 120, heightMapUnits: 68, cropB: 8},
			w: 1920, h: 1080, chroma: 2, bd: 0,
		},
		{
			name: "high 4:2:0 cropped on every side, 1000x500",
			spec: spsSpec{profile: 100, chroma: 1, frameMbsOnly: 1,
				widthMbs: 64, heightMapUnits: 32, cropL: 6, cropR: 6, cropT: 2, cropB: 4},
			w: 1000, h: 500, chroma: 1, bd: 0,
		},
		{
			name: "baseline POC type 1 with a cycle",
			spec: spsSpec{profile: 66, chroma: 1, pocType: 1, pocCycle: []int32{2, -2, 0}, frameMbsOnly: 1,
				widthMbs: 80, heightMapUnits: 45},
			w: 1280, h: 720, chroma: 1, bd: 0,
		},
		{
			name: "baseline POC type 2",
			spec: spsSpec{profile: 66, chroma: 1, pocType: 2, frameMbsOnly: 1,
				widthMbs: 40, heightMapUnits: 30},
			w: 640, h: 480, chroma: 1, bd: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nal := tc.spec.build()
			info, err := parseSPS(nal)
			if err != nil {
				t.Fatalf("parseSPS: %v", err)
			}
			if info.width != tc.w || info.height != tc.h {
				t.Fatalf("dimensions = %dx%d, want %dx%d", info.width, info.height, tc.w, tc.h)
			}
			if info.chromaFormatIDC != tc.chroma || info.bitDepthLumaMinus8 != tc.bd || info.bitDepthChromaMinus8 != tc.bd {
				t.Fatalf("chroma/bit depth = %d/%d/%d, want %d/%d", info.chromaFormatIDC,
					info.bitDepthLumaMinus8, info.bitDepthChromaMinus8, tc.chroma, tc.bd)
			}
		})
	}

	// The high-profile extension bytes of avcC carry the parsed chroma format
	// and bit depths.
	sps := spsSpec{profile: 244, chroma: 3, bitDepth: 2, frameMbsOnly: 1, widthMbs: 120, heightMapUnits: 68, cropB: 8}.build()
	cfg, err := ConfigFromSPSPPS([][]byte{sps}, [][]byte{mustHex(t, highPPSHex)})
	if err != nil {
		t.Fatalf("ConfigFromSPSPPS: %v", err)
	}
	ext := cfg.AvcC[len(cfg.AvcC)-4:]
	if want := []byte{0xff, 0xfa, 0xfa, 0x00}; !bytes.Equal(ext, want) {
		t.Fatalf("avcC extension = %x, want %x", ext, want)
	}
}

// An access unit may carry many parameter-set NALs. Duplicates collapse in
// linear time and the count limit trips before any large list is walked, so a
// crafted frame cannot hold the recorder lock.
func TestUniqueNALsBoundsAndDuplicates(t *testing.T) {
	nal := func(i int) []byte {
		return []byte{0x67, byte(i), byte(i >> 8), byte(i >> 16), 0xaa}
	}
	dup := nal(1)
	many := make([][]byte, 50000)
	for i := range many {
		many[i] = dup
	}
	got, err := uniqueNALs(many, 31)
	if err != nil || len(got) != 1 || !bytes.Equal(got[0], dup) {
		t.Fatalf("uniqueNALs(duplicates) = %d entries, %v; want the single NAL", len(got), err)
	}
	if got, err := uniqueNALs([][]byte{nil, dup, nil, dup}, 31); err != nil || len(got) != 1 {
		t.Fatalf("uniqueNALs with empties = %d entries, %v", len(got), err)
	}

	distinct := make([][]byte, 200000)
	for i := range distinct {
		distinct[i] = nal(i)
	}
	if _, err := uniqueNALs(distinct, 31); err == nil {
		t.Fatal("uniqueNALs accepted more than the limit")
	}
	if _, err := ConfigFromSPSPPS(distinct, [][]byte{mustHex(t, highPPSHex)}); err == nil {
		t.Fatal("ConfigFromSPSPPS accepted 200000 distinct SPS units")
	}
	// Exactly at the limits: 31 SPS and 255 PPS are valid.
	okSPS := make([][]byte, 31)
	for i := range okSPS {
		okSPS[i] = nal(i)
	}
	if _, err := uniqueNALs(okSPS, 31); err != nil {
		t.Fatalf("31 distinct SPS rejected: %v", err)
	}
	okPPS := make([][]byte, 255)
	for i := range okPPS {
		okPPS[i] = []byte{0x68, byte(i), byte(i >> 8)}
	}
	if _, err := uniqueNALs(okPPS, 255); err != nil {
		t.Fatalf("255 distinct PPS rejected: %v", err)
	}
	if _, err := uniqueNALs(append(okPPS, okPPS[0]), 255); err != nil {
		t.Fatalf("255 distinct PPS with a duplicate rejected: %v", err)
	}
	if _, err := uniqueNALs(append(okPPS, []byte{0x68, 0xff, 0xff}), 255); err == nil {
		t.Fatal("256 distinct PPS accepted")
	}
}

func BenchmarkSplitAnnexB(b *testing.B) {
	unit := make([]byte, 0, 300<<10)
	for _, nal := range [][]byte{
		{0x67, 0x64, 0x00, 0x1f},
		{0x68, 0xee, 0x3c},
		{0x06, 0x05, 0x01},
		append([]byte{0x65}, bytes.Repeat([]byte{0x88}, 300<<10)...),
	} {
		unit = append(unit, 0, 0, 0, 1)
		unit = append(unit, nal...)
	}
	b.SetBytes(int64(len(unit)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if len(SplitAnnexB(unit)) != 4 {
			b.Fatal("wrong NAL count")
		}
	}
}

// ScanAnnexBHead must agree with SplitAnnexB + ExtractParameterSets +
// accessUnitFlags on real access units without touching the slice body.
func TestScanAnnexBHeadMatchesFullSplit(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "tiny.h264"))
	if err != nil {
		t.Skipf("fixture missing: %v", err)
	}
	nals := SplitAnnexB(data)
	sps, pps := ExtractParameterSets(nals)
	if len(sps) == 0 || len(pps) == 0 {
		t.Fatal("fixture has no parameter sets")
	}
	// Split the fixture into access units at each AUD/SPS boundary the way
	// AVCCSample consumers see them: an IDR unit with SPS/PPS and the P units.
	units := [][]byte{
		append(append(append([]byte{0, 0, 0, 1, 0x09, 0xF0}, annexB(sps[0])...), annexB(pps[0])...), annexB(nals[3])...),
		annexB(nals[4]),
		annexB(nals[5]),
	}
	for i, u := range units {
		full := SplitAnnexB(u)
		fsps, fpps := ExtractParameterSets(full)
		fpic, fkey := accessUnitFlagsForTest(full)
		hsps, hpps, hpic, hkey := ScanAnnexBHead(u)
		if len(hsps) != len(fsps) || len(hpps) != len(fpps) {
			t.Fatalf("unit %d: head parameter sets = %d/%d, full = %d/%d", i, len(hsps), len(hpps), len(fsps), len(fpps))
		}
		for j := range fsps {
			if !bytes.Equal(hsps[j], fsps[j]) {
				t.Fatalf("unit %d: SPS %d differs", i, j)
			}
		}
		for j := range fpps {
			if !bytes.Equal(hpps[j], fpps[j]) {
				t.Fatalf("unit %d: PPS %d differs", i, j)
			}
		}
		if hpic != fpic || hkey != fkey {
			t.Fatalf("unit %d: head flags = %v/%v, full = %v/%v", i, hpic, hkey, fpic, fkey)
		}
	}
	// Non-picture units (parameter sets only) report no picture.
	if _, _, pic, key := ScanAnnexBHead(annexB(sps[0])); pic || key {
		t.Fatalf("parameter-set-only unit: picture=%v keyframe=%v", pic, key)
	}
	if _, _, pic, key := ScanAnnexBHead(nil); pic || key {
		t.Fatal("empty unit reported a picture")
	}
}

func annexB(nal []byte) []byte {
	return append([]byte{0, 0, 0, 1}, nal...)
}

// accessUnitFlagsForTest mirrors airplayd's accessUnitFlags.
func accessUnitFlagsForTest(nals [][]byte) (picture, keyframe bool) {
	for _, nal := range nals {
		if len(nal) == 0 {
			continue
		}
		typ := nal[0] & 0x1f
		if typ == 5 {
			return true, true
		}
		if typ >= 1 && typ <= 4 {
			picture = true
		}
	}
	return picture, false
}
