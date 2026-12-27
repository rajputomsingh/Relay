package relay

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/rajputomsingh/relay/internal/security"
)

const testWebhookSecret = "0123456789abcdef0123456789abcdef"

// signWebhookAt signs body with a timestamp offset from now and returns the
// two header values. SignWebhookBody always uses the current time, so it
// cannot produce the expired and future requests these tests need.
func signWebhookAt(t *testing.T, body []byte, offset time.Duration) (timestamp, signature string) {
	t.Helper()
	signer, err := security.NewSigner(testWebhookSecret)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	ts := security.TimestampNow() + int64(offset/time.Second)
	return strconv.FormatInt(ts, 10), signer.SignBody(ts, body)
}

func TestVerifyWebhookSignatureFreshness(t *testing.T) {
	body := []byte(`{"event_id":"abc"}`)

	// The clock can tick between signing and verifying, which makes past
	// timestamps older and future ones closer. Cases near the five-minute
	// limit leave room for that so they cannot flake.
	tests := []struct {
		name    string
		offset  time.Duration
		wantErr error
	}{
		{"current", 0, nil},
		{"past, inside window", -290 * time.Second, nil},
		{"past, just outside window", -301 * time.Second, security.ErrStaleTimestamp},
		{"expired", -10 * time.Minute, security.ErrStaleTimestamp},
		{"future, inside window", 290 * time.Second, nil},
		{"future, outside window", 10 * time.Minute, security.ErrStaleTimestamp},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			timestamp, signature := signWebhookAt(t, body, tt.offset)
			err := VerifyWebhookSignature(
				testWebhookSecret, timestamp, signature, body, 5*time.Minute,
			)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("VerifyWebhookSignature() = %v; want %v", err, tt.wantErr)
			}
		})
	}
}

// An expired request is rejected whether it is resent unchanged or with a
// new timestamp. Duplicates inside the window are still accepted, so
// receivers must deduplicate them.
func TestVerifyWebhookSignatureRejectsExpiredRequestAndTimestampTampering(t *testing.T) {
	body := []byte(`{"event_id":"abc"}`)
	timestamp, signature := signWebhookAt(t, body, -10*time.Minute)

	// The signature itself is valid: a wide enough window accepts it. The
	// rejection below is therefore caused by the timestamp alone.
	if err := VerifyWebhookSignature(
		testWebhookSecret, timestamp, signature, body, time.Hour,
	); err != nil {
		t.Fatalf("captured request should carry a valid signature: %v", err)
	}

	if err := VerifyWebhookSignature(
		testWebhookSecret, timestamp, signature, body, 5*time.Minute,
	); !errors.Is(err, security.ErrStaleTimestamp) {
		t.Errorf("resent unchanged: got %v; want %v", err, security.ErrStaleTimestamp)
	}

	// The HMAC covers the timestamp, so replacing it breaks the signature.
	fresh := strconv.FormatInt(security.TimestampNow(), 10)
	if err := VerifyWebhookSignature(
		testWebhookSecret, fresh, signature, body, 5*time.Minute,
	); !errors.Is(err, security.ErrInvalidSignature) {
		t.Errorf("resent with new timestamp: got %v; want %v", err, security.ErrInvalidSignature)
	}
}

func TestVerifyWebhookSignatureRequiresPositiveMaxAge(t *testing.T) {
	body := []byte(`{"event_id":"abc"}`)
	timestamp, signature := signWebhookAt(t, body, 0)

	for _, maxAge := range []time.Duration{0, -time.Minute} {
		if err := VerifyWebhookSignature(
			testWebhookSecret, timestamp, signature, body, maxAge,
		); err == nil {
			t.Errorf("maxAge %s: expected an error, got nil", maxAge)
		}
	}
}
