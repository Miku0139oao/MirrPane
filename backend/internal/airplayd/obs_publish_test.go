//go:build windows && amd64

package airplayd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/Miku0139oao/MirrPane/backend/internal/audioout"
	"github.com/Miku0139oao/MirrPane/backend/internal/decode"
	"github.com/Miku0139oao/MirrPane/backend/internal/frames"
	"github.com/Miku0139oao/MirrPane/backend/internal/mirror"
	"github.com/Miku0139oao/MirrPane/backend/internal/obsfeed"
	"github.com/Miku0139oao/MirrPane/backend/internal/receiver"
	"github.com/Miku0139oao/MirrPane/backend/internal/scrcpy"
	"github.com/Miku0139oao/MirrPane/backend/internal/yuv"
)

// openOBSPlugin opens the publisher and a consumer that stands in for the OBS
// plugin on a section name unique to this test.
func openOBSPlugin(t *testing.T, label string) (*obsfeed.Publisher, *obsfeed.Consumer) {
	t.Helper()
	name := fmt.Sprintf(`Local\MirrPaneOBS-%s-%d`, label, os.Getpid())
	pub, err := obsfeed.NewPublisher(name)
	if err != nil {
		t.Skipf("shared memory unavailable: %v", err)
	}
	t.Cleanup(pub.Close)
	consumer, err := obsfeed.OpenConsumer(name)
	if err != nil {
		t.Fatalf("OpenConsumer: %v", err)
	}
	t.Cleanup(consumer.Close)
	if !pub.ConsumerActive() {
		t.Fatal("plugin consumer is not active after OpenConsumer")
	}
	return pub, consumer
}

// With no UI window attached, an active OBS plugin still gets every picture in
// the shared-memory section, byte-identical to the UI's probe picture, while
// the UI consumer stays on its probe schedule.
func TestFrameSinkPublishesToOBSPluginWithoutUI(t *testing.T) {
	stream, err := os.ReadFile(filepath.Join("..", "decode", "testdata", "sample.h264"))
	if err != nil {
		t.Fatalf("fixture missing: %v", err)
	}
	units := splitTestAccessUnits(stream)
	if len(units) == 0 {
		t.Fatal("fixture has no access units")
	}

	uiName := fmt.Sprintf(`Local\MirrPaneSinkOBS-UI-%d`, os.Getpid())
	uiPub, err := frames.NewPublisher(uiName, 1920, 1080)
	if err != nil {
		t.Fatalf("frames.NewPublisher: %v", err)
	}
	t.Cleanup(uiPub.Close)
	obsPub, consumer := openOBSPlugin(t, "sink")

	dec, err := decode.NewDecoder()
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	sink := newFrameSink(dec, uiPub, nil, nil, nil, obsPub)
	defer sink.Close()
	if !sink.ObsPluginActive() {
		t.Fatal("sink does not report the active OBS plugin")
	}

	var idr []byte
	var first obsfeed.Picture
	for _, u := range units {
		sink.Handle(&mirror.Frame{Valid: true, Data: u})
		if pic, ok := consumer.Latest(); ok {
			idr = u
			first = pic
			break
		}
	}
	if first.Width != 320 || first.Height != 240 || first.Stride != 320*4 {
		t.Fatalf("OBS picture = %dx%d stride %d seq %d, want 320x240", first.Width, first.Height, first.Stride, first.Seq)
	}
	// The UI gate allows an immediate probe before any reader attaches, so the
	// same first picture must also be in the UI section: as NV12 planes that
	// convert to exactly the OBS RGBA picture.
	uiPic, ok := uiPub.Latest()
	if !ok || uiPic.Format != frames.FormatNV12 {
		t.Fatalf("UI probe picture missing or not NV12 (ok=%v format=%d)", ok, uiPic.Format)
	}
	uiRGBA := make([]byte, first.Width*4*first.Height)
	if _, err := dec.NV12ToRGBA(uiPic.Pixels, uiPic.UV, uiPic.Width, uiPic.Height, uiPic.Stride, uiPic.Stride, uiPic.Color, uiRGBA, uiPic.Width*4); err != nil {
		t.Fatalf("NV12ToRGBA: %v", err)
	}
	if !bytes.Equal(uiRGBA, first.Pixels) {
		t.Fatalf("OBS picture differs from the UI probe picture (ok=%v)", ok)
	}

	// Re-feed the IDR: the UI gate holds off (its probe is pending), but the
	// OBS plugin keeps receiving full-rate pictures.
	publishedBefore := uiPub.ConsumerStats().Published
	if !sink.Handle(&mirror.Frame{Valid: true, Data: idr}) {
		t.Fatal("second IDR produced no picture")
	}
	second, ok := consumer.Latest()
	if !ok || second.Seq <= first.Seq {
		t.Fatalf("OBS picture did not advance: seq %d -> %d (ok=%v)", first.Seq, second.Seq, ok)
	}
	if got := uiPub.ConsumerStats().Published; got != publishedBefore {
		t.Fatalf("UI section was written while its gate was closed (%d -> %d)", publishedBefore, got)
	}

	// Audio reaches the plugin ring while it is attached.
	samples := []int16{100, -200, 300, -400, 500, -600}
	obsPub.WriteAudio(samples, 48000, 2)
	chunks := consumer.ReadAudio()
	if len(chunks) != 1 || chunks[0].Frames != 3 || chunks[0].TimestampNS == 0 {
		t.Fatalf("audio chunks = %+v, want one 3-frame chunk with a timestamp", chunks)
	}
	want := []byte{0x64, 0x00, 0x38, 0xff, 0x2c, 0x01, 0x70, 0xfe, 0xf4, 0x01, 0xa8, 0xfd}
	if !bytes.Equal(chunks[0].PCM, want) {
		t.Fatalf("audio PCM = % x, want % x", chunks[0].PCM, want)
	}

	// A stream reset retracts the picture and restarts the audio timeline.
	sink.ResetStream()
	if _, ok := consumer.Latest(); ok {
		t.Fatal("OBS picture survived ResetStream")
	}
	obsPub.WriteAudio(samples, 48000, 2)
	chunks = consumer.ReadAudio()
	if len(chunks) != 1 || chunks[0].Frames != 3 {
		t.Fatalf("audio after ResetStream = %+v, want one 3-frame chunk", chunks)
	}

	// Closing the sink retracts the picture; detaching the plugin is visible
	// through ObsPluginActive.
	sink.Close()
	if _, ok := consumer.Latest(); ok {
		t.Fatal("OBS picture survived sink Close")
	}
	consumer.Close()
	if obsPub.ConsumerActive() || sink.ObsPluginActive() {
		t.Fatal("consumer still reported active after detach")
	}
}

