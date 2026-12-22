package record

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---------- a minimal EBML reader for the tests ----------

type tElem struct {
	id      uint32
	data    []byte
	fileOff int64 // offset of the element's ID
	dataOff int64 // offset of the element's payload
}

func parseID(b []byte) (uint32, int, error) {
	if len(b) == 0 {
		return 0, 0, errors.New("empty ID")
	}
	first := b[0]
	length := 0
	switch {
	case first&0x80 != 0:
		length = 1
	case first&0x40 != 0:
		length = 2
	case first&0x20 != 0:
		length = 3
	case first&0x10 != 0:
		length = 4
	default:
		return 0, 0, errors.New("invalid element ID")
	}
	if len(b) < length {
		return 0, 0, errors.New("truncated element ID")
	}
	var id uint32
	for i := 0; i < length; i++ {
		id = id<<8 | uint32(b[i])
	}
	return id, length, nil
}

func parseSize(b []byte) (uint64, bool, int, error) {
	if len(b) == 0 {
		return 0, false, 0, errors.New("empty size")
	}
	first := b[0]
	mask := byte(0x80)
	length := 1
	for length <= 8 && first&mask == 0 {
		mask >>= 1
		length++
	}
	if length > 8 || len(b) < length {
		return 0, false, 0, errors.New("invalid element size")
	}
	v := uint64(first & (mask - 1))
	allOnes := v == uint64(mask-1)
	for i := 1; i < length; i++ {
		v = v<<8 | uint64(b[i])
		allOnes = allOnes && b[i] == 0xff
	}
	return v, allOnes, length, nil
}

// parseElements reads consecutive EBML elements. When allowUnknownSize is
// true an element with an unknown size swallows the rest of the buffer.
func parseElements(buf []byte, base int64, allowUnknownSize bool) ([]tElem, error) {
	var out []tElem
	pos := 0
	for pos < len(buf) {
		id, idLen, err := parseID(buf[pos:])
		if err != nil {
			return nil, err
		}
		size, unknown, sizeLen, err := parseSize(buf[pos+idLen:])
		if err != nil {
			return nil, err
		}
		start := pos + idLen + sizeLen
		end := len(buf)
		if unknown {
			if !allowUnknownSize {
				return nil, errors.New("unexpected unknown element size")
			}
		} else {
			if size > uint64(len(buf)-start) {
				return nil, errors.New("element exceeds buffer")
			}
			end = start + int(size)
		}
		out = append(out, tElem{
			id:      id,
			data:    buf[start:end],
			fileOff: base + int64(pos),
			dataOff: base + int64(start),
		})
		pos = end
	}
	return out, nil
}

func children(t *testing.T, e tElem) []tElem {
	t.Helper()
	list, err := parseElements(e.data, e.dataOff, false)
	if err != nil {
		t.Fatalf("parse children of 0x%x: %v", e.id, err)
	}
	return list
}

func findByID(list []tElem, id uint32) *tElem {
	for i := range list {
		if list[i].id == id {
			return &list[i]
		}
	}
	return nil
}

func allByID(list []tElem, id uint32) []tElem {
	var out []tElem
	for _, e := range list {
		if e.id == id {
			out = append(out, e)
		}
	}
	return out
}

func elemUint(t *testing.T, e tElem) uint64 {
	t.Helper()
	if len(e.data) == 0 || len(e.data) > 8 {
		t.Fatalf("element 0x%x has %d-byte uint", e.id, len(e.data))
	}
	var v uint64
	for _, b := range e.data {
		v = v<<8 | uint64(b)
	}
	return v
}

func elemFloat(t *testing.T, e tElem) float64 {
	t.Helper()
	if len(e.data) == 8 {
		return math.Float64frombits(binary.BigEndian.Uint64(e.data))
	}
	if len(e.data) == 4 {
		return float64(math.Float32frombits(binary.BigEndian.Uint32(e.data)))
	}
	t.Fatalf("element 0x%x has %d-byte float", e.id, len(e.data))
	return 0
}

