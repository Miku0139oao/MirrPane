package main

import (
	"fmt"
	"image"
	"math"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/yuv"
	"github.com/egoist/mygo/ui"
)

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
//
// Brightness, contrast and saturation are applied here, on the CPU, into a
// scratch buffer that the next frame overwrites just before the next update:
// only when a slider is off its default, so the default path stays zero-copy.
// The transform lives in coloradjust.go.
func (a *mirrpaneApp) presentVideoFrame(img *image.RGBA) {
	if img == nil || a.bitmap == nil {
		return
	}
	a.rawRGBA, a.rawNV12, a.shownColor = img, nil, colorSettingsOf(a.prefs)
	if !a.prefs.IsColorDefault() {
		img = a.adjustVideoColor(img)
	} else {
		a.colorBuf = nil
	}
	a.showVideoRGBA(img)
}

// showVideoRGBA hands the final RGBA picture — colour adjustment already
// applied, held in a.colorBuf or owned by the frame source — to the bitmap.
func (a *mirrpaneApp) showVideoRGBA(img *image.RGBA) {
	if img == nil || a.bitmap == nil {
		return
	}
	a.videoYUV = nil
	a.videoPicture = img
	if a.applySamplingMode() {
		// The bitmap was rebuilt from this very picture: showing it again
		// would only upload the same pixels twice.
		return
	}
	a.bitmap.Update(img)
}

// nv12ConvLayout identifies the picture layout a cached NV12 converter was
// built for.
type nv12ConvLayout struct {
	w, h, yStride, uvStride int
	color                   yuv.Color
}

// nv12ConverterFor returns the converter for f's layout, rebuilding it only
// when the size, strides or colour metadata change.
func (a *mirrpaneApp) nv12ConverterFor(f *NV12Frame) *yuv.NV12Converter {
	key := nv12ConvLayout{f.Width, f.Height, f.YStride, f.UVStride, f.Color}
	if a.nv12Conv == nil || a.nv12ConvKey != key {
		a.nv12Conv = yuv.NewNV12Converter(f.Width, f.Height, f.YStride, f.UVStride, f.Color)
		a.nv12ConvKey = key
	}
	return a.nv12Conv
}

// presentVideoNV12 shows f, a picture in NV12 planes as the sidecar publishes
// it, on the video surface. With default color settings the bitmap takes the
// planes as they are and the GPU converts them while sampling: no CPU colour
// conversion, a third less uploaded than RGBA, and no mip levels (mygo draws
// a video surface's base image at every size instead of halving it per
// frame). When brightness, contrast or saturation is off its default the
// picture is converted on the CPU with the colour matrix fused into the same
// pass (byte-identical to converting and then adjusting), reusing the
// converter's tables and scratch buffer.
func (a *mirrpaneApp) presentVideoNV12(f *NV12Frame) {
	if f == nil || a.bitmap == nil || f.Width <= 0 || f.Height <= 0 {
		return
	}
	a.rawRGBA, a.rawNV12, a.shownColor = nil, f, colorSettingsOf(a.prefs)
	if !a.prefs.IsColorDefault() {
		need := f.Width * 4 * f.Height
		if cap(a.colorBuf) < need || (cap(a.colorBuf) > need*2 && cap(a.colorBuf) > 1<<20) {
			a.colorBuf = make([]byte, need)
		}
		cc := newColorCoeffs(a.prefs.Brightness, a.prefs.Contrast, a.prefs.Saturation)
		pix := a.nv12ConverterFor(f).ToRGBAAdjusted(a.colorBuf[:need], f.Y, f.UV, &yuv.Adjust{M: cc.m, O: cc.o})
		a.showVideoRGBA(&image.RGBA{
			Pix:    pix,
			Stride: f.Width * 4,
			Rect:   image.Rect(0, 0, f.Width, f.Height),
		})
		return
	}
	a.colorBuf = nil
	matrix, fullRange := yuvMatrixOf(f.Color)
	img := &ui.YUVImage{
		Format:    ui.NV12,
		Width:     f.Width,
		Height:    f.Height,
		Planes:    [3][]byte{f.Y, f.UV, nil},
		Strides:   [3]int{f.YStride, f.UVStride, 0},
		Matrix:    matrix,
		FullRange: fullRange,
	}
	a.videoPicture = nil
	a.videoYUV = img
	if a.applySamplingMode() {
		return
	}
	a.bitmap.UpdateYUV(img)
}

