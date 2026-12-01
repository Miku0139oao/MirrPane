package main

import (
	"image"
	"math"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/shader"
)

// videoColorEffect mixes saturation using Rec.709 luma weights, adjusts
// contrast around mid grey, then adds brightness.
var videoColorEffect = shader.MustCompile(`package main

var Brightness float
var Contrast float
var Saturation float

func ColorEffect(pos vec2, color vec4) vec4 {
	if color.a <= 0 {
		return color
	}
	c := color.rgb / color.a
	l := c.r*0.2126 + c.g*0.7152 + c.b*0.0722
	s := vec3(l) + (c-vec3(l))*Saturation
	s = (s-vec3(0.5))*Contrast + vec3(0.5) + vec3(Brightness)
	lo := max(s, vec3(0))
	hi := min(lo, vec3(1))
	return vec4(hi*color.a, color.a)
}
`)

func min32(a, b float32) float32 {
	if a < b {
		return a
	}
	return b
}

func max32(a, b float32) float32 {
	if a > b {
		return a
	}
	return b
}

// sharpSampling selects nearest-neighbour sampling for enlarged pixels.
func sharpSampling(filterQuality string) bool { return filterQuality == "none" }

// samplingChoices uses the existing preference keys. Saved low, medium and
// high values all select smooth interpolation.
var samplingChoices = []string{"銳利（像素）", "平滑（插值）"}

// samplingChoice maps a stored filterQuality, including legacy values, onto
// the mode the settings offer.
func samplingChoice(filterQuality string) string {
	if sharpSampling(filterQuality) {
		return samplingChoices[0]
	}
	return samplingChoices[1]
}

// filterQualityForChoice maps a settings choice back to the stored value. It
// writes "medium" for smooth so older builds read a valid value.
func filterQualityForChoice(choice string) string {
	if choice == samplingChoices[0] {
		return "none"
	}
	return "medium"
}

// opaqueBlank returns the picture the video surface shows when no session is
// live: one opaque black pixel, so nothing of the previous sender shows.
func opaqueBlank() *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.Pix[3] = 255
	return img
}

// presentVideoFrame shows img in the video surface, as the frame pump calls it
// on the UI thread. The pump adopts a picture and presents it in the same
// callback, so the bitmap points at the slot the frame source still holds;
// nothing can paint in between to read it half-adopted.
func (a *mirrpaneApp) presentVideoFrame(img *image.RGBA) {
	if img == nil || a.bitmap == nil {
		return
	}
	a.videoPicture = img
	if a.applySamplingMode() {
		// The bitmap was rebuilt from this very picture: showing it again
		// would only upload the same pixels twice.
		return
	}
	a.bitmap.Update(img)
}

// applySamplingMode makes the video surface's bitmap sample the way the
// preferences ask, and reports whether it replaced the bitmap. ui.Bitmap
// .Pixelated is one-way for the life of a bitmap, so switching back to smooth
// sampling rebuilds it from the picture still held by the frame source: the
// new bitmap shares those pixels, so the switch costs one texture upload and
// never a copy, and no frame goes blank in between.
//
// It runs on the UI thread, from presentVideoFrame and from the build.
func (a *mirrpaneApp) applySamplingMode() bool {
	sharp := sharpSampling(a.prefs.FilterQuality)
	if sharp == a.videoSharp || a.bitmap == nil {
		return false
	}
	if a.videoPicture == nil {
		// Before the first picture the surface shows a blank. Entering sharp
		// mode can mark that bitmap; leaving it needs a fresh one, since a
		// pixelated bitmap cannot go back to smoothing.
		a.videoSharp = sharp
		if sharp {
			a.bitmap.Pixelated()
			return false
		}
		a.bitmap = ui.NewBitmap(opaqueBlank())
		return true
	}
	next := ui.NewBitmap(a.videoPicture)
	if sharp {
		next.Pixelated()
	}
	a.bitmap = next
	a.videoSharp = sharp
	return true
}

// clearVideoPicture shows an opaque blank and forgets the picture, as when a
// session ends or the receiver restarts. Call it before the frame source is
// closed: it stops the surface from reading slot memory that is about to be
// unmapped, and stops a later sampling switch from reviving the last frame.
func (a *mirrpaneApp) clearVideoPicture() {
	a.videoPicture = nil
	a.bitmap = ui.NewBitmap(opaqueBlank())
	a.videoSharp = false
}

