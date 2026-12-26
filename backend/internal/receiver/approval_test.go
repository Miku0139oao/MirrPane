package receiver

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miku0139oao/MirrPane/backend/internal/trust"
)

type approvalClock struct{ now time.Time }

func approvalReceiver(t *testing.T) (*Receiver, *testMirror, *testAudio, *trust.Store, *approvalClock) {
	t.Helper()
	r, m, a := bindingReceiver(t)
	store, err := trust.Open(t.TempDir(), r.keys.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	clock := &approvalClock{now: time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)}
	r.now = func() time.Time { return clock.now }
	r.trust = store
	return r, m, a, store, clock
}

func requestApproval(t *testing.T, r *Receiver, remote string, identity ed25519.PrivateKey) string {
	t.Helper()
	finishVerificationAs(t, r, remote, identity)
	_, err := r.Setup(remote, streamRequest(110))
	wantProtocolError(t, err, 403, ErrUntrusted)
	return trust.Fingerprint(identity.Public().(ed25519.PublicKey))
}

func TestPendingApprovalsAreBoundedExpireAndCloneSnapshots(t *testing.T) {
	r, m, a, store, clock := approvalReceiver(t)
	fingerprints := make([]string, 0, maxPendingSenders+1)
	for i := range maxPendingSenders {
		fingerprints = append(fingerprints, requestApproval(t, r, fmt.Sprintf("192.168.1.%d", 20+i), senderIdentity(t)))
		clock.now = clock.now.Add(time.Second)
	}
	// A retry updates lastSeen, but does not make the oldest request immortal.
	_, err := r.Setup("192.168.1.20", streamRequest(110))
	wantProtocolError(t, err, 403, ErrUntrusted)
	fingerprints = append(fingerprints, requestApproval(t, r, "192.168.1.99", senderIdentity(t)))
	if len(r.pending) != maxPendingSenders {
		t.Fatal("pending approval bound was exceeded")
	}
	if _, exists := r.pending[fingerprints[0]]; exists {
		t.Fatal("a retry prevented eviction of the oldest approval request")
	}
	snapshot := r.PendingSenders()
	// Newest request first, oldest surviving request last.
	if len(snapshot) != maxPendingSenders || snapshot[0].Fingerprint != fingerprints[maxPendingSenders] ||
		snapshot[len(snapshot)-1].Fingerprint != fingerprints[1] {
		t.Fatalf("pending snapshots are not newest-first: first=%s last=%s", snapshot[0].Fingerprint, snapshot[len(snapshot)-1].Fingerprint)
	}
	snapshot[0].Fingerprint, snapshot[0].Remote = "changed", "changed"
	if r.PendingSenders()[0].Fingerprint != fingerprints[maxPendingSenders] {
		t.Fatal("snapshot mutation changed receiver state")
	}
	clock.now = r.pending[fingerprints[1]].firstSeen.Add(approvalLifetime)
	if err := r.ApproveSender(fingerprints[1]); !errors.Is(err, ErrNotPending) || store.IsTrustedSender(fingerprints[1]) {
		t.Fatal("expired pending request could be approved")
	}
	clock.now = clock.now.Add(approvalLifetime)
	if len(r.PendingSenders()) != 0 || len(r.pending) != 0 || m.prepares != 0 || a.configures != 0 {
		t.Fatal("expired approvals remained visible or configured media")
	}
}

// The approval window is deliberately short so an uninvited device cannot sit
// on the owner's screen for long.
func TestApprovalLifetimeIsShortButUsable(t *testing.T) {
	if approvalLifetime < time.Minute || approvalLifetime > 3*time.Minute {
		t.Fatalf("approvalLifetime = %v, want roughly two minutes", approvalLifetime)
	}
	if rejectionLifetime <= approvalLifetime {
		t.Fatalf("rejectionLifetime %v should outlive approvalLifetime %v", rejectionLifetime, approvalLifetime)
	}
	r, _, _, _, clock := approvalReceiver(t)
	fingerprint := requestApproval(t, r, "192.168.1.20", senderIdentity(t))
	clock.now = clock.now.Add(approvalLifetime - time.Second)
	if len(r.PendingSenders()) != 1 {
		t.Fatal("pending request expired before its lifetime")
	}
	clock.now = clock.now.Add(time.Second)
	if len(r.PendingSenders()) != 0 {
		t.Fatal("pending request outlived approvalLifetime")
	}
	if err := r.ApproveSender(fingerprint); !errors.Is(err, ErrNotPending) {
		t.Fatalf("expired approval = %v, want ErrNotPending", err)
	}
}

