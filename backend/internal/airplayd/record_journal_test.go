package airplayd

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

// writeTestJournal writes a recovery journal the way Start would have,
// returning its path.
func writeTestJournal(t *testing.T, dir, finalPath, workPath, format string) string {
	t.Helper()
	body, err := json.Marshal(recordJournal{
		Version:   recordJournalVersion,
		FinalPath: finalPath,
		WorkPath:  workPath,
		Format:    format,
		StartedAt: time.Unix(1700000000, 0).UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, recordJournalFileName(workPath))
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func readTestJournal(t *testing.T, path string) recordJournal {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("journal %s: %v", path, err)
	}
	var j recordJournal
	if err := json.Unmarshal(data, &j); err != nil {
		t.Fatalf("journal %s: %v", path, err)
	}
	return j
}

// Start writes the crash-recovery journal; a clean stop removes it, and an
// MP4 recording keeps it until the conversion has finished.
func TestRecordJournalLifecycle(t *testing.T) {
	r, clock := newTestRecorder(t)
	fx := loadRecordFixture(t)
	started := make(chan struct{})
	release := make(chan struct{})
	r.convertFn = func(mkvPath, mp4Path string) (record.Stats, error) {
		close(started)
		<-release
		return record.Stats{Bytes: 2048, DurationMs: 40, Blocks: 2}, nil
	}
	path, err := r.Start(recordOptions{source: recordSourceAndroid, withAudio: true, format: recordFormatMP4})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	journal := r.journalPath
	if journal == "" {
		t.Fatal("Start did not write a recovery journal")
	}
	mkvPath := strings.TrimSuffix(path, ".mp4") + ".mkv"
	j := readTestJournal(t, journal)
	if j.Version != recordJournalVersion || j.FinalPath != path || j.WorkPath != mkvPath || j.Format != recordFormatMP4 {
		t.Fatalf("journal = %+v, want final %q work %q format mp4", j, path, mkvPath)
	}
	r.WriteVideo(fx.aus[0], true)
	r.waitRecording()
	*clock = clock.Add(40 * time.Millisecond)

	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	<-started
	if _, err := os.Stat(journal); err != nil {
		t.Fatalf("journal vanished before the MP4 conversion finished: %v", err)
	}
	close(release)
	st := waitNotConverting(t, r)
	if st.Seq != 1 || st.Path != path {
		t.Fatalf("settled status = %+v", st)
	}
	if _, err := os.Stat(journal); !os.IsNotExist(err) {
		t.Fatalf("journal left behind after conversion: %v", err)
	}
	if _, err := os.Stat(filepath.Join(r.dir, filepath.Base(journal))); !os.IsNotExist(err) {
		t.Fatalf("journal file left in the recordings folder: %v", err)
	}

	// An MKV recording needs no conversion: its journal is removed by Stop.
	if _, err := r.Start(recordOptions{source: recordSourceAndroid, withAudio: true, format: recordFormatMKV}); err != nil {
		t.Fatalf("Start mkv: %v", err)
	}
	mkvJournal := r.journalPath
	if mkvJournal == "" {
		t.Fatal("Start mkv did not write a recovery journal")
	}
	if err := r.Stop(); err != nil {
		t.Fatalf("Stop mkv: %v", err)
	}
	if _, err := os.Stat(mkvJournal); !os.IsNotExist(err) {
		t.Fatalf("journal left behind after MKV stop: %v", err)
	}
}

// A crash leaves a journal and the Matroska capture behind. The next recorder
// constructed on that folder publishes the MKV through the normal finished
// recording state (Seq advances) and removes the journal, while a Matroska
// file not named by any journal is left alone.
func TestRecordRecoveryMKVOrphan(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, "orphan.mkv")
	writeTestMKV(t, work, true, nil, [][]byte{testTonePCM(20, 440), testTonePCM(20, 440)}, []int64{0, 20}, 100)
	info, err := os.Stat(work)
	if err != nil {
		t.Fatal(err)
	}
	journal := writeTestJournal(t, dir, work, work, recordFormatMKV)

	keep := filepath.Join(dir, "keep.mkv")
	if err := os.WriteFile(keep, []byte("user-kept matroska"), 0o644); err != nil {
		t.Fatal(err)
	}

	r := newScreenRecorder(log.New(io.Discard, "", 0), dir)
	defer r.Close()
	st := r.Status()
	if st.Active || st.Seq != 1 || st.Path != work || st.Bytes != uint64(info.Size()) || !strings.Contains(st.Note, "復原") {
		t.Fatalf("recovered status = %+v, want the MKV with Seq 1 and a recovery note", st)
	}
	if _, err := os.Stat(journal); !os.IsNotExist(err) {
		t.Fatalf("recovery kept its journal: %v", err)
	}
	if data, err := os.ReadFile(keep); err != nil || string(data) != "user-kept matroska" {
		t.Fatalf("recovery touched the unrelated MKV: %q, %v", data, err)
	}
}