// buildVideoSurface mounts the full-viewport video canvas and paints the current
// bitmap inside Draw. When live is true, Draw calls Painter.AnimationFrame so
// mygo repaints the video surface at display refresh without rebuilding or
// re-laying-out the view tree (including the glass-blur top bar). It returns
// the surface so the caller can handle its input there: mygo offers a press to
// the innermost handler before any child control, so a handler on the screen
// box would take the presses meant for the toolbar drawn over the picture.
func (a *mirrpaneApp) buildVideoSurface(c *ui.Context, live bool) ui.Element {
	surf := ui.Box(c).Fill().Draw(func(p *ui.Painter, r ui.Rect) {
		if live {
			p.AnimationFrame()
			a.presentFrame(p.Now())
		}
		a.applySamplingMode()
		a.paintVideoBitmap(p, r)
	})
	if !a.prefs.IsColorDefault() {
		surf.Effect(videoColorEffect.Effect(shader.Options{Uniforms: map[string]any{
			"Brightness": a.prefs.Brightness,
			"Contrast":   a.prefs.Contrast,
			"Saturation": a.prefs.Saturation,
		}}))
	}
	return surf
}

// paintVideoBitmap lays out and paints a.bitmap inside r for the current
// rotation, zoom mode, and horizontal flip. Computing the fitted box inside
// Draw keeps letterbox/aspect geometry accurate across mid-stream resolution
// changes without requiring a view rebuild.
func (a *mirrpaneApp) paintVideoBitmap(p *ui.Painter, r ui.Rect) {
	if a.bitmap == nil || r.W <= 0 || r.H <= 0 {
		return
	}
	rawW, rawH := a.bitmap.Size()
	if rawW <= 0 || rawH <= 0 {
		rawW, rawH = 16, 9
	}
	turn := ((a.quarterTurns % 4) + 4) % 4
	effW, effH := float32(rawW), float32(rawH)
	if turn%2 == 1 {
		effW, effH = effH, effW
	}

	var fit float32
	if a.prefs.FillViewport {
		fit = max32(r.W/effW, r.H/effH)
	} else {
		fit = min32(r.W/effW, r.H/effH)
	}
	dispW, dispH := effW*fit, effH*fit
	dispRect := ui.Rect{
		X: r.X + (r.W-dispW)/2,
		Y: r.Y + (r.H-dispH)/2,
		W: dispW,
		H: dispH,
	}

	imgW, imgH := dispW, dispH
	if turn%2 == 1 {
		imgW, imgH = dispH, dispW
	}
	imgRect := ui.Rect{
		X: r.X + (r.W-imgW)/2,
		Y: r.Y + (r.H-imgH)/2,
		W: imgW,
		H: imgH,
	}
	opts := ui.ImageOptions{FlipX: a.prefs.FlipHorizontal}
	p.Clip(dispRect, 0, func() {
		if turn == 0 {
			p.ImageRegion(a.bitmap, ui.Rect{}, imgRect, opts)
			return
		}
		// The pre-Draw layout painted the rotated Image through a widget,
		// whose op snapped its destination to device pixels before the
		// element rotation applied (mygo's drawBitmap always snaps).
		// ImageRegion deliberately skips snapping under a painter transform,
		// so snap the rect here first: rotated video keeps exactly main's
		// pixel grid at fractional (aspect != window) fits instead of
		// drifting by a sub-pixel phase in sharp mode.
		if s := p.Scale(); s > 0 {
			x0 := roundDevice(imgRect.X * s)
			y0 := roundDevice(imgRect.Y * s)
			x1 := roundDevice((imgRect.X + imgRect.W) * s)
			y1 := roundDevice((imgRect.Y + imgRect.H) * s)
			imgRect = ui.Rect{
				X: x0 / s,
				Y: y0 / s,
				W: (x1 - x0) / s,
				H: (y1 - y0) / s,
			}
		}
		cx, cy := r.X+r.W/2, r.Y+r.H/2
		p.Transform(ui.Rotation(float32(turn)*90), cx, cy, func() {
			p.ImageRegion(a.bitmap, ui.Rect{}, imgRect, opts)
		})
	})
}

// roundDevice snaps a DIP coordinate, scaled to device pixels, to the grid the
// way ui.Painter snaps untransformed image destinations.
func roundDevice(v float32) float32 { return float32(math.Round(float64(v))) }