// With the plugin advertising DXGI shared-texture support and D3D11VA active,
// the sink publishes a GPU slot to the OBS section (zero-copy) whenever the
// UI section is not written in the same frame, and falls back to CPU pictures
// as soon as the plugin stops asking for GPU slots.
func TestFrameSinkPublishesGPUSlotToOBSPlugin(t *testing.T) {
	stream, err := os.ReadFile(filepath.Join("..", "decode", "testdata", "sample.h264"))
	if err != nil {
		t.Fatalf("fixture missing: %v", err)
	}
	units := splitTestAccessUnits(stream)

	uiName := fmt.Sprintf(`Local\MirrPaneSinkOBS-GPU-UI-%d`, os.Getpid())
	uiPub, err := frames.NewPublisher(uiName, 1920, 1080)
	if err != nil {
		t.Fatalf("frames.NewPublisher: %v", err)
	}
	t.Cleanup(uiPub.Close)
	obsPub, consumer := openOBSPlugin(t, "sinkgpu")
	consumer.SetWantGPU(true)
	if !obsPub.ConsumerStats().WantGPU {
		t.Fatal("SetWantGPU did not reach the publisher")
	}

	dec, err := decode.NewDecoder()
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	sink := newFrameSink(dec, uiPub, nil, nil, nil, obsPub)
	defer sink.Close()

	// First picture: the UI gate's immediate probe is published to both
	// sections. With D3D11VA the OBS plugin takes the GPU zero-copy path
	// while the UI section receives NV12 planes from the same decoded
	// picture; without it both sections get CPU pictures.
	var idr []byte
	for _, u := range units {
		if sink.Handle(&mirror.Frame{Valid: true, Data: u}) {
			idr = u
			break
		}
	}
	if idr == nil {
		t.Fatal("fixture produced no picture")
	}
	_, format, ok := obsPub.LatestSlot()
	if !ok {
		t.Fatal("shared first picture missing from the OBS section")
	}
	if dec.Hardware() {
		if format != obsfeed.FormatDXGIBGRA {
			t.Fatalf("shared first picture: format=%d, want GPU slot while the UI is live", format)
		}
		if pic, uiOK := uiPub.Latest(); !uiOK || pic.Format != frames.FormatNV12 {
			t.Fatalf("UI section with OBS GPU slot: ok=%v format=%d, want NV12", uiOK, pic.Format)
		}
	} else if format != obsfeed.FormatRGBA {
		t.Fatalf("shared first picture: format=%d, want RGBA", format)
	}

	// Second picture: the UI gate holds off, so the OBS plugin alone gets it.
	if !sink.Handle(&mirror.Frame{Valid: true, Data: idr}) {
		t.Fatal("second picture was not produced")
	}
	_, format, ok = obsPub.LatestSlot()
	if !ok {
		t.Fatal("second picture missing from the OBS section")
	}
	if format != obsfeed.FormatDXGIBGRA {
		// No D3D11VA device (software decoding or GPU conversion refused):
		// the sink stays on the CPU path, which the plugin reads too.
		if dec.Hardware() && sink.Stats().GPUZeroCopy {
			t.Fatalf("reported zero-copy with slot format %d", format)
		}
		t.Logf("GPU zero-copy unavailable here (%s); CPU picture published", sink.Mode())
		return
	}
	if _, ok := consumer.Latest(); ok {
		t.Fatal("GPU slot was reported as a CPU RGBA picture")
	}
	if obsPub.ConsumerStats().Adopted != 0 && !sink.Stats().GPUZeroCopy {
		t.Fatal("GPU slot published without zero-copy telemetry")
	}

	// The plugin stops asking for GPU slots: the next picture is CPU RGBA.
	consumer.SetWantGPU(false)
	if !sink.Handle(&mirror.Frame{Valid: true, Data: idr}) {
		t.Fatal("third picture was not produced")
	}
	_, format, ok = obsPub.LatestSlot()
	if !ok || format != obsfeed.FormatRGBA {
		t.Fatalf("after SetWantGPU(false): ok=%v format=%d, want RGBA", ok, format)
	}
	pic, ok := consumer.Latest()
	if !ok || pic.Width != 320 || pic.Height != 240 || len(pic.Pixels) != 320*240*4 {
		t.Fatalf("CPU picture after GPU slot: ok=%v %dx%d (%d bytes)", ok, pic.Width, pic.Height, len(pic.Pixels))
	}
}

