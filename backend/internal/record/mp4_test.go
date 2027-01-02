package record

import (
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// tbox is one parsed MP4 box: its four-character type and payload (after the
// 8-byte header).
type tbox struct {
	typ     string
	payload []byte
}

// parseBoxes splits a concatenation of boxes. A box whose payload is a
// container is split further by mp4Children() on demand.
func mp4ParseBoxes(t *testing.T, b []byte) []tbox {
	t.Helper()
	var out []tbox
	for len(b) > 0 {
		if len(b) < 8 {
			t.Fatalf("truncated box header: %d bytes left", len(b))
		}
		size := binary.BigEndian.Uint32(b[:4])
		typ := string(b[4:8])
		if size == 1 {
			if len(b) < 16 {
				t.Fatal("truncated largesize box")
			}
			size = uint32(binary.BigEndian.Uint64(b[8:16]))
			out = append(out, tbox{typ: typ, payload: b[16:size]})
			b = b[size:]
			continue
		}
		if size < 8 || int(size) > len(b) {
			t.Fatalf("box %q has size %d in a %d-byte buffer", typ, size, len(b))
		}
		out = append(out, tbox{typ: typ, payload: b[8:size]})
		b = b[size:]
	}
	return out
}

func mp4Children(t *testing.T, b tbox) []tbox {
	t.Helper()
	return mp4ParseBoxes(t, b.payload)
}

func mp4Child(t *testing.T, b tbox, typ string) tbox {
	t.Helper()
	for _, c := range mp4Children(t, b) {
		if c.typ == typ {
			return c
		}
	}
	t.Fatalf("box %q has no %q child", b.typ, typ)
	return tbox{}
}

func mp4ChildOK(t *testing.T, b tbox, typ string) (tbox, bool) {
	t.Helper()
	for _, c := range mp4Children(t, b) {
		if c.typ == typ {
			return c, true
		}
	}
	return tbox{}, false
}

// fullBody returns the payload of a full box after version and flags.
func fullBody(t *testing.T, b tbox) (version byte, flags uint32, body []byte) {
	t.Helper()
	if len(b.payload) < 4 {
		t.Fatalf("box %q too short for a full box", b.typ)
	}
	return b.payload[0], uint32(b.payload[1])<<16 | uint32(b.payload[2])<<8 | uint32(b.payload[3]), b.payload[4:]
}

func u32(b []byte, off int) uint32 { return binary.BigEndian.Uint32(b[off:]) }
func u64(b []byte, off int) uint64 { return binary.BigEndian.Uint64(b[off:]) }

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// mp4TestFile is one file written by the tests: the box tree plus the samples
// fed in, for byte-exact reconstruction.
type mp4TestFile struct {
	path    string
	ftyp    tbox
	mdat    tbox
	moov    tbox
	raw     []byte
	samples [][][]byte // per track (video, audio): the sample payloads fed in
}

func writeTestMP4(t *testing.T, video *MP4VideoSpec, audio *MP4AudioSpec, add func(w *MP4Writer) error) mp4TestFile {
	t.Helper()
	path := filepath.Join(t.TempDir(), "out.mp4")
	w, err := NewMP4Writer(path, video, audio)
	if err != nil {
		t.Fatalf("NewMP4Writer: %v", err)
	}
	if err := add(w); err != nil {
		t.Fatalf("add samples: %v", err)
	}
	stats, err := w.Close()
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	raw := readFile(t, path)
	if uint64(len(raw)) != stats.Bytes {
		t.Fatalf("stats.Bytes = %d, file is %d bytes", stats.Bytes, len(raw))
	}
	top := mp4ParseBoxes(t, raw)
	if len(top) != 3 || top[0].typ != "ftyp" || top[1].typ != "mdat" || top[2].typ != "moov" {
		t.Fatalf("top-level boxes = %v, want ftyp, mdat, moov", mp4BoxTypes(top))
	}
	// The mdat largesize covers everything between ftyp and moov.
	mdatSize := binary.BigEndian.Uint64(raw[32+8 : 32+16])
	if int(mdatSize) != len(raw)-32-len(top[2].payload)-8 {
		t.Fatalf("mdat largesize = %d, want %d", mdatSize, len(raw)-32-len(top[2].payload)-8)
	}
	return mp4TestFile{path: path, ftyp: top[0], mdat: top[1], moov: top[2], raw: raw}
}

func mp4BoxTypes(list []tbox) []string {
	out := make([]string, len(list))
	for i, b := range list {
		out[i] = b.typ
	}
	return out
}

// trackSamples reconstructs the sample payloads of one trak from its sample
// tables (stsc, stco, stsz) and the mdat bytes, proving the tables address the
// media data correctly.
func trackSamples(t *testing.T, f mp4TestFile, trak tbox) [][]byte {
	t.Helper()
	stbl := mp4Child(t, mp4Child(t, mp4Child(t, mp4Child(t, trak, "mdia"), "minf"), "stbl"), "stsz")
	_, _, stsz := fullBody(t, stbl)
	count := int(u32(stsz, 4))
	sizes := make([]uint32, count)
	for i := range sizes {
		sizes[i] = u32(stsz, 8+i*4)
	}
	stblBox := mp4Child(t, mp4Child(t, mp4Child(t, trak, "mdia"), "minf"), "stbl")
	stscBox := mp4Child(t, stblBox, "stsc")
	_, _, stsc := fullBody(t, stscBox)
	entries := int(u32(stsc, 0))
	type stscEntry struct{ firstChunk, perChunk uint32 }
	stscEntries := make([]stscEntry, entries)
	for i := range stscEntries {
		stscEntries[i] = stscEntry{u32(stsc, 4+i*12), u32(stsc, 8+i*12)}
		if u32(stsc, 12+i*12) != 1 {
			t.Fatalf("stsc sample_description_index = %d, want 1", u32(stsc, 12+i*12))
		}
	}
	var offsets []uint64
	if stco, ok := mp4ChildOK(t, stblBox, "stco"); ok {
		_, _, body := fullBody(t, stco)
		for i := 0; i < int(u32(body, 0)); i++ {
			offsets = append(offsets, uint64(u32(body, 4+i*4)))
		}
	} else {
		co64 := mp4Child(t, stblBox, "co64")
		_, _, body := fullBody(t, co64)
		for i := 0; i < int(u32(body, 0)); i++ {
			offsets = append(offsets, u64(body, 4+i*8))
		}
	}
	mdatStart := mdatPayloadStart(t, f.raw)
	var out [][]byte
	sample := 0
	entry := 0
	for chunk := 0; chunk < len(offsets); chunk++ {
		for entry+1 < len(stscEntries) && uint32(chunk+1) >= stscEntries[entry+1].firstChunk {
			entry++
		}
		pos := int(offsets[chunk])
		for n := uint32(0); n < stscEntries[entry].perChunk; n++ {
			if sample >= count {
				t.Fatalf("chunks address more samples than stsz lists (%d)", count)
			}
			size := int(sizes[sample])
			if pos < mdatStart || pos+size > len(f.raw) {
				t.Fatalf("sample %d at %d+%d is outside the mdat", sample, pos, size)
			}
			out = append(out, append([]byte(nil), f.raw[pos:pos+size]...))
			pos += size
			sample++
		}
	}
	if sample != count {
		t.Fatalf("chunk tables address %d samples, stsz lists %d", sample, count)
	}
	return out
}

// mdatPayloadStart finds the top-level mdat box in a whole file and returns
// the offset of its payload (past the 8-byte header or the 16-byte largesize
// header), so sample reconstruction works for both the default ftyp/mdat/moov
// layout and the faststart ftyp/moov/mdat layout.
func mdatPayloadStart(t *testing.T, raw []byte) int {
	t.Helper()
	for off := 0; off < len(raw); {
		if off+8 > len(raw) {
			t.Fatalf("truncated top-level box at %d", off)
		}
		size := int(binary.BigEndian.Uint32(raw[off:]))
		hdr := 8
		if size == 1 {
			if off+16 > len(raw) {
				t.Fatalf("truncated largesize box at %d", off)
			}
			size = int(binary.BigEndian.Uint64(raw[off+8:]))
			hdr = 16
		}
		if size < hdr || off+size > len(raw) {
			t.Fatalf("top-level box at %d has invalid size %d", off, size)
		}
		if string(raw[off+4:off+8]) == "mdat" {
			return off + hdr
		}
		off += size
	}
	t.Fatalf("no mdat box in %d bytes", len(raw))
	return 0
}

func parseStts(t *testing.T, stbl tbox) [][2]uint32 {
	t.Helper()
	box := mp4Child(t, stbl, "stts")
	_, _, body := fullBody(t, box)
	n := int(u32(body, 0))
	out := make([][2]uint32, n)
	for i := range out {
		out[i] = [2]uint32{u32(body, 4+i*8), u32(body, 8+i*8)}
	}
	return out
}

func mp4FindTrak(t *testing.T, moov tbox, handler string) tbox {
	t.Helper()
	for _, c := range mp4Children(t, moov) {
		if c.typ != "trak" {
			continue
		}
		hdlr := mp4Child(t, mp4Child(t, c, "mdia"), "hdlr")
		if string(hdlr.payload[8:12]) == handler {
			return c
		}
	}
	t.Fatalf("no %q track in moov", handler)
	return tbox{}
}

func TestMP4WriterStructure(t *testing.T) {
	cfg, video, keys := tinyFixture(t)
	audioFrames := [][]byte{
		{0x21, 0x10, 0x04, 0x60, 0x8c, 0x1c},
		{0x21, 0x10, 0x04, 0x60, 0x8c, 0x1d, 0x00},
		{0x21, 0x10, 0x04, 0x60},
		{0x21, 0x10, 0x04, 0x60, 0x8c},
		{0x21, 0x10},
	}
	audioDurations := []int{1024, 1024, 1024, 1024, 352}
	asc := []byte{0x11, 0x90}
	videoSpec := &MP4VideoSpec{Width: cfg.Width, Height: cfg.Height, AvcC: cfg.AvcC}
	audioSpec := &MP4AudioSpec{SampleRate: 48000, Channels: 2, AudioSpecificConfig: asc, EncoderDelay: 1024}
	videoTimes := []int64{0, 33, 66, 100}
	f := writeTestMP4(t, videoSpec, audioSpec, func(w *MP4Writer) error {
		for i, s := range video {
			if err := w.AddVideo(videoTimes[i], keys[i], s); err != nil {
				return err
			}
		}
		pts := int64(0)
		for i, frame := range audioFrames {
			if err := w.AddAudio(pts, audioDurations[i], frame); err != nil {
				return err
			}
			pts += int64(audioDurations[i])
		}
		return nil
	})

	// ftyp: major isom, minor 512, four compatible brands.
	if got := string(f.ftyp.payload[:4]); got != "isom" {
		t.Fatalf("major brand = %q", got)
	}
	if len(f.ftyp.payload) != 24 || u32(f.ftyp.payload, 4) != 512 {
		t.Fatalf("ftyp payload = % x", f.ftyp.payload)
	}

	moov := f.moov
	mvhd := mp4Child(t, moov, "mvhd")
	version, flags, body := fullBody(t, mvhd)
	if version != 0 || flags != 0 {
		t.Fatalf("mvhd version %d flags %d", version, flags)
	}
	if ts, dur := u32(body, 8), u32(body, 12); ts != 1000 || dur != 134 {
		t.Fatalf("mvhd timescale/duration = %d/%d, want 1000/134", ts, dur)
	}
	if next := u32(body, len(body)-4); next != 3 {
		t.Fatalf("mvhd next_track_ID = %d, want 3", next)
	}
	if got := mp4BoxTypes(mp4Children(t, moov)); strings.Join(got, ",") != "mvhd,trak,trak" {
		t.Fatalf("moov children = %v", got)
	}

	// Video track: 4 samples at 0/33/66/100 ms, the last held for its frame
	// interval (34 ms), so 134 ms and 12060 ticks.
	vt := mp4FindTrak(t, moov, "vide")
	tkhd := mp4Child(t, vt, "tkhd")
	if _, _, b := fullBody(t, tkhd); u32(b, 8) != 1 || u32(b, 16) != 134 {
		t.Fatalf("video tkhd id/duration = %d/%d, want 1/134", u32(b, 8), u32(b, 16))
	}
	if w, h := u32(tkhd.payload, len(tkhd.payload)-8), u32(tkhd.payload, len(tkhd.payload)-4); w != uint32(cfg.Width)<<16 || h != uint32(cfg.Height)<<16 {
		t.Fatalf("tkhd size = %d/%d", w, h)
	}
	mdia := mp4Child(t, vt, "mdia")
	mdhd := mp4Child(t, mdia, "mdhd")
	if _, _, b := fullBody(t, mdhd); u32(b, 8) != 90000 || u32(b, 12) != 12060 {
		t.Fatalf("video mdhd timescale/duration = %d/%d, want 90000/12060", u32(b, 8), u32(b, 12))
	}
	if _, ok := mp4ChildOK(t, vt, "edts"); ok {
		t.Fatal("video track has an edit list")
	}
	vstbl := mp4Child(t, mp4Child(t, mdia, "minf"), "stbl")
	if got := parseStts(t, vstbl); len(got) != 2 || got[0] != [2]uint32{2, 2970} || got[1] != [2]uint32{2, 3060} {
		t.Fatalf("video stts = %v, want [(2,2970) (2,3060)]", got)
	}
	stss := mp4Child(t, vstbl, "stss")
	if _, _, b := fullBody(t, stss); u32(b, 0) != 1 || u32(b, 4) != 1 {
		t.Fatalf("stss = % x, want sample 1 only", b)
	}
	stsd := mp4Child(t, vstbl, "stsd")
	if _, _, b := fullBody(t, stsd); u32(b, 0) != 1 {
		t.Fatalf("video stsd entry count = %d", u32(b, 0))
	}
	entries := mp4ParseBoxes(t, stsd.payload[8:])
	if len(entries) != 1 || entries[0].typ != "avc1" {
		t.Fatalf("video sample entry = %v", mp4BoxTypes(entries))
	}
	avc1 := entries[0]
	if w, h := binary.BigEndian.Uint16(avc1.payload[24:]), binary.BigEndian.Uint16(avc1.payload[26:]); int(w) != cfg.Width || int(h) != cfg.Height {
		t.Fatalf("avc1 size = %dx%d, want %dx%d", w, h, cfg.Width, cfg.Height)
	}
	avcC := mp4EntryChild(t, avc1, "avcC")
	if !bytes.Equal(avcC.payload, cfg.AvcC) {
		t.Fatalf("avcC = % x, want % x", avcC.payload, cfg.AvcC)
	}
	if got := trackSamples(t, f, vt); len(got) != len(video) {
		t.Fatalf("reconstructed %d video samples, want %d", len(got), len(video))
	} else {
		for i := range video {
			if !bytes.Equal(got[i], video[i]) {
				t.Fatalf("video sample %d differs from the data fed in", i)
			}
		}
	}

	// Audio track: 5 AAC frames, the last one 352 samples long; the edit list
	// skips the 1024 priming samples, presenting 3424 samples = 71 ms.
	at := mp4FindTrak(t, moov, "soun")
	if kids := mp4Children(t, at); len(kids) != 3 || kids[0].typ != "tkhd" || kids[1].typ != "edts" || kids[2].typ != "mdia" {
		t.Fatalf("audio trak boxes = %v, want tkhd, edts, mdia", kids)
	}
	edts := mp4Child(t, at, "edts")
	elst := mp4Child(t, edts, "elst")
	version, _, elstBody := fullBody(t, elst)
	if version != 0 || u32(elstBody, 0) != 1 {
		t.Fatalf("elst version %d entries %d", version, u32(elstBody, 0))
	}
	if seg, media := u32(elstBody, 4), u32(elstBody, 8); seg != 71 || media != 1024 {
		t.Fatalf("elst segment_duration/media_time = %d/%d, want 71/1024", seg, media)
	}
	if rate := binary.BigEndian.Uint32(elstBody[12:]); rate != 0x00010000 {
		t.Fatalf("elst rate = %#x", rate)
	}
	atkhd := mp4Child(t, at, "tkhd")
	_, _, tkhdBody := fullBody(t, atkhd)
	if id, dur := u32(tkhdBody, 8), u32(tkhdBody, 16); id != 2 || dur != 71 {
		t.Fatalf("audio tkhd id/duration = %d/%d, want 2/71", id, dur)
	}
	if vol := binary.BigEndian.Uint16(atkhd.payload[36:]); vol != 0x0100 {
		t.Fatalf("audio tkhd volume = %#x, want 0x100", vol)
	}
	atmdia := mp4Child(t, at, "mdia")
	atmdhd := mp4Child(t, atmdia, "mdhd")
	if _, _, b := fullBody(t, atmdhd); u32(b, 8) != 48000 || u32(b, 12) != 4448 {
		t.Fatalf("audio mdhd timescale/duration = %d/%d, want 48000/4448", u32(b, 8), u32(b, 12))
	}
	astbl := mp4Child(t, mp4Child(t, atmdia, "minf"), "stbl")
	if got := parseStts(t, astbl); len(got) != 2 || got[0] != [2]uint32{4, 1024} || got[1] != [2]uint32{1, 352} {
		t.Fatalf("audio stts = %v, want [(4,1024) (1,352)]", got)
	}
	if _, ok := mp4ChildOK(t, astbl, "stss"); ok {
		t.Fatal("audio track has a sync sample table")
	}
	astsd := mp4Child(t, astbl, "stsd")
	aentries := mp4ParseBoxes(t, mp4StsdEntries(t, astsd))
	if len(aentries) != 1 || aentries[0].typ != "mp4a" {
		t.Fatalf("audio sample entry = %v", mp4BoxTypes(aentries))
	}
	mp4a := aentries[0]
	if ch, ss, sr := binary.BigEndian.Uint16(mp4a.payload[16:]), binary.BigEndian.Uint16(mp4a.payload[18:]), u32(mp4a.payload, 24); ch != 2 || ss != 16 || sr != 48000<<16 {
		t.Fatalf("mp4a channels/samplesize/rate = %d/%d/%#x", ch, ss, sr)
	}
	esds := mp4EntryChild(t, mp4a, "esds")
	if _, _, b := fullBody(t, esds); !esdsHasConfig(t, b, asc) {
		t.Fatalf("esds does not carry the AudioSpecificConfig % x: % x", asc, b)
	}
	if got := trackSamples(t, f, at); len(got) != len(audioFrames) {
		t.Fatalf("reconstructed %d audio frames, want %d", len(got), len(audioFrames))
	} else {
		for i := range audioFrames {
			if !bytes.Equal(got[i], audioFrames[i]) {
				t.Fatalf("audio frame %d differs from the data fed in", i)
			}
		}
	}
}

// Media Foundation refuses a file whose dref box ends before its url entry
// (MF_E_UNSUPPORTED_BYTESTREAM_TYPE), so the dinf/dref boxes must be exactly
// one dref holding one self-contained url entry.
func TestMP4DinfDref(t *testing.T) {
	cfg, video, keys := tinyFixture(t)
	f := writeTestMP4(t, &MP4VideoSpec{Width: cfg.Width, Height: cfg.Height, AvcC: cfg.AvcC}, nil, func(w *MP4Writer) error {
		for i, s := range video {
			if err := w.AddVideo(int64(i*33), keys[i], s); err != nil {
				return err
			}
		}
		return nil
	})
	vt := mp4FindTrak(t, f.moov, "vide")
	minf := mp4Child(t, mp4Child(t, vt, "mdia"), "minf")
	dinf := mp4Child(t, minf, "dinf")
	if got := mp4BoxTypes(mp4Children(t, dinf)); len(got) != 1 || got[0] != "dref" {
		t.Fatalf("dinf children = %v, want [dref]", got)
	}
	dref := mp4Child(t, dinf, "dref")
	version, flags, body := fullBody(t, dref)
	if version != 0 || flags != 0 || u32(body, 0) != 1 {
		t.Fatalf("dref version %d flags %d entries %d", version, flags, u32(body, 0))
	}
	urls := mp4ParseBoxes(t, body[4:])
	if len(urls) != 1 || urls[0].typ != "url " {
		t.Fatalf("dref entries = %v, want [url ]", mp4BoxTypes(urls))
	}
	if _, flags, _ := fullBody(t, urls[0]); flags != 1 {
		t.Fatalf("url flags = %d, want 1 (self-contained)", flags)
	}
}

func mp4StsdEntries(t *testing.T, stsd tbox) []byte {
	t.Helper()
	_, _, b := fullBody(t, stsd)
	if u32(b, 0) != 1 {
		t.Fatalf("audio stsd entry count = %d", u32(b, 0))
	}
	return b[4:]
}

// mp4EntryChild finds a child box of a sample entry (avc1 or mp4a), whose
// fixed fields precede the child boxes: 78 bytes for VisualSampleEntry, 28 for
// AudioSampleEntry.
func mp4EntryChild(t *testing.T, entry tbox, typ string) tbox {
	t.Helper()
	fixed := 0
	switch entry.typ {
	case "avc1":
		fixed = 78
	case "mp4a":
		fixed = 28
	default:
		t.Fatalf("unexpected sample entry %q", entry.typ)
	}
	if len(entry.payload) < fixed {
		t.Fatalf("sample entry %q is %d bytes, shorter than its %d-byte fixed part", entry.typ, len(entry.payload), fixed)
	}
	for _, c := range mp4ParseBoxes(t, entry.payload[fixed:]) {
		if c.typ == typ {
			return c
		}
	}
	t.Fatalf("sample entry %q has no %q child", entry.typ, typ)
	return tbox{}
}

// esdsHasConfig walks the MPEG-4 descriptors of an esds payload and reports
// whether the DecoderSpecificInfo equals want.
func esdsHasConfig(t *testing.T, b, want []byte) bool {
	t.Helper()
	readLen := func(b []byte) (int, int) {
		n, used := 0, 0
		for {
			if len(b) <= used {
				t.Fatal("truncated descriptor length")
			}
			c := b[used]
			used++
			n = n<<7 | int(c&0x7f)
			if c&0x80 == 0 {
				return n, used
			}
		}
	}
	if len(b) < 2 || b[0] != 0x03 {
		t.Fatalf("esds does not start with an ES descriptor: % x", b)
	}
	n, used := readLen(b[1:])
	es := b[1+used : 1+used+n]
	es = es[3:] // ES_ID (2) + flags (1)
	if len(es) < 2 || es[0] != 0x04 {
		t.Fatalf("missing DecoderConfigDescriptor: % x", es)
	}
	n, used = readLen(es[1:])
	dcd := es[1+used : 1+used+n]
	if len(dcd) < 14 || dcd[0] != 0x40 || dcd[1] != 0x15 {
		t.Fatalf("DecoderConfigDescriptor header = % x", dcd[:min(14, len(dcd))])
	}
	dsi := dcd[13:]
	if len(dsi) < 2 || dsi[0] != 0x05 {
		t.Fatalf("missing DecoderSpecificInfo: % x", dsi)
	}
	n, used = readLen(dsi[1:])
	return bytes.Equal(dsi[1+used:1+used+n], want)
}

func TestMP4WriterTracksAndTiming(t *testing.T) {
	cfg, video, keys := tinyFixture(t)
	videoSpec := &MP4VideoSpec{Width: cfg.Width, Height: cfg.Height, AvcC: cfg.AvcC}
	asc := []byte{0x11, 0x90}
	audioSpec := &MP4AudioSpec{SampleRate: 48000, Channels: 2, AudioSpecificConfig: asc, EncoderDelay: 1024}

	// Video only: one trak, no edit list, duration from the samples.
	f := writeTestMP4(t, videoSpec, nil, func(w *MP4Writer) error {
		for i, s := range video {
			if err := w.AddVideo(int64(i*33), keys[i], s); err != nil {
				return err
			}
		}
		w.MarkEnd(500)
		return nil
	})
	if got := mp4BoxTypes(mp4Children(t, f.moov)); strings.Join(got, ",") != "mvhd,trak" {
		t.Fatalf("video-only moov children = %v", got)
	}
	// The end hint holds the last picture until 500 ms.
	if _, _, b := fullBody(t, mp4Child(t, f.moov, "mvhd")); u32(b, 12) != 500 {
		t.Fatalf("video-only duration = %d ms, want 500", u32(b, 12))
	}
	vt := mp4FindTrak(t, f.moov, "vide")
	if _, _, b := fullBody(t, mp4Child(t, mp4Child(t, vt, "mdia"), "mdhd")); u32(b, 12) != 45000 {
		t.Fatalf("video-only mdhd duration = %d ticks, want 45000", u32(b, 12))
	}

	// Audio only, with priming: one trak with id 1, the edit list skips the
	// 1024 priming samples, duration is the presented 1024 samples = 21 ms.
	f = writeTestMP4(t, nil, audioSpec, func(w *MP4Writer) error {
		if err := w.AddAudio(0, 1024, []byte{1, 2, 3}); err != nil {
			return err
		}
		return w.AddAudio(1024, 1024, []byte{4, 5, 6})
	})
	if got := mp4BoxTypes(mp4Children(t, f.moov)); strings.Join(got, ",") != "mvhd,trak" {
		t.Fatalf("audio-only moov children = %v", got)
	}
	at := mp4FindTrak(t, f.moov, "soun")
	if _, _, b := fullBody(t, mp4Child(t, at, "tkhd")); u32(b, 8) != 1 || u32(b, 16) != 21 {
		t.Fatalf("audio-only tkhd id/duration = %d/%d, want 1/21", u32(b, 8), u32(b, 16))
	}
	if _, _, b := fullBody(t, mp4Child(t, f.moov, "mvhd")); u32(b, 12) != 21 {
		t.Fatalf("audio-only movie duration = %d ms, want 21", u32(b, 12))
	}
	elst := mp4Child(t, mp4Child(t, at, "edts"), "elst")
	if _, _, b := fullBody(t, elst); u32(b, 4) != 21 || u32(b, 8) != 1024 {
		t.Fatalf("audio-only elst = %d/%d, want 21/1024", u32(b, 4), u32(b, 8))
	}

	// No priming delay: no edit list, duration is the whole media.
	noDelay := &MP4AudioSpec{SampleRate: 44100, Channels: 2, AudioSpecificConfig: []byte{0x12, 0x10}}
	f = writeTestMP4(t, nil, noDelay, func(w *MP4Writer) error {
		for i := 0; i < 2; i++ {
			if err := w.AddAudio(int64(i*1024), 1024, []byte{byte(i)}); err != nil {
				return err
			}
		}
		return nil
	})
	at = mp4FindTrak(t, f.moov, "soun")
	if _, ok := mp4ChildOK(t, at, "edts"); ok {
		t.Fatal("audio track without priming has an edit list")
	}
	if _, _, b := fullBody(t, mp4Child(t, at, "tkhd")); u32(b, 16) != 46 {
		t.Fatalf("44.1 kHz duration = %d ms, want 46", u32(b, 16))
	}
}

func TestMP4WriterErrors(t *testing.T) {
	dir := t.TempDir()
	cfg, video, keys := tinyFixture(t)
	videoSpec := &MP4VideoSpec{Width: cfg.Width, Height: cfg.Height, AvcC: cfg.AvcC}
	audioSpec := &MP4AudioSpec{SampleRate: 48000, Channels: 2, AudioSpecificConfig: []byte{0x11, 0x90}}
	if _, err := NewMP4Writer(filepath.Join(dir, "none.mp4"), nil, nil); err == nil {
		t.Fatal("writer with no tracks was created")
	}
	if _, err := NewMP4Writer(filepath.Join(dir, "bad-v.mp4"), &MP4VideoSpec{Width: 0, Height: 90, AvcC: cfg.AvcC}, nil); err == nil {
		t.Fatal("writer with a zero width was created")
	}
	if _, err := NewMP4Writer(filepath.Join(dir, "bad-a.mp4"), nil, &MP4AudioSpec{SampleRate: 48000, Channels: 2}); err == nil {
		t.Fatal("writer with no AudioSpecificConfig was created")
	}

	// Audio frames must be contiguous and start at sample 0.
	w, err := NewMP4Writer(filepath.Join(dir, "gap.mp4"), nil, audioSpec)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.AddAudio(1024, 1024, []byte{1}); err == nil {
		t.Fatal("audio track not starting at 0 was accepted")
	}
	if err := w.AddAudio(0, 1024, []byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := w.AddAudio(2048, 1024, []byte{2}); err == nil {
		t.Fatal("audio frame after a gap was accepted")
	}
	if _, err := w.Close(); err != nil {
		t.Fatalf("Close after rejected frames: %v", err)
	}

	// Empty close: no moov, Blocks == 0, no error.
	empty := filepath.Join(dir, "empty.mp4")
	w, err = NewMP4Writer(empty, videoSpec, nil)
	if err != nil {
		t.Fatal(err)
	}
	stats, err := w.Close()
	if err != nil {
		t.Fatalf("empty Close: %v", err)
	}
	if stats.Blocks != 0 {
		t.Fatalf("empty Close blocks = %d, want 0", stats.Blocks)
	}
	if raw := readFile(t, empty); len(raw) != 48 {
		t.Fatalf("empty file is %d bytes, want just ftyp and the mdat header", len(raw))
	}

	// Adds after Close are rejected.
	w, err = NewMP4Writer(filepath.Join(dir, "late.mp4"), videoSpec, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.AddVideo(0, keys[0], video[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.AddVideo(33, false, video[1]); err == nil {
		t.Fatal("AddVideo after Close was accepted")
	}

	// Invalid audio frames.
	w, err = NewMP4Writer(filepath.Join(dir, "dur.mp4"), nil, audioSpec)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.AddAudio(0, 0, []byte{1}); err == nil {
		t.Fatal("zero-duration audio frame was accepted")
	}
	if err := w.AddAudio(-1, 1024, []byte{1}); err == nil {
		t.Fatal("negative audio timestamp was accepted")
	}
	w.Close()
}

func TestMP4ChunkOffsetsWide(t *testing.T) {
	small := mp4ChunkOffsets([]mp4Chunk{{offset: 48, count: 3}, {offset: 500, count: 1}}, 0, false)
	if typ := string(small[4:8]); typ != "stco" {
		t.Fatalf("small offsets use %q, want stco", typ)
	}
	wide := mp4ChunkOffsets([]mp4Chunk{{offset: 48, count: 1}, {offset: 1 << 33, count: 1}}, 0, false)
	if typ := string(wide[4:8]); typ != "co64" {
		t.Fatalf("wide offsets use %q, want co64", typ)
	}
	if off := u64(wide, 16+8); off != 1<<33 {
		t.Fatalf("co64 second offset = %d", off)
	}
	// A faststart shift that pushes an in-range offset past 4 GiB switches the
	// table to co64 and stores the shifted offset.
	shifted := mp4ChunkOffsets([]mp4Chunk{{offset: math.MaxUint32 - 100, count: 1}}, 400, false)
	if typ := string(shifted[4:8]); typ != "co64" {
		t.Fatalf("shifted offsets use %q, want co64", typ)
	}
	if off := u64(shifted, 16); off != uint64(math.MaxUint32-100+400) {
		t.Fatalf("shifted co64 offset = %d, want %d", off, uint64(math.MaxUint32-100+400))
	}
	// forceWide stores offsets in co64 even when they would fit stco.
	forced := mp4ChunkOffsets([]mp4Chunk{{offset: 48, count: 1}}, 24, true)
	if typ := string(forced[4:8]); typ != "co64" {
		t.Fatalf("forced offsets use %q, want co64", typ)
	}
	if off := u64(forced, 16); off != 72 {
		t.Fatalf("forced co64 offset = %d, want 72", off)
	}
}

// stripADTSFixture splits the 44.1 kHz AAC-LC fixture (an ADTS stream) into
// raw access units the MP4 audio track can carry.
func stripADTSFixture(t *testing.T) [][]byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "decode", "testdata", "tone.aac"))
	if err != nil {
		t.Skipf("AAC fixture missing: %v", err)
	}
	var units [][]byte
	for off := 0; off+7 <= len(b); {
		if b[off] != 0xFF || b[off+1]&0xF0 != 0xF0 {
			t.Fatalf("no ADTS sync at %d", off)
		}
		length := int(b[off+3]&0x03)<<11 | int(b[off+4])<<3 | int(b[off+5])>>5
		if length < 7 || off+length > len(b) {
			t.Fatalf("bad ADTS frame length %d at %d", length, off)
		}
		units = append(units, append([]byte(nil), b[off+7:off+length]...))
		off += length
	}
	return units
}

// TestMP4FFmpegDecodes builds an MP4 from the H.264 fixture and real AAC-LC
// frames and lets FFmpeg demux and decode it, which checks the box layout
// against an independent reader. It runs where ffmpeg is installed and skips
// otherwise (CI has no ffmpeg).
func TestMP4FFmpegDecodes(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	cfg, video, keys := tinyFixture(t)
	units := stripADTSFixture(t)
	if len(units) < 10 {
		t.Fatalf("AAC fixture has only %d frames", len(units))
	}
	f := writeTestMP4(t, &MP4VideoSpec{Width: cfg.Width, Height: cfg.Height, AvcC: cfg.AvcC},
		&MP4AudioSpec{SampleRate: 44100, Channels: 2, AudioSpecificConfig: []byte{0x12, 0x10}},
		func(w *MP4Writer) error {
			for i, s := range video {
				if err := w.AddVideo(int64(i*33), keys[i], s); err != nil {
					return err
				}
			}
			for i, u := range units {
				if err := w.AddAudio(int64(i*1024), 1024, u); err != nil {
					return err
				}
			}
			return nil
		})

	// Decode everything: any demux or decode error fails.
	cmd := exec.Command(ffmpeg, "-v", "error", "-nostdin", "-i", f.path, "-f", "null", "-")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("ffmpeg decode: %v\n%s", err, stderr.String())
	}
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		t.Fatalf("ffmpeg reported errors:\n%s", msg)
	}
	// Both streams are recognized with the right codecs.
	probe := exec.Command(ffmpeg, "-hide_banner", "-nostdin", "-i", f.path, "-f", "null", "-")
	out, _ := probe.CombinedOutput()
	for _, want := range []string{"Video: h264", "Audio: aac", "160x90"} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("ffmpeg stream listing lacks %q:\n%s", want, out)
		}
	}
}

