// Package signature signs webhook requests and verifies them on the
// receiving side.
//
// The header looks like:
//
//	Hookrelay-Signature: t=1763550000,v1=5f2b...e9
//
// v1 is the hex HMAC-SHA256 of "<t>.<body>" keyed with the endpoint secret.
// Including the timestamp in the signed content means an attacker who
// captures a request cannot replay it later with a fresh timestamp.
package signature

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"
)

// Header is the HTTP header that carries the signature.
const Header = "Hookrelay-Signature"

var (
	ErrMalformed = errors.New("signature: malformed header")
	ErrExpired   = errors.New("signature: timestamp outside tolerance")
	ErrMismatch  = errors.New("signature: no matching signature")
)

// Sign returns the header value for body signed with secret at timestamp.
func Sign(secret string, timestamp int64, body []byte) string {
	return "t=" + strconv.FormatInt(timestamp, 10) + ",v1=" + compute(secret, timestamp, body)
}

// Verify checks header against body. It rejects requests whose timestamp is
// more than tolerance away from now. A header may carry several v1 values
// (for example while a secret is being rotated); any one matching is enough.
func Verify(secret, header string, body []byte, tolerance time.Duration, now time.Time) error {
	timestamp := int64(-1)
	var signatures []string
	for _, part := range strings.Split(header, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return ErrMalformed
		}
		switch key {
		case "t":
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil || n < 0 {
				return ErrMalformed
			}
			timestamp = n
		case "v1":
			signatures = append(signatures, value)
		}
	}
	if timestamp < 0 || len(signatures) == 0 {
		return ErrMalformed
	}

	age := now.Sub(time.Unix(timestamp, 0))
	if age > tolerance || age < -tolerance {
		return ErrExpired
	}

	want := []byte(compute(secret, timestamp, body))
	for _, sig := range signatures {
		// Constant-time comparison so response timing reveals nothing
		// about how many leading characters matched.
		if hmac.Equal([]byte(sig), want) {
			return nil
		}
	}
	return ErrMismatch
}

func compute(secret string, timestamp int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(timestamp, 10)))
	mac.Write([]byte{'.'})
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}