func TestPendingMetadataRefreshDoesNotExtendExpiry(t *testing.T) {
	r, _, _, store, clock := approvalReceiver(t)
	identity := senderIdentity(t)
	fingerprint := requestApproval(t, r, "192.168.1.20", identity)
	firstSeen := clock.now
	clock.now = clock.now.Add(5 * time.Second)
	finishVerificationAs(t, r, "2001:db8::20", identity)
	_, err := r.Setup("2001:db8::20", map[string]any{
		"name":    "  iPhone\n\u202e" + strings.Repeat("界", 100),
		"model":   "iPhone18,2",
		"streams": []any{map[string]any{"type": uint64(110)}},
	})
	wantProtocolError(t, err, 403, ErrUntrusted)
	snapshot := r.PendingSenders()
	pending := r.pending[fingerprint]
	if len(snapshot) != 1 || snapshot[0].Remote != "2001:db8::20" || snapshot[0].AgeSeconds != 5 ||
		snapshot[0].Model != "iPhone18,2" ||
		!pending.firstSeen.Equal(firstSeen) || !pending.lastSeen.Equal(clock.now) ||
		len([]rune(snapshot[0].Label)) != 64 || strings.ContainsAny(snapshot[0].Label, "\n\u202e") {
		t.Fatalf("pending retry lost metadata, duplicated identity or exposed an unsafe label: %+v", snapshot)
	}
	clock.now = firstSeen.Add(-time.Second)
	if r.PendingSenders()[0].AgeSeconds != 0 {
		t.Fatal("clock adjustment produced a negative UI age")
	}
	clock.now = firstSeen.Add(approvalLifetime)
	if len(r.PendingSenders()) != 0 {
		t.Fatal("retry extended the first-seen approval lifetime")
	}
	if len(store.TrustedSenders()) != 0 {
		t.Fatal("pending retry enrolled a sender")
	}
}

// A verified device that only sends an empty or key-less setup probe must not
// create an approval request: otherwise a squatter can fill the queue (and the
// UI) without ever asking to stream.
func TestKeyOnlySetupDoesNotCreatePendingApproval(t *testing.T) {
	r, _, _, _, _ := approvalReceiver(t)
	const remote = "192.168.1.20"
	finishVerificationAs(t, r, remote, senderIdentity(t))
	for _, req := range []map[string]any{
		{},
		{"name": "Squatter", "model": "iPhone"},
		{"name": "Squatter", "streams": []any{}},
	} {
		_, err := r.Setup(remote, req)
		wantProtocolError(t, err, 403, ErrUntrusted)
		if len(r.PendingSenders()) != 0 {
			t.Fatalf("material-free setup %v created a pending approval", req)
		}
	}
	// Real stream material (a stream list, or ekey/eiv) does create exactly one
	// pending request, with its label and model.
	_, err := r.Setup(remote, map[string]any{
		"name":  "Owner iPhone",
		"model": "iPhone18,2",
		"ekey":  make([]byte, 72),
		"eiv":   make([]byte, 16),
	})
	wantProtocolError(t, err, 403, ErrUntrusted)
	snapshot := r.PendingSenders()
	if len(snapshot) != 1 || snapshot[0].Label != "Owner iPhone" || snapshot[0].Model != "iPhone18,2" {
		t.Fatalf("material setup pending = %+v", snapshot)
	}
}

func TestRejectionSuppressesRetriesAndIsBounded(t *testing.T) {
	r, m, a, store, clock := approvalReceiver(t)
	fingerprint := requestApproval(t, r, "192.168.1.20", senderIdentity(t))
	for range 2 {
		if err := r.RejectSender(fingerprint); err != nil {
			t.Fatal(err)
		}
	}
	_, err := r.Setup("192.168.1.20", streamRequest(110))
	wantProtocolError(t, err, 403, ErrUntrusted)
	if len(r.PendingSenders()) != 0 || store.IsTrustedSender(fingerprint) || m.prepares != 0 || a.configures != 0 {
		t.Fatal("rejected sender repopulated the approval UI or configured media")
	}
	if err := r.ApproveSender(fingerprint); !errors.Is(err, ErrNotPending) {
		t.Fatal("rejected identity could be approved without a fresh request")
	}
	clock.now = clock.now.Add(rejectionLifetime)
	_, err = r.Setup("192.168.1.20", streamRequest(110))
	wantProtocolError(t, err, 403, ErrUntrusted)
	if len(r.PendingSenders()) != 1 {
		t.Fatal("rejection cooldown did not expire")
	}
	firstRejected := trust.Fingerprint([]byte{0})
	for i := range maxRejectedSenders + 1 {
		clock.now = clock.now.Add(time.Second)
		if err := r.RejectSender(trust.Fingerprint([]byte{byte(i)})); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.rejected) != maxRejectedSenders {
		t.Fatal("rejected fingerprint bound was exceeded")
	}
	if _, exists := r.rejected[firstRejected]; exists {
		t.Fatal("oldest rejected fingerprint was not evicted")
	}
}

