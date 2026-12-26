package airplayd

import (
	"errors"
	"strings"
	"sync"
	"testing"
)

// fakePCClipboard stands in for the Windows clipboard so tests never touch the
// user's real clipboard.
type fakePCClipboard struct {
	mu      sync.Mutex
	text    string
	hasText bool
	seq     uint32
	writes  []string
	fail    error
}

func (f *fakePCClipboard) read() (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.text, f.hasText
}

func (f *fakePCClipboard) write(text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.text, f.hasText = text, true
	f.seq++
	f.writes = append(f.writes, text)
	return nil
}

func (f *fakePCClipboard) sequence() uint32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seq
}

// userCopy simulates the user copying text on the PC: new content and a
// bumped change counter.
func (f *fakePCClipboard) userCopy(text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.text, f.hasText = text, true
	f.seq++
}

func (f *fakePCClipboard) writeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.writes)
}

// installFakeClipboard swaps the platform clipboard hooks for f until the test
// ends.
func installFakeClipboard(t *testing.T, f *fakePCClipboard) {
	t.Helper()
	oldRead, oldWrite, oldSeq := readClipboard, writeClipboard, clipboardChangeSeq
	readClipboard, writeClipboard, clipboardChangeSeq = f.read, f.write, f.sequence
	t.Cleanup(func() {
		readClipboard, writeClipboard, clipboardChangeSeq = oldRead, oldWrite, oldSeq
	})
}

func TestClipboardBridgeSyncsBothWaysWithoutEcho(t *testing.T) {
	pc := &fakePCClipboard{}
	installFakeClipboard(t, pc)

	bridge := newClipboardBridge(true, nil)
	var sent []string
	bridge.setSend(func(text string) error {
		sent = append(sent, text)
		return nil
	})
	bridge.Start()

	// Device copies "from phone": it lands on the PC clipboard once.
	bridge.DeviceText("from phone")
	if pc.text != "from phone" || pc.writeCount() != 1 {
		t.Fatalf("device text not written to PC clipboard: text=%q writes=%v", pc.text, pc.writes)
	}
	// The write bumped the PC sequence; the next poll must not send it back.
	bridge.PollPC()
	if len(sent) != 0 {
		t.Fatalf("device text echoed back to device: %v", sent)
	}

	// User copies "from pc" on the PC: it goes to the device once.
	pc.userCopy("from pc")
	bridge.PollPC()
	if len(sent) != 1 || sent[0] != "from pc" {
		t.Fatalf("PC copy not sent to device: %v", sent)
	}
	// The device reports its clipboard changed to the text it just received;
	// that echo must not overwrite the PC clipboard.
	bridge.DeviceText("from pc")
	if pc.writeCount() != 1 {
		t.Fatalf("device echo rewrote the PC clipboard: %v", pc.writes)
	}
	bridge.PollPC()
	if len(sent) != 1 {
		t.Fatalf("repeated poll resent text: %v", sent)
	}

	// Device copies again: the new text reaches the PC and is not pushed back.
	bridge.DeviceText("second from phone")
	if pc.text != "second from phone" || pc.writeCount() != 2 {
		t.Fatalf("second device text not written: text=%q writes=%v", pc.text, pc.writes)
	}
	bridge.PollPC()
	if len(sent) != 1 {
		t.Fatalf("second device text was pushed back: %v", sent)
	}

	// Empty and non-text clips are ignored in both directions.
	bridge.DeviceText("")
	pc.userCopy("")
	bridge.PollPC()
	if len(sent) != 1 {
		t.Fatalf("empty PC text was sent: %v", sent)
	}
	pc.mu.Lock()
	pc.hasText = false
	pc.text = ""
	pc.seq++
	pc.mu.Unlock()
	bridge.PollPC()
	if len(sent) != 1 {
		t.Fatalf("non-text PC clipboard was sent: %v", sent)
	}
}

func TestClipboardBridgeDoesNotPushClipboardPresentAtStart(t *testing.T) {
	pc := &fakePCClipboard{}
	installFakeClipboard(t, pc)
	pc.userCopy("already there")

	bridge := newClipboardBridge(true, nil)
	var sent []string
	bridge.setSend(func(text string) error {
		sent = append(sent, text)
		return nil
	})
	bridge.Start()
	bridge.PollPC()
	if len(sent) != 0 {
		t.Fatalf("text present before connect was pushed: %v", sent)
	}

	pc.userCopy("new")
	bridge.PollPC()
	if len(sent) != 1 || sent[0] != "new" {
		t.Fatalf("new PC copy not pushed: %v", sent)
	}
}

func TestClipboardBridgeDisabledDoesNothing(t *testing.T) {
	pc := &fakePCClipboard{}
	installFakeClipboard(t, pc)
	bridge := newClipboardBridge(false, nil)
	var sent []string
	bridge.setSend(func(text string) error {
		sent = append(sent, text)
		return nil
	})
	bridge.Start()
	bridge.DeviceText("phone")
	pc.userCopy("pc")
	bridge.PollPC()
	if pc.writeCount() != 0 || len(sent) != 0 {
		t.Fatalf("disabled bridge synced: writes=%v sent=%v", pc.writes, sent)
	}
}

func TestClipboardBridgeSkipsOversizedText(t *testing.T) {
	pc := &fakePCClipboard{}
	pc.seq = 1 // Start records this as the baseline
	installFakeClipboard(t, pc)
	var logs []string
	bridge := newClipboardBridge(true, func(format string, args ...any) {
		logs = append(logs, format)
	})
	var sent []string
	bridge.setSend(func(text string) error {
		sent = append(sent, text)
		return nil
	})
	bridge.Start()

	huge := strings.Repeat("a", maxClipboardSyncBytes+1)
	pc.userCopy(huge)
	bridge.PollPC()
	if len(sent) != 0 {
		t.Fatalf("oversized PC text was sent (%d bytes)", len(sent[0]))
	}
	bridge.DeviceText(huge)
	if pc.writeCount() != 0 {
		t.Fatalf("oversized device text was written to the PC clipboard")
	}
	if len(logs) != 2 {
		t.Fatalf("oversized text was not logged: %v", logs)
	}
}

func TestClipboardBridgeLogsFailures(t *testing.T) {
	pc := &fakePCClipboard{fail: errors.New("clipboard is busy")}
	pc.seq = 1 // Start records this as the baseline
	installFakeClipboard(t, pc)
	var logs []string
	bridge := newClipboardBridge(true, func(format string, args ...any) {
		logs = append(logs, format)
	})
	bridge.setSend(func(text string) error { return errors.New("control write failed") })
	bridge.Start()

	// A failed PC write is logged and the text is still remembered, so the
	// device's copy is not pushed back.
	bridge.DeviceText("phone")
	if len(logs) != 1 || !strings.Contains(logs[0], "to PC") {
		t.Fatalf("write failure not logged: %v", logs)
	}
	pc.fail = nil
	pc.userCopy("pc")
	bridge.PollPC()
	if len(logs) != 2 || !strings.Contains(logs[1], "to device") {
		t.Fatalf("send failure not logged: %v", logs)
	}
}
