// Package auth verifies HS256 JSON Web Tokens.
package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Errors returned by Verify.
var (
	ErrMalformed   = errors.New("auth: malformed token")
	ErrAlg         = errors.New("auth: unsupported algorithm")
	ErrSignature   = errors.New("auth: bad signature")
	ErrExpired     = errors.New("auth: token expired")
	ErrNotYetValid = errors.New("auth: token not yet valid")
	ErrNoSecret    = errors.New("auth: empty secret")
	ErrNoExp       = errors.New("auth: token has no exp claim")
)

// Policy holds the verification settings of a route.
type Policy struct {
	// Leeway widens the exp and nbf checks in both directions.
	Leeway time.Duration
	// RequireExp rejects tokens without an exp claim. A token without exp
	// never expires, so ferry requires exp by default.
	RequireExp bool
}

// Claims are the registered claims that ferry reads.
type Claims struct {
	Subject string
	Exp     *time.Time
	Nbf     *time.Time
}

type header struct {
	Alg string `json:"alg"`
}

type payload struct {
	Sub string   `json:"sub"`
	Exp *float64 `json:"exp"`
	Nbf *float64 `json:"nbf"`
}

var enc = base64.RawURLEncoding

// Verify checks token against secret at time now. leeway widens the exp and
// nbf checks in both directions. Only alg "HS256" is accepted. The claims
// exp and nbf are checked when present; exp is not required. Use
// Policy.Verify to require exp.
func Verify(token string, secret []byte, now time.Time, leeway time.Duration) (*Claims, error) {
	return Policy{Leeway: leeway}.Verify(token, secret, now)
}

// Verify checks token against secret at time now under the policy p.
func (p Policy) Verify(token string, secret []byte, now time.Time) (*Claims, error) {
	leeway := p.Leeway
	if len(secret) == 0 {
		return nil, ErrNoSecret
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, ErrMalformed
	}
	hb, err := enc.DecodeString(parts[0])
	if err != nil {
		return nil, ErrMalformed
	}
	var h header
	if err := json.Unmarshal(hb, &h); err != nil {
		return nil, ErrMalformed
	}
	if h.Alg != "HS256" {
		return nil, ErrAlg
	}
	sig, err := enc.DecodeString(parts[2])
	if err != nil {
		return nil, ErrMalformed
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return nil, ErrSignature
	}
	pb, err := enc.DecodeString(parts[1])
	if err != nil {
		return nil, ErrMalformed
	}
	var pl payload
	if err := json.Unmarshal(pb, &pl); err != nil {
		return nil, ErrMalformed
	}
	c := &Claims{Subject: pl.Sub}
	if pl.Exp == nil && p.RequireExp {
		return nil, ErrNoExp
	}
	if pl.Exp != nil {
		t := unix(*pl.Exp)
		c.Exp = &t
		if now.After(t.Add(leeway)) {
			return nil, ErrExpired
		}
	}
	if pl.Nbf != nil {
		t := unix(*pl.Nbf)
		c.Nbf = &t
		if now.Before(t.Add(-leeway)) {
			return nil, ErrNotYetValid
		}
	}
	return c, nil
}

func unix(f float64) time.Time {
	return time.Unix(0, int64(f*1e9))
}

// SignHS256 builds a signed token from a claims map. It is meant for tests and tools.
func SignHS256(claims map[string]any, secret []byte) string {
	hb, _ := json.Marshal(map[string]string{"alg": "HS256", "typ": "JWT"})
	pb, _ := json.Marshal(claims)
	signing := enc.EncodeToString(hb) + "." + enc.EncodeToString(pb)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(signing))
	return signing + "." + enc.EncodeToString(mac.Sum(nil))
}
