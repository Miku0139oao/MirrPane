package airplayd

import (
	"net/http/httptest"
	"os/exec"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
)

// An AirPlay stream that starts while a player is already connected must show
// its first picture without waiting for the H.264 encoder (which takes about
// half a second to open): the opening keyframe is repeated liveOpeningCopies
// times, so a player that probes with FFmpeg's FLV demuxer the way OBS's Media
// Source does (AVFMT_FLAG_NOBUFFER, with or without fpsprobesize=0) discards
// the copies during the probe and plays the next copy. This runs the system
// ffmpeg as the player and checks the timestamp of the first frame it outputs:
// it has to be one of the copies (tens of milliseconds), not an encoder IDR
// half a second later or a frame after the phone's inter frames.
func TestLiveOutputOpeningKeyframesStartFFmpegProbe(t *testing.T) {
	if !decode.AACEncoderAvailable() {
		t.Skip("FFmpeg runtime has no AAC encoder")
	}
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found on PATH")
	}
	fx := loadRecordFixture(t)
	for _, mode := range []string{"default", "fpsprobesize=0"} {
		t.Run(mode, func(t *testing.T) {
			live := newLiveOutput(discardLogger())
			t.Cleanup(live.Close)
			live.SetSource(recordSourceAirPlay, false, true)
			srv := httptest.NewServer(live)
			t.Cleanup(srv.Close)
			args := []string{"-hide_banner", "-loglevel", "info", "-fflags", "nobuffer"}
			if mode == "fpsprobesize=0" {
				args = append(args, "-fpsprobesize", "0")
			}
			args = append(args, "-i", srv.URL+"/live.flv", "-vf", "showinfo", "-frames:v", "3", "-f", "null", "-")
			cmd := exec.Command(ff, args...)
			var out []byte
			done := make(chan struct{})
			go func() {
				out, _ = cmd.CombinedOutput()
				close(done)
			}()
			deadline := time.Now().Add(5 * time.Second)
			for live.Clients() == 0 && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			if live.Clients() == 0 {
				_ = cmd.Process.Kill()
				<-done
				t.Fatal("ffmpeg did not connect to the live stream")
			}
			// The player is connected and probing before mirroring starts.
			time.Sleep(50 * time.Millisecond)
			live.WriteVideo(fx.aus[0], true) // opening keyframe: repeated for the probe
			// The phone's inter frames follow in real time; the first frame the
			// player outputs must still come from the opening copies.
			feedDone := make(chan struct{})
			go func() {
				defer close(feedDone)
				for i := 0; ; i++ {
					select {
					case <-done:
						return
					case <-time.After(16 * time.Millisecond):
					}
					live.WriteVideo(fx.aus[1+i%3], true)
					if i > 100 {
						return
					}
				}
			}()
			select {
			case <-done:
				<-feedDone
			case <-time.After(5 * time.Second):
				_ = cmd.Process.Kill()
				<-done
				<-feedDone
				t.Fatalf("ffmpeg did not finish:\n%s", out)
			}
			var pts []float64
			for _, m := range regexp.MustCompile(`Parsed_showinfo.*pts_time:\s*([0-9.]+)`).FindAllStringSubmatch(string(out), -1) {
				v, _ := strconv.ParseFloat(m[1], 64)
				pts = append(pts, v)
			}
			if len(pts) == 0 {
				t.Fatalf("ffmpeg output no frames:\n%s", out)
			}
			// The first frame is one of the opening copies (the player's probe
			// consumes most of them; the first played copy is at tens of ms).
			if pts[0] > 0.1 {
				t.Fatalf("first frame at %.3f s, want an opening keyframe copy within 0.1 s (all: %v)", pts[0], pts)
			}
			if regexp.MustCompile(`illegal|Invalid data|Error while`).MatchString(string(out)) {
				t.Fatalf("ffmpeg reported errors decoding the stream:\n%s", out)
			}
		})
	}
}