func TestMP4WriterAddVideoOwned(t *testing.T) {
	cfg, video, keys := tinyFixture(t)
	videoSpec := &MP4VideoSpec{Width: cfg.Width, Height: cfg.Height, AvcC: cfg.AvcC}

	write := func(owned bool) []byte {
		path := filepath.Join(t.TempDir(), "out.mp4")
		w, err := NewMP4Writer(path, videoSpec, nil)
		if err != nil {
			t.Fatalf("NewMP4Writer: %v", err)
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
		return readFile(t, path)
	}
	// The pending window holds all four samples (they span 99 ms), so the
	// ownership check above always inspects the block just queued.
	if a, b := write(true), write(false); !bytes.Equal(a, b) {
		t.Fatalf("AddVideoOwned output differs from AddVideo (%d vs %d bytes)", len(a), len(b))
	}
}

// writeTestMP4FastStart writes one faststart file and checks its top-level
// layout: ftyp, moov, mdat.
func writeTestMP4FastStart(t *testing.T, video *MP4VideoSpec, audio *MP4AudioSpec, add func(w *MP4Writer) error) mp4TestFile {
	t.Helper()
	path := filepath.Join(t.TempDir(), "faststart.mp4")
	w, err := NewMP4WriterFastStart(path, video, audio)
	if err != nil {
		t.Fatalf("NewMP4WriterFastStart: %v", err)
	}
	if err := add(w); err != nil {
		t.Fatalf("add samples: %v", err)
	}
	stats, err := w.Close()
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	raw := readFile(t, path)
	if uint64(len(raw)) != stats.Bytes {
		t.Fatalf("stats.Bytes = %d, file is %d bytes", stats.Bytes, len(raw))
	}
	top := mp4ParseBoxes(t, raw)
	if len(top) != 3 || top[0].typ != "ftyp" || top[1].typ != "moov" || top[2].typ != "mdat" {
		t.Fatalf("top-level boxes = %v, want ftyp, moov, mdat", mp4BoxTypes(top))
	}
	// The mdat box at the end carries the 64-bit largesize header and its size
	// must cover exactly the remaining bytes of the file.
	mdatOff := len(raw) - len(top[2].payload) - 16
	if string(raw[mdatOff+4:mdatOff+8]) != "mdat" || binary.BigEndian.Uint32(raw[mdatOff:]) != 1 {
		t.Fatalf("mdat header at %d is not a largesize box", mdatOff)
	}
	if got := binary.BigEndian.Uint64(raw[mdatOff+8:]); got != uint64(len(top[2].payload))+16 {
		t.Fatalf("mdat largesize = %d, want %d", got, len(top[2].payload)+16)
	}
	return mp4TestFile{path: path, ftyp: top[0], moov: top[1], mdat: top[2], raw: raw}
}

// With faststart the moov is written ahead of the mdat and every chunk offset
// in stco/co64 points at the media after the moov: the sample tables still
// reconstruct every sample byte for byte.
func TestMP4WriterFastStartVideoAndAudio(t *testing.T) {
	cfg, video, keys := tinyFixture(t)
	audioFrames := [][]byte{
		{0x21, 0x10, 0x04, 0x60, 0x8c, 0x1c},
		{0x21, 0x10, 0x04, 0x60, 0x8c, 0x1d, 0x00},
		{0x21, 0x10, 0x04, 0x60},
		{0x21, 0x10, 0x04, 0x60, 0x8c},
		{0x21, 0x10},
	}
	audioDurations := []int{1024, 1024, 1024, 1024, 352}
	videoTimes := []int64{0, 33, 66, 100}
	videoSpec := &MP4VideoSpec{Width: cfg.Width, Height: cfg.Height, AvcC: cfg.AvcC}
	audioSpec := &MP4AudioSpec{SampleRate: 48000, Channels: 2, AudioSpecificConfig: []byte{0x11, 0x90}, EncoderDelay: 1024}

	f := writeTestMP4FastStart(t, videoSpec, audioSpec, func(w *MP4Writer) error {
		for i, s := range video {
			if err := w.AddVideo(videoTimes[i], keys[i], s); err != nil {
				return err
			}
			if i < len(audioFrames) {
				pts := int64(0)
				for j := 0; j < i; j++ {
					pts += int64(audioDurations[j])
				}
				if err := w.AddAudio(pts, audioDurations[i], audioFrames[i]); err != nil {
					return err
				}
			}
		}
		// The remaining audio frames continue the contiguous timeline.
		pts := int64(0)
		for j := 0; j < len(video); j++ {
			pts += int64(audioDurations[j])
		}
		for i := len(video); i < len(audioFrames); i++ {
			if err := w.AddAudio(pts, audioDurations[i], audioFrames[i]); err != nil {
				return err
			}
			pts += int64(audioDurations[i])
		}
		w.MarkEnd(400)
		return nil
	})
	// The moov must be larger than zero and every chunk offset must land inside
	// the trailing mdat (trackSamples verifies both).
	vt := mp4FindTrak(t, f.moov, "vide")
	at := mp4FindTrak(t, f.moov, "soun")
	gotVideo := trackSamples(t, f, vt)
	gotAudio := trackSamples(t, f, at)
	if len(gotVideo) != len(video) || len(gotAudio) != len(audioFrames) {
		t.Fatalf("reconstructed %d video / %d audio samples, want %d / %d", len(gotVideo), len(gotAudio), len(video), len(audioFrames))
	}
	for i := range video {
		if !bytes.Equal(gotVideo[i], video[i]) {
			t.Fatalf("video sample %d differs after faststart", i)
		}
	}
	for i := range audioFrames {
		if !bytes.Equal(gotAudio[i], audioFrames[i]) {
			t.Fatalf("audio sample %d differs after faststart", i)
		}
	}
	// The stco table is present (offsets are small) and the first offset is the
	// mdat payload start, right after ftyp, moov and the mdat header.
	stbl := mp4Child(t, mp4Child(t, mp4Child(t, vt, "mdia"), "minf"), "stbl")
	stco := mp4Child(t, stbl, "stco")
	_, _, body := fullBody(t, stco)
	if first := uint64(u32(body, 4)); first != uint64(mdatPayloadStart(t, f.raw)) {
		t.Fatalf("first chunk offset = %d, want mdat payload start %d", first, mdatPayloadStart(t, f.raw))
	}
}

// Audio-only faststart files are laid out the same way.
func TestMP4WriterFastStartAudioOnly(t *testing.T) {
	audioSpec := &MP4AudioSpec{SampleRate: 48000, Channels: 2, AudioSpecificConfig: []byte{0x11, 0x90}, EncoderDelay: 1024}
	frames := [][]byte{{1, 2, 3}, {4, 5, 6}, {7, 8}}
	f := writeTestMP4FastStart(t, nil, audioSpec, func(w *MP4Writer) error {
		for i, fr := range frames {
			if err := w.AddAudio(int64(i*1024), 1024, fr); err != nil {
				return err
			}
		}
		return nil
	})
	at := mp4FindTrak(t, f.moov, "soun")
	got := trackSamples(t, f, at)
	if len(got) != len(frames) {
		t.Fatalf("reconstructed %d audio samples, want %d", len(got), len(frames))
	}
	for i := range frames {
		if !bytes.Equal(got[i], frames[i]) {
			t.Fatalf("audio sample %d differs after faststart", i)
		}
	}
}

// When the moov's own size pushes a chunk offset past 4 GiB, faststart planning
// switches the table to co64. The co64 moov is larger, so the shift delta must
// come from the co64 moov's size, not the stco one.
func TestMP4FastStartPlanningSwitchesToCo64(t *testing.T) {
	cfg, video, _ := tinyFixture(t)
	makeTrack := func(offset int64) *mp4Track {
		return &mp4Track{
			video:  &MP4VideoSpec{Width: cfg.Width, Height: cfg.Height, AvcC: cfg.AvcC},
			pts:    []int64{0},
			sizes:  []uint32{uint32(len(video[0]))},
			keys:   []uint32{1},
			chunks: []mp4Chunk{{offset: offset, count: 1}},
		}
	}
	// An offset close to 4 GiB: the stco moov is a few hundred bytes, enough to
	// overflow. The plan must use co64 and shift by the co64 moov's length.
	w := &MP4Writer{video: makeTrack(math.MaxUint32 - 64)}
	moov, delta, _, err := w.fastStartMoov()
	if err != nil {
		t.Fatalf("fastStartMoov: %v", err)
	}
	if delta != int64(len(moov)) {
		t.Fatalf("delta = %d, want the co64 moov size %d", delta, len(moov))
	}
	moovBox := mp4ParseBoxes(t, moov)[0]
	stbl := mp4Child(t, mp4Child(t, mp4Child(t, mp4FindTrak(t, moovBox, "vide"), "mdia"), "minf"), "stbl")
	if _, ok := mp4ChildOK(t, stbl, "stco"); ok {
		t.Fatal("faststart kept stco after the shifted offset passed 4 GiB")
	}
	co64 := mp4Child(t, stbl, "co64")
	_, _, body := fullBody(t, co64)
	want := uint64(math.MaxUint32 - 64 + delta)
	if got := u64(body, 4); got != want {
		t.Fatalf("co64 offset = %d, want %d", got, want)
	}
	if want <= math.MaxUint32 {
		t.Fatalf("test fixture did not overflow stco: offset %d", want)
	}

	// An offset already above 4 GiB (non-faststart would use co64 too) stays
	// co64 and is shifted by the co64 moov's length.
	w = &MP4Writer{video: makeTrack(1 << 33)}
	moov, delta, _, err = w.fastStartMoov()
	if err != nil {
		t.Fatalf("fastStartMoov above 4 GiB: %v", err)
	}
	moovBox = mp4ParseBoxes(t, moov)[0]
	stbl = mp4Child(t, mp4Child(t, mp4Child(t, mp4FindTrak(t, moovBox, "vide"), "mdia"), "minf"), "stbl")
	co64 = mp4Child(t, stbl, "co64")
	_, _, body = fullBody(t, co64)
	if got, want := u64(body, 4), uint64(1<<33+delta); got != want {
		t.Fatalf("co64 offset = %d, want %d", got, want)
	}

	// A small offset keeps stco and shifts by the stco moov's length.
	w = &MP4Writer{video: makeTrack(48)}
	moov, delta, _, err = w.fastStartMoov()
	if err != nil {
		t.Fatalf("fastStartMoov small: %v", err)
	}
	moovBox = mp4ParseBoxes(t, moov)[0]
	stbl = mp4Child(t, mp4Child(t, mp4Child(t, mp4FindTrak(t, moovBox, "vide"), "mdia"), "minf"), "stbl")
	stco := mp4Child(t, stbl, "stco")
	_, _, body = fullBody(t, stco)
	if got, want := uint64(u32(body, 4)), uint64(48+delta); got != want {
		t.Fatalf("stco offset = %d, want %d", got, want)
	}
}
