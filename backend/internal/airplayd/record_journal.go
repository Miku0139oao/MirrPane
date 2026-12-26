package airplayd

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/record"
)

// Recording crash-recovery journal. Start writes a small JSON file describing
// the recording it armed; a clean end removes it once the result is published.
// When the receiver process dies mid-recording (or mid-conversion), the next
// newScreenRecorder scans the recordings directory for journals and recovers
// every journaled file: an MKV capture is published as is, an MP4 recording is
// converted from its Matroska work file (tolerating a truncated tail), and an
// orphan .mp4.partial is deleted. Only paths named in a journal are touched, so
// Matroska files the user kept are never modified.
const (
	recordJournalSuffix  = ".recjournal"
	recordJournalVersion = 1
	recordJournalPrefix  = "recording-"
)

// recordJournal is the JSON body of a recovery journal.
type recordJournal struct {
	Version   int    `json:"version"`
	FinalPath string `json:"finalPath"`
	WorkPath  string `json:"workPath"`
	Format    string `json:"format"`
	StartedAt string `json:"startedAt"`
}

// recordJournalFileName derives the journal's file name from the recording's
// work path, so a path has exactly one journal and the name is safe on every
// filesystem.
func recordJournalFileName(workPath string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(workPath))))
	return recordJournalPrefix + hex.EncodeToString(sum[:8]) + recordJournalSuffix
}

// writeJournalLocked records the armed recording in the recorder's journal
// directory (the default recordings folder, so a custom destination survives
// too). It returns the journal path, or "" when no journal could be written
// (the recording still proceeds). The caller holds r.mu.
func (r *screenRecorder) writeJournalLocked(finalPath, workPath, format string, started time.Time) string {
	if r.dir == "" || workPath == "" {
		return ""
	}
	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		r.log.Printf("record: cannot prepare recovery journal folder: %v", err)
		return ""
	}
	path := filepath.Join(r.dir, recordJournalFileName(workPath))
	body, err := json.Marshal(recordJournal{
		Version:   recordJournalVersion,
		FinalPath: finalPath,
		WorkPath:  workPath,
		Format:    format,
		StartedAt: started.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return ""
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		r.log.Printf("record: cannot write recovery journal: %v", err)
		_ = os.Remove(tmp)
		return ""
	}
	// Windows refuses to rename over an existing file; a journal left for the
	// same path is stale (recovery ran first), so replace it.
	_ = os.Remove(path)
	if err := os.Rename(tmp, path); err != nil {
		r.log.Printf("record: cannot publish recovery journal: %v", err)
		_ = os.Remove(tmp)
		return ""
	}
	return path
}

// removeJournal deletes a recording's journal; a missing journal is fine.
func (r *screenRecorder) removeJournal(path string) {
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		r.log.Printf("record: cannot remove recovery journal %s: %v", path, err)
	}
}

// recordRecoveryJob is one journaled MP4 recording whose Matroska work file is
// waiting to be converted.
type recordRecoveryJob struct {
	journalPath string
	j           recordJournal
	workBytes   uint64
}

// recoverOrphans scans the journal directory for recordings a previous process
// left behind and publishes or schedules their recovery. It runs once when the
// recorder is constructed (before the control surface exists) and is safe to call
// again.
func (r *screenRecorder) recoverOrphans() {
	if r == nil || r.dir == "" {
		return
	}
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		return
	}
	var jobs []recordRecoveryJob
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, recordJournalPrefix) || !strings.HasSuffix(name, recordJournalSuffix) {
			continue
		}
		journalPath := filepath.Join(r.dir, name)
		data, err := os.ReadFile(journalPath)
		if err != nil {
			continue
		}
		var j recordJournal
		if err := json.Unmarshal(data, &j); err != nil || j.Version != recordJournalVersion ||
			!filepath.IsAbs(j.FinalPath) || !filepath.IsAbs(j.WorkPath) ||
			(j.Format != recordFormatMP4 && j.Format != recordFormatMKV) {
			r.log.Printf("record: removing unreadable recovery journal %s", name)
			_ = os.Remove(journalPath)
			continue
		}
		if job, ok := r.recoverOne(journalPath, j); ok {
			jobs = append(jobs, job)
		}
	}
	if len(jobs) == 0 {
		return
	}
	r.mu.Lock()
	r.converting = true
	r.convertPath = jobs[0].j.FinalPath
	r.convertElapsedMs = 0
	r.convertBytes = jobs[0].workBytes
	r.convertNote = ""
	r.convertWG.Add(1)
	r.mu.Unlock()
	go r.recoverConversions(jobs)
}

