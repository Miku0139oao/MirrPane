package main

import (
	"image"
	"image/color"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func solidRGBA(w, h int, v byte) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = v
	}
	return img
}

// newVideoTestApp is the smallest app the presentation methods need.
func newVideoTestApp(quality string) *mirrpaneApp {
	prefs := DefaultUIPrefs()
	prefs.FilterQuality = quality
	return &mirrpaneApp{
		bitmap: ui.NewBitmap(opaqueBlank()),
		prefs:  prefs,
	}
}

func TestVideoSamplingBothDirections(t *testing.T) {
	a := newVideoTestApp("medium")
	first := solidRGBA(64, 32, 0x40)
	a.presentVideoFrame(first)
	if a.videoPicture != first {
		t.Fatal("presentVideoFrame did not remember the picture")
	}
	if w, h := a.bitmap.Size(); w != 64 || h != 32 {
		t.Fatalf("bitmap size = %dx%d, want 64x32", w, h)
	}
	if a.videoSharp {
		t.Fatal("a smooth preference made a nearest-neighbour bitmap")
	}

	// Switching to sharp rebuilds from the held picture, not from a blank.
	a.prefs.FilterQuality = "none"
	if !a.applySamplingMode() {
		t.Fatal("switching to sharp did not replace the bitmap")
	}
	if !a.videoSharp {
		t.Fatal("the sharp bitmap samples smoothly")
	}
	if w, h := a.bitmap.Size(); w != 64 || h != 32 {
		t.Fatalf("sharp bitmap size = %dx%d, want 64x32", w, h)
	}

	// No change, no rebuild.
	sharpBitmap := a.bitmap
	if a.applySamplingMode() {
		t.Fatal("the sampler rebuilt without a change")
	}
	if a.bitmap != sharpBitmap {
		t.Fatal("the sampler replaced the bitmap without a change")
	}

	// And back to smooth: the direction the old one-way Pixelated could not do.
	a.prefs.FilterQuality = "high"
	if !a.applySamplingMode() {
		t.Fatal("switching back to smooth did not replace the bitmap")
	}
	if a.videoSharp {
		t.Fatal("the smooth bitmap still samples nearest-neighbour")
	}
	if w, h := a.bitmap.Size(); w != 64 || h != 32 {
		t.Fatalf("smooth bitmap size = %dx%d, want 64x32", w, h)
	}

	// A new picture while sharp: presentVideoFrame moves the rebuilt bitmap to
	// it without a second upload, and keeps sampling sharp.
	a.prefs.FilterQuality = "none"
	a.applySamplingMode()
	second := solidRGBA(80, 40, 0x80)
	a.presentVideoFrame(second)
	if a.videoPicture != second {
		t.Fatal("presentVideoFrame did not adopt the new picture")
	}
	if w, h := a.bitmap.Size(); w != 80 || h != 40 {
		t.Fatalf("bitmap size after a new picture = %dx%d, want 80x40", w, h)
	}
	if !a.videoSharp {
		t.Fatal("presenting a picture dropped nearest-neighbour sampling")
	}
}

func TestVideoSamplingBeforeFirstPicture(t *testing.T) {
	a := newVideoTestApp("none")
	// The blank opening picture cannot be un-pixelated, and needs nothing.
	a.applySamplingMode()
	if !a.videoSharp {
		t.Fatal("sharp mode was not recorded before the first picture")
	}
	img := solidRGBA(32, 16, 0x20)
	bitmap := a.bitmap
	a.presentVideoFrame(img)
	if a.bitmap != bitmap {
		t.Fatal("presenting the first picture replaced the already sharp bitmap")
	}
	if !a.videoSharp {
		t.Fatal("the first picture dropped nearest-neighbour sampling")
	}
	if w, h := a.bitmap.Size(); w != 32 || h != 16 {
		t.Fatalf("bitmap size = %dx%d, want 32x16", w, h)
	}
}

