package scrcpy

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	controlMsgTypeInjectKeycode            byte = 0
	controlMsgTypeInjectText               byte = 1
	controlMsgTypeInjectTouchEvent         byte = 2
	controlMsgTypeInjectScrollEvent        byte = 3
	controlMsgTypeBackOrScreenOn           byte = 4
	controlMsgTypeExpandNotificationPanel  byte = 5
	controlMsgTypeExpandSettingsPanel      byte = 6
	controlMsgTypeCollapsePanels           byte = 7
	controlMsgTypeGetClipboard             byte = 8
	controlMsgTypeSetClipboard             byte = 9
	controlMsgTypeSetDisplayPower          byte = 10
	controlMsgTypeRotateDevice             byte = 11
	controlMsgTypeUhidCreate               byte = 12
	controlMsgTypeUhidInput                byte = 13
	controlMsgTypeUhidDestroy              byte = 14
	controlMsgTypeOpenHardKeyboardSettings byte = 15
	controlMsgTypeStartApp                 byte = 16
	controlMsgTypeResetVideo               byte = 17
	controlMsgTypeCameraSetTorch           byte = 18
	controlMsgTypeCameraZoomIn             byte = 19
	controlMsgTypeCameraZoomOut            byte = 20
	controlMsgTypeResizeDisplay            byte = 21
	controlMsgTypeScanFile                 byte = 22

	injectTextMaxLength = 300

	// clipboardTextMaxLength is the longest text a SET_CLIPBOARD message can
	// carry (control_msg.h: SC_CONTROL_MSG_MAX_SIZE - 14 bytes of header).
	clipboardTextMaxLength = deviceMsgMaxSize - 14
	// scanFilePathMaxLength is the longest path a SCAN_FILE message can carry
	// (control_msg.h: SC_CONTROL_MSG_SCAN_FILE_PATH_MAX_LENGTH).
	scanFilePathMaxLength = 256
)

// TouchAction represents an Android MotionEvent action for touch injection.
type TouchAction uint8

const (
	TouchDown TouchAction = 0
	TouchUp   TouchAction = 1
	TouchMove TouchAction = 2

	TouchActionDown = TouchDown
	TouchActionUp   = TouchUp
	TouchActionMove = TouchMove
)

// KeyAction represents an Android KeyEvent action for key injection.
type KeyAction uint8

const (
	KeyDown KeyAction = 0
	KeyUp   KeyAction = 1

	KeyActionDown = KeyDown
	KeyActionUp   = KeyUp
)

// Well-known scrcpy pointer IDs from control_msg.h.
const (
	PointerIDMouse         uint64 = ^uint64(0) // -1
	PointerIDGenericFinger uint64 = ^uint64(1) // -2
	PointerIDVirtualFinger uint64 = ^uint64(2) // -3
)

// Controller sends serialized scrcpy v5.0.1 control messages over the control socket.
// All methods are safe for concurrent use. A failed write poisons the controller
// and closes its socket: a partial message has no resynchronisation point in the
// scrcpy control stream, so nothing more may be sent after one.
type Controller struct {
	// slot is a one-token semaphore serialising whole messages. It is a
	// channel rather than a mutex so a bounded write can also give up while
	// waiting behind an earlier message.
	slot   chan struct{}
	w      io.Writer
	conn   net.Conn // w when it is a socket: the deadline target and socket to close
	closed bool
	broken error
	// clipSeq numbers SET_CLIPBOARD messages; the device echoes the sequence
	// back in ACK_CLIPBOARD.
	clipSeq atomic.Uint64
	// onBroken, when set, is notified once with the error that poisoned the
	// controller; the session uses it to end the session. Called holding slot.
	onBroken func(error)
}

func newController(w io.Writer) *Controller {
	c := &Controller{slot: make(chan struct{}, 1), w: w}
	if nc, ok := w.(net.Conn); ok {
		c.conn = nc
	}
	return c
}

// close marks the controller closed and closes its socket. The socket goes
// first: a Write wedged on a dead link holds the slot, and closing the
// connection is what unblocks it, so waiting for the slot beforehand would
// let a stalled socket hold Close (and the receiver's Stop) hostage.
func (c *Controller) close() {
	if c.conn != nil {
		_ = c.conn.Close()
	}
	c.slot <- struct{}{}
	c.closed = true
	<-c.slot
}

// acquire takes the slot, giving up at deadline when it is set.
func (c *Controller) acquire(deadline time.Time) error {
	if deadline.IsZero() {
		c.slot <- struct{}{}
		return nil
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return fmt.Errorf("scrcpy: control channel busy: %w", os.ErrDeadlineExceeded)
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case c.slot <- struct{}{}:
		return nil
	case <-timer.C:
		return fmt.Errorf("scrcpy: control channel busy: %w", os.ErrDeadlineExceeded)
	}
}