// A journaled recording that crashed before any block reached the file is not
// published: its header-only work file and journal are removed and Seq stays 0.
func TestRecordRecoveryIgnoresEmptyOrphan(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, "empty.mkv")
	w, err := record.NewWriter(work, nil, true)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if _, err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	journal := writeTestJournal(t, dir, work, work, recordFormatMKV)
	r := newScreenRecorder(log.New(io.Discard, "", 0), dir)
	defer r.Close()
	st := r.Status()
	if st.Seq != 0 || st.Path != "" || st.Active {
		t.Fatalf("status after an empty orphan = %+v, want nothing published", st)
	}
	if _, err := os.Stat(work); !os.IsNotExist(err) {
		t.Fatalf("empty orphan work file left behind: %v", err)
	}
	if _, err := os.Stat(journal); !os.IsNotExist(err) {
		t.Fatalf("empty orphan journal left behind: %v", err)
	}
}

// An MP4 recording orphaned by a crash is converted from its Matroska work
// file after deleting the interrupted .mp4.partial; the result is published
// through the Converting state and Seq exactly like a normal MP4 recording. A
// failed recovery conversion keeps the Matroska file as the recovered result.
func TestRecordRecoveryMP4Orphan(t *testing.T) {
	for name, convertErr := range map[string]error{"success": nil, "failure": errors.New("aac 編碼器不可用")} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			r := newScreenRecorder(log.New(io.Discard, "", 0), dir)
			defer r.Close()
			work := filepath.Join(dir, "clip.mkv")
			final := filepath.Join(dir, "clip.mp4")
			writeTestMKV(t, work, true, nil, [][]byte{testTonePCM(20, 440), testTonePCM(20, 440)}, []int64{0, 20}, 100)
			workInfo, err := os.Stat(work)
			if err != nil {
				t.Fatal(err)
			}
			partial := final + ".partial"
			if err := os.WriteFile(partial, []byte("interrupted conversion"), 0o644); err != nil {
				t.Fatal(err)
			}
			journal := writeTestJournal(t, dir, final, work, recordFormatMP4)
			partialAtConvert := make(chan bool, 1)
			r.convertFn = func(mkvPath, mp4Path string) (record.Stats, error) {
				_, statErr := os.Stat(partial)
				partialAtConvert <- os.IsNotExist(statErr)
				if convertErr != nil {
					return record.Stats{}, convertErr
				}
				if err := os.WriteFile(mp4Path, []byte("converted mp4"), 0o644); err != nil {
					t.Errorf("writing fake mp4: %v", err)
				}
				return record.Stats{Bytes: 4096, DurationMs: 120, Blocks: 4}, nil
			}

			r.recoverOrphans()
			st := r.Status()
			if !st.Converting || st.Path != final {
				t.Fatalf("status right after recovery scan = %+v, want Converting at %q", st, final)
			}
			if !<-partialAtConvert {
				t.Fatal("the orphan .mp4.partial was not removed before the conversion ran")
			}
			st = waitNotConverting(t, r)
			if convertErr != nil {
				wantNote := "無法轉換為 MP4：" + convertErr.Error()
				if st.Seq != 1 || st.Path != work || st.Bytes != uint64(workInfo.Size()) || !strings.Contains(st.Note, "復原") || !strings.Contains(st.Note, wantNote) {
					t.Fatalf("failed recovery status = %+v, want the MKV with recovery note %q", st, wantNote)
				}
				if _, err := os.Stat(work); err != nil {
					t.Fatalf("failed recovery lost the Matroska capture: %v", err)
				}
				if _, err := os.Stat(final); !os.IsNotExist(err) {
					t.Fatalf("failed recovery produced an MP4: %v", err)
				}
			} else {
				if st.Seq != 1 || st.Path != final || st.Bytes != 4096 || st.ElapsedMs != 120 || !strings.Contains(st.Note, "復原") {
					t.Fatalf("recovered status = %+v, want the MP4 with Seq 1 and a recovery note", st)
				}
				if data, err := os.ReadFile(final); err != nil || string(data) != "converted mp4" {
					t.Fatalf("recovered MP4 = %q, %v", data, err)
				}
				if _, err := os.Stat(work); !os.IsNotExist(err) {
					t.Fatalf("recovered work file left behind: %v", err)
				}
			}
			if _, err := os.Stat(partial); !os.IsNotExist(err) {
				t.Fatalf("orphan .partial left behind: %v", err)
			}
			if _, err := os.Stat(journal); !os.IsNotExist(err) {
				t.Fatalf("recovery journal left behind: %v", err)
			}
		})
	}
}