func TestApprovalValidationAndResetClearAllDecisionState(t *testing.T) {
	r, m, a, store, _ := approvalReceiver(t)
	const owner = "192.168.1.20"
	approved := requestApproval(t, r, owner, senderIdentity(t))
	for _, invalid := range []string{"", "bad", "sha256:" + strings.Repeat("A", 64)} {
		if !errors.Is(r.ApproveSender(invalid), ErrInvalidFingerprint) || !errors.Is(r.RejectSender(invalid), ErrInvalidFingerprint) {
			t.Fatal("malformed fingerprint was accepted by a decision method")
		}
	}
	if err := r.ApproveSender(trust.Fingerprint([]byte("not pending"))); !errors.Is(err, ErrNotPending) {
		t.Fatal("arbitrary fingerprint could be approved")
	}
	if err := r.ApproveSender(approved); err != nil {
		t.Fatal(err)
	}
	if err := r.ApproveSender(approved); !errors.Is(err, ErrNotPending) {
		t.Fatal("consumed approval request remained pending")
	}
	if _, err := r.Setup(owner, streamKeys(t, r, owner, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Setup(owner, streamRequest(110, 96)); err != nil {
		t.Fatal(err)
	}
	rejected := requestApproval(t, r, "192.168.1.21", senderIdentity(t))
	if err := r.RejectSender(rejected); err != nil {
		t.Fatal(err)
	}
	requestApproval(t, r, "192.168.1.22", senderIdentity(t))
	if err := r.ClearTrustedSenders(); err != nil {
		t.Fatal(err)
	}
	if len(r.pending)+len(r.rejected)+len(r.sessions)+len(r.approvalSources) != 0 || len(r.PendingSenders()) != 0 ||
		store.IsTrustedSender(approved) || m.drops != 1 || a.clears != 1 || r.activeRemote != "" {
		t.Fatal("trust reset retained approved, pending, rejected or active media state")
	}
	if len(store.TrustedSenders()) != 0 {
		t.Fatal("trust reset retained sender metadata")
	}
}

func TestEarlyAttackerCannotPinApprovalSlot(t *testing.T) {
	r, _, _, store, clock := approvalReceiver(t)
	attacker := requestApproval(t, r, "192.168.1.20", senderIdentity(t))
	clock.now = clock.now.Add(time.Second)
	owner := requestApproval(t, r, "192.168.1.10", senderIdentity(t))
	snapshot := r.PendingSenders()
	if len(snapshot) != 2 || snapshot[0].Fingerprint != owner || snapshot[1].Fingerprint != attacker {
		t.Fatalf("newest request is not displayed first: %+v", snapshot)
	}
	// As the queue fills, the oldest attacker request is evicted before the
	// later owner request, even though the attacker keeps retrying.
	for i := range maxPendingSenders - 2 {
		clock.now = clock.now.Add(time.Second)
		_, err := r.Setup("192.168.1.20", streamRequest(110))
		wantProtocolError(t, err, 403, ErrUntrusted)
		requestApproval(t, r, fmt.Sprintf("192.168.1.%d", 30+i), senderIdentity(t))
	}
	clock.now = clock.now.Add(time.Second)
	requestApproval(t, r, "192.168.1.90", senderIdentity(t))
	if len(r.pending) != maxPendingSenders {
		t.Fatalf("pending queue = %d, want %d", len(r.pending), maxPendingSenders)
	}
	if _, exists := r.pending[attacker]; exists {
		t.Fatal("oldest attacker request survived a full-queue churn")
	}
	if _, exists := r.pending[owner]; !exists {
		t.Fatal("owner request was evicted before the older attacker request")
	}
	if err := r.ApproveSender(owner); err != nil || !store.IsTrustedSender(owner) {
		t.Fatalf("owner approval failed after churn: %v", err)
	}
	// The rejected/approved entries are gone from the list.
	for _, pending := range r.PendingSenders() {
		if pending.Fingerprint == owner {
			t.Fatal("approved request remained in the pending list")
		}
	}
}

func TestPendingSourceChurnCannotExceedQuotaOrGrantTrust(t *testing.T) {
	r, m, a, store, _ := approvalReceiver(t)
	owner := requestApproval(t, r, "192.168.1.10", senderIdentity(t))
	if snapshot := r.PendingSenders(); len(snapshot) != 1 || snapshot[0].Fingerprint != owner {
		t.Fatal("owner request was not shown")
	}
	attackerFingerprints := make([]string, 0, 20)
	for range 20 {
		attackerFingerprints = append(attackerFingerprints, requestApproval(t, r, "192.168.1.20", senderIdentity(t)))
	}
	if len(r.pending) != 1+maxPendingPerSource {
		t.Fatal("one source churned the pending queue beyond its quota")
	}
	for i, fingerprint := range attackerFingerprints {
		_, exists := r.pending[fingerprint]
		if exists != (i < maxPendingPerSource) || store.IsTrustedSender(fingerprint) {
			t.Fatal("source churn created extra approval requests or granted trust")
		}
	}
	// Both the owner's request and the attacker's admitted requests remain
	// individually approvable.
	foundOwner := false
	for _, pending := range r.PendingSenders() {
		if pending.Fingerprint == owner {
			foundOwner = true
		}
	}
	if !foundOwner {
		t.Fatal("owner request missing from snapshot")
	}
	if err := r.ApproveSender(owner); err != nil || !store.IsTrustedSender(owner) {
		t.Fatalf("owner request was no longer approvable: %v", err)
	}
	if m.prepares != 0 || a.configures != 0 {
		t.Fatal("approval churn changed media configuration")
	}
}

func TestPendingSourceQuotaGroupsAddressesAndSurvivesApproval(t *testing.T) {
	for _, tc := range []struct{ name, first, second, third, other string }{
		{"IPv4 and mapped IPv4", "192.168.1.20", "::ffff:192.168.1.20", "192.168.1.20", "192.168.1.21"},
		{"IPv6 /64", "2001:db8:1:2::1", "2001:db8:1:2::2", "2001:db8:1:2::3", "2001:db8:1:3::1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, _, _, clock := approvalReceiver(t)
			first := requestApproval(t, r, tc.first, senderIdentity(t))
			requestApproval(t, r, tc.second, senderIdentity(t))
			third := requestApproval(t, r, tc.third, senderIdentity(t))
			if len(r.pending) != maxPendingPerSource {
				t.Fatal("source addresses bypassed the per-TTL quota")
			}
			if _, exists := r.pending[third]; exists {
				t.Fatal("third fingerprint from a source was admitted")
			}
			if err := r.ApproveSender(first); err != nil {
				t.Fatal(err)
			}
			_, err := r.Setup(tc.third, streamRequest(110))
			wantProtocolError(t, err, 403, ErrUntrusted)
			if _, exists := r.pending[third]; exists {
				t.Fatal("approval/removal reopened the source churn budget")
			}
			other := requestApproval(t, r, tc.other, senderIdentity(t))
			if _, exists := r.pending[other]; !exists {
				t.Fatal("different source inherited another source's quota")
			}
			clock.now = clock.now.Add(approvalLifetime)
			_, err = r.Setup(tc.third, streamRequest(110))
			wantProtocolError(t, err, 403, ErrUntrusted)
			if len(r.pending) != 1 {
				t.Fatal("source quota did not expire after its rolling TTL")
			}
			if _, exists := r.pending[third]; !exists {
				t.Fatal("new request remained blocked after source quota expiry")
			}
		})
	}
}

func TestPendingRequestExpiryAndRejectReleaseSlot(t *testing.T) {
	r, _, _, _, clock := approvalReceiver(t)
	fingerprint := requestApproval(t, r, "192.168.1.20", senderIdentity(t))
	if err := r.RejectSender(fingerprint); err != nil {
		t.Fatal(err)
	}
	if len(r.PendingSenders()) != 0 {
		t.Fatal("rejected request remained pending")
	}
	next := requestApproval(t, r, "192.168.1.21", senderIdentity(t))
	clock.now = clock.now.Add(approvalLifetime)
	if err := r.ApproveSender(next); !errors.Is(err, ErrNotPending) || len(r.PendingSenders()) != 0 {
		t.Fatal("pending request outlived its approval window")
	}
}

func TestPendingSourceMetadataIsBoundedAndInvalidSourcesFailClosed(t *testing.T) {
	r, _, _, _, clock := approvalReceiver(t)
	r.mu.Lock()
	for i := range maxApprovalSources {
		r.recordPendingLocked(trust.Fingerprint([]byte(fmt.Sprint(i))), fmt.Sprintf("10.0.%d.1", i), "", "")
	}
	r.recordPendingLocked(trust.Fingerprint([]byte("over capacity")), "10.1.0.1", "", "")
	r.recordPendingLocked(trust.Fingerprint([]byte("invalid source")), "not-an-ip", "", "")
	if len(r.approvalSources) != maxApprovalSources || len(r.pending) > maxPendingSenders {
		t.Error("source metadata or approval queue exceeded its bound")
	}
	r.mu.Unlock()
	clock.now = clock.now.Add(approvalLifetime)
	r.PendingSenders()
	if len(r.approvalSources) != 0 {
		t.Fatal("expired source metadata was retained")
	}
}

func TestConcurrentApprovalAndResetCannotRetainStaleTrust(t *testing.T) {
	r, _, _, store, _ := approvalReceiver(t)
	fingerprint := requestApproval(t, r, "192.168.1.20", senderIdentity(t))
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := r.ApproveSender(fingerprint); err != nil && !errors.Is(err, ErrNotPending) {
			t.Error(err)
		}
	})
	wg.Go(func() {
		if err := r.ClearTrustedSenders(); err != nil {
			t.Error(err)
		}
	})
	for range 8 {
		wg.Go(func() { _ = r.PendingSenders() })
	}
	wg.Wait()
	if store.IsTrustedSender(fingerprint) || len(r.PendingSenders()) != 0 {
		t.Fatal("approval/reset race retained a stale request or trust")
	}
}

