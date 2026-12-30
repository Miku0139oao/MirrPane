package record

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func tinyFixture(t *testing.T) (cfg *VideoConfig, samples [][]byte, keys []bool) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "tiny.h264"))
	if err != nil {
		t.Fatal(err)
	}
	nals := SplitAnnexB(data)
	sps, pps := ExtractParameterSets(nals)
	cfg, err = ConfigFromSPSPPS(sps, pps)
	if err != nil {
		t.Fatal(err)
	}
	// SPS, PPS, SEI, IDR, three P slices.
	aus := [][][]byte{
		append([][]byte{sps[0], pps[0]}, nals[2], nals[3]),
		{nals[4]},
		{nals[5]},
		{nals[6]},
	}
	for _, au := range aus {
		sample, key, picture := AVCCSample(au)
		if !picture || len(sample) == 0 {
			t.Fatal("fixture access unit has no picture")
		}
		samples = append(samples, sample)
		keys = append(keys, key)
	}
	return cfg, samples, keys
}

// TestReadMKVRoundTrip writes a recording with the Matroska writer and reads
// it back with the reader the MP4 converter uses: the track layout, duration
// and every block must come back unchanged.
func TestReadMKVRoundTrip(t *testing.T) {
	cfg, samples, keys := tinyFixture(t)
	path := filepath.Join(t.TempDir(), "rec.mkv")
	w, err := NewWriter(path, &VideoSpec{Width: cfg.Width, Height: cfg.Height, AvcC: cfg.AvcC}, true)
	if err != nil {
		t.Fatal(err)
	}
	for i, sample := range samples {
		if err := w.AddVideo(int64(i*33), keys[i], sample); err != nil {
			t.Fatal(err)
		}
	}
	chunks := [][]byte{
		make([]byte, 960*4),
		make([]byte, 960*4),
		make([]byte, 960*4),
	}
	for i, pcm := range chunks {
		for j := range pcm {
			pcm[j] = byte(i*31 + j)
		}
		if err := w.AddAudio(int64(i*20), pcm); err != nil {
			t.Fatal(err)
		}
	}
	w.MarkEnd(150)
	if _, err := w.Close(); err != nil {
		t.Fatal(err)
	}

	r, err := OpenMKV(path)
	if err != nil {
		t.Fatalf("OpenMKV: %v", err)
	}
	defer r.Close()
	info := r.Info()
	if info.Video == nil || info.Video.Width != cfg.Width || info.Video.Height != cfg.Height || string(info.Video.AvcC) != string(cfg.AvcC) {
		t.Fatalf("video info = %+v, want %dx%d with the same avcC", info.Video, cfg.Width, cfg.Height)
	}
	if info.Audio == nil || info.Audio.SampleRate != 48000 || info.Audio.Channels != 2 || info.Audio.BitDepth != 16 {
		t.Fatalf("audio info = %+v, want 48000 Hz stereo 16-bit PCM", info.Audio)
	}
	if info.DurationMs != 150 {
		t.Fatalf("duration = %d ms, want 150", info.DurationMs)
	}

	var video [][]byte
	var videoTimes []int64
	var videoKeys []bool
	var audio [][]byte
	var audioTimes []int64
	for {
		b, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		switch b.Track {
		case 1:
			video = append(video, b.Data)
			videoTimes = append(videoTimes, b.TimeMs)
			videoKeys = append(videoKeys, b.Key)
		case 2:
			audio = append(audio, b.Data)
			audioTimes = append(audioTimes, b.TimeMs)
		default:
			t.Fatalf("unexpected track %d", b.Track)
		}
	}
	if len(video) != len(samples) {
		t.Fatalf("read %d video blocks, want %d", len(video), len(samples))
	}
	for i := range samples {
		if string(video[i]) != string(samples[i]) {
			t.Fatalf("video block %d differs", i)
		}
		if videoTimes[i] != int64(i*33) || videoKeys[i] != keys[i] {
			t.Fatalf("video block %d = ts %d key %v, want ts %d key %v", i, videoTimes[i], videoKeys[i], i*33, keys[i])
		}
	}
	if len(audio) != len(chunks) {
		t.Fatalf("read %d audio blocks, want %d", len(audio), len(chunks))
	}
	for i := range chunks {
		if string(audio[i]) != string(chunks[i]) {
			t.Fatalf("audio block %d differs", i)
		}
		if audioTimes[i] != int64(i*20) {
			t.Fatalf("audio block %d ts = %d, want %d", i, audioTimes[i], i*20)
		}
	}
}