// An attached DirectShow virtual camera is a consumer on its own: the sink
// publishes CPU RGBA pictures with no OBS plugin and no UI window live. If the
// OBS plugin attaches alongside asking for GPU slots, the section keeps CPU
// RGBA while the camera is attached; once the camera detaches, the plugin gets
// GPU slots again.
func TestFrameSinkPublishesToVirtualCamera(t *testing.T) {
	stream, err := os.ReadFile(filepath.Join("..", "decode", "testdata", "sample.h264"))
	if err != nil {
		t.Fatalf("fixture missing: %v", err)
	}
	units := splitTestAccessUnits(stream)
	if len(units) == 0 {
		t.Fatal("fixture has no access units")
	}

	obsPub, cam := openOBSPlugin(t, "vircam")
	cam.Detach() // the OBS plugin is not attached; only the virtual camera is
	cam.AttachVirtualCamera(obsfeed.VCamFlagAttached)
	t.Cleanup(cam.DetachVirtualCamera)
	if obsPub.ConsumerActive() {
		t.Fatal("OBS plugin reported active with only the virtual camera attached")
	}
	if !obsPub.VCamActive() {
		t.Fatal("virtual camera not active after AttachVirtualCamera")
	}

	dec, err := decode.NewDecoder()
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	sink := newFrameSink(dec, nil, nil, nil, nil, obsPub)
	defer sink.Close()
	if sink.ObsPluginActive() || !sink.VirtualCameraActive() {
		t.Fatalf("sink reports OBS plugin=%v virtual camera=%v, want false/true",
			sink.ObsPluginActive(), sink.VirtualCameraActive())
	}

	var idr []byte
	for _, u := range units {
		if sink.Handle(&mirror.Frame{Valid: true, Data: u}) {
			idr = u
			break
		}
	}
	if idr == nil {
		t.Fatal("fixture produced no picture")
	}
	_, format, ok := obsPub.LatestSlot()
	if !ok || format != obsfeed.FormatRGBA {
		t.Fatalf("virtual camera picture: ok=%v format=%d, want CPU RGBA", ok, format)
	}
	pic, ok := cam.Latest()
	if !ok || pic.Width != 320 || pic.Height != 240 || pic.Stride != 320*4 || len(pic.Pixels) != 320*240*4 {
		t.Fatalf("virtual camera picture: ok=%v %dx%d stride %d (%d bytes)", ok, pic.Width, pic.Height, pic.Stride, len(pic.Pixels))
	}

	// The OBS plugin attaches too and asks for GPU slots; the camera keeps the
	// section on CPU RGBA so it can read the picture.
	plugin, err := obsfeed.OpenConsumer(obsPub.Name())
	if err != nil {
		t.Fatalf("OpenConsumer: %v", err)
	}
	t.Cleanup(plugin.Close)
	plugin.SetWantGPU(true)
	if !obsPub.ConsumerActive() || !obsPub.ConsumerStats().WantGPU || !sink.ObsPluginActive() {
		t.Fatal("OBS plugin not reported active alongside the virtual camera")
	}
	if !sink.Handle(&mirror.Frame{Valid: true, Data: idr}) {
		t.Fatal("picture was not produced with both consumers attached")
	}
	_, format, ok = obsPub.LatestSlot()
	if !ok || format != obsfeed.FormatRGBA {
		t.Fatalf("picture with plugin and camera attached: ok=%v format=%d, want CPU RGBA", ok, format)
	}
	if pic, ok = cam.Latest(); !ok || pic.Width != 320 || pic.Height != 240 {
		t.Fatalf("virtual camera picture alongside plugin: ok=%v %dx%d", ok, pic.Width, pic.Height)
	}

	// The camera detaches: the plugin's GPU request takes effect again.
	cam.DetachVirtualCamera()
	if sink.VirtualCameraActive() {
		t.Fatal("virtual camera still reported active after detach")
	}
	if !sink.Handle(&mirror.Frame{Valid: true, Data: idr}) {
		t.Fatal("picture was not produced after the camera detached")
	}
	_, format, ok = obsPub.LatestSlot()
	if !ok {
		t.Fatal("picture missing after the camera detached")
	}
	if format != obsfeed.FormatDXGIBGRA {
		// No D3D11VA device (software decoding or GPU conversion refused):
		// the sink stays on the CPU path, which the plugin reads too.
		if dec.Hardware() && sink.Stats().GPUZeroCopy {
			t.Fatalf("reported zero-copy with slot format %d", format)
		}
		t.Logf("GPU zero-copy unavailable here (%s); CPU picture published", sink.Mode())
		return
	}
	if _, ok := plugin.Latest(); ok {
		t.Fatal("GPU slot was reported as a CPU RGBA picture")
	}
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// With a request word (Reserved1[3]) the sink builds the virtual camera's
// picture itself: scaled and letterboxed NV12 at the requested size and in
// BT.709 studio range, which the filter copies without scaling. While the OBS
// plugin is attached too the section keeps its RGBA/GPU picture and the
// camera falls back to reading RGBA; detaching the plugin brings the NV12
// request back.
func TestFrameSinkPublishesNV12ToVirtualCamera(t *testing.T) {
	stream, err := os.ReadFile(filepath.Join("..", "decode", "testdata", "sample.h264"))
	if err != nil {
		t.Fatalf("fixture missing: %v", err)
	}
	units := splitTestAccessUnits(stream)
	if len(units) == 0 {
		t.Fatal("fixture has no access units")
	}

	obsPub, cam := openOBSPlugin(t, "vircamnv12")
	cam.Detach() // only the virtual camera is attached
	cam.AttachVirtualCamera(obsfeed.VCamFlagAttached)
	t.Cleanup(cam.DetachVirtualCamera)
	cam.SetVirtualCameraRequest(1280, 720, obsfeed.VCamFormatNV12)
	if req, ok := obsPub.VCamRequest(); !ok || req.Width != 1280 || req.Height != 720 {
		t.Fatalf("VCamRequest = %+v ok=%v", req, ok)
	}

	dec, err := decode.NewDecoder()
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	sink := newFrameSink(dec, nil, nil, nil, nil, obsPub)
	defer sink.Close()

	var idr []byte
	for _, u := range units {
		if sink.Handle(&mirror.Frame{Valid: true, Data: u}) {
			idr = u
			break
		}
	}
	if idr == nil {
		t.Fatal("fixture produced no picture")
	}
	_, format, ok := obsPub.LatestSlot()
	if !ok || format != obsfeed.FormatNV12 {
		t.Fatalf("virtual camera slot: ok=%v format=%d, want NV12", ok, format)
	}
	pic, ok := cam.Latest()
	if !ok || pic.Format != obsfeed.FormatNV12 || pic.Color != obsfeed.NV12ColorBT709Studio ||
		pic.Width != 1280 || pic.Height != 720 || pic.Stride != 1280 ||
		len(pic.Pixels) != 1280*720 || len(pic.UV) != 1280*720/2 {
		t.Fatalf("virtual camera NV12 picture: ok=%v format=%d color=%d %dx%d stride=%d (%d+%d bytes)",
			ok, pic.Format, pic.Color, pic.Width, pic.Height, pic.Stride, len(pic.Pixels), len(pic.UV))
	}
	// The 320x240 (4:3) source fits 1280x720 (16:9) as 960x720 at x=160.
	fit := obsfeed.FitRect(320, 240, 1280, 720)
	if fit != (obsfeed.Rect{X: 160, Y: 0, W: 960, H: 720}) {
		t.Fatalf("FitRect = %+v", fit)
	}
	if got := pic.Pixels[360*1280+10]; got != 16 {
		t.Fatalf("left bar Y = %d, want 16", got)
	}
	if got := pic.Pixels[360*1280+1270]; got != 16 {
		t.Fatalf("right bar Y = %d, want 16", got)
	}
	if pic.UV[180*1280+10] != 128 || pic.UV[180*1280+11] != 128 || pic.UV[180*1280+1270] != 128 || pic.UV[180*1280+1271] != 128 {
		t.Fatal("letterbox bars are not neutral black chroma (128)")
	}

	// The picture's centre must match the decoded source picture converted to
	// RGBA: convert both and compare the RGB channels (the scaler is bilinear
	// and the output BT.709 studio, so allow rounding).
	ref, err := decode.NewDecoder()
	if err != nil {
		t.Fatalf("reference NewDecoder: %v", err)
	}
	defer ref.Close()
	refDecoded := false
	for _, u := range units {
		if err := ref.ReceiveAccessUnit(u, true); err == nil {
			refDecoded = true
			break
		}
	}
	if !refDecoded {
		t.Fatal("reference decode produced no picture")
	}
	rw, rh := ref.FrameSize()
	if rw != 320 || rh != 240 {
		t.Fatalf("fixture size %dx%d, want 320x240", rw, rh)
	}
	refRGBA := make([]byte, rw*rh*4)
	if _, err := ref.CopyImageTo(refRGBA, rw*4); err != nil {
		t.Fatalf("reference CopyImageTo: %v", err)
	}
	gotRGBA := yuv.NV12ToRGBA(nil, pic.Pixels, pic.UV, pic.Width, pic.Height, pic.Stride, pic.Stride, yuv.Color(pic.Color))
	// The 3x upscale maps source column sx to fit column 3*sx+1 (and source
	// row 120 to row 361); a flat source patch must keep its colour there.
	sx := flatSourceX(refRGBA, rw, rh, 120)
	if sx < 0 {
		t.Fatal("fixture has no flat source column to compare")
	}
	dx, dy := fit.X+3*sx+1, 361
	for _, c := range []int{0, 1, 2} {
		got := int(gotRGBA[(dy*1280+dx)*4+c])
		want := int(refRGBA[(120*rw+sx)*4+c])
		if absInt(got-want) > 12 {
			t.Errorf("scaled RGB[%d] at (%d,%d) = %d, want ~%d (source %d,%d)", c, dx, dy, got, want, sx, 120)
		}
	}
	// A bar pixel converts to black (16/128 studio converts to RGB ~0).
	for _, c := range []int{0, 1, 2} {
		if v := int(gotRGBA[(360*1280+10)*4+c]); v > 2 {
			t.Errorf("bar RGB[%d] = %d, want ~0", c, v)
		}
	}

	// The OBS plugin attaches too: the section carries the plugin's RGBA/GPU
	// picture and the camera falls back to reading RGBA.
	plugin, err := obsfeed.OpenConsumer(obsPub.Name())
	if err != nil {
		t.Fatalf("OpenConsumer: %v", err)
	}
	t.Cleanup(plugin.Close)
	plugin.SetWantGPU(true)
	if !sink.Handle(&mirror.Frame{Valid: true, Data: idr}) {
		t.Fatal("picture not produced with the plugin attached")
	}
	_, format, ok = obsPub.LatestSlot()
	if !ok || format == obsfeed.FormatNV12 {
		t.Fatalf("slot with plugin and camera attached: ok=%v format=%d, want RGBA/GPU", ok, format)
	}
	if pic, ok := cam.Latest(); !ok || pic.Format != obsfeed.FormatRGBA || pic.Width != 320 || pic.Height != 240 {
		t.Fatalf("camera fallback picture: ok=%v format=%d %dx%d", ok, pic.Format, pic.Width, pic.Height)
	}
	plugin.Close()
	if !sink.Handle(&mirror.Frame{Valid: true, Data: idr}) {
		t.Fatal("picture not produced after the plugin detached")
	}
	if _, format, ok := obsPub.LatestSlot(); !ok || format != obsfeed.FormatNV12 {
		t.Fatalf("slot after plugin detach: ok=%v format=%d, want NV12", ok, format)
	}
}

// With the UI window live and the virtual camera requesting NV12, the UI
// section gets the full-size NV12 planes and the OBS section the scaled,
// letterboxed NV12 picture at the requested size, both from one download.
func TestFrameSinkPublishesNV12ToVirtualCameraWithUI(t *testing.T) {
	stream, err := os.ReadFile(filepath.Join("..", "decode", "testdata", "sample.h264"))
	if err != nil {
		t.Fatalf("fixture missing: %v", err)
	}
	units := splitTestAccessUnits(stream)
	uiName := fmt.Sprintf(`Local\MirrPaneSinkNV12-UI-%d`, os.Getpid())
	uiPub, err := frames.NewPublisher(uiName, 1920, 1080)
	if err != nil {
		t.Fatalf("frames.NewPublisher: %v", err)
	}
	t.Cleanup(uiPub.Close)
	obsPub, cam := openOBSPlugin(t, "vircamnv12ui")
	cam.Detach()
	cam.AttachVirtualCamera(obsfeed.VCamFlagAttached)
	t.Cleanup(cam.DetachVirtualCamera)
	cam.SetVirtualCameraRequest(640, 480, obsfeed.VCamFormatNV12)

	dec, err := decode.NewDecoder()
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	sink := newFrameSink(dec, uiPub, nil, nil, nil, obsPub)
	defer sink.Close()
	published := false
	for _, u := range units {
		if sink.Handle(&mirror.Frame{Valid: true, Data: u}) {
			published = true
			break
		}
	}
	if !published {
		t.Fatal("fixture produced no picture")
	}
	uiPic, ok := uiPub.Latest()
	if !ok || uiPic.Format != frames.FormatNV12 || uiPic.Width != 320 || uiPic.Height != 240 {
		t.Fatalf("UI picture: ok=%v format=%d %dx%d", ok, uiPic.Format, uiPic.Width, uiPic.Height)
	}
	pic, ok := cam.Latest()
	if !ok || pic.Format != obsfeed.FormatNV12 || pic.Color != obsfeed.NV12ColorBT709Studio ||
		pic.Width != 640 || pic.Height != 480 || len(pic.Pixels) != 640*480 || len(pic.UV) != 640*240 {
		t.Fatalf("camera NV12 picture: ok=%v format=%d %dx%d", ok, pic.Format, pic.Width, pic.Height)
	}
	// 320x240 into 640x480 is a full-frame 2x upscale: source column sx lands
	// at destination column 2*sx+1 (blended with its flat neighbour), so the
	// colours agree there once both pictures are converted to RGBA.
	uiRGBA := yuv.NV12ToRGBA(nil, uiPic.Pixels, uiPic.UV, uiPic.Width, uiPic.Height, uiPic.Stride, uiPic.Stride, uiPic.Color)
	camRGBA := yuv.NV12ToRGBA(nil, pic.Pixels, pic.UV, pic.Width, pic.Height, pic.Stride, pic.Stride, yuv.Color(pic.Color))
	sx := flatSourceX(uiRGBA, 320, 240, 120)
	if sx < 0 {
		t.Fatal("fixture has no flat source column to compare")
	}
	for _, c := range []int{0, 1, 2} {
		got := int(camRGBA[((2*120+1)*640+2*sx+1)*4+c])
		want := int(uiRGBA[(120*320+sx)*4+c])
		if absInt(got-want) > 12 {
			t.Errorf("scaled RGB[%d] = %d, want ~%d (source column %d)", c, got, want, sx)
		}
	}
}

// flatSourceX returns a column in row y whose colour is constant across
// [x-2, x+2] and not black, so a scaled picture can be compared there without
// bilinear edge blending.
func flatSourceX(rgba []byte, w, h, y int) int {
	if y < 0 || y >= h {
		return -1
	}
	for x := 2; x+2 < w; x++ {
		base := (y*w + x) * 4
		c := rgba[base : base+3]
		flat := true
		for k := -2; k <= 2; k++ {
			o := (y*w + x + k) * 4
			if !bytes.Equal(rgba[o:o+3], c) {
				flat = false
				break
			}
		}
		if flat && int(c[0])+int(c[1])+int(c[2]) > 60 {
			return x
		}
	}
	return -1
}

// The Android audio pump feeds the plugin ring alongside the recorder and live
// output.
func TestAndroidPumpAudioFeedsOBSPlugin(t *testing.T) {
	obsPub, consumer := openOBSPlugin(t, "android")
	am := newAndroidManager(discardLogger(), nil, newRuntimeState(), nil, nil, nil, obsPub)
	pcm := make([]byte, 1920*4) // 20 ms of 48 kHz stereo s16le
	for i := range pcm {
		pcm[i] = byte(i)
	}
	sess := &fakeAudioSession{packets: []scrcpy.AudioPacket{
		{Config: true, Data: pcm}, // codec configuration: not PCM, skipped
		{Data: pcm[:3]},           // shorter than one sample: skipped
		{Data: pcm},
		{Data: pcm},
	}}
	am.pumpAudio(context.Background(), sess)
	if sess.read != len(sess.packets) {
		t.Fatalf("pumpAudio stopped after %d of %d packets", sess.read, len(sess.packets))
	}
	chunks := consumer.ReadAudio()
	if len(chunks) != 2 {
		t.Fatalf("audio chunks = %d, want 2 (pumpAudio -> OBS ring)", len(chunks))
	}
	for i, c := range chunks {
		if c.Frames != 1920 || !bytes.Equal(c.PCM, pcm) {
			t.Fatalf("chunk %d: frames=%d pcm match=%v", i, c.Frames, bytes.Equal(c.PCM, pcm))
		}
	}
}

// The AirPlay receiver callbacks feed the plugin ring too.
func TestReceiverWiringFeedsOBSPlugin(t *testing.T) {
	obsPub, consumer := openOBSPlugin(t, "wiring")
	state := newRuntimeState()
	speaker := audioout.NewReceiverPlayer("")
	defer speaker.Close()
	am := newAndroidManager(discardLogger(), nil, state, nil, nil, nil, nil)
	var frames, audio atomic.Uint64
	wiring := &receiverWiring{
		sink:        &frameSink{},
		speaker:     speaker,
		obs:         obsPub,
		state:       state,
		android:     am,
		frameCount:  &frames,
		audioFrames: &audio,
		running:     func() *receiver.Receiver { return nil },
	}
	pcm := make([]int16, 960)
	for i := range pcm {
		pcm[i] = int16(i*7 - 3000)
	}
	for range 3 {
		wiring.events().OnAudio(&decode.AudioFrame{Samples: pcm, SampleRate: 48000, Channels: 2})
	}
	chunks := consumer.ReadAudio()
	if len(chunks) != 3 {
		t.Fatalf("audio chunks = %d, want 3 (OnAudio -> OBS ring)", len(chunks))
	}
	for i, c := range chunks {
		if c.Frames != 480 {
			t.Fatalf("chunk %d: frames=%d, want 480", i, c.Frames)
		}
	}
	if chunks[0].TimestampNS >= chunks[1].TimestampNS || chunks[1].TimestampNS >= chunks[2].TimestampNS {
		t.Fatalf("chunk timestamps are not increasing: %d, %d, %d",
			chunks[0].TimestampNS, chunks[1].TimestampNS, chunks[2].TimestampNS)
	}
}
