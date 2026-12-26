package main

import (
	"github.com/egoist/mygo/ui"
)

// writeAndroidInput drains forwarded input onto the receiver's control channel. Pointer
// moves are coalesced to the newest queued position, so a burst (a UI stall or
// a high-rate mouse) reaches the device at once instead of sending every
// intermediate point as its own request; down, up, key, scroll and other
// non-move events are never dropped. The UI thread never blocks on the
// receiver.
func (a *mirrpaneApp) writeAndroidInput() {
	defer a.workers.Done()
	for {
		in, ok := a.popAndroidInput()
		if !ok {
			return
		}
		// Coalesce queued events into one android.input request (the receiver
		// accepts up to 64 per batch; the sender keeps each request at 32); a
		// lone event keeps the unwrapped format.
		batch := []AndroidInput{in}
		for len(batch) < 32 {
			next, ok := a.popAndroidInputReady()
			if !ok {
				break
			}
			batch = append(batch, next)
		}
		if len(batch) == 1 {
			a.sendAndroidInput(batch[0])
		} else {
			a.sendAndroidInputBatch(batch)
		}
	}
}

func (a *mirrpaneApp) sendAndroidInputBatch(events []AndroidInput) {
	if err := a.sidecar.AndroidInputBatch(events); err != nil && !a.closed.Load() {
		// Input errors are transient (session ended); see sendAndroidInput.
	}
}

// popAndroidInput waits for and returns the next queued event, collapsing a
// consecutive run of touch moves into the newest one. It returns false once
// the queue is closed and drained.
func (a *mirrpaneApp) popAndroidInput() (AndroidInput, bool) {
	for {
		if in, ok := a.popAndroidInputReady(); ok {
			return in, true
		}
		a.inputMu.Lock()
		closed := a.inputClosed
		a.inputMu.Unlock()
		if closed {
			return AndroidInput{}, false
		}
		<-a.inputWake
	}
}

// popAndroidInputReady removes the next queued event without waiting,
// collapsing a consecutive run of touch moves into the newest one.
func (a *mirrpaneApp) popAndroidInputReady() (AndroidInput, bool) {
	a.inputMu.Lock()
	defer a.inputMu.Unlock()
	if len(a.inputQ) == 0 {
		return AndroidInput{}, false
	}
	in := a.inputQ[0]
	a.inputQ[0] = AndroidInput{}
	a.inputQ = a.inputQ[1:]
	if isAndroidTouchMove(in) {
		for len(a.inputQ) > 0 && isAndroidTouchMove(a.inputQ[0]) {
			in = a.inputQ[0]
			a.inputQ[0] = AndroidInput{}
			a.inputQ = a.inputQ[1:]
		}
	}
	if len(a.inputQ) == 0 {
		a.inputQ = a.inputQ[:0]
	}
	return in, true
}

func (a *mirrpaneApp) notifyAndroidInput() {
	select {
	case a.inputWake <- struct{}{}:
	default:
	}
}

func (a *mirrpaneApp) sendAndroidInput(in AndroidInput) {
	if err := a.sidecar.AndroidInput(in); err != nil && !a.closed.Load() {
		// Input errors are transient (session ended); the polled state is
		// the source of truth, so they do not become toasts per event.
	}
}

// isAndroidTouchMove reports whether in is a touch drag position, the only
// input kind that can be coalesced with its neighbours.
func isAndroidTouchMove(in AndroidInput) bool {
	return in.Kind == "touch" && in.Action == "move"
}

// forwardInput queues one input message for the Android session. A touch move
// replaces the previous queued move so drags stay bounded; all other events are
// always kept in order (coalescing only moves after the fact).
func (a *mirrpaneApp) forwardInput(in AndroidInput) {
	if a.closed.Load() || a.demo {
		return
	}
	a.inputMu.Lock()
	if a.inputClosed {
		a.inputMu.Unlock()
		return
	}
	if isAndroidTouchMove(in) && len(a.inputQ) > 0 && isAndroidTouchMove(a.inputQ[len(a.inputQ)-1]) {
		a.inputQ[len(a.inputQ)-1] = in
	} else {
		a.inputQ = append(a.inputQ, in)
	}
	a.inputMu.Unlock()
	a.notifyAndroidInput()
}