// TestReadMKVAudioOnly reads a recording with no video track.
func TestReadMKVAudioOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audio.mkv")
	w, err := NewWriter(path, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	pcm := make([]byte, 4800)
	if err := w.AddAudio(0, pcm); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := OpenMKV(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if info := r.Info(); info.Video != nil || info.Audio == nil {
		t.Fatalf("info = %+v, want audio only", info)
	}
	b, err := r.Next()
	if err != nil || b.Track != 2 || len(b.Data) != len(pcm) {
		t.Fatalf("block = %+v, %v", b, err)
	}
	if _, err := r.Next(); err != io.EOF {
		t.Fatalf("second Next = %v, want io.EOF", err)
	}
}

// TestReadMKVUnclosedFile reads a recording whose writer was never closed: the
// Segment size is unknown and there are no Cues, which is what a hard kill
// leaves behind. Everything flushed so far must still be readable.
func TestReadMKVUnclosedFile(t *testing.T) {
	cfg, samples, keys := tinyFixture(t)
	path := filepath.Join(t.TempDir(), "open.mkv")
	w, err := NewWriter(path, &VideoSpec{Width: cfg.Width, Height: cfg.Height, AvcC: cfg.AvcC}, false)
	if err != nil {
		t.Fatal(err)
	}
	// Closing is idempotent; this only releases the handle when a check below
	// fails early, so TempDir cleanup can remove the file.
	t.Cleanup(func() { w.Close() })
	for i, sample := range samples {
		if err := w.AddVideo(int64(i*33), keys[i], sample); err != nil {
			t.Fatal(err)
		}
	}
	// Tick flushes the queued blocks and the open cluster to the file. The
	// cluster itself is written by the background writer goroutine, so wait
	// until it has reached the disk before reading.
	if err := w.Tick(1 << 30); err != nil {
		t.Fatal(err)
	}
	waitWriterOnDisk(t, w, path)
	// Read a copy taken while the writer is still open.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(t.TempDir(), "partial.mkv")
	if err := os.WriteFile(copyPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := OpenMKV(copyPath)
	if err != nil {
		t.Fatalf("OpenMKV(partial): %v", err)
	}
	defer r.Close()
	if info := r.Info(); info.Video == nil || info.Audio != nil || info.DurationMs != 0 {
		t.Fatalf("info = %+v", info)
	}
	count := 0
	for {
		_, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		count++
	}
	if count != len(samples) {
		t.Fatalf("read %d blocks from the unclosed file, want %d", count, len(samples))
	}
	// The partial copy was taken before Close; closing the writer now just
	// releases the file handle.
	if _, err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestReadMKVLenientTruncatedTail reads a recording whose last cluster was cut
// short (a crash while the writer flushed it). The strict reader rejects the
// tail; the lenient reader returns every complete block before the cut and
// ends cleanly with io.EOF.
func TestReadMKVLenientTruncatedTail(t *testing.T) {
	cfg, samples, keys := tinyFixture(t)
	path := filepath.Join(t.TempDir(), "open.mkv")
	w, err := NewWriter(path, &VideoSpec{Width: cfg.Width, Height: cfg.Height, AvcC: cfg.AvcC}, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	for i, sample := range samples {
		if err := w.AddVideo(int64(i*33), keys[i], sample); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Tick(1 << 30); err != nil {
		t.Fatal(err)
	}
	waitWriterOnDisk(t, w, path)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Cut the last block short: its complete predecessors must survive.
	cutLen := len(raw) - 5
	cutPath := filepath.Join(t.TempDir(), "cut.mkv")
	if err := os.WriteFile(cutPath, raw[:cutLen], 0o644); err != nil {
		t.Fatal(err)
	}

	strict, err := OpenMKV(cutPath)
	if err != nil {
		t.Fatalf("OpenMKV(cut): %v", err)
	}
	strictBlocks := 0
	var strictErr error
	for {
		if _, strictErr = strict.Next(); strictErr != nil {
			break
		}
		strictBlocks++
	}
	strict.Close()
	if strictErr == io.EOF {
		t.Fatalf("strict reader accepted the truncated tail after %d blocks", strictBlocks)
	}

	lenient, err := OpenMKVLenient(cutPath)
	if err != nil {
		t.Fatalf("OpenMKVLenient(cut): %v", err)
	}
	defer lenient.Close()
	var got [][]byte
	for {
		b, err := lenient.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("lenient Next: %v", err)
		}
		got = append(got, b.Data)
	}
	if len(got) < 1 || len(got) > strictBlocks || len(got) >= len(samples) {
		t.Fatalf("lenient read %d blocks (strict %d of %d samples), want the complete blocks before the cut", len(got), strictBlocks, len(samples))
	}
	for i := range got {
		if string(got[i]) != string(samples[i]) {
			t.Fatalf("lenient block %d differs from the sample", i)
		}
	}
}

// TestReadMKVRejectsGarbage makes sure a file that is not an EBML recording
// produces an ordinary error instead of a panic or a hang.
func TestReadMKVRejectsGarbage(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string][]byte{
		"empty.mkv": {},
		"text.mkv":  []byte("not a matroska file at all"),
		"short.mkv": {0x1a, 0x45, 0xdf, 0xa3, 0x01},
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatal(err)
		}
		r, err := OpenMKV(path)
		if err == nil {
			_, err = r.Next()
			r.Close()
		}
		if err == nil {
			t.Fatalf("%s: expected an error", name)
		}
		if errors.Is(err, io.EOF) {
			t.Fatalf("%s: expected a format error, got io.EOF", name)
		}
	}
	if _, err := OpenMKV(filepath.Join(dir, "missing.mkv")); err == nil {
		t.Fatal("missing file opened")
	}
}

// TestReadMKVRejectsZeroElementSize guards against zero-filled EBML size bytes
// (e.g. NTFS zeroed tails after a hard crash), which previously caused an
// infinite loop in readElementHeader and mkvChildHeader.
func TestReadMKVRejectsZeroElementSize(t *testing.T) {
	// Top-level EBML header with size byte 0x00.
	dir := t.TempDir()
	path := filepath.Join(dir, "zero-size.mkv")
	if err := os.WriteFile(path, []byte{0x1a, 0x45, 0xdf, 0xa3, 0x00}, 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := OpenMKV(path)
	if err == nil {
		r.Close()
		t.Fatal("expected error for zero EBML element size")
	}

	// Child element header (e.g. Info/TimestampScale) with size byte 0x00.
	if _, _, _, ok := mkvChildHeader([]byte{0x2a, 0xd7, 0xb1, 0x00, 0x00}); ok {
		t.Fatal("mkvChildHeader accepted zero element size")
	}
}
