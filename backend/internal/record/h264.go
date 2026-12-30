// Package record writes a mirroring session to a Matroska file without
// re-encoding. H.264 access units are repackaged from Annex-B to the
// length-prefixed AVC form Matroska expects, and the decoded 48 kHz stereo
// PCM is stored uncompressed. The bundled FFmpeg runtime is decode-only, so
// passing the already-encoded video through avoids needing an encoder or any
// new dependency.
package record

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

// H.264 NAL unit types.
const (
	nalTypeSlice  = 1
	nalTypeIDR    = 5
	nalTypeSPS    = 7
	nalTypePPS    = 8
	nalTypeAUD    = 9
	nalTypeFiller = 12
)

// SplitAnnexB splits one Annex-B access unit into its NAL units: start codes
// are removed and zero padding between NAL units is trimmed. The returned
// slices alias data. Parameter sets are returned alongside picture data.
func SplitAnnexB(data []byte) [][]byte {
	return SplitAnnexBInto(make([][]byte, 0, 4), data)
}

// SplitAnnexBInto is SplitAnnexB writing into dst[:0], reusing its backing
// array so a steady stream allocates nothing. The returned slices alias data.
func SplitAnnexBInto(dst [][]byte, data []byte) [][]byte {
	nals := dst[:0]
	pos := 0
	for {
		sc := findStartCode(data, pos)
		if sc < 0 {
			break
		}
		start := sc + 3
		next := findStartCode(data, start)
		end := len(data)
		if next >= 0 {
			end = next
		}
		for end > start && data[end-1] == 0 {
			end--
		}
		if end > start {
			nals = append(nals, data[start:end])
		}
		if next < 0 {
			break
		}
		pos = next
	}
	return nals
}

// ScanAnnexBHead reads only the NAL units of an Annex-B access unit up to its
// first coded slice: the parameter sets and the picture and keyframe flags are
// known there, because parameter sets precede the slices they configure and an
// IDR picture contains only IDR slices. It lets a tap that will not write the
// frame (no recording, no subscriber) skip walking the slice body. The
// returned parameter-set slices alias data.
func ScanAnnexBHead(data []byte) (sps, pps [][]byte, picture, keyframe bool) {
	pos := 0
	for {
		sc := findStartCode(data, pos)
		if sc < 0 {
			return sps, pps, false, false
		}
		start := sc + 3
		if start >= len(data) {
			return sps, pps, false, false
		}
		t := data[start] & 0x1f
		if t >= nalTypeSlice && t <= nalTypeIDR {
			return sps, pps, true, t == nalTypeIDR
		}
		next := findStartCode(data, start)
		end := len(data)
		if next >= 0 {
			end = next
		}
		for end > start && data[end-1] == 0 {
			end--
		}
		if end > start {
			switch t {
			case nalTypeSPS:
				sps = append(sps, data[start:end])
			case nalTypePPS:
				pps = append(pps, data[start:end])
			}
		}
		if next < 0 {
			return sps, pps, false, false
		}
		pos = next
	}
}

// annexBStartCode is the three-byte start-code prefix; a four-byte start code
// ends with the same prefix, so searching for it alone finds both forms.
var annexBStartCode = []byte{0, 0, 1}

// findStartCode returns the index of the 00 00 01 prefix at or after from, or
// -1. A four-byte 00 00 00 01 start code is found one byte in, at its 00 00 01
// tail, which leaves the extra zero to be trimmed as padding.
func findStartCode(data []byte, from int) int {
	if from >= len(data) {
		return -1
	}
	i := bytes.Index(data[from:], annexBStartCode)
	if i < 0 {
		return -1
	}
	return from + i
}

// ExtractParameterSets returns the SPS and PPS NAL units present in nals.
func ExtractParameterSets(nals [][]byte) (sps, pps [][]byte) {
	for _, nal := range nals {
		if len(nal) == 0 {
			continue
		}
		switch nal[0] & 0x1f {
		case nalTypeSPS:
			sps = append(sps, nal)
		case nalTypePPS:
			pps = append(pps, nal)
		}
	}
	return sps, pps
}

// VideoConfig is the H.264 decoder configuration for one stream.
type VideoConfig struct {
	Width, Height int
	AvcC          []byte
}