// androidKeyMap lists the editing and navigation keys forwarded to Android.
// Letters stay with the app's shortcuts; typing text is handled separately.
var androidKeyMap = []struct {
	key  ui.Key
	code int
}{
	{ui.KeyTab, 61}, {ui.KeyBackspace, 67}, {ui.KeyEnter, 66}, {ui.KeyDelete, 112},
	{ui.KeyLeft, 21}, {ui.KeyRight, 22}, {ui.KeyUp, 19}, {ui.KeyDown, 20},
}

// forwardAndroidKeys sends editing and navigation keys to an Android device,
// including auto-repeat and key-up so holding Backspace or an arrow moves like
// a real keyboard. MyGo only reports a key-down shortcut while the key is
// pressed; KeysDown tells whether it is still held, so a missing key-up on
// focus loss cannot leave the phone stuck holding the key.
func (a *mirrpaneApp) forwardAndroidKeys(c *ui.Context) {
	if a.androidHeldKeys == nil {
		a.androidHeldKeys = map[ui.Key]bool{}
		a.androidKeyRepeat = map[ui.Key]int{}
	}
	heldNow := map[ui.Key]bool{}
	for _, k := range c.KeysDown() {
		heldNow[k] = true
	}
	for _, p := range androidKeyMap {
		if c.Shortcut(0, p.key) {
			if a.androidHeldKeys[p.key] {
				if c.ShortcutRepeated() {
					a.androidKeyRepeat[p.key]++
				}
			} else {
				a.androidHeldKeys[p.key] = true
				a.androidKeyRepeat[p.key] = 0
			}
			a.forwardInput(AndroidInput{Kind: "key", Action: "down", Keycode: p.code, Repeat: a.androidKeyRepeat[p.key]})
			continue
		}
		if a.androidHeldKeys[p.key] && !heldNow[p.key] {
			delete(a.androidHeldKeys, p.key)
			delete(a.androidKeyRepeat, p.key)
			a.forwardInput(AndroidInput{Kind: "key", Action: "up", Keycode: p.code})
		}
	}
}

// releaseAndroidKeys lifts any key still held on the phone, as when the toolbar
// takes focus, a dialog opens, or the session ends.
func (a *mirrpaneApp) releaseAndroidKeys() {
	if len(a.androidHeldKeys) == 0 {
		return
	}
	for _, p := range androidKeyMap {
		if a.androidHeldKeys[p.key] {
			delete(a.androidHeldKeys, p.key)
			delete(a.androidKeyRepeat, p.key)
			a.forwardInput(AndroidInput{Kind: "key", Action: "up", Keycode: p.code})
		}
	}
}

// androidPoint maps a pointer event in the video surface onto the device's
// pixel grid, undoing the view's rotation and mirror flip.
func (a *mirrpaneApp) androidPoint(x, y float32, c *ui.Context) (int, int, bool) {
	availW, availH := c.Size()
	if availW <= 0 || availH <= 0 {
		// Event handlers run after the frame that built them, when the build
		// context reports 0×0; the live screen's last build recorded its
		// content size, which leaves out the inspector pane a development
		// build shows beside the app, as the window's page area does not.
		availW, availH = a.viewW, a.viewH
	}
	rawW, rawH := a.bitmap.Size()
	return androidMapPoint(x, y, availW, availH, float32(rawW), float32(rawH),
		((a.quarterTurns%4)+4)%4, a.prefs.FlipHorizontal, a.prefs.FillViewport)
}

