package model

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAll27ErrorCodes(t *testing.T) {
	expected := map[ErrorCode]int{
		CodeAuthMissingHeaders:         http.StatusUnauthorized,
		CodeAuthInvalidTimestamp:       http.StatusUnauthorized,
		CodeAuthTimestampSkew:          http.StatusUnauthorized,
		CodeAuthNonceReplay:            http.StatusUnauthorized,
		CodeAuthInvalidSignature:       http.StatusUnauthorized,
		CodeAuthDeviceRevoked:          http.StatusUnauthorized,
		CodeAuthMemberOffboarded:       http.StatusForbidden,
		CodeEnrollmentCodeInvalid:      http.StatusUnauthorized,
		CodeEnrollmentCodeExpired:      http.StatusGone,
		CodeEnrollmentCodeConsumed:     http.StatusConflict,
		CodePublicKeyAlreadyRegistered: http.StatusConflict,
		CodeForbidden:                  http.StatusForbidden,
		CodeNotConversationMember:      http.StatusForbidden,
		CodeBotNotFound:                http.StatusNotFound,
		CodeBotHostMismatch:            http.StatusForbidden,
		CodeBotOffboarded:              http.StatusForbidden,
		CodeInvalidArgument:            http.StatusBadRequest,
		CodePayloadTooLarge:            http.StatusRequestEntityTooLarge,
		CodeNotFound:                   http.StatusNotFound,
		CodeHandleAlreadyTaken:         http.StatusConflict,
		CodeConflict:                   http.StatusConflict,
		CodeIdempotencyConflict:        http.StatusConflict,
		CodeDMMutationNotAllowed:       http.StatusConflict,
		CodeMemberOffboarded:           http.StatusConflict,
		CodeRateLimited:                http.StatusTooManyRequests,
		CodeInternalError:              http.StatusInternalServerError,
		CodeServiceUnavailable:         http.StatusServiceUnavailable,
	}

	if len(AllErrorCodes) != 27 {
		t.Fatalf("expected exactly 27 error codes, got %d", len(AllErrorCodes))
	}
	for code, wantStatus := range expected {
		if got := code.HTTPStatus(); got != wantStatus {
			t.Errorf("code %s: want HTTP %d, got %d", code, wantStatus, got)
		}
	}
}

func TestValidationAndTimestampFormatting(t *testing.T) {
	if err := ValidateHandle("alice"); err != nil {
		t.Fatalf("valid handle rejected: %v", err)
	}
	if err := ValidateHandle("reviewer-bot.v1_0"); err != nil {
		t.Fatalf("valid handle rejected: %v", err)
	}
	if err := ValidateHandle("Alice"); err == nil {
		t.Fatalf("uppercase handle should fail")
	}
	if err := ValidateHandle("a"); err == nil {
		t.Fatalf("1-char handle should fail")
	}

	if err := ValidateMessageBody(strings.Repeat("a", MaxMessageBodyBytes)); err != nil {
		t.Fatalf("exact 32768-byte body should succeed: %v", err)
	}
	err := ValidateMessageBody(strings.Repeat("a", MaxMessageBodyBytes+1))
	ae, ok := AsAppError(err)
	if !ok || ae.Code != CodePayloadTooLarge {
		t.Fatalf("expected PAYLOAD_TOO_LARGE for 32769 bytes, got %v", err)
	}

	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64.RawURLEncoding.EncodeToString(pub)
	if _, err := ValidatePublicKey(encoded); err != nil {
		t.Fatalf("valid ed25519 key rejected: %v", err)
	}
	if _, err := ValidatePublicKey("too-short"); err == nil {
		t.Fatalf("invalid key should fail")
	}

	ts := NewTimestamp(time.Date(2026, 12, 12, 8, 54, 38, 123456789, time.UTC))
	raw, err := json.Marshal(ts)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `"2026-12-12T08:54:38.123Z"` {
		t.Fatalf("unexpected timestamp wire format: %s", raw)
	}
}