// ConfigFromSPSPPS builds the AVC decoder configuration record (avcC) and the
// coded dimensions from the parameter sets of one stream.
func ConfigFromSPSPPS(spsList, ppsList [][]byte) (*VideoConfig, error) {
	if len(spsList) == 0 || len(ppsList) == 0 {
		return nil, errors.New("record: H.264 parameter sets missing")
	}
	// Deduplicate before anything else, in linear time: the lists come straight
	// from an access unit and a crafted one can carry many parameter-set NALs.
	sps, err := uniqueNALs(spsList, 31)
	if err != nil {
		return nil, err
	}
	pps, err := uniqueNALs(ppsList, 255)
	if err != nil {
		return nil, err
	}
	if len(sps) == 0 || len(pps) == 0 {
		return nil, errors.New("record: H.264 parameter sets missing")
	}
	primary := sps[0]
	if len(primary) < 4 {
		return nil, errors.New("record: SPS too short")
	}
	info, err := parseSPS(primary)
	if err != nil {
		return nil, err
	}

	avcc := make([]byte, 0, 16+len(primary))
	avcc = append(avcc, 1, primary[1], primary[2], primary[3], 0xff)
	avcc = append(avcc, byte(0xe0|len(sps)))
	for _, s := range sps {
		if len(s) > 0xffff {
			return nil, errors.New("record: SPS too large")
		}
		avcc = binary.BigEndian.AppendUint16(avcc, uint16(len(s)))
		avcc = append(avcc, s...)
	}
	avcc = append(avcc, byte(len(pps)))
	for _, p := range pps {
		if len(p) > 0xffff {
			return nil, errors.New("record: PPS too large")
		}
		avcc = binary.BigEndian.AppendUint16(avcc, uint16(len(p)))
		avcc = append(avcc, p...)
	}
	// Baseline, Main and Extended carry no chroma/bit-depth extension; every
	// other profile does, matching what FFmpeg writes for its MP4/MKV muxers.
	if primary[1] != 66 && primary[1] != 77 && primary[1] != 88 {
		avcc = append(avcc,
			0xfc|byte(info.chromaFormatIDC&3),
			0xf8|byte(info.bitDepthLumaMinus8&7),
			0xf8|byte(info.bitDepthChromaMinus8&7),
			0)
	}
	return &VideoConfig{Width: info.width, Height: info.height, AvcC: avcc}, nil
}

// uniqueNALs drops empty and duplicate units and fails once more than max
// distinct ones are seen, so the count limit holds before any O(n) work scales
// with an attacker-sized list.
func uniqueNALs(list [][]byte, max int) ([][]byte, error) {
	seen := make(map[string]struct{}, min(len(list), max))
	out := make([][]byte, 0, min(len(list), max))
	for _, nal := range list {
		if len(nal) == 0 {
			continue
		}
		key := string(nal)
		if _, dup := seen[key]; dup {
			continue
		}
		if len(out) >= max {
			return nil, errors.New("record: too many H.264 parameter sets")
		}
		seen[key] = struct{}{}
		out = append(out, nal)
	}
	return out, nil
}

// skipAVCCNAL reports whether a NAL unit type is dropped from an AVC sample:
// parameter sets (carried by the avcC), access unit delimiters and filler.
func skipAVCCNAL(t byte) bool {
	return t == nalTypeSPS || t == nalTypePPS || t == nalTypeAUD || t == nalTypeFiller
}

// AVCCSample converts one Annex-B access unit into the length-prefixed AVC
// sample Matroska stores in a block. Parameter sets, access unit delimiters
// and filler data are dropped (the avcC carries the parameter sets), and the
// remaining NAL units get four-byte big-endian lengths. A unit with only
// parameter sets or delimiters yields no sample.
func AVCCSample(nals [][]byte) (sample []byte, keyframe, hasPicture bool) {
	size := 0
	for _, nal := range nals {
		if len(nal) == 0 || skipAVCCNAL(nal[0]&0x1f) {
			continue
		}
		t := nal[0] & 0x1f
		size += 4 + len(nal)
		if t == nalTypeIDR {
			keyframe = true
		}
		if t >= nalTypeSlice && t <= nalTypeIDR {
			hasPicture = true
		}
	}
	if size == 0 {
		return nil, false, false
	}
	sample = make([]byte, 0, size)
	for _, nal := range nals {
		if len(nal) == 0 || skipAVCCNAL(nal[0]&0x1f) {
			continue
		}
		sample = binary.BigEndian.AppendUint32(sample, uint32(len(nal)))
		sample = append(sample, nal...)
	}
	return sample, keyframe, hasPicture
}

// spsInfo is what the recorder needs from a sequence parameter set.
type spsInfo struct {
	width, height                            int
	chromaFormatIDC                          int
	separateColourPlane                      int
	bitDepthLumaMinus8, bitDepthChromaMinus8 int
}

func isHighProfile(profileIDC uint32) bool {
	switch profileIDC {
	case 100, 110, 122, 144, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		return true
	default:
		return false
	}
}

