package auth

import (
	"errors"
	"strings"
	"testing"
)

func TestHashAndVerify(t *testing.T) {
	hash, err := HashPassword("correct horse battery", Argon2Params{}, cryptoRandFill)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if !strings.HasPrefix(hash, "$argon2id$v=19$") {
		t.Fatalf("hash is not a PHC argon2id string: %q", hash)
	}
	ok, err := VerifyPassword("correct horse battery", hash)
	if err != nil || !ok {
		t.Fatalf("VerifyPassword = %v, %v; want true, nil", ok, err)
	}
	ok, err = VerifyPassword("wrong password", hash)
	if err != nil {
		t.Fatalf("VerifyPassword(wrong): %v", err)
	}
	if ok {
		t.Fatal("wrong password verified")
	}
}

func TestHashesAreSalted(t *testing.T) {
	a, _ := HashPassword("same-password-twice", Argon2Params{}, cryptoRandFill)
	b, _ := HashPassword("same-password-twice", Argon2Params{}, cryptoRandFill)
	if a == b {
		t.Fatal("identical passwords produced identical hashes — salt is not random")
	}
}

func TestWeakPasswordRejected(t *testing.T) {
	_, err := HashPassword("short", Argon2Params{}, cryptoRandFill)
	if !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("err = %v, want ErrWeakPassword", err)
	}
}

func TestMalformedHashRejected(t *testing.T) {
	for _, bad := range []string{
		"", "plaintext", "$argon2i$v=19$m=65536,t=3,p=2$abc$def",
		"$argon2id$v=19$m=0,t=0,p=0$!!!$???", "$argon2id$v=99$m=65536,t=3,p=2$abc$def",
	} {
		if _, err := VerifyPassword("whatever", bad); err == nil {
			t.Errorf("VerifyPassword(%q) accepted a malformed hash", bad)
		}
	}
}

func TestNeedsRehash(t *testing.T) {
	weak := Argon2Params{Memory: 8 * 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32}
	hash, err := HashPassword("long-enough-password", weak, cryptoRandFill)
	if err != nil {
		t.Fatal(err)
	}
	if !NeedsRehash(hash, DefaultArgon2Params()) {
		t.Fatal("a hash weaker than policy should be flagged for rehash")
	}
	strong, _ := HashPassword("long-enough-password", DefaultArgon2Params(), cryptoRandFill)
	if NeedsRehash(strong, DefaultArgon2Params()) {
		t.Fatal("a current hash should not be flagged")
	}
}
