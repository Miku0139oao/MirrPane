// Package trust persists the pairing identities allowed to start a stream.
package trust

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Miku0139oao/MirrPane/backend/internal/config"
)

// FileName is stored beside config.json, independently of config settings.
const FileName = "trusted_senders.json"

const (
	// MaxTrustedSenders bounds the persisted trust list so auto-enrollment
	// cannot grow trusted_senders.json without bound.
	MaxTrustedSenders = 64
	// enrollRateLimit / enrollRateWindow cap new enrollments from a single
	// remote IPv4 address or IPv6 /64 prefix to prevent fsync amplification
	// and cache-eviction thrashing.
	enrollRateLimit  = 8
	enrollRateWindow = time.Minute
	// maxEnrollBuckets bounds the in-memory rate-limit table.
	maxEnrollBuckets = 1024
)

// ErrEnrollRateLimited reports that a remote peer exceeded the enrollment rate
// limit for new sender identities.
var ErrEnrollRateLimited = errors.New("trust: enrollment rate limit exceeded")

type enrollWindow struct {
	count int
	start time.Time
}

// Fingerprint identifies a public pairing key without disclosing the key.
func Fingerprint(publicKey []byte) string {
	sum := sha256.Sum256(publicKey)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// SenderInfo is the optional display metadata recorded when a trusted sender is
// enrolled or seen again. The remote device supplies it, so it is display-only:
// trust is still decided by the fingerprint alone.
type SenderInfo struct {
	Label  string
	Model  string
	Remote string
	// Seen is when the sender was observed. Zero means the current time.
	Seen time.Time
	// FirstSeen, when non-zero on enrollment, remembers when the sender first
	// asked for approval rather than when it was approved. Ignored for existing
	// identities, whose stored firstSeen is kept.
	FirstSeen time.Time
}

// TrustedSender is one enrolled sender together with whatever display metadata
// the store holds for it. Fields other than Fingerprint are empty for entries
// written by older builds.
type TrustedSender struct {
	Fingerprint string
	Label       string
	Model       string
	LastRemote  string
	FirstSeen   time.Time
	LastSeen    time.Time
}

// senderRecord is the persisted metadata for one trusted fingerprint. The
// legacy trustedSenders string array remains authoritative for membership, so
// older builds can still read and rewrite the file.
type senderRecord struct {
	Fingerprint string `json:"fingerprint"`
	Label       string `json:"label,omitempty"`
	Model       string `json:"model,omitempty"`
	LastRemote  string `json:"lastRemote,omitempty"`
	FirstSeen   string `json:"firstSeen,omitempty"`
	LastSeen    string `json:"lastSeen,omitempty"`
}

type record struct {
	Receiver       string         `json:"receiver"`
	TrustedSenders []string       `json:"trustedSenders,omitempty"`
	Senders        []senderRecord `json:"senders,omitempty"`
}

// Store serializes trust decisions with persistence. A failed save never
// changes the in-memory policy. One sidecar owns the data directory.
type Store struct {
	mu             sync.Mutex
	path           string
	data           record
	enrollAttempts map[string]*enrollWindow
}

// Open loads trust for this receiver identity. The UI resets pairing by
// deleting config.json and restarting; the new receiver key invalidates the
// old trust list without requiring changes to the config or frontend writers.
// Malformed or unreadable files fail closed rather than reopening enrollment.
func Open(dir string, receiverPublicKey []byte) (*Store, error) {
	if len(receiverPublicKey) != 32 {
		return nil, errors.New("trust: receiver public key must be 32 bytes")
	}
	s := &Store{path: filepath.Join(dir, FileName), data: record{Receiver: Fingerprint(receiverPublicKey)}}
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() {
			if err := config.RestrictDirACL(dir); err != nil {
				return nil, fmt.Errorf("trust: permissions: %w", err)
			}
		}
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("trust: read: %w", err)
	}
	var saved record
	if err := json.Unmarshal(b, &saved); err != nil {
		return nil, fmt.Errorf("trust: parse: %w", err)
	}
	if !validFingerprint(saved.Receiver) {
		return nil, errors.New("trust: invalid receiver fingerprint")
	}
	normalized, err := validateRecord(saved)
	if err != nil {
		return nil, err
	}
	if normalized.Receiver != s.data.Receiver {
		if err := s.save(s.data); err != nil {
			return nil, err
		}
	} else {
		if err := config.RestrictDirACL(filepath.Dir(s.path)); err != nil {
			return nil, fmt.Errorf("trust: permissions: %w", err)
		}
		if err := os.Chmod(s.path, 0o600); err != nil {
			return nil, fmt.Errorf("trust: permissions: %w", err)
		}
		if err := config.RestrictFileACL(s.path); err != nil {
			return nil, fmt.Errorf("trust: permissions: %w", err)
		}
		s.data = normalized
	}
	return s, nil
}