// parseSPS reads the coded picture dimensions (after cropping) and the
// chroma/bit-depth fields the avcC extension needs from an SPS NAL unit.
func parseSPS(nal []byte) (spsInfo, error) {
	var info spsInfo
	if len(nal) < 4 {
		return info, errors.New("record: SPS too short")
	}
	r := &bitReader{data: unescapeRBSP(nal)}
	profileIDC, err := r.bits(8)
	if err != nil {
		return info, fmt.Errorf("record: parse SPS: %w", err)
	}
	if _, err := r.bits(8); err != nil { // constraint flags + reserved
		return info, fmt.Errorf("record: parse SPS: %w", err)
	}
	if _, err := r.bits(8); err != nil { // level_idc
		return info, fmt.Errorf("record: parse SPS: %w", err)
	}
	if _, err := r.ue(); err != nil { // seq_parameter_set_id
		return info, fmt.Errorf("record: parse SPS: %w", err)
	}

	info.chromaFormatIDC = 1 // 4:2:0 unless a high profile says otherwise
	if isHighProfile(profileIDC) {
		chroma, err := r.ue()
		if err != nil {
			return info, fmt.Errorf("record: parse SPS: %w", err)
		}
		if chroma > 3 {
			return info, errors.New("record: parse SPS: invalid chroma_format_idc")
		}
		info.chromaFormatIDC = int(chroma)
		if chroma == 3 {
			sep, err := r.bit()
			if err != nil {
				return info, fmt.Errorf("record: parse SPS: %w", err)
			}
			info.separateColourPlane = int(sep)
		}
		bdLuma, err := r.ue()
		if err != nil {
			return info, fmt.Errorf("record: parse SPS: %w", err)
		}
		bdChroma, err := r.ue()
		if err != nil {
			return info, fmt.Errorf("record: parse SPS: %w", err)
		}
		if bdLuma > 7 || bdChroma > 7 {
			return info, errors.New("record: parse SPS: unsupported bit depth")
		}
		info.bitDepthLumaMinus8 = int(bdLuma)
		info.bitDepthChromaMinus8 = int(bdChroma)
		if _, err := r.bit(); err != nil { // qpprime_y_zero_transform_bypass_flag
			return info, fmt.Errorf("record: parse SPS: %w", err)
		}
		scaling, err := r.bit()
		if err != nil {
			return info, fmt.Errorf("record: parse SPS: %w", err)
		}
		if scaling == 1 {
			count := 8
			if chroma == 3 {
				count = 12
			}
			for i := 0; i < count; i++ {
				present, err := r.bit()
				if err != nil {
					return info, fmt.Errorf("record: parse SPS: %w", err)
				}
				if present == 0 {
					continue
				}
				size := 16
				if i >= 6 {
					size = 64
				}
				if err := skipScalingList(r, size); err != nil {
					return info, fmt.Errorf("record: parse SPS: %w", err)
				}
			}
		}
	}

	if _, err := r.ue(); err != nil { // log2_max_frame_num_minus4
		return info, fmt.Errorf("record: parse SPS: %w", err)
	}
	pocType, err := r.ue()
	if err != nil {
		return info, fmt.Errorf("record: parse SPS: %w", err)
	}
	switch pocType {
	case 0:
		if _, err := r.ue(); err != nil { // log2_max_pic_order_cnt_lsb_minus4
			return info, fmt.Errorf("record: parse SPS: %w", err)
		}
	case 1:
		if _, err := r.bit(); err != nil { // delta_pic_order_always_zero_flag
			return info, fmt.Errorf("record: parse SPS: %w", err)
		}
		if _, err := r.se(); err != nil {
			return info, fmt.Errorf("record: parse SPS: %w", err)
		}
		if _, err := r.se(); err != nil {
			return info, fmt.Errorf("record: parse SPS: %w", err)
		}
		cycle, err := r.ue()
		if err != nil {
			return info, fmt.Errorf("record: parse SPS: %w", err)
		}
		if cycle > 255 {
			return info, errors.New("record: parse SPS: invalid POC cycle")
		}
		for i := uint32(0); i < cycle; i++ {
			if _, err := r.se(); err != nil {
				return info, fmt.Errorf("record: parse SPS: %w", err)
			}
		}
	case 2:
	default:
		return info, errors.New("record: parse SPS: invalid pic_order_cnt_type")
	}
	if _, err := r.ue(); err != nil { // max_num_ref_frames
		return info, fmt.Errorf("record: parse SPS: %w", err)
	}
	if _, err := r.bit(); err != nil { // gaps_in_frame_num_value_allowed_flag
		return info, fmt.Errorf("record: parse SPS: %w", err)
	}
	widthMbs, err := r.ue()
	if err != nil {
		return info, fmt.Errorf("record: parse SPS: %w", err)
	}
	heightMapUnits, err := r.ue()
	if err != nil {
		return info, fmt.Errorf("record: parse SPS: %w", err)
	}
	if widthMbs > 1024 || heightMapUnits > 1024 {
		return info, errors.New("record: parse SPS: dimensions out of range")
	}
	frameMbsOnly, err := r.bit()
	if err != nil {
		return info, fmt.Errorf("record: parse SPS: %w", err)
	}
	if frameMbsOnly == 0 {
		if _, err := r.bit(); err != nil { // mb_adaptive_frame_field_flag
			return info, fmt.Errorf("record: parse SPS: %w", err)
		}
	}
	if _, err := r.bit(); err != nil { // direct_8x8_inference_flag
		return info, fmt.Errorf("record: parse SPS: %w", err)
	}
	cropping, err := r.bit()
	if err != nil {
		return info, fmt.Errorf("record: parse SPS: %w", err)
	}
	var cropLeft, cropRight, cropTop, cropBottom uint32
	if cropping == 1 {
		vals := make([]uint32, 4)
		for i := range vals {
			v, err := r.ue()
			if err != nil {
				return info, fmt.Errorf("record: parse SPS: %w", err)
			}
			vals[i] = v
		}
		cropLeft, cropRight, cropTop, cropBottom = vals[0], vals[1], vals[2], vals[3]
	}

	width := (int(widthMbs) + 1) * 16
	height := (2 - int(frameMbsOnly)) * (int(heightMapUnits) + 1) * 16
	cropUnitX, cropUnitY := 1, 2-int(frameMbsOnly)
	if info.chromaFormatIDC != 0 && info.separateColourPlane == 0 {
		switch info.chromaFormatIDC {
		case 1: // 4:2:0
			cropUnitX, cropUnitY = 2, 2*(2-int(frameMbsOnly))
		case 2: // 4:2:2
			cropUnitX, cropUnitY = 2, 1*(2-int(frameMbsOnly))
		case 3: // 4:4:4
			cropUnitX, cropUnitY = 1, 1*(2-int(frameMbsOnly))
		}
	}
	cropX := (uint64(cropLeft) + uint64(cropRight)) * uint64(cropUnitX)
	cropY := (uint64(cropTop) + uint64(cropBottom)) * uint64(cropUnitY)
	if cropX >= uint64(width) || cropY >= uint64(height) {
		return info, fmt.Errorf("record: parse SPS: invalid crop (%d,%d) for %dx%d", cropX, cropY, width, height)
	}
	width -= int(cropX)
	height -= int(cropY)
	if width <= 0 || height <= 0 {
		return info, fmt.Errorf("record: parse SPS: invalid dimensions %dx%d", width, height)
	}
	info.width, info.height = width, height
	return info, nil
}

