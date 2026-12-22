package main

import (
	"math"

	"github.com/egoist/mygo"
)

// effectiveLandscape reports whether a picture of w×h is displayed wider than
// tall once the view rotation quarterTurns (90° steps, as R applies it) is
// taken into account.
func effectiveLandscape(w, h, quarterTurns int) bool {
	if w <= 0 || h <= 0 {
		return false
	}
	landscape := w >= h
	if ((quarterTurns%4)+4)%4%2 == 1 {
		landscape = !landscape
	}
	return landscape
}

// rotatedContentSize returns the content size a window takes when its
// picture's orientation flips: width and height swap, and the result is
// scaled down proportionally when it would not fit inside maxW×maxH. A
// non-positive bound means unbounded.
func rotatedContentSize(w, h, maxW, maxH int) (int, int) {
	if w <= 0 || h <= 0 {
		return w, h
	}
	nw, nh := h, w
	if maxW > 0 && maxH > 0 && (nw > maxW || nh > maxH) {
		scale := math.Min(float64(maxW)/float64(nw), float64(maxH)/float64(nh))
		nw = max(1, int(math.Round(float64(nw)*scale)))
		nh = max(1, int(math.Round(float64(nh)*scale)))
	}
	return nw, nh
}

// windowWorkAreaRect returns the work area (taskbar excluded) of the display
// the window bounds are on, or of the primary display when none matches.
func windowWorkAreaRect(b mygo.Rectangle) (mygo.Rectangle, bool) {
	cx, cy := b.X+b.Width/2, b.Y+b.Height/2
	displays := mygo.Screen.Displays()
	for _, d := range displays {
		wa := d.WorkArea
		if wa.Width > 0 && wa.Height > 0 && cx >= wa.X && cx < wa.X+wa.Width && cy >= wa.Y && cy < wa.Y+wa.Height {
			return wa, true
		}
	}
	for _, d := range displays {
		if d.Primary && d.WorkArea.Width > 0 && d.WorkArea.Height > 0 {
			return d.WorkArea, true
		}
	}
	return mygo.Rectangle{}, false
}

// windowWorkArea returns the work area's width and height for the display the
// window bounds are on, or 0, 0 when no display matches.
func windowWorkArea(b mygo.Rectangle) (w, h int) {
	wa, ok := windowWorkAreaRect(b)
	if !ok {
		return 0, 0
	}
	return wa.Width, wa.Height
}

// clampWindowOrigin moves a window of w×h at (x, y) back inside the work area
// when it sticks out past its right or bottom edge; a window larger than the
// work area is pinned to the work area's top-left corner.
func clampWindowOrigin(x, y, w, h int, wa mygo.Rectangle) (int, int) {
	if wa.Width <= 0 || wa.Height <= 0 {
		return x, y
	}
	if x+w > wa.X+wa.Width {
		x = wa.X + wa.Width - w
	}
	if y+h > wa.Y+wa.Height {
		y = wa.Y + wa.Height - h
	}
	if x < wa.X {
		x = wa.X
	}
	if y < wa.Y {
		y = wa.Y
	}
	return x, y
}

// rotateResizeMargin is the room left around a resized window inside the work
// area, so it does not touch the screen edges or the taskbar.
const rotateResizeMargin = 48

// orientationTracker remembers whether the last displayed picture was wider
// than tall, so a flip can be told from the steady state.
type orientationTracker struct {
	landscape bool
	known     bool
}

// update records the current orientation and reports whether it flipped from
// the previously recorded one. The first call never reports a flip.
func (t *orientationTracker) update(landscape bool) (flipped bool) {
	flipped = t.known && t.landscape != landscape
	t.landscape, t.known = landscape, true
	return flipped
}

// notePictureOrientation tracks the displayed picture's effective orientation
// and adapts the window's proportions when it flips (the sender rotated its
// screen, or the view was rotated with R). UI thread only.
func (a *mirrpaneApp) notePictureOrientation(w, h int) {
	if w <= 0 || h <= 0 {
		return
	}
	if a.orient.update(effectiveLandscape(w, h, a.quarterTurns)) {
		a.adaptWindowToOrientation()
	}
}

// adaptWindowToOrientation swaps the main window's width and height so a
// rotated picture keeps filling it, scaled down to fit the display. It leaves
// a maximized, full-screen, minimized or hidden window alone, as well as
// sessions that are not live.
func (a *mirrpaneApp) adaptWindowToOrientation() {
	if !a.prefs.AutoResizeOnRotate || a.snap.Phase != PhaseLive {
		return
	}
	win := a.win
	if win == nil || win.IsDestroyed() || win.IsMaximized() || win.IsFullScreen() || win.IsMinimized() {
		return
	}
	cw, ch := win.ContentSize()
	if cw <= 0 || ch <= 0 {
		return
	}
	maxW, maxH := windowWorkArea(win.Bounds())
	if maxW > 2*rotateResizeMargin {
		maxW -= 2 * rotateResizeMargin
	}
	if maxH > 2*rotateResizeMargin {
		maxH -= 2 * rotateResizeMargin
	}
	nw, nh := rotatedContentSize(cw, ch, maxW, maxH)
	if nw == cw && nh == ch {
		return
	}
	win.SetContentSize(nw, nh)
	// SetContentSize keeps the top-left corner, so a window near the right or
	// bottom screen edge would grow off-screen; slide it back inside.
	if wa, ok := windowWorkAreaRect(win.Bounds()); ok {
		b := win.Bounds()
		if x, y := clampWindowOrigin(b.X, b.Y, b.Width, b.Height, wa); x != b.X || y != b.Y {
			win.SetPosition(x, y)
		}
	}
}