// recoverOne handles one journaled recording. Recordings that need no
// conversion are published immediately (through the recorder's Seq path); an
// MP4 recording whose Matroska work file survives returns a job for the
// background conversion. The journal is removed once the recording is final.
func (r *screenRecorder) recoverOne(journalPath string, j recordJournal) (recordRecoveryJob, bool) {
	// A partial MP4 from an interrupted conversion is never a recording.
	partial := j.FinalPath + ".partial"
	if err := os.Remove(partial); err == nil {
		r.log.Printf("record: removed orphan partial file %s", partial)
	} else if !errors.Is(err, os.ErrNotExist) {
		r.log.Printf("record: cannot remove orphan partial file %s: %v", partial, err)
	}

	workInfo, workErr := os.Stat(j.WorkPath)
	haveWork := workErr == nil && workInfo.Mode().IsRegular() && workInfo.Size() > 0
	finalInfo, finalErr := os.Stat(j.FinalPath)
	haveFinal := finalErr == nil && finalInfo.Mode().IsRegular() && finalInfo.Size() > 0

	if j.Format == recordFormatMP4 {
		if haveFinal {
			// The conversion had already produced the MP4 (the process died
			// between the rename and the cleanup): publish it and drop the
			// leftover work file the journal names.
			if haveWork {
				if err := os.Remove(j.WorkPath); err != nil {
					r.log.Printf("record: cannot remove recovered work file %s: %v", j.WorkPath, err)
				}
			}
			r.publishRecovered(j.FinalPath, uint64(finalInfo.Size()), 0, "程式上次未正常結束，已復原錄影")
			r.removeJournal(journalPath)
			return recordRecoveryJob{}, false
		}
		if haveWork {
			if !recordHasBlocks(j.WorkPath) {
				// The process died right after the file opened, before any block
				// reached the disk: there is nothing to recover.
				_ = os.Remove(j.WorkPath)
				r.removeJournal(journalPath)
				return recordRecoveryJob{}, false
			}
			return recordRecoveryJob{journalPath: journalPath, j: j, workBytes: uint64(workInfo.Size())}, true
		}
		r.removeJournal(journalPath)
		return recordRecoveryJob{}, false
	}

	// Matroska recording: the work file is the final file.
	if haveWork {
		if !recordHasBlocks(j.WorkPath) {
			_ = os.Remove(j.WorkPath)
			r.removeJournal(journalPath)
			return recordRecoveryJob{}, false
		}
		r.publishRecovered(j.WorkPath, uint64(workInfo.Size()), 0, "程式上次未正常結束，已復原錄影")
		r.removeJournal(journalPath)
		return recordRecoveryJob{}, false
	}
	if haveFinal && j.FinalPath != j.WorkPath {
		r.publishRecovered(j.FinalPath, uint64(finalInfo.Size()), 0, "程式上次未正常結束，已復原錄影")
	}
	r.removeJournal(journalPath)
	return recordRecoveryJob{}, false
}

// recoverConversions converts recovered MP4 recordings one at a time, keeping
// the Matroska capture when the conversion fails, and advances the recorder's
// Seq for each recovered file so the UI announces it.
func (r *screenRecorder) recoverConversions(jobs []recordRecoveryJob) {
	defer r.convertWG.Done()
	convert := r.convertFn
	if convert == nil {
		convert = convertRecordingToMP4
	}
	for i, job := range jobs {
		if i > 0 {
			r.mu.Lock()
			r.convertPath = job.j.FinalPath
			r.convertElapsedMs = 0
			r.convertBytes = job.workBytes
			r.convertNote = ""
			r.mu.Unlock()
		}
		stats, err := convert(job.j.WorkPath, job.j.FinalPath)
		if err != nil {
			bytes := job.workBytes
			if info, statErr := os.Stat(job.j.WorkPath); statErr == nil {
				bytes = uint64(info.Size())
			}
			r.publishRecovered(job.j.WorkPath, bytes, 0, "程式上次未正常結束，已復原錄影；無法轉換為 MP4："+err.Error())
			r.removeJournal(job.journalPath)
		} else {
			if removeErr := os.Remove(job.j.WorkPath); removeErr != nil {
				r.log.Printf("record: could not remove %s after recovery conversion yet (%v); retrying", job.j.WorkPath, removeErr)
				r.removeWorkFileLater(job.j.WorkPath, removeErr)
			}
			r.publishRecovered(job.j.FinalPath, stats.Bytes, stats.DurationMs, "程式上次未正常結束，已復原並轉換為 MP4")
			r.removeJournal(job.journalPath)
		}
		if i == len(jobs)-1 {
			r.mu.Lock()
			r.converting = false
			r.mu.Unlock()
		}
	}
}

// publishRecovered reports a recovered recording through the same state the
// state exposes for finished recordings, advancing Seq so the UI announces it.
func (r *screenRecorder) publishRecovered(path string, bytes uint64, elapsedMs int64, note string) {
	r.mu.Lock()
	r.recordSavedLocked(path, bytes, elapsedMs, note)
	r.mu.Unlock()
}

// recordHasBlocks reports whether a Matroska recording holds at least one
// complete media block. A truncated tail is tolerated; a header-only or
// unreadable file has none.
func recordHasBlocks(path string) bool {
	rd, err := record.OpenMKVLenient(path)
	if err != nil {
		return false
	}
	defer rd.Close()
	_, err = rd.Next()
	return err == nil
}