// writeMsg serialises one complete control message behind earlier writes.
func (c *Controller) writeMsg(buf []byte) error {
	if err := c.acquire(time.Time{}); err != nil {
		return err
	}
	defer func() { <-c.slot }()
	return c.writeLocked(buf, time.Time{})
}

// writeMsgAfterSerial waits for earlier messages to drain, then writes buf
// under a socket deadline of timeout (when positive) measured from that
// point. The deadline is armed and cleared while the slot is held, so it
// bounds only this message and never an input write already in flight.
func (c *Controller) writeMsgAfterSerial(buf []byte, timeout time.Duration) error {
	if err := c.acquire(time.Time{}); err != nil {
		return err
	}
	defer func() { <-c.slot }()
	var deadline time.Time
	if timeout > 0 && c.conn != nil {
		deadline = time.Now().Add(timeout)
	}
	return c.writeLocked(buf, deadline)
}

// writeMsgWithin bounds the wait for the slot and the write together by
// timeout. Close uses it: teardown must finish even when the slot is stuck
// behind a message on a wedged socket.
func (c *Controller) writeMsgWithin(buf []byte, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	if err := c.acquire(deadline); err != nil {
		return err
	}
	defer func() { <-c.slot }()
	if c.conn == nil {
		deadline = time.Time{}
	}
	return c.writeLocked(buf, deadline)
}

// writeLocked writes one complete message with the slot held. deadline, when
// non-zero, bounds the socket write. Any write error poisons the controller
// and closes the socket so a torn frame cannot desync later messages.
func (c *Controller) writeLocked(buf []byte, deadline time.Time) error {
	if c.broken != nil {
		return fmt.Errorf("scrcpy: controller is broken: %w", c.broken)
	}
	if c.closed || c.w == nil {
		return errors.New("scrcpy: controller is closed")
	}
	if !deadline.IsZero() {
		if !time.Now().Before(deadline) {
			return fmt.Errorf("scrcpy: control write: %w", os.ErrDeadlineExceeded)
		}
		_ = c.conn.SetWriteDeadline(deadline)
	}
	written := 0
	for written < len(buf) {
		n, err := c.w.Write(buf[written:])
		written += n
		if err == nil && n == 0 {
			err = io.ErrShortWrite
		}
		if err != nil {
			if !deadline.IsZero() {
				_ = c.conn.SetWriteDeadline(time.Time{})
			}
			if written > 0 {
				err = fmt.Errorf("%w (after %d of %d bytes)", err, written, len(buf))
			}
			err = fmt.Errorf("scrcpy: control write failed: %w", err)
			c.poison(err)
			return err
		}
	}
	if !deadline.IsZero() {
		_ = c.conn.SetWriteDeadline(time.Time{})
	}
	return nil
}

// poison marks the control stream unusable and closes its socket so a write
// blocked on a dead link wakes up. The caller holds the slot.
func (c *Controller) poison(err error) {
	first := c.broken == nil
	if first {
		c.broken = err
	}
	if c.conn != nil {
		_ = c.conn.Close()
	}
	if first && c.onBroken != nil {
		c.onBroken(err)
	}
}

func displayPowerMessage(on bool) [2]byte {
	var value byte
	if on {
		value = 1
	}
	return [2]byte{controlMsgTypeSetDisplayPower, value}
}

// Touch injects a touch or mouse pointer event.
// In scrcpy v5.0.1 the wire format carries both actionButton and buttons;
// for TouchDown and TouchUp when buttons != 0, actionButton is set to buttons.
func (c *Controller) Touch(action TouchAction, pointerID uint64, x, y, screenW, screenH int, pressure float32, buttons int) error {
	actionButton := 0
	if buttons != 0 && (action == TouchDown || action == TouchUp) {
		actionButton = buttons
	}
	msg := encodeTouch(action, pointerID, x, y, screenW, screenH, pressure, actionButton, buttons)
	return c.writeMsg(msg[:])
}

// Scroll injects a scroll event at (x, y) within a screen of (screenW, screenH).
// dx and dy follow scrcpy's [-16, 16] unit range and are clamped accordingly.
func (c *Controller) Scroll(x, y, screenW, screenH int, dx, dy float32) error {
	msg := encodeScroll(x, y, screenW, screenH, dx, dy, 0)
	return c.writeMsg(msg[:])
}