func TestClearVideoPictureShowsOpaqueBlank(t *testing.T) {
	a := newVideoTestApp("none")
	a.presentVideoFrame(solidRGBA(48, 24, 0x11))
	a.clearVideoPicture()
	if a.videoPicture != nil {
		t.Fatal("clearVideoPicture kept the picture")
	}
	if w, h := a.bitmap.Size(); w != 1 || h != 1 {
		t.Fatalf("blank bitmap size = %dx%d, want 1x1", w, h)
	}
	// Nothing of the old frame may come back through a later switch.
	a.prefs.FilterQuality = "medium"
	if a.applySamplingMode() {
		t.Fatal("a sampling switch revived a cleared picture")
	}
	if _, ok := a.videoPicture.(*image.RGBA); ok {
		t.Fatal("videoPicture is set after clearVideoPicture")
	}
}

// TestFrameSourcesStopAtClose checks a build that still runs after shutdown
// cannot take another picture: presenting after Close would read buffers the
// app has already let go.
func TestFrameSourcesStopAtClose(t *testing.T) {
	syn := NewSyntheticFrameSource(8, 4)
	if _, ok := syn.Latest(); !ok {
		t.Fatal("the synthetic source produced no picture before Close")
	}
	if err := syn.Close(); err != nil {
		t.Fatalf("synthetic Close: %v", err)
	}
	if _, ok := syn.Latest(); ok {
		t.Fatal("the synthetic source handed out a picture after Close")
	}

	demo := NewDemoFrameSource(32, 18)
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, ok := demo.Latest(); ok {
			break
		}
		if time.Now().After(deadline) {
			_ = demo.Close()
			t.Fatal("the demo source produced no picture")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := demo.Close(); err != nil {
		t.Fatalf("demo Close: %v", err)
	}
	if _, ok := demo.Latest(); ok {
		t.Fatal("the demo source handed out a picture after Close")
	}
	// Close is idempotent, including from the deferred call in shutdown paths.
	if err := demo.Close(); err != nil {
		t.Fatalf("second demo Close: %v", err)
	}
}

func TestGradientScratchReusesBuffers(t *testing.T) {
	buf := image.NewRGBA(image.Rect(0, 0, 320, 180))
	var s gradientScratch
	s.render(buf, 0)
	u, r := &s.uIdx[0], &s.rBase[0]
	s.render(buf, 1)
	if &s.uIdx[0] != u || &s.rBase[0] != r {
		t.Fatal("the gradient scratch reallocated its lookup tables")
	}
	s.render(buf, 2) // warm every slice before counting
	if allocs := testing.AllocsPerRun(10, func() { s.render(buf, 3) }); allocs != 0 {
		t.Fatalf("rendering a frame allocated %v times, want 0", allocs)
	}
}

// oneShotSource hands out one picture, then nothing: the live screen only
// needs the first build to adopt it.
type oneShotSource struct{ img *image.RGBA }

func (s *oneShotSource) Latest() (*image.RGBA, bool) {
	frame := s.img
	s.img = nil
	return frame, frame != nil
}

func (*oneShotSource) Close() error { return nil }

// stripedPicture is 4×4 of one-pixel black and white stripes: enlarged, a
// nearest-neighbour bitmap shows stripes of solid black and white, a smooth
// one blends between them.
func stripedPicture() *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			v := uint8(0)
			if x%2 == 1 {
				v = 255
			}
			i := y*img.Stride + x*4
			img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = v, v, v, 255
		}
	}
	return img
}

