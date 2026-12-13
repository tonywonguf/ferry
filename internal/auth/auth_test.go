package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"
)

var (
	secret = []byte("test-secret")
	now    = time.Unix(1_700_000_000, 0)
)

func macSign(signing string, secret []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(signing))
	return enc.EncodeToString(mac.Sum(nil))
}

// raw builds a correctly signed token from literal header and payload text.
func raw(header, payload string, secret []byte) string {
	return signedRaw(header, enc.EncodeToString([]byte(payload)), secret)
}

// signedRaw takes an already encoded payload segment.
func signedRaw(header, payloadSeg string, secret []byte) string {
	signing := enc.EncodeToString([]byte(header)) + "." + payloadSeg
	return signing + "." + macSign(signing, secret)
}

func TestVerify(t *testing.T) {
	n := float64(now.Unix())
	tests := []struct {
		name  string
		token string
		want  error
		sub   string
	}{
		{"valid", SignHS256(map[string]any{"sub": "alice", "exp": n + 60}, secret), nil, "alice"},
		{"valid no exp", SignHS256(map[string]any{"sub": "bob"}, secret), nil, "bob"},
		{"expired", SignHS256(map[string]any{"sub": "a", "exp": n - 60}, secret), ErrExpired, ""},
		{"expired within leeway", SignHS256(map[string]any{"exp": n - 3}, secret), nil, ""},
		{"expired at leeway edge", SignHS256(map[string]any{"exp": n - 5}, secret), nil, ""},
		{"expired just past leeway", SignHS256(map[string]any{"exp": n - 6}, secret), ErrExpired, ""},
		{"not yet valid", SignHS256(map[string]any{"nbf": n + 60}, secret), ErrNotYetValid, ""},
		{"nbf within leeway", SignHS256(map[string]any{"nbf": n + 3}, secret), nil, ""},
		{"nbf just past leeway", SignHS256(map[string]any{"nbf": n + 6}, secret), ErrNotYetValid, ""},
		{"wrong secret", SignHS256(map[string]any{"sub": "a"}, []byte("other")), ErrSignature, ""},
		{"alg none", raw(`{"alg":"none"}`, `{"sub":"a"}`, nil), ErrAlg, ""},
		{"alg none empty sig", enc.EncodeToString([]byte(`{"alg":"none"}`)) + "." + enc.EncodeToString([]byte(`{"sub":"a"}`)) + ".", ErrAlg, ""},
		{"alg lowercase", raw(`{"alg":"hs256"}`, `{}`, secret), ErrAlg, ""},
		{"alg HS512", raw(`{"alg":"HS512"}`, `{}`, secret), ErrAlg, ""},
		{"alg RS256", raw(`{"alg":"RS256"}`, `{}`, secret), ErrAlg, ""},
		{"missing alg", raw(`{}`, `{}`, secret), ErrAlg, ""},
		{"empty", "", ErrMalformed, ""},
		{"two parts", "a.b", ErrMalformed, ""},
		{"four parts", "a.b.c.d", ErrMalformed, ""},
		{"bad header b64", "!!!.e30.AAAA", ErrMalformed, ""},
		{"header not json", raw(`nope`, `{}`, secret), ErrMalformed, ""},
		{"payload not json", raw(`{"alg":"HS256"}`, `nope`, secret), ErrMalformed, ""},
		{"bad sig b64", enc.EncodeToString([]byte(`{"alg":"HS256"}`)) + ".e30.!!!", ErrMalformed, ""},
		{"bad payload b64 signed", signedRaw(`{"alg":"HS256"}`, "!!!", secret), ErrMalformed, ""},
		{"exp wrong type", raw(`{"alg":"HS256"}`, `{"exp":"soon"}`, secret), ErrMalformed, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Verify(tc.token, secret, now, 5*time.Second)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if err == nil && c.Subject != tc.sub {
				t.Fatalf("sub = %q, want %q", c.Subject, tc.sub)
			}
		})
	}
}

func TestTamperedPayload(t *testing.T) {
	tok := SignHS256(map[string]any{"sub": "alice"}, secret)
	parts := strings.Split(tok, ".")
	parts[1] = enc.EncodeToString([]byte(`{"sub":"admin"}`))
	if _, err := Verify(strings.Join(parts, "."), secret, now, 0); !errors.Is(err, ErrSignature) {
		t.Fatalf("err = %v", err)
	}
}

func TestEmptySecret(t *testing.T) {
	tok := SignHS256(map[string]any{"sub": "a"}, nil)
	if _, err := Verify(tok, nil, now, 0); !errors.Is(err, ErrNoSecret) {
		t.Fatalf("err = %v", err)
	}
}

func TestClaimsTimes(t *testing.T) {
	tok := SignHS256(map[string]any{"exp": 1_700_000_100, "nbf": 1_699_999_900}, secret)
	c, err := Verify(tok, secret, now, 0)
	if err != nil {
		t.Fatal(err)
	}
	if c.Exp.Unix() != 1_700_000_100 || c.Nbf.Unix() != 1_699_999_900 {
		t.Fatalf("claims = %+v %+v", c.Exp, c.Nbf)
	}
}

func TestPolicyRequireExp(t *testing.T) {
	n := float64(now.Unix())
	strict := Policy{Leeway: 5 * time.Second, RequireExp: true}
	lax := Policy{Leeway: 5 * time.Second}
	noExp := SignHS256(map[string]any{"sub": "a"}, secret)
	withExp := SignHS256(map[string]any{"sub": "a", "exp": n + 60}, secret)
	expired := SignHS256(map[string]any{"sub": "a", "exp": n - 60}, secret)
	if _, err := strict.Verify(noExp, secret, now); !errors.Is(err, ErrNoExp) {
		t.Errorf("strict, no exp: err = %v, want ErrNoExp", err)
	}
	if c, err := strict.Verify(withExp, secret, now); err != nil || c.Subject != "a" {
		t.Errorf("strict, exp: %v %v", c, err)
	}
	if _, err := strict.Verify(expired, secret, now); !errors.Is(err, ErrExpired) {
		t.Errorf("strict, expired: err = %v", err)
	}
	if _, err := lax.Verify(noExp, secret, now); err != nil {
		t.Errorf("lax, no exp: err = %v", err)
	}
	// The signature is checked before the exp requirement: a forged token
	// without exp reports a bad signature, not a missing claim.
	forged := SignHS256(map[string]any{"sub": "a"}, []byte("other"))
	if _, err := strict.Verify(forged, secret, now); !errors.Is(err, ErrSignature) {
		t.Errorf("strict, forged: err = %v", err)
	}
}