func childUint(t *testing.T, list []tElem, id uint32) uint64 {
	t.Helper()
	e := findByID(list, id)
	if e == nil {
		t.Fatalf("missing child 0x%x", id)
	}
	return elemUint(t, *e)
}

// topLevel parses EBML + Segment, returning the Segment element and its data
// offset. A Segment with unknown size extends to the end of the buffer.
func topLevel(t *testing.T, raw []byte) (ebml tElem, segment tElem) {
	t.Helper()
	top, err := parseElements(raw, 0, true)
	if err != nil {
		t.Fatalf("parse top level: %v", err)
	}
	if len(top) != 2 || top[0].id != 0x1a45dfa3 || top[1].id != 0x18538067 {
		t.Fatalf("unexpected top-level elements: %+v", top)
	}
	return top[0], top[1]
}

// ---------- element IDs used by the assertions ----------

const (
	tidDocType      = 0x4282
	tidSeekHead     = 0x114d9b74
	tidSeek         = 0x4dbb
	tidSeekID       = 0x53ab
	tidSeekPosition = 0x53ac
	tidInfo         = 0x1549a966
	tidTimeScale    = 0x2ad7b1
	tidDuration     = 0x4489
	tidTracks       = 0x1654ae6b
	tidTrackEntry   = 0xae
	tidTrackNumber  = 0xd7
	tidTrackType    = 0x83
	tidCodecID      = 0x86
	tidCodecPrivate = 0x63a2
	tidVideo        = 0xe0
	tidPixelWidth   = 0xb0
	tidPixelHeight  = 0xba
	tidAudio        = 0xe1
	tidSampleRate   = 0xb5
	tidChannels     = 0x9f
	tidBitDepth     = 0x6264
	tidCluster      = 0x1f43b675
	tidTimestamp    = 0xe7
	tidSimpleBlock  = 0xa3
	tidCues         = 0x1c53bb6b
	tidCuePoint     = 0xbb
	tidCueTime      = 0xb3
	tidCueTrackPos  = 0xb7
	tidCueTrack     = 0xf7
	tidCueCluster   = 0xf1
)

type gotBlock struct {
	track int
	ts    int64
	key   bool
	data  []byte
}

func collectBlocks(t *testing.T, clusters []tElem) []gotBlock {
	t.Helper()
	var blocks []gotBlock
	for _, c := range clusters {
		kids := children(t, c)
		base := int64(childUint(t, kids, tidTimestamp))
		for _, sb := range allByID(kids, tidSimpleBlock) {
			if len(sb.data) < 4 {
				t.Fatalf("short SimpleBlock: %x", sb.data)
			}
			track := int(sb.data[0] & 0x7f)
			rel := int16(binary.BigEndian.Uint16(sb.data[1:3]))
			blocks = append(blocks, gotBlock{
				track: track,
				ts:    base + int64(rel),
				key:   sb.data[3]&0x80 != 0,
				data:  sb.data[4:],
			})
		}
	}
	return blocks
}

