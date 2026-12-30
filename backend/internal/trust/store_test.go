package trust

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func testStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(dir, bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func TestExplicitApprovalsPersistAndUnknownSendersRemainUntrusted(t *testing.T) {
	s, dir := testStore(t)
	a, b := Fingerprint([]byte("sender A")), Fingerprint([]byte("sender B"))
	if s.IsTrustedSender(a) || s.IsTrustedSender(b) {
		t.Fatal("empty store implicitly trusted a sender")
	}
	if err := s.TrustSender(a); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	reloaded, err := Open(dir, bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.IsTrustedSender(a) || reloaded.IsTrustedSender(b) {
		t.Fatal("restart did not retain the exact allowlist")
	}
	if err := reloaded.TrustSender(a); err != nil {
		t.Fatal(err)
	}
	if reloaded.IsTrustedSender(b) {
		t.Fatal("unknown sender was implicitly approved")
	}
	after, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("unknown sender modified the persisted allowlist")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(dir, FileName))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("trust file permissions: %v, %v", info, err)
		}
	}
	if err := reloaded.TrustSender(b); err != nil {
		t.Fatal(err)
	}
	if !reloaded.IsTrustedSender(b) {
		t.Fatal("explicit owner enrollment failed")
	}
}

func TestClearTrustAndReceiverIdentityReset(t *testing.T) {
	s, dir := testStore(t)
	old := Fingerprint([]byte("old sender"))
	if err := s.TrustSender(old); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearTrustedSenders(); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Open(dir, bytes.Repeat([]byte{1}, 32))
	if err != nil || reloaded.IsTrustedSender(old) {
		t.Fatalf("clear did not survive restart: %v", err)
	}
	if err := reloaded.TrustSender(old); err != nil {
		t.Fatal(err)
	}
	newIdentity := bytes.Repeat([]byte{2}, 32)
	reset, err := Open(dir, newIdentity)
	if err != nil || reset.IsTrustedSender(old) {
		t.Fatalf("receiver identity reset retained old trust: %v", err)
	}
	reset, err = Open(dir, newIdentity)
	if err != nil || reset.IsTrustedSender(old) {
		t.Fatalf("identity reset was not persisted: %v", err)
	}
}

func TestInvalidTrustFilesFailClosed(t *testing.T) {
	for _, body := range []string{"{", "null", "{}", `{"receiver":"bad"}`,
		`{"receiver":"` + Fingerprint([]byte("receiver")) + `","trustedSenders":["bad"]}`} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, FileName), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir, bytes.Repeat([]byte{1}, 32)); err == nil {
			t.Fatalf("invalid trust file reopened enrollment: %q", body)
		}
	}
	s, _ := testStore(t)
	if err := s.TrustSender("invalid"); err == nil || s.IsTrustedSender("invalid") {
		t.Fatal("malformed fingerprint was enrolled")
	}
}

func TestSaveFailureDoesNotChangeTrustAndCleansTemporaryFile(t *testing.T) {
	s, dir := testStore(t)
	a, b := Fingerprint([]byte("sender A")), Fingerprint([]byte("sender B"))
	path := s.path
	blocked := filepath.Join(dir, "directory")
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	s.path = blocked // A rename cannot replace a directory with a file.
	if err := s.TrustSender(a); err == nil || s.IsTrustedSender(a) {
		t.Fatal("failed first enrollment changed the policy")
	}
	s.path = path
	if err := s.TrustSender(b); err != nil {
		t.Fatal(err)
	}
	s.path = blocked
	if err := s.ClearTrustedSenders(); err == nil || !s.IsTrustedSender(b) {
		t.Fatal("failed clear changed the policy")
	}
	if err := s.TrustSender(a); err == nil || s.IsTrustedSender(a) {
		t.Fatal("failed explicit enrollment changed the policy")
	}
	temps, err := filepath.Glob(filepath.Join(dir, ".trusted-senders-*"))
	if err != nil || len(temps) != 0 {
		t.Fatalf("failed save left temporary files: %v, %v", temps, err)
	}
}