// TestVideoSurfaceSamplesSharpAndSmoothWithoutRestart draws the live screen
// through mygo's renderer, switches the filter quality in both directions
// while the same session runs, and checks the picture really is resampled the
// way each setting asks (the old code marked the bitmap pixelated forever once
// "none" had been used).
func TestVideoSurfaceSamplesSharpAndSmoothWithoutRestart(t *testing.T) {
	a := newMirrPaneApp(t.TempDir(), &oneShotSource{stripedPicture()}, true)
	defer a.shutdown()
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &ReceiverState{Sender: "Test"}})

	view := ui.NewTester(a.view, 900, 540)
	// 4×4 scaled into the 900×540 window: stripes span the screen height.
	grays := func() int {
		img := view.Image()
		n := 0
		for x := 200; x < 700; x++ {
			if v := img.RGBAAt(x, 340).R; v > 10 && v < 245 {
				n++
			}
		}
		return n
	}

	if got := grays(); got < 8 {
		t.Fatalf("smooth sampling shows %d blended pixels along a stripe edge, want many", got)
	}

	// Switch to nearest-neighbour without touching the frame source.
	a.prefs.FilterQuality = "none"
	view.Frame()
	if got := grays(); got != 0 {
		t.Fatalf("sharp sampling shows %d blended pixels, want none", got)
	}
	sharp := a.bitmap
	if w, h := sharp.Size(); w != 4 || h != 4 {
		t.Fatalf("sharp bitmap is %dx%d, want 4x4", w, h)
	}

	// And back to smooth, still the same live session and same picture.
	a.prefs.FilterQuality = "medium"
	view.Frame()
	if got := grays(); got < 8 {
		t.Fatalf("switching back to smooth shows %d blended pixels, want many", got)
	}
	if w, h := a.bitmap.Size(); w != 4 || h != 4 {
		t.Fatalf("smooth bitmap is %dx%d, want 4x4", w, h)
	}

	// A quality change with no new frame at all: the held picture is reused.
	a.prefs.FilterQuality = "none"
	view.Frame()
	if got := grays(); got != 0 {
		t.Fatalf("sharp sampling after an idle switch shows %d blended pixels", got)
	}
}

type queuedFrameSource struct {
	frames []*image.RGBA
	calls  int
}

func (q *queuedFrameSource) Latest() (*image.RGBA, bool) {
	q.calls++
	if len(q.frames) == 0 {
		return nil, false
	}
	img := q.frames[0]
	q.frames = q.frames[1:]
	return img, true
}

func (*queuedFrameSource) Close() error { return nil }

func rgbFrame(w, h int, r, g, b byte) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = r, g, b, 255
	}
	return img
}

// TestLiveRepaintDoesNotRebuildView verifies that live video frames pace via
// Painter.AnimationFrame (repaints only, zero view rebuilds) including across
// mid-stream aspect/resolution changes, and stops pacing when interrupted or
// audio-only.
func TestLiveRepaintDoesNotRebuildView(t *testing.T) {
	src := &queuedFrameSource{
		frames: []*image.RGBA{
			rgbFrame(160, 90, 180, 40, 40),
		},
	}
	a := newMirrPaneApp(t.TempDir(), src, true)
	defer a.shutdown()
	a.prefs.BarHideSeconds = 0
	a.applySnapshot(Snapshot{
		Phase: PhaseLive,
		State: &ReceiverState{Status: "live", Sender: "Test", FPS: 60},
	})

	builds := 0
	view := ui.NewTester(func(c *ui.Context) {
		builds++
		a.view(c)
	}, 900, 540)

	// NewTester.settle() runs runFrame() while FramePending() is true; once
	// settled, surface refreshes driven by Advance must use repaintFrame().
	baseBuilds := builds
	if !view.FramePending() {
		t.Fatal("live video surface did not request next repaint frame")
	}
	if got := view.Image().RGBAAt(450, 270); got != (color.RGBA{180, 40, 40, 255}) {
		t.Fatalf("initial frame center = %v, want {180 40 40 255}", got)
	}

	// Queue subsequent frames (including a mid-stream portrait resolution
	// change) and advance through multiple 60 Hz display refreshes.
	src.calls = 0
	src.frames = append(src.frames,
		rgbFrame(160, 90, 40, 180, 40),
		rgbFrame(90, 160, 40, 80, 200),
	)
	view.Advance(100 * time.Millisecond)
	if builds != baseBuilds {
		t.Fatalf("view rebuilt during live video playback: builds = %d, want %d", builds, baseBuilds)
	}
	if src.calls < 4 {
		t.Fatalf("Latest called %d times over 100ms, expected >= 4 repaint polls", src.calls)
	}
	if !view.FramePending() {
		t.Fatal("live video surface stopped requesting repaint frames")
	}
	img := view.Image()
	if got := img.RGBAAt(450, 270); got != (color.RGBA{40, 80, 200, 255}) {
		t.Fatalf("portrait frame center = %v, want {40 80 200 255}", got)
	}
	// Portrait 9:16 in 900x540 leaves black pillarbox bars on the left/right.
	if got := img.RGBAAt(50, 270); got != (color.RGBA{0, 0, 0, 255}) {
		t.Fatalf("portrait pillarbox = %v, want pure black", got)
	}

	// Interrupted phase freezes the picture and stops Painter.AnimationFrame.
	a.applySnapshot(Snapshot{Phase: PhaseInterrupted, State: &ReceiverState{Status: "interrupted", FPS: 60}})
	view.Frame()
	if builds != baseBuilds+1 {
		t.Fatalf("builds after PhaseInterrupted = %d, want %d", builds, baseBuilds+1)
	}
	if view.FramePending() {
		t.Fatal("interrupted screen still requests animation repaints")
	}

	// Audio-only live phase also stops video repaint pacing.
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &ReceiverState{Status: "live", Reason: "audio", Sender: "Phone", FPS: 60}})
	view.Frame()
	if builds != baseBuilds+2 {
		t.Fatalf("builds after audio-only PhaseLive = %d, want %d", builds, baseBuilds+2)
	}
	if view.FramePending() {
		t.Fatal("audio-only live screen still requests animation repaints")
	}
}