// colorSettings are the brightness, contrast and saturation of a picture.
type colorSettings struct{ brightness, contrast, saturation float64 }

func colorSettingsOf(p UIPrefs) colorSettings {
	return colorSettings{p.Brightness, p.Contrast, p.Saturation}
}

// refreshVideoColor presents the picture on screen again when the colour
// settings changed since it was presented. New frames pick the settings up by
// themselves; a paused sender or a static Android screen sends none.
func (a *mirrpaneApp) refreshVideoColor() {
	if a.shownColor == colorSettingsOf(a.prefs) {
		return
	}
	switch {
	case a.rawNV12 != nil:
		a.presentVideoNV12(a.rawNV12)
	case a.rawRGBA != nil:
		a.presentVideoFrame(a.rawRGBA)
	}
}

// yuvMatrixOf maps the shared-memory slot's colour metadata to the matrix
// and range ui.YUVImage takes.
func yuvMatrixOf(c yuv.Color) (ui.YUVMatrix, bool) {
	matrix := ui.BT709
	switch c & yuv.MatrixMask {
	case yuv.BT601:
		matrix = ui.BT601
	case yuv.BT2020:
		matrix = ui.BT2020
	}
	return matrix, c&yuv.FullRange != 0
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
	if a.videoPicture == nil && a.videoYUV == nil {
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
	var next *ui.Bitmap
	if a.videoYUV != nil {
		next = ui.NewBitmap(opaqueBlank())
		next.UpdateYUV(a.videoYUV)
	} else {
		next = ui.NewBitmap(a.videoPicture)
	}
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
	a.videoYUV = nil
	a.rawRGBA, a.rawNV12 = nil, nil
	a.colorBuf = nil
	a.bitmap = ui.NewBitmap(opaqueBlank())
	a.videoSharp = false
}

// buildVideoSurface mounts the full-viewport video canvas and paints the current
// bitmap inside Draw. When live is true, Draw calls Painter.AnimationFrame
// shortly after pictures arrive so mygo repaints the video surface at display
// refresh without rebuilding or re-laying-out the view tree (including the
// glass-blur top bar). When the stream stops publishing pictures (a paused
// sender, a static Android screen, a hidden main window's clean view), it
// falls back to occasional repaint polls instead of presenting every vsync. It
// returns the surface so the caller can handle its input there: mygo offers a
// press to the innermost handler before any child control, so a handler on the
// screen box would take the presses meant for the toolbar drawn over the
// picture.
func (a *mirrpaneApp) buildVideoSurface(c *ui.Context, live bool) ui.Element {
	label := tr("鏡像畫面")
	if st := a.snap.State; st != nil {
		if st.Sender != "" {
			label += tr("：") + st.Sender
		}
		if st.Width > 0 && st.Height > 0 {
			label += tr("，") + fmt.Sprintf("%d×%d", st.Width, st.Height)
		}
	}
	surf := ui.Box(c).Fill().Role(ui.RoleImage).Label(label).Draw(func(p *ui.Painter, r ui.Rect) {
		if live {
			now := p.Now()
			got := a.presentFrame(now)
			if got || (!a.lastNewFrame.IsZero() && now.Sub(a.lastNewFrame) < 250*time.Millisecond) {
				p.AnimationFrame()
			} else {
				// Poll at 10 Hz while idle; a resumed stream's first picture
				// is adopted here and in the 250 ms window switches back to
				// display-refresh repaints.
				p.After(100 * time.Millisecond)
			}
		}
		a.refreshVideoColor()
		a.applySamplingMode()
		a.paintVideoBitmap(p, r)
	})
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