// validateRecord checks a decoded trust file and returns its canonical form.
// Trust files are security state, so anything inconsistent fails closed.
func validateRecord(saved record) (record, error) {
	out := record{Receiver: saved.Receiver}
	trusted := make(map[string]struct{}, len(saved.TrustedSenders))
	for _, sender := range saved.TrustedSenders {
		if !validFingerprint(sender) {
			return record{}, errors.New("trust: invalid sender fingerprint")
		}
		if _, dup := trusted[sender]; dup {
			continue
		}
		trusted[sender] = struct{}{}
		out.TrustedSenders = append(out.TrustedSenders, sender)
	}
	metadata := make(map[string]senderRecord, len(saved.Senders))
	for _, rec := range saved.Senders {
		if !validFingerprint(rec.Fingerprint) {
			return record{}, errors.New("trust: invalid sender metadata fingerprint")
		}
		if _, ok := trusted[rec.Fingerprint]; !ok {
			return record{}, errors.New("trust: sender metadata is not a trusted sender")
		}
		if _, dup := metadata[rec.Fingerprint]; dup {
			return record{}, errors.New("trust: duplicate sender metadata")
		}
		cleaned := senderRecord{
			Fingerprint: rec.Fingerprint,
			Label:       cleanDisplay(rec.Label, maxLabelRunes),
			Model:       cleanDisplay(rec.Model, maxLabelRunes),
			LastRemote:  cleanDisplay(rec.LastRemote, maxRemoteRunes),
		}
		if _, err := parseSeen(rec.FirstSeen); err != nil {
			return record{}, fmt.Errorf("trust: invalid first-seen time: %w", err)
		}
		if _, err := parseSeen(rec.LastSeen); err != nil {
			return record{}, fmt.Errorf("trust: invalid last-seen time: %w", err)
		}
		cleaned.FirstSeen, cleaned.LastSeen = rec.FirstSeen, rec.LastSeen
		metadata[rec.Fingerprint] = cleaned
	}
	for _, fingerprint := range out.TrustedSenders {
		if rec, ok := metadata[fingerprint]; ok {
			out.Senders = append(out.Senders, rec)
		}
	}
	return out, nil
}

// IsTrustedSender checks the current policy, including revocations since pairing.
func (s *Store) IsTrustedSender(fingerprint string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.contains(fingerprint)
}

func (s *Store) contains(fingerprint string) bool {
	return slices.Contains(s.data.TrustedSenders, fingerprint)
}

// TrustSender enrolls a sender identity without metadata: automatically on
// first use, or after the owner approves it in manual approval mode. Calling it
// for an already trusted sender leaves the stored file untouched.
func (s *Store) TrustSender(fingerprint string) error {
	return s.TrustSenderInfo(fingerprint, SenderInfo{})
}

// TrustSenderInfo enrolls a sender identity, or refreshes the display metadata
// of an already trusted one. A save failure leaves both membership and metadata
// unchanged.
func (s *Store) TrustSenderInfo(fingerprint string, info SenderInfo) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !validFingerprint(fingerprint) {
		return errors.New("trust: invalid sender fingerprint")
	}
	seen := info.Seen
	if seen.IsZero() {
		seen = time.Now()
	}
	seen = seen.UTC()
	label := cleanDisplay(info.Label, maxLabelRunes)
	model := cleanDisplay(info.Model, maxLabelRunes)
	remote := cleanDisplay(info.Remote, maxRemoteRunes)

	next := cloneRecord(s.data)
	existing, has := next.senderRecordFor(fingerprint)
	if !s.contains(fingerprint) {
		if remote != "" && !s.allowEnrollLocked(remote, seen) {
			return ErrEnrollRateLimited
		}
		for len(next.TrustedSenders) >= MaxTrustedSenders {
			victim := oldestTrustedIndex(next)
			if victim < 0 {
				break
			}
			evicted := next.TrustedSenders[victim]
			next.TrustedSenders = slices.Delete(next.TrustedSenders, victim, victim+1)
			next.removeSenderRecord(evicted)
		}
		next.TrustedSenders = append(next.TrustedSenders, fingerprint)
		first := seen
		if !info.FirstSeen.IsZero() && info.FirstSeen.Before(seen) {
			first = info.FirstSeen.UTC()
		}
		existing = senderRecord{
			Fingerprint: fingerprint,
			Label:       label,
			Model:       model,
			LastRemote:  remote,
			FirstSeen:   formatSeen(first),
			LastSeen:    formatSeen(seen),
		}
		next.setSenderRecord(existing)
	} else {
		if !has {
			existing.Fingerprint = fingerprint
		}
		changed := false
		if label != "" && label != existing.Label {
			existing.Label, changed = label, true
		}
		if model != "" && model != existing.Model {
			existing.Model, changed = model, true
		}
		if remote != "" && remote != existing.LastRemote {
			existing.LastRemote, changed = remote, true
		}
		// A bare TrustSender call only refreshes metadata when there is some;
		// repeating it must not rewrite the file (older builds rely on that).
		// Any real observation refreshes lastSeen even when the display fields
		// are unchanged.
		if info.Seen.IsZero() && label == "" && model == "" && remote == "" {
			changed = false
		} else {
			changed = true
		}
		if changed {
			existing.LastSeen = formatSeen(seen)
			if existing.FirstSeen == "" {
				existing.FirstSeen = formatSeen(seen)
			}
		}
		if changed || has {
			next.setSenderRecord(existing)
		}
	}
	next.canonicalize()
	if recordsEqual(s.data, next) {
		return nil
	}
	if err := s.save(next); err != nil {
		return err
	}
	s.data = next
	return nil
}