// With the real converter, a journal left in the recordings folder is picked
// up by the recorder's constructor (the receiver-startup path): the orphaned
// Matroska capture becomes an MP4 and its interrupted partial is deleted.
func TestRecordRecoveryMP4FromConstructor(t *testing.T) {
	if !decode.AACEncoderAvailable() {
		t.Skip("FFmpeg runtime has no AAC encoder")
	}
	dir := t.TempDir()
	work := filepath.Join(dir, "orphan.mkv")
	final := filepath.Join(dir, "orphan.mp4")
	writeTestMKV(t, work, true, nil, [][]byte{testTonePCM(20, 440), testTonePCM(20, 440)}, []int64{0, 20}, 100)
	if err := os.WriteFile(final+".partial", []byte("interrupted conversion"), 0o644); err != nil {
		t.Fatal(err)
	}
	journal := writeTestJournal(t, dir, final, work, recordFormatMP4)

	r := newScreenRecorder(log.New(io.Discard, "", 0), dir)
	defer r.Close()
	st := waitNotConverting(t, r)
	if st.Seq != 1 || st.Path != final || st.Bytes == 0 || st.ElapsedMs <= 0 || !strings.Contains(st.Note, "復原") {
		t.Fatalf("recovered status = %+v, want the converted MP4 with Seq 1", st)
	}
	if fi, err := os.Stat(final); err != nil || uint64(fi.Size()) != st.Bytes {
		t.Fatalf("recovered MP4 = %v, status bytes = %d", err, st.Bytes)
	}
	for _, gone := range []string{work, final + ".partial", journal} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("recovery left %s behind: %v", gone, err)
		}
	}
}

// The MP4 converter tolerates a Matroska capture cut off mid-tail by a crash:
// the complete blocks before the cut are converted and the truncated tail is
// dropped instead of failing the recovery.
func TestConvertRecordingToMP4ToleratesTruncatedMKV(t *testing.T) {
	if !decode.AACEncoderAvailable() {
		t.Skip("FFmpeg runtime has no AAC encoder")
	}
	dir := t.TempDir()
	mkvPath := filepath.Join(dir, "cut.mkv")
	mp4Path := filepath.Join(dir, "cut.mp4")
	audio := [][]byte{testTonePCM(20, 440), testTonePCM(20, 440), testTonePCM(20, 440), testTonePCM(20, 440)}
	writeTestMKV(t, mkvPath, true, nil, audio, []int64{0, 20, 40, 60}, 120)
	info, err := os.Stat(mkvPath)
	if err != nil {
		t.Fatal(err)
	}
	// Cut the file in the middle of its media so the last block(s) are partial.
	if err := os.Truncate(mkvPath, info.Size()*2/3); err != nil {
		t.Fatal(err)
	}
	stats, err := convertRecordingToMP4(mkvPath, mp4Path)
	if err != nil {
		t.Fatalf("conversion of a truncated recording: %v", err)
	}
	if stats.Blocks < 1 || stats.DurationMs <= 0 {
		t.Fatalf("stats = %+v, want the complete blocks before the cut", stats)
	}
	if _, err := os.Stat(mp4Path); err != nil {
		t.Fatalf("no MP4 written from the truncated capture: %v", err)
	}
	if _, err := os.Stat(mp4Path + ".partial"); !os.IsNotExist(err) {
		t.Fatalf("partial file left behind: %v", err)
	}
}

// An MP4 recording orphaned by a crash after the worker already encoded the
// audio is recovered from an unclosed, truncated AAC work file: the lenient
// reader drops the cut-off tail, the conversion remuxes the surviving AAC
// frames into the MP4 without needing an AAC encoder, and the work file and
// journal are removed.
func TestRecordRecoveryMP4OrphanAACWorkFile(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, "clip.mkv")
	final := filepath.Join(dir, "clip.mp4")
	writeUnclosedAACMKV(t, work, true, 800, 40)
	info, err := os.Stat(work)
	if err != nil {
		t.Fatal(err)
	}
	// Cut the tail mid-cluster, as a process killed while flushing would.
	if err := os.Truncate(work, info.Size()*3/4); err != nil {
		t.Fatal(err)
	}
	journal := writeTestJournal(t, dir, final, work, recordFormatMP4)

	// The recovery conversion runs the real converter (no fake) and must not
	// depend on the FFmpeg AAC encoder: the work file's frames are remuxed.
	r := newScreenRecorder(log.New(io.Discard, "", 0), dir)
	defer r.Close()
	st := waitNotConverting(t, r)
	if st.Active || st.Converting || st.Seq != 1 || st.Path != final || st.Bytes == 0 || st.ElapsedMs <= 0 || !strings.Contains(st.Note, "復原") {
		t.Fatalf("recovered AAC status = %+v, want the remuxed MP4 with Seq 1 and a recovery note", st)
	}
	fi, err := os.Stat(final)
	if err != nil || uint64(fi.Size()) != st.Bytes {
		t.Fatalf("recovered MP4 = %v, status bytes = %d", err, st.Bytes)
	}
	for _, gone := range []string{work, final + ".partial", journal} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("recovery left %s behind: %v", gone, err)
		}
	}
}