func TestConcurrentExplicitApprovalsPersistEveryApprovedIdentity(t *testing.T) {
	s, dir := testStore(t)
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			if err := s.TrustSender(Fingerprint([]byte{byte(i)})); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	reloaded, err := Open(dir, bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 32 {
		if !reloaded.IsTrustedSender(Fingerprint([]byte{byte(i)})) {
			t.Fatalf("concurrent approval %d was lost", i)
		}
	}
}

func TestTrustMetadataPersistsNextToLegacyArray(t *testing.T) {
	s, dir := testStore(t)
	a, b := Fingerprint([]byte("sender A")), Fingerprint([]byte("sender B"))
	seen := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if err := s.TrustSenderInfo(a, SenderInfo{
		Label:  "  Miku\n的 iPhone\u202e" + strings.Repeat("界", 100),
		Model:  "iPhone18,2",
		Remote: "2001:db8::20",
		Seen:   seen,
	}); err != nil {
		t.Fatal(err)
	}
	// A legacy caller enrolling another fingerprint keeps the metadata format
	// and still shows up in the list.
	if err := s.TrustSender(b); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Open(dir, bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	list := reloaded.TrustedSenders()
	if len(list) != 2 || list[0].Fingerprint != a || list[1].Fingerprint != b {
		t.Fatalf("trusted list = %+v", list)
	}
	got := list[0]
	if got.Model != "iPhone18,2" || got.LastRemote != "2001:db8::20" ||
		!got.FirstSeen.Equal(seen) || !got.LastSeen.Equal(seen) {
		t.Fatalf("metadata = %+v", got)
	}
	if len([]rune(got.Label)) > maxLabelRunes || strings.ContainsAny(got.Label, "\n\u202e") ||
		!strings.HasPrefix(got.Label, "Miku") {
		t.Fatalf("label not sanitized/capped: %q", got.Label)
	}
	if list[1].Label != "" || list[1].Model != "" || list[1].LastRemote != "" || list[1].FirstSeen.IsZero() {
		t.Fatalf("metadata-only enrollment = %+v", list[1])
	}

	// Re-observing an existing sender refreshes lastSeen but keeps firstSeen.
	later := seen.Add(2 * time.Hour)
	if err := reloaded.TrustSenderInfo(a, SenderInfo{Label: "Renamed", Remote: "192.168.1.9", Seen: later}); err != nil {
		t.Fatal(err)
	}
	got = reloaded.TrustedSenders()[0]
	if got.Label != "Renamed" || got.Model != "iPhone18,2" || got.LastRemote != "192.168.1.9" ||
		!got.FirstSeen.Equal(seen) || !got.LastSeen.Equal(later) {
		t.Fatalf("refreshed metadata = %+v", got)
	}

	// Observing the same metadata again still refreshes lastSeen.
	again := later.Add(time.Hour)
	if err := reloaded.TrustSenderInfo(a, SenderInfo{Label: "Renamed", Remote: "192.168.1.9", Seen: again}); err != nil {
		t.Fatal(err)
	}
	got = reloaded.TrustedSenders()[0]
	if !got.FirstSeen.Equal(seen) || !got.LastSeen.Equal(again) {
		t.Fatalf("same-metadata refresh = %+v", got)
	}
	beforeBare, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	// A bare legacy TrustSender call leaves the file byte-identical.
	if err := reloaded.TrustSender(a); err != nil {
		t.Fatal(err)
	}
	afterBare, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil || !bytes.Equal(beforeBare, afterBare) {
		t.Fatalf("bare TrustSender rewrote the file: %v", err)
	}

	// The persisted file still carries the legacy string array for older builds.
	raw, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	var legacy struct {
		Receiver       string   `json:"receiver"`
		TrustedSenders []string `json:"trustedSenders"`
		Senders        []struct {
			Fingerprint string `json:"fingerprint"`
			Label       string `json:"label"`
		} `json:"senders"`
	}
	if err := json.Unmarshal(raw, &legacy); err != nil {
		t.Fatal(err)
	}
	if len(legacy.TrustedSenders) != 2 || legacy.TrustedSenders[0] != a || legacy.TrustedSenders[1] != b {
		t.Fatalf("legacy array = %+v", legacy.TrustedSenders)
	}
	if len(legacy.Senders) != 2 || legacy.Senders[0].Label != "Renamed" {
		t.Fatalf("metadata records = %+v", legacy.Senders)
	}
}

func TestLegacyTrustFileWithoutMetadataStillLoads(t *testing.T) {
	dir := t.TempDir()
	a := Fingerprint([]byte("legacy sender"))
	body := `{"receiver":"` + Fingerprint(bytes.Repeat([]byte{1}, 32)) + `","trustedSenders":["` + a + `"]}`
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir, bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if !s.IsTrustedSender(a) {
		t.Fatal("legacy trusted sender was dropped")
	}
	list := s.TrustedSenders()
	if len(list) != 1 || list[0].Fingerprint != a || list[0].Label != "" {
		t.Fatalf("legacy list = %+v", list)
	}
}

func TestCorruptTrustMetadataFailsClosed(t *testing.T) {
	receiver := Fingerprint(bytes.Repeat([]byte{1}, 32))
	a := Fingerprint([]byte("sender"))
	valid := `{"fingerprint":"` + a + `","label":"iPhone","firstSeen":"2026-12-01T10:00:00Z","lastSeen":"2026-12-01T10:00:00Z"}`
	invalid := []string{
		`{"receiver":"` + receiver + `","trustedSenders":["` + a + `"],"senders":[{"fingerprint":"bad"}]}`,
		`{"receiver":"` + receiver + `","trustedSenders":["` + a + `"],"senders":[{"fingerprint":"` + Fingerprint([]byte("other")) + `"}]}`,
		`{"receiver":"` + receiver + `","trustedSenders":["` + a + `"],"senders":[` + valid + `,` + valid + `]}`,
		`{"receiver":"` + receiver + `","trustedSenders":["` + a + `"],"senders":[{"fingerprint":"` + a + `","firstSeen":"yesterday"}]}`,
		`{"receiver":"` + receiver + `","trustedSenders":["` + a + `"],"senders":"not a list"}`,
	}
	for _, body := range invalid {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, FileName), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(dir, bytes.Repeat([]byte{1}, 32)); err == nil {
			t.Fatalf("corrupt metadata file reopened enrollment: %s", body)
		}
	}
	dir := t.TempDir()
	ok := `{"receiver":"` + receiver + `","trustedSenders":["` + a + `"],"senders":[` + valid + `]}`
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(ok), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir, bytes.Repeat([]byte{1}, 32))
	if err != nil || len(s.TrustedSenders()) != 1 || s.TrustedSenders()[0].Label != "iPhone" {
		t.Fatalf("valid metadata file rejected: %v", err)
	}
}

