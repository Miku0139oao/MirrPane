package trust

// ValidFingerprint checks the canonical SHA-256 pairing-key identifier accepted
// by the trust control methods (trust.approve / trust.reject) and the persisted
// trust store.
func ValidFingerprint(fingerprint string) bool { return validFingerprint(fingerprint) }