// A flood from many sources must not prevent a new (owner) source from asking
// for approval: the oldest source budget is evicted instead.
func TestManySourcesDoNotBlockNewSource(t *testing.T) {
	r, _, _, _, clock := approvalReceiver(t)
	for i := 0; i < maxApprovalSources; i++ {
		remote := fmt.Sprintf("10.%d.%d.1", (i/256)%256, i%256)
		for j := 0; j < maxPendingPerSource; j++ {
			requestApproval(t, r, remote, senderIdentity(t))
		}
		clock.now = clock.now.Add(time.Millisecond)
	}
	identity := senderIdentity(t)
	fingerprint := requestApproval(t, r, "192.168.50.10", identity)
	for _, pending := range r.PendingSenders() {
		if pending.Fingerprint == fingerprint {
			return
		}
	}
	t.Fatal("a new source was refused after a multi-source flood")
}

// Approval feeds the trust store's display metadata; the sender's first-seen
// time comes from the pending request, not from when the owner tapped approve.
func TestApprovalRecordsTrustMetadata(t *testing.T) {
	r, _, _, store, clock := approvalReceiver(t)
	const remote = "2001:db8::20"
	identity := senderIdentity(t)
	finishVerificationAs(t, r, remote, identity)
	_, err := r.Setup(remote, map[string]any{
		"name":    "Miku 的 iPhone",
		"model":   "iPhone18,2",
		"streams": []any{map[string]any{"type": uint64(110)}},
	})
	wantProtocolError(t, err, 403, ErrUntrusted)
	firstSeen := clock.now
	clock.now = clock.now.Add(30 * time.Second)
	fingerprint := trust.Fingerprint(identity.Public().(ed25519.PublicKey))
	if err := r.ApproveSender(fingerprint); err != nil {
		t.Fatal(err)
	}
	list := r.TrustedSenders()
	if len(list) != 1 || list[0].Fingerprint != fingerprint || list[0].Label != "Miku 的 iPhone" ||
		list[0].Model != "iPhone18,2" || list[0].LastRemote != remote ||
		!list[0].FirstSeen.Equal(firstSeen) || !list[0].LastSeen.Equal(clock.now) {
		t.Fatalf("trusted sender metadata = %+v", list)
	}
	if persisted := store.TrustedSenders(); len(persisted) != 1 || persisted[0].Fingerprint != fingerprint ||
		persisted[0].Label != "Miku 的 iPhone" {
		t.Fatalf("persisted metadata = %+v", persisted)
	}
}