func TestWriterMKVStructure(t *testing.T) {
	const (
		avcCWidth  = 160
		avcCHeight = 90
	)
	avcc := []byte{1, 0x42, 0xc0, 0x0b, 0xff, 0xe1, 0x00, 0x06, 0x67, 1, 2, 3, 4, 5, 0x01, 0x00, 0x03, 0x68, 9, 8, 7}
	path := filepath.Join(t.TempDir(), "out.mkv")
	w, err := NewWriter(path, &VideoSpec{Width: avcCWidth, Height: avcCHeight, AvcC: avcc}, true)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	idr := []byte{0, 0, 0, 4, 0x65, 1, 2, 3}
	pFrame := []byte{0, 0, 0, 3, 0x41, 4, 5}
	pcmA := bytes.Repeat([]byte{0x11, 0x22}, 1920) // 20 ms stereo s16
	pcmB := bytes.Repeat([]byte{0x33, 0x44}, 1920)

	if err := w.AddVideo(0, true, idr); err != nil {
		t.Fatal(err)
	}
	if err := w.AddAudio(0, pcmA); err != nil {
		t.Fatal(err)
	}
	if err := w.AddAudio(20, pcmB); err != nil {
		t.Fatal(err)
	}
	if err := w.AddVideo(33, false, pFrame); err != nil {
		t.Fatal(err)
	}
	w.MarkEnd(100)
	stats, err := w.Close()
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if stats.DurationMs != 100 {
		t.Fatalf("duration = %d, want 100", stats.DurationMs)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Bytes != uint64(len(raw)) {
		t.Fatalf("stats.Bytes = %d, file = %d", stats.Bytes, len(raw))
	}

	ebmlElem, segment := topLevel(t, raw)
	ebmlKids := children(t, ebmlElem)
	if dt := findByID(ebmlKids, tidDocType); dt == nil || string(dt.data) != "matroska" {
		t.Fatalf("DocType = %+v, want matroska", dt)
	}
	if int64(len(raw))-segment.dataOff != int64(len(segment.data)) {
		t.Fatalf("Segment size not patched: data %d, file rest %d", len(segment.data), int64(len(raw))-segment.dataOff)
	}
	top := children(t, segment)

	// SeekHead entries must point at the elements they name, relative to the
	// Segment data start.
	seekHead := findByID(top, tidSeekHead)
	if seekHead == nil {
		t.Fatal("missing SeekHead")
	}
	seekTargets := map[uint32]int64{}
	for _, seek := range allByID(children(t, *seekHead), tidSeek) {
		kids := children(t, seek)
		idElem := findByID(kids, tidSeekID)
		posElem := findByID(kids, tidSeekPosition)
		if idElem == nil || posElem == nil || len(idElem.data) != 4 {
			t.Fatalf("malformed Seek entry: %x", seek.data)
		}
		targetID := binary.BigEndian.Uint32(idElem.data)
		seekTargets[targetID] = int64(elemUint(t, *posElem))
	}
	for _, wantID := range []uint32{tidInfo, tidTracks, tidCues} {
		rel, ok := seekTargets[wantID]
		if !ok {
			t.Fatalf("SeekHead has no entry for 0x%x", wantID)
		}
		at := int(segment.dataOff + rel)
		if at+4 > len(raw) {
			t.Fatalf("SeekHead target 0x%x out of range: %d", wantID, rel)
		}
		gotID, _, err := parseID(raw[at:])
		if err != nil || gotID != wantID {
			t.Fatalf("SeekHead target 0x%x points at 0x%x (%v)", wantID, gotID, err)
		}
	}

	info := findByID(top, tidInfo)
	if info == nil {
		t.Fatal("missing Info")
	}
	infoKids := children(t, *info)
	if scale := childUint(t, infoKids, tidTimeScale); scale != 1000000 {
		t.Fatalf("TimestampScale = %d", scale)
	}
	durElem := findByID(infoKids, tidDuration)
	if durElem == nil || elemFloat(t, *durElem) != 100 {
		t.Fatalf("Duration = %+v, want 100", durElem)
	}

	tracks := findByID(top, tidTracks)
	if tracks == nil {
		t.Fatal("missing Tracks")
	}
	entries := allByID(children(t, *tracks), tidTrackEntry)
	if len(entries) != 2 {
		t.Fatalf("TrackEntry count = %d, want 2", len(entries))
	}
	v := children(t, entries[0])
	if childUint(t, v, tidTrackNumber) != 1 || childUint(t, v, tidTrackType) != 1 {
		t.Fatalf("video track entry fields wrong: %+v", v)
	}
	if cid := findByID(v, tidCodecID); cid == nil || string(cid.data) != "V_MPEG4/ISO/AVC" {
		t.Fatalf("video CodecID = %+v", cid)
	}
	if cp := findByID(v, tidCodecPrivate); cp == nil || !bytes.Equal(cp.data, avcc) {
		t.Fatalf("video CodecPrivate = %+v, want %x", cp, avcc)
	}
	vid := findByID(v, tidVideo)
	if vid == nil {
		t.Fatal("missing Video element")
	}
	vidKids := children(t, *vid)
	if childUint(t, vidKids, tidPixelWidth) != avcCWidth || childUint(t, vidKids, tidPixelHeight) != avcCHeight {
		t.Fatalf("dimensions = %dx%d", childUint(t, vidKids, tidPixelWidth), childUint(t, vidKids, tidPixelHeight))
	}
	a := children(t, entries[1])
	if childUint(t, a, tidTrackNumber) != 2 || childUint(t, a, tidTrackType) != 2 {
		t.Fatalf("audio track entry fields wrong: %+v", a)
	}
	if cid := findByID(a, tidCodecID); cid == nil || string(cid.data) != "A_PCM/INT/LIT" {
		t.Fatalf("audio CodecID = %+v", cid)
	}
	aud := findByID(a, tidAudio)
	if aud == nil {
		t.Fatal("missing Audio element")
	}
	audKids := children(t, *aud)
	if sr := findByID(audKids, tidSampleRate); sr == nil || elemFloat(t, *sr) != 48000 {
		t.Fatalf("SamplingFrequency = %+v", sr)
	}
	if childUint(t, audKids, tidChannels) != 2 || childUint(t, audKids, tidBitDepth) != 16 {
		t.Fatalf("audio format = %d ch %d bit", childUint(t, audKids, tidChannels), childUint(t, audKids, tidBitDepth))
	}

	clusters := allByID(top, tidCluster)
	if len(clusters) == 0 {
		t.Fatal("no Clusters written")
	}
	blocks := collectBlocks(t, clusters)
	if len(blocks) != 4 {
		t.Fatalf("block count = %d, want 4", len(blocks))
	}
	type wantBlock struct {
		track int
		ts    int64
		key   bool
		data  []byte
	}
	wants := []wantBlock{
		{1, 0, true, idr},
		{2, 0, false, pcmA},
		{2, 20, false, pcmB},
		{1, 33, false, pFrame},
	}
	for i, want := range wants {
		got := blocks[i]
		if got.track != want.track || got.ts != want.ts || got.key != want.key || !bytes.Equal(got.data, want.data) {
			t.Fatalf("block %d = track %d ts %d key %v (%d bytes), want track %d ts %d key %v (%d bytes)",
				i, got.track, got.ts, got.key, len(got.data), want.track, want.ts, want.key, len(want.data))
		}
	}

	// A finished file carries exactly one Cues element, after the clusters, and
	// the rewritten SeekHead points at it (checked above). FFmpeg treats the
	// first Cues it meets as final, so a header placeholder would hide this one.
	cuesList := allByID(top, tidCues)
	if len(cuesList) != 1 {
		t.Fatalf("Cues elements = %d, want 1", len(cuesList))
	}
	if cuesList[0].fileOff <= clusters[len(clusters)-1].fileOff {
		t.Fatalf("Cues at %d is not after the last cluster at %d", cuesList[0].fileOff, clusters[len(clusters)-1].fileOff)
	}
	if stats.Blocks != len(blocks) {
		t.Fatalf("stats.Blocks = %d, want %d", stats.Blocks, len(blocks))
	}
	cues := children(t, cuesList[0])
	points := allByID(cues, tidCuePoint)
	if len(points) != 1 {
		t.Fatalf("CuePoint count = %d, want 1", len(points))
	}
	pkids := children(t, points[0])
	if elemUint(t, *findByID(pkids, tidCueTime)) != 0 {
		t.Fatal("CueTime is not the keyframe timestamp")
	}
	tps := children(t, *findByID(pkids, tidCueTrackPos))
	if childUint(t, tps, tidCueTrack) != 1 {
		t.Fatal("CueTrack is not the video track")
	}
	wantPos := uint64(clusters[0].fileOff - segment.dataOff)
	if got := childUint(t, tps, tidCueCluster); got != wantPos {
		t.Fatalf("CueClusterPosition = %d, want %d", got, wantPos)
	}
}

func TestWriterUnclosedFileIsPlayable(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "tiny.h264"))
	if err != nil {
		t.Fatal(err)
	}
	nals := SplitAnnexB(data)
	sps, pps := ExtractParameterSets(nals)
	cfg, err := ConfigFromSPSPPS(sps, pps)
	if err != nil {
		t.Fatal(err)
	}
	aus := [][][]byte{
		append([][]byte{sps[0], pps[0]}, nals[2], nals[3]),
		{nals[4]},
		{nals[5]},
		{nals[6]},
	}
	type avSample struct {
		data []byte
		key  bool
	}
	var samples []avSample
	for _, au := range aus {
		sample, key, pic := AVCCSample(au)
		if !pic {
			t.Fatal("fixture AU has no picture")
		}
		samples = append(samples, avSample{data: sample, key: key})
	}

	path := filepath.Join(t.TempDir(), "cut.mkv")
	w, err := NewWriter(path, &VideoSpec{Width: cfg.Width, Height: cfg.Height, AvcC: cfg.AvcC}, true)
	if err != nil {
		t.Fatal(err)
	}
	// Keep the writer open, as a killed process would: the header, SeekHead and
	// completed clusters must already be usable.
	defer w.Close()
	pcm := make([]byte, 48000*2*2/50) // 20 ms of stereo 48 kHz silence
	// Five seconds: enough for the keyframe's cluster to exceed the 2 s
	// cluster span and reach the file before Close.
	for ts := int64(0); ts <= 5000; ts += 20 {
		if err := w.AddAudio(ts, pcm); err != nil {
			t.Fatal(err)
		}
	}
	for i, ts := 0, int64(0); ts <= 5000; i, ts = i+1, ts+33 {
		s := samples[i%len(samples)]
		if err := w.AddVideo(ts, s.key, s.data); err != nil {
			t.Fatal(err)
		}
	}
	waitWriterOnDisk(t, w, path)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ebmlElem, segment := topLevel(t, raw)
	if dt := findByID(children(t, ebmlElem), tidDocType); dt == nil || string(dt.data) != "matroska" {
		t.Fatalf("unclosed file lost its EBML header: %+v", dt)
	}
	top := children(t, segment)
	info := findByID(top, tidInfo)
	if info == nil {
		t.Fatal("unclosed file lost Info")
	}
	if dur := findByID(children(t, *info), tidDuration); dur == nil || elemFloat(t, *dur) != 0 {
		t.Fatalf("unclosed Duration = %+v, want placeholder 0", dur)
	}
	clusters := allByID(top, tidCluster)
	if len(clusters) == 0 {
		t.Fatal("no cluster reached the file while the writer was open")
	}
	blocks := collectBlocks(t, clusters)
	if len(blocks) == 0 {
		t.Fatal("no blocks reached the file while the writer was open")
	}
	// The first video block flushed must be the keyframe; audio may open a
	// cluster of its own at timestamp 0 before the keyframe's cluster.
	firstVideo := -1
	for i, b := range blocks {
		if b.track == 1 {
			firstVideo = i
			break
		}
	}
	if firstVideo < 0 || !blocks[firstVideo].key {
		got := "none"
		if firstVideo >= 0 {
			b := blocks[firstVideo]
			got = fmt.Sprintf("track %d ts %d key %v", b.track, b.ts, b.key)
		}
		t.Fatalf("first flushed video block is %s (of %d blocks), want a keyframe", got, len(blocks))
	}
	// The header's SeekHead must still be structurally valid: every target is
	// a real element. Until Close it names Info and Tracks only, with a Void
	// element holding the reserved Cues slot, so there is no empty Cues
	// element for a player to mistake for the index.
	seekHead := findByID(top, tidSeekHead)
	if seekHead == nil {
		t.Fatal("unclosed file lost SeekHead")
	}
	if len(allByID(top, tidCues)) != 0 {
		t.Fatal("unclosed file already carries a Cues element")
	}
	seeks := allByID(children(t, *seekHead), tidSeek)
	if len(seeks) != 2 {
		t.Fatalf("unclosed SeekHead has %d entries, want Info and Tracks only", len(seeks))
	}
	if void := findByID(children(t, *seekHead), 0xec); void == nil {
		t.Fatal("unclosed SeekHead left no Void filler for the Cues slot")
	}
	if int64(len(seekHead.data)) != int64(len(buildSeekHead(0, 0, 0))-12) {
		t.Fatalf("unclosed SeekHead is %d bytes, want the finished size %d", len(seekHead.data), len(buildSeekHead(0, 0, 0))-12)
	}
	for _, seek := range seeks {
		kids := children(t, seek)
		idElem := findByID(kids, tidSeekID)
		posElem := findByID(kids, tidSeekPosition)
		at := int(segment.dataOff + int64(elemUint(t, *posElem)))
		gotID, _, err := parseID(raw[at:])
		if err != nil || gotID != binary.BigEndian.Uint32(idElem.data) {
			t.Fatalf("unclosed SeekHead entry broken: target 0x%x at %d is 0x%x (%v)",
				binary.BigEndian.Uint32(idElem.data), at, gotID, err)
		}
	}

	// A demuxer must accept the unclosed byte stream as-is, as the user's
	// recording after a hard kill would be.
	if ffprobe, err := exec.LookPath("ffprobe"); err == nil {
		cut := filepath.Join(t.TempDir(), "cut-copy.mkv")
		if err := os.WriteFile(cut, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(ffprobe, "-v", "error", "-show_entries", "stream=codec_type", "-of", "csv=p=0", cut).CombinedOutput()
		if err != nil {
			t.Fatalf("ffprobe on unclosed file: %v\n%s", err, out)
		}
		if msg := string(out); !strings.Contains(msg, "video") || !strings.Contains(msg, "audio") {
			t.Fatalf("unclosed file streams = %q, want video and audio", msg)
		}
		if ffmpeg, err := exec.LookPath("ffmpeg"); err == nil {
			cmd := exec.Command(ffmpeg, "-v", "error", "-i", cut, "-f", "null", "-")
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("ffmpeg decode of unclosed file: %v\n%s", err, stderr.String())
			}
			if msg := strings.TrimSpace(stderr.String()); msg != "" {
				t.Fatalf("ffmpeg reported errors on unclosed file:\n%s", msg)
			}
		}
	}
}