func TestRevokeSenderRemovesOnlyOneIdentity(t *testing.T) {
	s, dir := testStore(t)
	a, b := Fingerprint([]byte("sender A")), Fingerprint([]byte("sender B"))
	for _, fp := range []string{a, b} {
		if err := s.TrustSenderInfo(fp, SenderInfo{Label: "phone", Remote: "192.168.1.20"}); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := s.RevokeSender(a)
	if err != nil || !removed {
		t.Fatalf("revoke = %v, %v", removed, err)
	}
	if s.IsTrustedSender(a) || !s.IsTrustedSender(b) {
		t.Fatal("revoke removed the wrong identity")
	}
	if removed, err := s.RevokeSender(a); err != nil || removed {
		t.Fatalf("second revoke = %v, %v", removed, err)
	}
	if _, err := s.RevokeSender("bad"); err == nil {
		t.Fatal("invalid fingerprint accepted by revoke")
	}
	reloaded, err := Open(dir, bytes.Repeat([]byte{1}, 32))
	if err != nil || reloaded.IsTrustedSender(a) || !reloaded.IsTrustedSender(b) {
		t.Fatalf("revoke did not persist: %v", err)
	}
	if list := reloaded.TrustedSenders(); len(list) != 1 || list[0].Fingerprint != b || list[0].Label != "phone" {
		t.Fatalf("list after revoke = %+v", list)
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, FileName)); bytes.Contains(raw, []byte(a)) {
		t.Fatal("revoked fingerprint remained in the trust file")
	}
	if err := reloaded.ClearTrustedSenders(); err != nil {
		t.Fatal(err)
	}
	if len(reloaded.TrustedSenders()) != 0 || reloaded.IsTrustedSender(b) {
		t.Fatal("clear retained trusted metadata")
	}
}

