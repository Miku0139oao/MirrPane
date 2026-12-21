package airplayd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A custom file name template names the recording: placeholders expand from
// the start time, source and format, the extension follows the format, and
// the work file of an MP4 recording shares the rendered stem.
func TestScreenRecorderStartNameTemplate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		template string
		format   string
		dir      string
		occupied []string
		want     string // relative to dir
		wantWork string // relative to dir
	}{
		{
			name:     "default",
			format:   recordFormatMP4,
			want:     "MirrPane-20261222-055450.mp4",
			wantWork: "MirrPane-20261222-055450.mkv",
		},
		{
			name:     "custom placeholders and pattern",
			template: "airplay-{date:yyyy-MM-dd}_{time:HH.mm.ss}-{source}",
			format:   recordFormatMP4,
			want:     "airplay-2026-12-22_05.54.50-airplay.mp4",
			wantWork: "airplay-2026-12-22_05.54.50-airplay.mkv",
		},
		{
			name:     "mkv format and format placeholder",
			template: "clip-{source}-{format}.MKV",
			format:   recordFormatMKV,
			want:     "clip-airplay-mkv.mkv",
			wantWork: "clip-airplay-mkv.mkv",
		},
		{
			name:     "invalid characters become underscores",
			template: "a/b:c*{date}",
			format:   recordFormatMP4,
			want:     "a_b_c_20261222.mp4",
			wantWork: "a_b_c_20261222.mkv",
		},
		{
			name:     "empty rendered name falls back to the default",
			template: "....",
			format:   recordFormatMP4,
			want:     "MirrPane-20261222-055450.mp4",
			wantWork: "MirrPane-20261222-055450.mkv",
		},
		{
			name:     "existing file gets a numeric suffix",
			template: "clip-{date}",
			format:   recordFormatMP4,
			dir:      "sub",
			occupied: []string{"clip-20261222.mp4"},
			want:     "clip-20261222-2.mp4",
			wantWork: "clip-20261222-2.mkv",
		},
		{
			name:     "existing work file gets a numeric suffix",
			template: "clip-{date}",
			format:   recordFormatMP4,
			occupied: []string{"clip-20261222.mkv"},
			want:     "clip-20261222-2.mp4",
			wantWork: "clip-20261222-2.mkv",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, clock := newTestRecorder(t)
			*clock = time.Date(2026, 12, 22, 5, 54, 50, 0, time.Local)
			dir := filepath.Join(t.TempDir(), "clips")
			if tc.dir != "" {
				dir = filepath.Join(dir, tc.dir)
			}
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, name := range tc.occupied {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			path, err := r.Start(recordOptions{
				source:       recordSourceAirPlay,
				withAudio:    true,
				format:       tc.format,
				dir:          dir,
				nameTemplate: tc.template,
			})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			if want := filepath.Join(dir, tc.want); path != want {
				t.Fatalf("Start path = %q, want %q", path, want)
			}
			if want := filepath.Join(dir, tc.wantWork); r.workPath != want {
				t.Fatalf("work path = %q, want %q", r.workPath, want)
			}
			if err := r.Stop(); err != nil {
				t.Fatalf("Stop: %v", err)
			}
		})
	}
}

// A template that only differs from the default by surrounding space or by
// being the default text itself is normalized to the empty default.
func TestScreenRecorderStartDefaultTemplateText(t *testing.T) {
	r, clock := newTestRecorder(t)
	*clock = time.Date(2026, 12, 22, 5, 54, 50, 0, time.Local)
	dir := t.TempDir()
	path, err := r.Start(recordOptions{
		source:       recordSourceAndroid,
		format:       recordFormatMKV,
		dir:          dir,
		nameTemplate: "  MirrPane-{date}-{time}  ",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if want := filepath.Join(dir, "MirrPane-20261222-055450.mkv"); path != want {
		t.Fatalf("Start path = %q, want %q", path, want)
	}
	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// The first recording's name stays untouched when a template includes no
// unique part: the second start of the same name is refused by freeRecordingPath
// only through the numeric suffix, never by overwriting the first file.
func TestScreenRecorderStartNameTemplateDoesNotOverwrite(t *testing.T) {
	dir := t.TempDir()
	for i, want := range []string{"same.mp4", "same-2.mp4"} {
		r, clock := newTestRecorder(t)
		*clock = time.Date(2026, 12, 22, 5, 54, 50, 0, time.Local)
		path, err := r.Start(recordOptions{source: recordSourceAirPlay, format: recordFormatMP4, dir: dir, nameTemplate: "same"})
		if err != nil {
			t.Fatalf("Start %d: %v", i, err)
		}
		if filepath.Base(path) != want {
			t.Fatalf("Start %d path = %q, want %q", i, filepath.Base(path), want)
		}
		if err := os.WriteFile(strings.TrimSuffix(path, ".mp4")+".mkv", []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := r.Stop(); err != nil {
			t.Fatalf("Stop %d: %v", i, err)
		}
	}
}