// androidMapPoint is the pure geometry behind androidPoint, shared with its
// tests: the video is letterboxed (or cover-cropped) into availW×availH, the
// picture may be rotated clockwise by turn quarter turns and mirrored.
func androidMapPoint(x, y, availW, availH, rawW, rawH float32, turn int, flip, fill bool) (int, int, bool) {
	if rawW <= 0 || rawH <= 0 || availW <= 0 || availH <= 0 {
		return 0, 0, false
	}
	turn = ((turn % 4) + 4) % 4
	effW, effH := rawW, rawH
	if turn%2 == 1 {
		effW, effH = effH, effW
	}
	var fit float32
	if fill {
		fit = max32(availW/effW, availH/effH)
	} else {
		fit = min32(availW/effW, availH/effH)
	}
	dispW, dispH := effW*fit, effH*fit
	left, top := (availW-dispW)/2, (availH-dispH)/2
	u := (x - left) / dispW
	v := (y - top) / dispH
	if u < 0 {
		u = 0
	}
	if u > 1 {
		u = 1
	}
	if v < 0 {
		v = 0
	}
	if v > 1 {
		v = 1
	}
	// Undo the clockwise view rotation the picture is drawn with.
	var iu, iv float32
	switch turn {
	case 1:
		iu, iv = v, 1-u
	case 2:
		iu, iv = 1-u, 1-v
	case 3:
		iu, iv = 1-v, u
	default:
		iu, iv = u, v
	}
	if flip {
		iu = 1 - iu
	}
	dx := int(iu * rawW)
	dy := int(iv * rawH)
	if dx >= int(rawW) {
		dx = int(rawW) - 1
	}
	if dy >= int(rawH) {
		dy = int(rawH) - 1
	}
	if dx < 0 {
		dx = 0
	}
	if dy < 0 {
		dy = 0
	}
	return dx, dy, true
}

// androidPointerEvent converts one pointer event into touch injection.
func (a *mirrpaneApp) androidPointerEvent(ev ui.InputEvent, c *ui.Context) {
	x, y, ok := a.androidPoint(ev.X, ev.Y, c)
	if !ok {
		return
	}
	w, h := a.bitmap.Size()
	action := "move"
	switch ev.Kind {
	case ui.InputPointerDown:
		action = "down"
		a.androidPointer = true
	case ui.InputPointerUp:
		action = "up"
		a.androidPointer = false
	}
	a.forwardInput(AndroidInput{
		Kind: "touch", Action: action, X: x, Y: y, W: w, H: h,
		Pressure: float64(ev.Pressure),
	})
}

// androidScrollEvent forwards a wheel motion as a scrcpy scroll message. The
// API's units run from -16 to 16; a wheel notch is about that much. MyGo's DY
// grows down the content, while Android's vScroll is positive upwards, so the
// sign flips on the way.
func (a *mirrpaneApp) androidScrollEvent(ev ui.InputEvent, c *ui.Context) {
	x, y, ok := a.androidPoint(ev.X, ev.Y, c)
	if !ok {
		return
	}
	w, h := a.bitmap.Size()
	units := func(v float32) float64 {
		v /= 8
		if v > 16 {
			v = 16
		}
		if v < -16 {
			v = -16
		}
		return -float64(v)
	}
	a.forwardInput(AndroidInput{
		Kind: "scroll", X: x, Y: y, W: w, H: h,
		DX: units(ev.DX), DY: units(ev.DY),
	})
}

func androidTextIsShortASCII(text string) bool {
	if len(text) == 0 || len(text) > 300 {
		return false
	}
	for i := 0; i < len(text); i++ {
		if text[i] < 0x20 || text[i] > 0x7e {
			return false
		}
	}
	return true
}

// sendAndroidText routes text to the phone: short printable ASCII through
// INJECT_TEXT, everything else through clipboard SET_CLIPBOARD with paste.
func (a *mirrpaneApp) sendAndroidText(text string) {
	if text == "" {
		return
	}
	if androidTextIsShortASCII(text) {
		a.forwardInput(AndroidInput{Kind: "text", Text: text})
		return
	}
	a.forwardInput(AndroidInput{Kind: "paste", Text: text})
}