// Key injects an Android KeyEvent.
func (c *Controller) Key(action KeyAction, keycode, repeat, meta int) error {
	msg := encodeKey(action, keycode, repeat, meta)
	return c.writeMsg(msg[:])
}

// Text injects UTF-8 text (truncated at a UTF-8 codepoint boundary to 300 bytes).
func (c *Controller) Text(text string) error {
	msg := encodeText(text)
	return c.writeMsg(msg)
}

// BackOrScreenOn injects BACK if the screen is on, or powers the screen on on KeyDown.
func (c *Controller) BackOrScreenOn(action KeyAction) error {
	msg := encodeBackOrScreenOn(action)
	return c.writeMsg(msg[:])
}

// SetDisplayPower turns the device display on or off without ending the
// session. scrcpy blanks the panel through SurfaceControl instead of pressing
// POWER, so the device stays awake and unlocked while video capture and input
// injection continue — the "turn screen off" mode. The write is serialised
// behind earlier messages and bounded by panelWriteTimeout from the moment it
// may send, so a stalled control socket fails the toggle instead of holding it
// forever, while an input write already in flight is never disturbed by its
// deadline.
func (c *Controller) SetDisplayPower(on bool) error {
	return c.setDisplayPowerAfterSerial(on, panelWriteTimeout)
}

func (c *Controller) setDisplayPowerAfterSerial(on bool, timeout time.Duration) error {
	msg := displayPowerMessage(on)
	return c.writeMsgAfterSerial(msg[:], timeout)
}

func (c *Controller) setDisplayPowerWithin(on bool, timeout time.Duration) error {
	msg := displayPowerMessage(on)
	return c.writeMsgWithin(msg[:], timeout)
}

// Rotate sends a rotate-device control message.
func (c *Controller) Rotate() error {
	msg := encodeEmpty(controlMsgTypeRotateDevice)
	return c.writeMsg(msg[:])
}

// RequestKeyframe asks the server to reset video capture, which restarts the
// encoder: a fresh configuration packet and an IDR frame follow. A recording
// can then begin immediately even while the phone screen is static and
// scrcpy would not send another frame on its own.
//
// The wait for the write slot and the write itself are bounded by
// panelWriteTimeout: /api/record/start calls this before answering, and a
// wedged control socket must not hold the handler (or the armed recording)
// forever.
func (c *Controller) RequestKeyframe() error {
	msg := encodeEmpty(controlMsgTypeResetVideo)
	return c.writeMsgWithin(msg[:], panelWriteTimeout)
}

// SetClipboard sends text to the device's clipboard. paste also asks the
// device to paste it into the focused field. Text longer than the protocol
// limit is truncated at a UTF-8 boundary; empty text sends nothing (scrcpy
// never sends a zero-length SET_CLIPBOARD). The write is bounded by
// panelWriteTimeout so a wedged control socket fails the call instead of
// holding the caller forever.
func (c *Controller) SetClipboard(text string, paste bool) error {
	msg := c.encodeSetClipboard(text, paste)
	if msg == nil {
		return nil
	}
	return c.writeMsgAfterSerial(msg, panelWriteTimeout)
}

func (c *Controller) encodeSetClipboard(text string, paste bool) []byte {
	n := utf8TruncateLen(text, clipboardTextMaxLength)
	if n == 0 {
		return nil
	}
	// [type][sequence:8 BE][paste:1][len:4 BE][utf8 text]
	buf := make([]byte, 1+8+1+4+n)
	buf[0] = controlMsgTypeSetClipboard
	binary.BigEndian.PutUint64(buf[1:9], c.clipSeq.Add(1))
	if paste {
		buf[9] = 1
	}
	binary.BigEndian.PutUint32(buf[10:14], uint32(n))
	copy(buf[14:], text[:n])
	return buf
}

// ScanFile asks the device's media scanner to index a file that was pushed
// to its storage, so it shows up in the gallery and file apps. Paths longer
// than the protocol allows are truncated at a UTF-8 boundary.
func (c *Controller) ScanFile(path string) error {
	msg := encodeScanFile(path)
	if msg == nil {
		return nil
	}
	return c.writeMsg(msg)
}

func encodeScanFile(path string) []byte {
	n := utf8TruncateLen(path, scanFilePathMaxLength)
	if n == 0 {
		return nil
	}
	// [type][len:4 BE][utf8 path]
	buf := make([]byte, 1+4+n)
	buf[0] = controlMsgTypeScanFile
	binary.BigEndian.PutUint32(buf[1:5], uint32(n))
	copy(buf[5:], path[:n])
	return buf
}

