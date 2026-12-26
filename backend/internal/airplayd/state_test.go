package airplayd

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/airplayrpc"
	"github.com/Miku0139oao/MirrPane/backend/internal/audio"
	"github.com/Miku0139oao/MirrPane/backend/internal/config"
	"github.com/Miku0139oao/MirrPane/backend/internal/protocol"
	"github.com/Miku0139oao/MirrPane/backend/internal/receiver"
	"github.com/Miku0139oao/MirrPane/backend/internal/trust"
)

func newTestAPIHandler(receivers ...receiverControl) *controlAPI {
	info := protocol.NewDeviceInfo("鏡屏", "AA:BB:CC:DD:EE:FF")
	cfg := &config.Config{
		Name:            "鏡屏",
		Width:           1920,
		Height:          1080,
		MaxFPS:          60,
		DecoderMode:     "auto",
		ColorRange:      "auto",
		ScaleFilter:     "fast",
		AudioBuffer:     "balanced",
		RequireApproval: true,
	}
	var recv receiverControl
	if len(receivers) > 0 {
		recv = receivers[0]
	}
	return newControlAPI(info, 7000, cfg, newRuntimeState(), nil, recv, nil, "", nil, nil, nil, nil, nil)
}

type trustResetControl struct {
	resets                    int
	err                       error
	pending                   []receiver.PendingSender
	approved, rejected        []string
	approvalErr, rejectionErr error
	trusted                   []trust.TrustedSender
	revoked                   []string
	revokeErr                 error
	nowPlaying                receiver.NowPlayingInfo
	artwork                   []byte
	artworkType               string
}

func (c *trustResetControl) Disconnect() {}
func (c *trustResetControl) ClearTrustedSenders() error {
	c.resets++
	if c.err == nil {
		c.pending = nil
		c.trusted = nil
	}
	return c.err
}

func (c *trustResetControl) TrustedSenders() []trust.TrustedSender {
	return append([]trust.TrustedSender(nil), c.trusted...)
}

func (c *trustResetControl) RevokeTrustedSender(fingerprint string) error {
	if c.revokeErr != nil {
		return c.revokeErr
	}
	for i, sender := range c.trusted {
		if sender.Fingerprint == fingerprint {
			c.trusted = append(c.trusted[:i], c.trusted[i+1:]...)
			c.revoked = append(c.revoked, fingerprint)
			return nil
		}
	}
	return receiver.ErrUnknownTrustedSender
}

func (c *trustResetControl) PendingSenders() []receiver.PendingSender {
	return append([]receiver.PendingSender(nil), c.pending...)
}

func (c *trustResetControl) AudioLateDropped() uint64 { return 0 }

func (c *trustResetControl) AudioDiagnostics() audio.Diagnostics { return audio.Diagnostics{} }

func (c *trustResetControl) NowPlaying() receiver.NowPlayingInfo { return c.nowPlaying }

func (c *trustResetControl) Artwork() ([]byte, string) {
	if len(c.artwork) == 0 {
		return nil, ""
	}
	return append([]byte(nil), c.artwork...), c.artworkType
}

func (c *trustResetControl) ApproveSender(fingerprint string) error {
	if c.approvalErr != nil {
		return c.approvalErr
	}
	for i, pending := range c.pending {
		if pending.Fingerprint == fingerprint {
			c.pending = append(c.pending[:i], c.pending[i+1:]...)
			c.approved = append(c.approved, fingerprint)
			return nil
		}
	}
	return receiver.ErrNotPending
}

func (c *trustResetControl) RejectSender(fingerprint string) error {
	if c.rejectionErr != nil {
		return c.rejectionErr
	}
	for i, pending := range c.pending {
		if pending.Fingerprint == fingerprint {
			c.pending = append(c.pending[:i], c.pending[i+1:]...)
			break
		}
	}
	c.rejected = append(c.rejected, fingerprint)
	return nil
}

func TestTrustResetMethodIsIdempotent(t *testing.T) {
	control := &trustResetControl{}
	api := newTestAPIHandler(control)
	for range 3 {
		body := mustControl(t, api, "trust.reset", nil)
		if strings.TrimSpace(string(body)) != `{"ok":true}` {
			t.Fatalf("trust.reset result = %s", body)
		}
	}
	if control.resets != 3 {
		t.Fatalf("trust.reset called receiver %d times, want 3", control.resets)
	}
}

func TestTrustResetMethodReportsFailures(t *testing.T) {
	for _, control := range []receiverControl{nil, &trustResetControl{err: errors.New("trust persistence failed")}} {
		api := newTestAPIHandler(control)
		_, err := controlCall(t, api, "trust.reset", nil)
		if control == nil {
			wantControlError(t, err, airplayrpc.CodeUnavailable, "receiver unavailable")
		} else {
			wantControlError(t, err, airplayrpc.CodeInternal, "trust persistence failed")
		}
	}
}

func TestLocalIPCacheTTLAndRefresh(t *testing.T) {
	now := time.Unix(1000, 0)
	var lookups int
	currentIP := "192.168.1.10"

	c := newLocalIPCache(30*time.Second, func() string {
		lookups++
		return currentIP
	})
	c.mu.Lock()
	c.now = func() time.Time { return now }
	c.expires = now.Add(30 * time.Second)
	c.mu.Unlock()

	if lookups != 1 {
		t.Fatalf("startup lookups = %d, want 1", lookups)
	}
	for range 5 {
		if got := c.get(); got != "192.168.1.10" {
			t.Fatalf("cached ip = %q, want 192.168.1.10", got)
		}
	}
	if lookups != 1 {
		t.Fatalf("lookups before TTL = %d, want 1", lookups)
	}

	// Advance past TTL: cache refreshes and returns the updated IP.
	currentIP = "192.168.1.25"
	now = now.Add(30 * time.Second)
	if got := c.get(); got != "192.168.1.25" {
		t.Fatalf("refreshed ip = %q, want 192.168.1.25", got)
	}
	if lookups != 2 {
		t.Fatalf("lookups after TTL = %d, want 2", lookups)
	}

	// Empty lookup uses the shorter retry TTL.
	currentIP = ""
	now = now.Add(30 * time.Second)
	if got := c.get(); got != "" {
		t.Fatalf("offline ip = %q, want empty", got)
	}
	now = now.Add(4 * time.Second)
	currentIP = "192.168.1.30"
	if got := c.get(); got != "" {
		t.Fatalf("ip before empty retry TTL = %q, want empty", got)
	}
	now = now.Add(1 * time.Second)
	if got := c.get(); got != "192.168.1.30" {
		t.Fatalf("ip after empty retry TTL = %q, want 192.168.1.30", got)
	}
}