// Re-observing a trusted sender refreshes lastSeen/label/model/lastRemote while
// keeping the original firstSeen.
func TestTrustedSetupRefreshesMetadataAndRevokeDropsSession(t *testing.T) {
	r, m, a, store, clock := approvalReceiver(t)
	const owner, other = "192.168.1.20", "192.168.1.21"
	identity := senderIdentity(t)
	finishVerificationAs(t, r, owner, identity)
	_, err := r.Setup(owner, map[string]any{
		"name":    "Old Name",
		"model":   "iPhone17,1",
		"streams": []any{map[string]any{"type": uint64(110)}},
	})
	wantProtocolError(t, err, 403, ErrUntrusted)
	firstSeen := clock.now
	fingerprint := trust.Fingerprint(identity.Public().(ed25519.PublicKey))
	if err := r.ApproveSender(fingerprint); err != nil {
		t.Fatal(err)
	}
	clock.now = clock.now.Add(time.Minute)
	keys := streamKeys(t, r, owner, 1)
	keys["name"], keys["model"] = "New Name", "iPhone18,2"
	if _, err := r.Setup(owner, keys); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Setup(owner, streamRequest(110, 96)); err != nil {
		t.Fatal(err)
	}
	list := store.TrustedSenders()
	if len(list) != 1 || list[0].Label != "New Name" || list[0].Model != "iPhone18,2" ||
		!list[0].FirstSeen.Equal(firstSeen) || !list[0].LastSeen.Equal(clock.now) {
		t.Fatalf("refreshed metadata = %+v", list)
	}

	// A second trusted sender stays untouched when the first is revoked.
	otherIdentity := senderIdentity(t)
	finishVerificationAs(t, r, other, otherIdentity)
	_, err = r.Setup(other, map[string]any{
		"name":    "Other",
		"streams": []any{map[string]any{"type": uint64(110)}},
	})
	wantProtocolError(t, err, 403, ErrUntrusted)
	otherFingerprint := trust.Fingerprint(otherIdentity.Public().(ed25519.PublicKey))
	if err := r.ApproveSender(otherFingerprint); err != nil {
		t.Fatal(err)
	}

	// Revoking the active sender drops its session and media immediately.
	if err := r.RevokeTrustedSender(fingerprint); err != nil {
		t.Fatal(err)
	}
	if store.IsTrustedSender(fingerprint) || !store.IsTrustedSender(otherFingerprint) {
		t.Fatal("revoke removed the wrong trusted sender")
	}
	if r.activeRemote != "" || r.activeFingerprint != "" || m.drops != 1 || a.clears != 1 || r.videoSession != 0 {
		t.Fatalf("revoking the active sender kept media state: active=%q drops=%d clears=%d", r.activeRemote, m.drops, a.clears)
	}
	for _, cs := range r.sessions {
		if cs.pair != nil && cs.pair.Verified() && trust.Fingerprint(cs.pair.PeerPublicKey()) == fingerprint {
			t.Fatal("revoked sender's verified session remained")
		}
	}
	if err := r.RevokeTrustedSender(fingerprint); !errors.Is(err, ErrUnknownTrustedSender) {
		t.Fatalf("second revoke = %v, want ErrUnknownTrustedSender", err)
	}
	if err := r.RevokeTrustedSender("bad"); !errors.Is(err, ErrInvalidFingerprint) {
		t.Fatalf("invalid revoke fingerprint = %v", err)
	}
	if list := store.TrustedSenders(); len(list) != 1 || list[0].Fingerprint != otherFingerprint {
		t.Fatalf("remaining trusted senders = %+v", list)
	}
}

func TestAutoTrustRecordsSenderMetadata(t *testing.T) {
	r, _, _, store, clock := approvalReceiver(t)
	r.requireApproval = false
	const remote = "192.168.1.20"
	identity := senderIdentity(t)
	finishVerificationAs(t, r, remote, identity)
	keys := streamKeys(t, r, remote, 1)
	keys["name"], keys["model"] = "Miku 的 iPhone", "iPhone18,2"
	if _, err := r.Setup(remote, keys); err != nil {
		t.Fatal(err)
	}
	fingerprint := trust.Fingerprint(identity.Public().(ed25519.PublicKey))
	list := store.TrustedSenders()
	if len(list) != 1 || list[0].Fingerprint != fingerprint || list[0].Label != "Miku 的 iPhone" ||
		list[0].Model != "iPhone18,2" || list[0].LastRemote != remote ||
		!list[0].FirstSeen.Equal(clock.now) || !list[0].LastSeen.Equal(clock.now) {
		t.Fatalf("auto-trusted metadata = %+v", list)
	}
}