// TrustedSenders lists enrolled senders in enrollment order, with their
// optional metadata. The result is a copy.
func (s *Store) TrustedSenders() []TrustedSender {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]TrustedSender, 0, len(s.data.TrustedSenders))
	for _, fingerprint := range s.data.TrustedSenders {
		entry := TrustedSender{Fingerprint: fingerprint}
		if rec, ok := s.data.senderRecordFor(fingerprint); ok {
			entry.Label, entry.Model, entry.LastRemote = rec.Label, rec.Model, rec.LastRemote
			entry.FirstSeen, _ = parseSeen(rec.FirstSeen)
			entry.LastSeen, _ = parseSeen(rec.LastSeen)
		}
		out = append(out, entry)
	}
	return out
}

// RevokeSender durably removes one trusted identity. It reports whether the
// fingerprint was present; a failed save leaves the policy unchanged.
func (s *Store) RevokeSender(fingerprint string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !validFingerprint(fingerprint) {
		return false, errors.New("trust: invalid sender fingerprint")
	}
	idx := slices.Index(s.data.TrustedSenders, fingerprint)
	if idx < 0 {
		return false, nil
	}
	next := cloneRecord(s.data)
	next.TrustedSenders = slices.Delete(next.TrustedSenders, idx, idx+1)
	next.removeSenderRecord(fingerprint)
	next.canonicalize()
	if err := s.save(next); err != nil {
		return false, err
	}
	s.data = next
	return true, nil
}

// ClearTrustedSenders durably clears every trusted identity and its metadata.
func (s *Store) ClearTrustedSenders() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := record{Receiver: s.data.Receiver}
	if err := s.save(next); err != nil {
		return err
	}
	s.data = next
	return nil
}

func cloneRecord(in record) record {
	out := record{Receiver: in.Receiver}
	out.TrustedSenders = append([]string(nil), in.TrustedSenders...)
	out.Senders = append([]senderRecord(nil), in.Senders...)
	return out
}

// oldestTrustedIndex chooses the least recently seen entry in r (ties broken
// by earliest enrollment order) for bounded LRU eviction.
func oldestTrustedIndex(r record) int {
	if len(r.TrustedSenders) == 0 {
		return -1
	}
	victim := 0
	var victimSeen time.Time
	haveVictimSeen := false
	if rec, ok := r.senderRecordFor(r.TrustedSenders[0]); ok {
		if t, err := parseSeen(rec.LastSeen); err == nil && !t.IsZero() {
			victimSeen, haveVictimSeen = t, true
		}
	}
	for i := 1; i < len(r.TrustedSenders); i++ {
		var seen time.Time
		haveSeen := false
		if rec, ok := r.senderRecordFor(r.TrustedSenders[i]); ok {
			if t, err := parseSeen(rec.LastSeen); err == nil && !t.IsZero() {
				seen, haveSeen = t, true
			}
		}
		if !haveSeen {
			if haveVictimSeen {
				victim, victimSeen, haveVictimSeen = i, time.Time{}, false
			}
			continue
		}
		if haveVictimSeen && seen.Before(victimSeen) {
			victim, victimSeen = i, seen
		}
	}
	return victim
}

func enrollPrefix(remote string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(remote))
	if err != nil {
		return remote
	}
	addr = addr.Unmap().WithZone("")
	if addr.Is6() {
		if p, err := addr.Prefix(64); err == nil {
			return p.String()
		}
	}
	return addr.String()
}