// TestVideoColorEffectKeepsLetterboxBlackAndTransforms verifies that color
// adjustments leave letterbox bars pure black, preserve rotation + flip
// geometry, and still avoid view rebuilds across frames.
func TestVideoColorEffectKeepsLetterboxBlackAndTransforms(t *testing.T) {
	// 4x2 picture with distinct left (red) and right (blue) halves.
	pic := image.NewRGBA(image.Rect(0, 0, 4, 2))
	for y := 0; y < 2; y++ {
		for x := 0; x < 4; x++ {
			i := y*pic.Stride + x*4
			if x < 2 {
				pic.Pix[i], pic.Pix[i+1], pic.Pix[i+2], pic.Pix[i+3] = 180, 40, 40, 255
			} else {
				pic.Pix[i], pic.Pix[i+1], pic.Pix[i+2], pic.Pix[i+3] = 40, 40, 180, 255
			}
		}
	}
	a := newMirrPaneApp(t.TempDir(), &oneShotSource{pic}, true)
	defer a.shutdown()
	a.prefs.BarHideSeconds = 0
	a.prefs.FilterQuality = "none"
	a.prefs.Brightness = 0.2
	a.prefs.Contrast = 1.2
	a.prefs.Saturation = 0.8
	a.prefs.FlipHorizontal = true
	a.quarterTurns = 1 // 90 deg CW: flipped-X places original red (left->right) at bottom
	a.applySnapshot(Snapshot{Phase: PhaseLive, State: &ReceiverState{Status: "live", FPS: 60}})

	builds := 0
	view := ui.NewTester(func(c *ui.Context) {
		builds++
		a.view(c)
	}, 800, 800)

	baseBuilds := builds
	view.Advance(50 * time.Millisecond)
	if builds != baseBuilds {
		t.Fatalf("view rebuilt with color effect active: builds = %d, want %d", builds, baseBuilds)
	}
	img := view.Image()
	// 2:1 rotated 90 deg becomes 1:2 (400x800 centered in 800x800), leaving black bars at x=50 and x=750.
	if got := img.RGBAAt(50, 400); got != (color.RGBA{0, 0, 0, 255}) {
		t.Fatalf("left letterbox with color effect = %v, want pure black", got)
	}
	if got := img.RGBAAt(750, 400); got != (color.RGBA{0, 0, 0, 255}) {
		t.Fatalf("right letterbox with color effect = %v, want pure black", got)
	}
	// Top half (y=200) should be blueish (B > R), bottom half (y=600) reddish (R > B) after flip+90CW.
	top := img.RGBAAt(400, 200)
	bot := img.RGBAAt(400, 600)
	if top.B <= top.R || bot.R <= bot.B {
		t.Fatalf("unexpected rotated+flipped color halves: top=%v bot=%v", top, bot)
	}
}