// skipScalingList consumes one scaling list without interpreting the values.
func skipScalingList(r *bitReader, size int) error {
	last, next := int32(8), int32(8)
	for j := 0; j < size; j++ {
		if next != 0 {
			delta, err := r.se()
			if err != nil {
				return err
			}
			next = (last + delta + 256) % 256
		}
		if next != 0 {
			last = next
		}
	}
	return nil
}

// unescapeRBSP returns the RBSP (NAL header removed, emulation-prevention
// bytes removed) of one NAL unit.
func unescapeRBSP(nal []byte) []byte {
	if len(nal) <= 1 {
		return nil
	}
	src := nal[1:]
	out := make([]byte, 0, len(src))
	zeros := 0
	for _, b := range src {
		if zeros == 2 && b == 3 {
			zeros = 0
			continue
		}
		out = append(out, b)
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

type bitReader struct {
	data []byte
	pos  int // bit position from the start of data
}

var errSPSBits = errors.New("SPS truncated")

func (r *bitReader) bit() (uint32, error) {
	if r.pos/8 >= len(r.data) {
		return 0, errSPSBits
	}
	b := (r.data[r.pos/8] >> uint(7-r.pos%8)) & 1
	r.pos++
	return uint32(b), nil
}

func (r *bitReader) bits(n int) (uint32, error) {
	var v uint32
	for i := 0; i < n; i++ {
		b, err := r.bit()
		if err != nil {
			return 0, err
		}
		v = v<<1 | b
	}
	return v, nil
}

func (r *bitReader) ue() (uint32, error) {
	zeros := 0
	for {
		b, err := r.bit()
		if err != nil {
			return 0, err
		}
		if b == 1 {
			break
		}
		zeros++
		if zeros > 31 {
			return 0, errors.New("invalid exp-Golomb code")
		}
	}
	if zeros == 0 {
		return 0, nil
	}
	rest, err := r.bits(zeros)
	if err != nil {
		return 0, err
	}
	return (uint32(1)<<uint(zeros) - 1) + rest, nil
}

func (r *bitReader) se() (int32, error) {
	u, err := r.ue()
	if err != nil {
		return 0, err
	}
	if u&1 == 1 {
		return int32((u + 1) / 2), nil
	}
	return -int32(u / 2), nil
}