func (s *Store) allowEnrollLocked(remote string, now time.Time) bool {
	if s.enrollAttempts == nil {
		s.enrollAttempts = make(map[string]*enrollWindow)
	}
	key := enrollPrefix(remote)
	w := s.enrollAttempts[key]
	if w == nil || now.Sub(w.start) >= enrollRateWindow || w.start.After(now.Add(enrollRateWindow)) {
		if len(s.enrollAttempts) >= maxEnrollBuckets {
			for k, v := range s.enrollAttempts {
				if now.Sub(v.start) >= enrollRateWindow {
					delete(s.enrollAttempts, k)
				}
			}
			if len(s.enrollAttempts) >= maxEnrollBuckets {
				var oldestKey string
				var oldest time.Time
				found := false
				for k, v := range s.enrollAttempts {
					if !found || v.start.Before(oldest) {
						oldestKey, oldest, found = k, v.start, true
					}
				}
				if found {
					delete(s.enrollAttempts, oldestKey)
				}
			}
		}
		s.enrollAttempts[key] = &enrollWindow{count: 1, start: now}
		return true
	}
	if w.count >= enrollRateLimit {
		return false
	}
	w.count++
	return true
}

func (r *record) senderRecordFor(fingerprint string) (senderRecord, bool) {
	for _, rec := range r.Senders {
		if rec.Fingerprint == fingerprint {
			return rec, true
		}
	}
	return senderRecord{}, false
}

func (r *record) removeSenderRecord(fingerprint string) {
	senders := r.Senders[:0]
	for _, rec := range r.Senders {
		if rec.Fingerprint != fingerprint {
			senders = append(senders, rec)
		}
	}
	r.Senders = senders
	if len(r.Senders) == 0 {
		r.Senders = nil
	}
}

func (r *record) setSenderRecord(rec senderRecord) {
	for i := range r.Senders {
		if r.Senders[i].Fingerprint == rec.Fingerprint {
			r.Senders[i] = rec
			return
		}
	}
	r.Senders = append(r.Senders, rec)
}

// canonicalize orders metadata by the trusted list and drops orphan entries so
// the file stays deterministic.
func (r *record) canonicalize() {
	if len(r.Senders) == 0 {
		r.Senders = nil
		return
	}
	ordered := make([]senderRecord, 0, len(r.Senders))
	for _, fingerprint := range r.TrustedSenders {
		if rec, ok := r.senderRecordFor(fingerprint); ok {
			rec.Fingerprint = fingerprint
			ordered = append(ordered, rec)
		}
	}
	if len(ordered) == 0 {
		r.Senders = nil
		return
	}
	r.Senders = ordered
}

func recordsEqual(a, b record) bool {
	if a.Receiver != b.Receiver || !slices.Equal(a.TrustedSenders, b.TrustedSenders) || len(a.Senders) != len(b.Senders) {
		return false
	}
	for i := range a.Senders {
		if a.Senders[i] != b.Senders[i] {
			return false
		}
	}
	return true
}

func validFingerprint(fingerprint string) bool {
	hexValue, ok := strings.CutPrefix(fingerprint, "sha256:")
	if !ok || len(hexValue) != 64 || hexValue != strings.ToLower(hexValue) {
		return false
	}
	_, err := hex.DecodeString(hexValue)
	return err == nil
}

// Metadata comes from remote devices and is rendered by the UI, so it is kept
// to one bounded line without control or format characters.
const (
	maxLabelRunes  = 64
	maxRemoteRunes = 64
)

func cleanDisplay(value string, limit int) string {
	var b strings.Builder
	runes := 0
	for _, r := range strings.TrimSpace(value) {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if runes >= limit {
			break
		}
		b.WriteRune(r)
		runes++
	}
	return strings.TrimSpace(b.String())
}

func formatSeen(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parseSeen(raw string) (time.Time, error) {
	if raw == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

// save uses an owner-only temporary file in the destination directory and an
// atomic rename, applying 0600 permissions and the platform protected DACL.
func (s *Store) save(next record) error {
	b, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return fmt.Errorf("trust: encode: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("trust: directory: %w", err)
	}
	if err := config.RestrictDirACL(filepath.Dir(s.path)); err != nil {
		return fmt.Errorf("trust: permissions: %w", err)
	}
	f, err := os.CreateTemp(filepath.Dir(s.path), ".trusted-senders-*")
	if err != nil {
		return fmt.Errorf("trust: create: %w", err)
	}
	temp := f.Name()
	defer os.Remove(temp)
	defer f.Close()
	if err := f.Chmod(0o600); err != nil {
		return fmt.Errorf("trust: permissions: %w", err)
	}
	if err := config.RestrictFileACL(temp); err != nil {
		return fmt.Errorf("trust: permissions: %w", err)
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("trust: write: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("trust: sync: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("trust: close: %w", err)
	}
	if err := os.Rename(temp, s.path); err != nil {
		return fmt.Errorf("trust: replace: %w", err)
	}
	if err := os.Chmod(s.path, 0o600); err != nil {
		return fmt.Errorf("trust: permissions: %w", err)
	}
	if err := config.RestrictFileACL(s.path); err != nil {
		return fmt.Errorf("trust: permissions: %w", err)
	}
	return nil
}