// TestWriterFFmpegDecodesSample round-trips a real H.264 stream plus silence
// through the muxer and asks FFmpeg to demux and decode the result. It runs
// where ffmpeg/ffprobe are installed and skips otherwise (CI has no ffmpeg).
func TestWriterFFmpegDecodesSample(t *testing.T) {
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	data, err := os.ReadFile(filepath.Join("testdata", "tiny.h264"))
	if err != nil {
		t.Fatal(err)
	}
	nals := SplitAnnexB(data)
	sps, pps := ExtractParameterSets(nals)
	if len(sps) == 0 || len(pps) == 0 {
		t.Fatal("fixture has no parameter sets")
	}
	cfg, err := ConfigFromSPSPPS(sps, pps)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Width != 160 || cfg.Height != 90 {
		t.Fatalf("fixture dimensions = %dx%d", cfg.Width, cfg.Height)
	}
	// The fixture is SPS, PPS, SEI, IDR, three P slices; each VCL NAL is one
	// access unit here.
	aus := [][][]byte{
		append([][]byte{sps[0], pps[0]}, nals[2], nals[3]),
		{nals[4]},
		{nals[5]},
		{nals[6]},
	}

	path := filepath.Join(t.TempDir(), "ffmpeg-check.mkv")
	w, err := NewWriter(path, &VideoSpec{Width: cfg.Width, Height: cfg.Height, AvcC: cfg.AvcC}, true)
	if err != nil {
		t.Fatal(err)
	}
	for i, au := range aus {
		sample, key, pic := AVCCSample(au)
		if !pic {
			t.Fatalf("AU %d has no picture", i)
		}
		if err := w.AddVideo(int64(i*33), key, sample); err != nil {
			t.Fatal(err)
		}
	}
	// 8 * 20 ms of stereo 48 kHz silence.
	pcm := make([]byte, 48000*2*2/50)
	for i := 0; i < 8; i++ {
		if err := w.AddAudio(int64(i*20), pcm); err != nil {
			t.Fatal(err)
		}
	}
	w.MarkEnd(160)
	if _, err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	out, err := exec.Command(ffprobe, "-v", "error", "-show_streams", "-show_format", "-of", "json", path).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	var probe struct {
		Streams []struct {
			CodecName  string `json:"codec_name"`
			CodecType  string `json:"codec_type"`
			Width      int    `json:"width"`
			Height     int    `json:"height"`
			SampleRate string `json:"sample_rate"`
			Channels   int    `json:"channels"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &probe); err != nil {
		t.Fatalf("ffprobe JSON: %v\n%s", err, out)
	}
	var sawVideo, sawAudio bool
	for _, s := range probe.Streams {
		switch s.CodecType {
		case "video":
			sawVideo = true
			if s.CodecName != "h264" || s.Width != 160 || s.Height != 90 {
				t.Fatalf("video stream = %+v, want h264 160x90", s)
			}
		case "audio":
			sawAudio = true
			if s.CodecName != "pcm_s16le" || s.SampleRate != "48000" || s.Channels != 2 {
				t.Fatalf("audio stream = %+v, want pcm_s16le 48000 Hz stereo", s)
			}
		}
	}
	if !sawVideo || !sawAudio {
		t.Fatalf("ffprobe streams = %+v, want video and audio", probe.Streams)
	}

	// Decode the whole file; any error text fails the test.
	cmd := exec.Command(ffmpeg, "-v", "error", "-i", path, "-f", "null", "-")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("ffmpeg decode: %v\n%s", err, stderr.String())
	}
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		t.Fatalf("ffmpeg reported errors:\n%s", msg)
	}
}

// A source that goes quiet (a resting phone screen, a video-only capture) must
// still reach disk: Tick flushes queued blocks and a cluster that has spanned
// its maximum span without waiting for another block.
// waitWriterOnDisk waits until the writer's background goroutine has handed
// every logical byte (w.Bytes) to the file.
func waitWriterOnDisk(t *testing.T, w *Writer, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		info, err := os.Stat(path)
		if err == nil && info.Size() >= int64(w.Bytes()) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("writer did not reach %d bytes on disk (%v)", w.Bytes(), err)
		}
		time.Sleep(time.Millisecond)
	}
}

// A failure of the background cluster writer is reported by the next
// operation and by Close instead of being lost.
func TestWriterReportsBackgroundWriteError(t *testing.T) {
	avcc := []byte{1, 0x42, 0xc0, 0x0b, 0xff, 0xe1, 0x00, 0x06, 0x67, 1, 2, 3, 4, 5, 0x01, 0x00, 0x03, 0x68, 9, 8, 7}
	path := filepath.Join(t.TempDir(), "broken.mkv")
	w, err := NewWriter(path, &VideoSpec{Width: 160, Height: 90, AvcC: avcc}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.f.Close(); err != nil {
		t.Fatal(err)
	}
	idr := []byte{0, 0, 0, 4, 0x65, 1, 2, 3}
	if err := w.AddVideo(0, true, idr); err != nil {
		t.Fatalf("AddVideo: %v", err)
	}
	if err := w.Tick(maxClusterMs + 10); err != nil {
		t.Fatalf("Tick before the cluster flushed: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for w.Tick(maxClusterMs+20) == nil {
		if time.Now().After(deadline) {
			t.Fatal("a failed background cluster write was not reported")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := w.Close(); err == nil {
		t.Fatal("Close did not report the failed write")
	}
}

func TestWriterTickFlushesQuietSource(t *testing.T) {
	avcc := []byte{1, 0x42, 0xc0, 0x0b, 0xff, 0xe1, 0x00, 0x06, 0x67, 1, 2, 3, 4, 5, 0x01, 0x00, 0x03, 0x68, 9, 8, 7}
	path := filepath.Join(t.TempDir(), "quiet.mkv")
	w, err := NewWriter(path, &VideoSpec{Width: 160, Height: 90, AvcC: avcc}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	idr := []byte{0, 0, 0, 4, 0x65, 1, 2, 3}
	if err := w.AddVideo(0, true, idr); err != nil {
		t.Fatal(err)
	}

	clustersOnDisk := func() []tElem {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		_, seg := topLevel(t, raw)
		return allByID(children(t, seg), tidCluster)
	}
	if got := clustersOnDisk(); len(got) != 0 {
		t.Fatalf("a block inside the interleave window reached the file before Tick: %d clusters", len(got))
	}
	// Past the interleave window the queued IDR is written, but its cluster is
	// still open and buffered.
	if err := w.Tick(interleaveWindowMs + 10); err != nil {
		t.Fatal(err)
	}
	if got := clustersOnDisk(); len(got) != 0 {
		t.Fatalf("cluster flushed before its span elapsed: %d clusters", len(got))
	}
	// Once the cluster has spanned maxClusterMs it reaches the file although no
	// further block ever arrives.
	if err := w.Tick(maxClusterMs + 10); err != nil {
		t.Fatal(err)
	}
	waitWriterOnDisk(t, w, path)
	clusters := clustersOnDisk()
	if len(clusters) != 1 {
		t.Fatalf("clusters on disk = %d, want 1", len(clusters))
	}
	blocks := collectBlocks(t, clusters)
	if len(blocks) != 1 || blocks[0].track != 1 || !blocks[0].key || !bytes.Equal(blocks[0].data, idr) {
		t.Fatalf("flushed blocks = %+v, want the IDR alone", blocks)
	}
	// Tick keeps the recording open: the file is playable as-is, and Close
	// still finishes it normally.
	stats, err := w.Close()
	if err != nil {
		t.Fatal(err)
	}
	if stats.Blocks != 1 {
		t.Fatalf("stats.Blocks = %d, want 1", stats.Blocks)
	}
}

// Closing a writer that never received a block reports zero blocks, so the
// recorder can discard the header-only file instead of calling it saved.
func TestWriterEmptyCloseReportsNoBlocks(t *testing.T) {
	avcc := []byte{1, 0x42, 0xc0, 0x0b, 0xff, 0xe1, 0x00, 0x06, 0x67, 1, 2, 3, 4, 5, 0x01, 0x00, 0x03, 0x68, 9, 8, 7}
	path := filepath.Join(t.TempDir(), "empty.mkv")
	w, err := NewWriter(path, &VideoSpec{Width: 160, Height: 90, AvcC: avcc}, true)
	if err != nil {
		t.Fatal(err)
	}
	stats, err := w.Close()
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if stats.Blocks != 0 {
		t.Fatalf("stats.Blocks = %d, want 0", stats.Blocks)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Bytes != uint64(len(raw)) {
		t.Fatalf("stats.Bytes = %d, file = %d", stats.Bytes, len(raw))
	}
	_, seg := topLevel(t, raw)
	top := children(t, seg)
	if len(allByID(top, tidCluster)) != 0 {
		t.Fatal("a writer without blocks produced a cluster")
	}
	// The finished file still has a single, valid (empty) Cues element.
	cuesList := allByID(top, tidCues)
	if len(cuesList) != 1 || len(children(t, cuesList[0])) != 0 {
		t.Fatalf("empty writer Cues = %d elements", len(cuesList))
	}
}

func TestWriterAddVideoOwned(t *testing.T) {
	cfg, video, keys := tinyFixture(t)
	write := func(owned bool) []byte {
		path := filepath.Join(t.TempDir(), "out.mkv")
		w, err := NewWriter(path, &VideoSpec{Width: cfg.Width, Height: cfg.Height, AvcC: cfg.AvcC}, false)
		if err != nil {
			t.Fatalf("NewWriter: %v", err)
		}
		for i, s := range video {
			buf := append([]byte(nil), s...)
			if owned {
				err = w.AddVideoOwned(int64(i)*33, keys[i], buf)
			} else {
				err = w.AddVideo(int64(i)*33, keys[i], buf)
			}
			if err != nil {
				t.Fatalf("add sample %d: %v", i, err)
			}
			last := &w.pending[len(w.pending)-1]
			same := &last.data[0] == &buf[0]
			if owned && !same {
				t.Fatalf("sample %d: AddVideoOwned copied the sample", i)
			}
			if !owned && same {
				t.Fatalf("sample %d: AddVideo did not copy the sample", i)
			}
		}
		if _, err := w.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if a, b := write(true), write(false); !bytes.Equal(a, b) {
		t.Fatalf("AddVideoOwned output differs from AddVideo (%d vs %d bytes)", len(a), len(b))
	}
}
