package signature

import (
	"errors"
	"testing"
	"time"
)

func TestSignAndVerify(t *testing.T) {
	const secret = "whsec_test_secret_1234"
	body := []byte(`{"order_id":42}`)
	now := time.Unix(1_763_550_000, 0)
	header := Sign(secret, now.Unix(), body)

	tests := []struct {
		name    string
		secret  string
		header  string
		body    []byte
		now     time.Time
		wantErr error
	}{
		{"valid", secret, header, body, now, nil},
		{"valid within tolerance", secret, header, body, now.Add(4 * time.Minute), nil},
		{"tampered body", secret, header, []byte(`{"order_id":43}`), now, ErrMismatch},
		{"wrong secret", "whsec_other_secret_99", header, body, now, ErrMismatch},
		{"too old", secret, header, body, now.Add(6 * time.Minute), ErrExpired},
		{"from the future", secret, header, body, now.Add(-6 * time.Minute), ErrExpired},
		{"empty header", secret, "", body, now, ErrMalformed},
		{"missing timestamp", secret, "v1=abc", body, now, ErrMalformed},
		{"missing signature", secret, "t=1763550000", body, now, ErrMalformed},
		{"bad timestamp", secret, "t=soon,v1=abc", body, now, ErrMalformed},
		{"second signature matches", secret, "t=1763550000,v1=deadbeef," + header[len("t=1763550000,"):], body, now, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Verify(tt.secret, tt.header, tt.body, 5*time.Minute, tt.now)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Verify() error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestSignIsDeterministic(t *testing.T) {
	a := Sign("secret", 100, []byte("body"))
	b := Sign("secret", 100, []byte("body"))
	if a != b {
		t.Fatalf("Sign is not deterministic: %q != %q", a, b)
	}
	if c := Sign("secret", 101, []byte("body")); c == a {
		t.Fatal("changing the timestamp did not change the signature")
	}
}
