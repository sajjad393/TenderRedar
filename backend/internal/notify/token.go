package notify

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// TokenSigner mints and verifies unsubscribe tokens.
//
// The token has to work from an email client with no session, no cookie and no
// JavaScript, in a browser that has never visited the site — so it cannot be a
// database row keyed to a login. It is an HMAC over the preference id plus an
// expiry: verifiable by the server alone, unforgeable without the key, and
// revocable by rotating the key (every old link dies at once).
//
// Why not just the random `unsubscribe_token` column? Because a bearer string
// with no expiry is forever. A link that leaks in a forwarded email should stop
// working eventually; 400 days is long enough for a legitimate subscriber.
type TokenSigner struct {
	key []byte
	ttl time.Duration
	now func() time.Time
}

// ErrBadToken (declared in subscriber.go) is returned for any token that does
// not verify. The reason is deliberately not distinguished: an attacker learns
// nothing from "expired" versus "forged".

// NewTokenSigner builds a signer. An empty key disables the feature (used by
// tests that do not care), and every verification then fails closed.
func NewTokenSigner(key string, ttl time.Duration) *TokenSigner {
	if ttl <= 0 {
		ttl = 400 * 24 * time.Hour
	}
	return &TokenSigner{key: []byte(key), ttl: ttl, now: time.Now}
}

// Sign returns "<prefID>.<expiryUnix>.<mac>" in URL-safe base64.
func (t *TokenSigner) Sign(prefID string) (string, error) {
	if len(t.key) == 0 {
		return "", errors.New("no signing key configured")
	}
	if strings.TrimSpace(prefID) == "" {
		return "", errors.New("empty preference id")
	}
	exp := t.now().Add(t.ttl).Unix()
	payload := fmt.Sprintf("%s.%d", prefID, exp)
	mac := t.mac(payload)
	return base64.RawURLEncoding.EncodeToString([]byte(payload + "." + mac)), nil
}

// Verify checks the signature and expiry and returns the preference id.
func (t *TokenSigner) Verify(token string) (string, error) {
	if len(t.key) == 0 || token == "" {
		return "", ErrBadToken
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return "", ErrBadToken
	}
	parts := strings.Split(string(raw), ".")
	if len(parts) != 3 {
		return "", ErrBadToken
	}
	payload := parts[0] + "." + parts[1]

	// Constant-time compare: a byte-by-byte "==" here would leak the MAC one
	// character at a time to anyone willing to send a few thousand requests.
	if !hmac.Equal([]byte(parts[2]), []byte(t.mac(payload))) {
		return "", ErrBadToken
	}

	var exp int64
	if _, err := fmt.Sscanf(parts[1], "%d", &exp); err != nil {
		return "", ErrBadToken
	}
	if t.now().Unix() > exp {
		return "", ErrBadToken
	}
	return parts[0], nil
}

func (t *TokenSigner) mac(payload string) string {
	h := hmac.New(sha256.New, t.key)
	h.Write([]byte("unsubscribe:" + payload))
	return hex.EncodeToString(h.Sum(nil))
}
