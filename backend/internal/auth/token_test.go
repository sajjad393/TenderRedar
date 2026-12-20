package auth

import (
	"errors"
	"strings"
	"testing"
	"time"
)

const testSecret = "0123456789abcdef0123456789abcdef"

func newTestIssuer(t *testing.T) *TokenIssuer {
	t.Helper()
	iss, err := NewTokenIssuer(testSecret, "tenderradar", 15*time.Minute)
	if err != nil {
		t.Fatalf("NewTokenIssuer: %v", err)
	}
	return iss
}

func TestIssueAndParse(t *testing.T) {
	iss := newTestIssuer(t)
	tok, err := iss.Issue("user-1", "reviewer")
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	claims, err := iss.Parse(tok)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if claims.Subject != "user-1" || claims.Role != "reviewer" {
		t.Fatalf("claims = %+v", claims)
	}
	if claims.Issuer != "tenderradar" || claims.ID == "" {
		t.Fatalf("missing issuer or jti: %+v", claims)
	}
}

func TestExpiredTokenRejected(t *testing.T) {
	iss := newTestIssuer(t)
	iss.now = func() time.Time { return time.Now().Add(-2 * time.Hour) }
	tok, err := iss.Issue("user-1", "user")
	if err != nil {
		t.Fatal(err)
	}
	iss.now = time.Now
	if _, err := iss.Parse(tok); !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("err = %v, want ErrTokenExpired", err)
	}
}

func TestWrongSecretRejected(t *testing.T) {
	iss := newTestIssuer(t)
	tok, _ := iss.Issue("user-1", "user")

	other, _ := NewTokenIssuer(strings.Repeat("z", 40), "tenderradar", time.Minute)
	if _, err := other.Parse(tok); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("err = %v, want ErrTokenInvalid", err)
	}
}

func TestWrongIssuerRejected(t *testing.T) {
	iss := newTestIssuer(t)
	tok, _ := iss.Issue("user-1", "user")

	other, _ := NewTokenIssuer(testSecret, "someone-else", time.Minute)
	if _, err := other.Parse(tok); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("err = %v, want ErrTokenInvalid", err)
	}
}

func TestAlgConfusionRejected(t *testing.T) {
	// "alg":"none" must never be accepted.
	unsigned := "eyJhbGciOiJub25lIiwidHlwIjoiSldUIn0.eyJzdWIiOiJ1c2VyLTEiLCJpc3MiOiJ0ZW5kZXJyYWRhciJ9."
	iss := newTestIssuer(t)
	if _, err := iss.Parse(unsigned); err == nil {
		t.Fatal("unsigned token was accepted")
	}
}

func TestShortSecretRejected(t *testing.T) {
	if _, err := NewTokenIssuer("too-short", "x", time.Minute); err == nil {
		t.Fatal("short secret accepted")
	}
}