func TestTrustedSendersBoundedLRUAndEnrollRateLimit(t *testing.T) {
	s, dir := testStore(t)
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var first, newest string
	for i := range MaxTrustedSenders + 5 {
		fp := Fingerprint([]byte{byte(i >> 8), byte(i)})
		if i == 0 {
			first = fp
		}
		newest = fp
		if err := s.TrustSenderInfo(fp, SenderInfo{
			Remote: "192.168.1.20",
			Seen:   base.Add(time.Duration(i) * time.Minute),
		}); err != nil {
			t.Fatalf("enroll %d: %v", i, err)
		}
	}
	if list := s.TrustedSenders(); len(list) != MaxTrustedSenders {
		t.Fatalf("trusted count = %d, want cap %d", len(list), MaxTrustedSenders)
	}
	if s.IsTrustedSender(first) {
		t.Fatal("oldest sender was not evicted at capacity")
	}
	if !s.IsTrustedSender(newest) {
		t.Fatal("newest sender was not retained")
	}
	reloaded, err := Open(dir, bytes.Repeat([]byte{1}, 32))
	if err != nil || len(reloaded.TrustedSenders()) != MaxTrustedSenders {
		t.Fatalf("bounded list did not persist: %v", err)
	}

	// Rate limit applies per IPv4 address and per IPv6 /64 prefix.
	s2, _ := testStore(t)
	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	for i := range enrollRateLimit {
		fp := Fingerprint([]byte("ipv6-" + string(rune('a'+i))))
		remote := "2001:db8:1:2::" + string(rune('1'+i))
		if err := s2.TrustSenderInfo(fp, SenderInfo{Remote: remote, Seen: t0}); err != nil {
			t.Fatalf("enroll %d within burst: %v", i, err)
		}
	}
	over := Fingerprint([]byte("ipv6-over"))
	if err := s2.TrustSenderInfo(over, SenderInfo{Remote: "2001:db8:1:2::ff", Seen: t0}); err != ErrEnrollRateLimited {
		t.Fatalf("over-limit enrollment = %v, want ErrEnrollRateLimited", err)
	}
	if s2.IsTrustedSender(over) {
		t.Fatal("rate-limited sender was enrolled")
	}
	// A different /64 is allowed immediately, and the same /64 recovers after the window.
	other := Fingerprint([]byte("ipv6-other"))
	if err := s2.TrustSenderInfo(other, SenderInfo{Remote: "2001:db8:1:3::1", Seen: t0}); err != nil {
		t.Fatalf("different /64 rejected: %v", err)
	}
	if err := s2.TrustSenderInfo(over, SenderInfo{Remote: "2001:db8:1:2::ff", Seen: t0.Add(enrollRateWindow)}); err != nil {
		t.Fatalf("post-window enrollment rejected: %v", err)
	}
}