// ExpandNotificationPanel expands the Android notification shade.
func (c *Controller) ExpandNotificationPanel() error {
	msg := encodeEmpty(controlMsgTypeExpandNotificationPanel)
	return c.writeMsg(msg[:])
}

// CollapsePanels collapses all expanded notification/settings panels.
func (c *Controller) CollapsePanels() error {
	msg := encodeEmpty(controlMsgTypeCollapsePanels)
	return c.writeMsg(msg[:])
}

func putPosition(dst []byte, x, y, screenW, screenH int) {
	if screenW < 0 {
		screenW = 0
	} else if screenW > math.MaxUint16 {
		screenW = math.MaxUint16
	}
	if screenH < 0 {
		screenH = 0
	} else if screenH > math.MaxUint16 {
		screenH = math.MaxUint16
	}
	binary.BigEndian.PutUint32(dst[0:4], uint32(int32(x)))
	binary.BigEndian.PutUint32(dst[4:8], uint32(int32(y)))
	binary.BigEndian.PutUint16(dst[8:10], uint16(screenW))
	binary.BigEndian.PutUint16(dst[10:12], uint16(screenH))
}

func floatToU16FP(f float32) uint16 {
	if math.IsNaN(float64(f)) || f <= 0 {
		return 0
	}
	if f >= 1 {
		return 0xffff
	}
	u := uint32(float64(f) * 65536.0)
	if u >= 0xffff {
		return 0xffff
	}
	return uint16(u)
}

func floatToI16FP(f float32) int16 {
	if math.IsNaN(float64(f)) {
		return 0
	}
	if f <= -1 {
		return -0x8000
	}
	if f >= 1 {
		return 0x7fff
	}
	i := int32(float64(f) * 32768.0)
	if i < -0x8000 {
		return -0x8000
	}
	if i >= 0x7fff {
		return 0x7fff
	}
	return int16(i)
}

func encodeTouch(action TouchAction, pointerID uint64, x, y, screenW, screenH int, pressure float32, actionButton, buttons int) [32]byte {
	var buf [32]byte
	buf[0] = controlMsgTypeInjectTouchEvent
	buf[1] = byte(action)
	binary.BigEndian.PutUint64(buf[2:10], pointerID)
	putPosition(buf[10:22], x, y, screenW, screenH)
	binary.BigEndian.PutUint16(buf[22:24], floatToU16FP(pressure))
	binary.BigEndian.PutUint32(buf[24:28], uint32(int32(actionButton)))
	binary.BigEndian.PutUint32(buf[28:32], uint32(int32(buttons)))
	return buf
}

func encodeScroll(x, y, screenW, screenH int, dx, dy float32, buttons int) [21]byte {
	var buf [21]byte
	buf[0] = controlMsgTypeInjectScrollEvent
	putPosition(buf[1:13], x, y, screenW, screenH)

	hNorm := float32(0)
	if !math.IsNaN(float64(dx)) {
		hNorm = dx / 16.0
	}
	vNorm := float32(0)
	if !math.IsNaN(float64(dy)) {
		vNorm = dy / 16.0
	}

	binary.BigEndian.PutUint16(buf[13:15], uint16(floatToI16FP(hNorm)))
	binary.BigEndian.PutUint16(buf[15:17], uint16(floatToI16FP(vNorm)))
	binary.BigEndian.PutUint32(buf[17:21], uint32(int32(buttons)))
	return buf
}

func encodeKey(action KeyAction, keycode, repeat, meta int) [14]byte {
	var buf [14]byte
	buf[0] = controlMsgTypeInjectKeycode
	buf[1] = byte(action)
	binary.BigEndian.PutUint32(buf[2:6], uint32(int32(keycode)))
	binary.BigEndian.PutUint32(buf[6:10], uint32(int32(repeat)))
	binary.BigEndian.PutUint32(buf[10:14], uint32(int32(meta)))
	return buf
}

func utf8TruncateLen(s string, maxBytes int) int {
	if len(s) <= maxBytes {
		return len(s)
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return n
}

func encodeText(text string) []byte {
	n := utf8TruncateLen(text, injectTextMaxLength)
	buf := make([]byte, 1+4+n)
	buf[0] = controlMsgTypeInjectText
	binary.BigEndian.PutUint32(buf[1:5], uint32(n))
	copy(buf[5:], text[:n])
	return buf
}

func encodeBackOrScreenOn(action KeyAction) [2]byte {
	return [2]byte{controlMsgTypeBackOrScreenOn, byte(action)}
}

func encodeEmpty(msgType byte) [1]byte {
	return [1]byte{msgType}
}
