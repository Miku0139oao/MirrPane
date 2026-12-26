package airplayd

import (
	"sync"
	"time"
)

// clipboardPollInterval is how often the PC clipboard is checked for new text
// while an Android session syncs the clipboard. Copying is rare, so a cheap
// sequence-number check a few times a second is enough.
const clipboardPollInterval = 300 * time.Millisecond

// maxClipboardSyncBytes bounds one synced clipboard text in either direction.
// Oversized texts are skipped with a log line instead of being truncated in the
// middle of a character or kept unbounded in memory.
const maxClipboardSyncBytes = 256 << 10

// Platform clipboard hooks. They are variables so tests can substitute fakes
// and never touch the user's real clipboard.
var (
	readClipboard      = readPlatformClipboard
	writeClipboard     = writePlatformClipboard
	clipboardChangeSeq = platformClipboardSequence
)

// clipboardBridge keeps the PC clipboard and an Android device's clipboard in
// step, suppressing the echoes each side produces when it receives the other's
// text:
//
//   - DeviceText (device → PC) writes the device's text to the PC clipboard
//     and records it as the last synced text, so the PC poller skips it.
//   - PollPC (PC → device) reads the PC clipboard only when its sequence
//     number changed, sends the new text to the device, and records it so the
//     device's echo is not written back to the PC clipboard.
type clipboardBridge struct {
	mu      sync.Mutex
	enabled bool
	read    func() (string, bool)
	write   func(string) error
	seq     func() uint32
	send    func(string) error
	logf    func(string, ...any)

	haveSeq bool
	lastSeq uint32
	// lastPC is the last PC clipboard text that took part in a sync; lastDev
	// is the last text known to be on the device (sent to it or received from
	// it). Equal texts are echoes, not new copies.
	lastPC  string
	lastDev string
}

func newClipboardBridge(enabled bool, logf func(string, ...any)) *clipboardBridge {
	return &clipboardBridge{
		enabled: enabled,
		read:    readClipboard,
		write:   writeClipboard,
		seq:     clipboardChangeSeq,
		logf:    logf,
	}
}

func (b *clipboardBridge) logfPrintf(format string, args ...any) {
	if b.logf != nil {
		b.logf(format, args...)
	}
}

// setSend installs the device-side sender (Controller.SetClipboard). It is
// called once the scrcpy session exists, before polling starts.
func (b *clipboardBridge) setSend(send func(string) error) {
	b.mu.Lock()
	b.send = send
	b.mu.Unlock()
}

// Start records the PC clipboard's current sequence number as the baseline so
// text that was already on the clipboard when the session connected is not
// pushed to the device.
func (b *clipboardBridge) Start() {
	if !b.enabled {
		return
	}
	s := b.seq()
	if s == 0 {
		return
	}
	b.mu.Lock()
	b.haveSeq = true
	b.lastSeq = s
	b.mu.Unlock()
}

// DeviceText handles clipboard text reported by the device. It is called from
// the scrcpy control reader goroutine.
func (b *clipboardBridge) DeviceText(text string) {
	if !b.enabled || text == "" {
		return
	}
	if len(text) > maxClipboardSyncBytes {
		b.logfPrintf("android: clipboard from device skipped: %d bytes exceeds %d", len(text), maxClipboardSyncBytes)
		return
	}
	b.mu.Lock()
	if text == b.lastDev || text == b.lastPC {
		b.mu.Unlock()
		return
	}
	b.lastDev, b.lastPC = text, text
	write, seq := b.write, b.seq
	b.mu.Unlock()

	if err := write(text); err != nil {
		b.logfPrintf("android: clipboard to PC: %v", err)
		return
	}
	// Writing bumped the PC clipboard's sequence number; record it so PollPC
	// does not read the text back as a new copy.
	if s := seq(); s != 0 {
		b.mu.Lock()
		b.lastSeq, b.haveSeq = s, true
		b.mu.Unlock()
	}
}

// PollPC checks the PC clipboard for new text and sends it to the device. It
// is called periodically while the session is live.
func (b *clipboardBridge) PollPC() {
	if !b.enabled {
		return
	}
	b.mu.Lock()
	seq, read := b.seq, b.read
	b.mu.Unlock()

	s := seq()
	if s == 0 {
		return
	}
	b.mu.Lock()
	if !b.haveSeq {
		b.haveSeq, b.lastSeq = true, s
		b.mu.Unlock()
		return
	}
	if s == b.lastSeq {
		b.mu.Unlock()
		return
	}
	b.lastSeq = s
	b.mu.Unlock()

	text, ok := read()
	if !ok || text == "" {
		return
	}
	if len(text) > maxClipboardSyncBytes {
		b.logfPrintf("android: clipboard to device skipped: %d bytes exceeds %d", len(text), maxClipboardSyncBytes)
		return
	}
	b.mu.Lock()
	if text == b.lastPC || text == b.lastDev || b.send == nil {
		b.mu.Unlock()
		return
	}
	b.lastPC, b.lastDev = text, text
	send := b.send
	b.mu.Unlock()
	if err := send(text); err != nil {
		b.logfPrintf("android: clipboard to device: %v", err)
	}
}
