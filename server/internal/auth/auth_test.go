package auth

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/id"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/store"
)

func enrollTestDevice(t *testing.T, st store.Store) (string, string, ed25519.PrivateKey) {
	t.Helper()
	ctx := context.Background()
	handle := "alice"
	name := "Alice Chen"
	plain := "GIAN-TEST-AUTH-0001"
	_, err := st.CreateEnrollmentCode(ctx, store.CreateEnrollmentCodeInput{
		CodeHash:       id.HashEnrollmentCode(plain),
		Mode:           model.EnrollmentModeNewHuman,
		NewHandle:      &handle,
		NewDisplayName: &name,
		IssuedBy:       "test",
		ExpiresAt:      time.Now().UTC().Add(15 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	res, err := st.EnrollDevice(ctx, store.EnrollInput{
		CodeHash:    id.HashEnrollmentCode(plain),
		PublicKey:   base64.RawURLEncoding.EncodeToString(pub),
		DeviceLabel: "MacBook Pro",
		Platform:    model.DevicePlatformMacOS,
	})
	if err != nil {
		t.Fatal(err)
	}
	return res.Device.ID, res.Member.ID, priv
}

func TestVerifierAuthRules(t *testing.T) {
	st := store.NewMemoryStore()
	devID, memID, priv := enrollTestDevice(t, st)
	v := NewVerifier(st)

	fixedNow := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	v.SetClockForTest(func() time.Time { return fixedNow })

	// 1. Missing headers
	req := httptest.NewRequest(http.MethodGet, "/v1/me", nil)
	_, err := v.Authenticate(req)
	assertErrCode(t, err, model.CodeAuthMissingHeaders)

	// 2. Invalid timestamp
	req = httptest.NewRequest(http.MethodGet, "/v1/me", nil)
	req.Header.Set(HeaderDeviceID, devID)
	req.Header.Set(HeaderTimestamp, "not-a-number")
	req.Header.Set(HeaderNonce, "abcdefghijklmnop")
	req.Header.Set(HeaderSignature, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	_, err = v.Authenticate(req)
	assertErrCode(t, err, model.CodeAuthInvalidTimestamp)

	// 3. Clock skew > 60s
	req = httptest.NewRequest(http.MethodGet, "/v1/me", nil)
	_ = SignRequest(req, devID, priv, nil, fixedNow.Add(-61*time.Second))
	_, err = v.Authenticate(req)
	assertErrCode(t, err, model.CodeAuthTimestampSkew)
	if ae, _ := model.AsAppError(err); ae.Details["skew_seconds"] != int64(61) {
		t.Fatalf("expected skew_seconds=61, got %#v", ae.Details)
	}

	// 4. Invalid signature MUST NOT pollute nonce cache
	reuseNonce := "uniqueNonce1234567890"
	_, wrongPriv, _ := ed25519.GenerateKey(rand.Reader)
	req = httptest.NewRequest(http.MethodPost, "/v1/bots", bytes.NewReader([]byte(`{"a":1}`)))
	_ = SignRequestWithParams(req, devID, wrongPriv, []byte(`{"a":1}`), strconv.FormatInt(fixedNow.Unix(), 10), reuseNonce)
	_, err = v.Authenticate(req)
	assertErrCode(t, err, model.CodeAuthInvalidSignature)

	// Same nonce with valid signature must succeed!
	body := []byte(`{"a":1}`)
	req = httptest.NewRequest(http.MethodPost, "/v1/bots", bytes.NewReader(body))
	_ = SignRequestWithParams(req, devID, priv, body, strconv.FormatInt(fixedNow.Unix(), 10), reuseNonce)
	p, err := v.Authenticate(req)
	if err != nil {
		t.Fatalf("valid signature after failed attempt should succeed: %v", err)
	}
	if p.Device.ID != devID || p.Member.ID != memID {
		t.Fatalf("unexpected principal: %+v", p)
	}

	// 5. Replaying the same (device_id, nonce) must fail with AUTH_NONCE_REPLAY
	req = httptest.NewRequest(http.MethodPost, "/v1/bots", bytes.NewReader(body))
	_ = SignRequestWithParams(req, devID, priv, body, strconv.FormatInt(fixedNow.Unix(), 10), reuseNonce)
	_, err = v.Authenticate(req)
	assertErrCode(t, err, model.CodeAuthNonceReplay)

	// 6. Unknown device_id -> AUTH_INVALID_SIGNATURE
	req = httptest.NewRequest(http.MethodGet, "/v1/me", nil)
	_ = SignRequest(req, "dev_unknown_0000000000000000000000", priv, nil, fixedNow)
	_, err = v.Authenticate(req)
	assertErrCode(t, err, model.CodeAuthInvalidSignature)

	// 7. Revoked device -> AUTH_DEVICE_REVOKED
	if _, err := st.RevokeDevice(context.Background(), devID); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodGet, "/v1/me", nil)
	_ = SignRequest(req, devID, priv, nil, fixedNow)
	_, err = v.Authenticate(req)
	assertErrCode(t, err, model.CodeAuthDeviceRevoked)
}

func assertErrCode(t *testing.T, err error, want model.ErrorCode) {
	t.Helper()
	ae, ok := model.AsAppError(err)
	if !ok {
		t.Fatalf("expected AppError %s, got %v", want, err)
	}
	if ae.Code != want {
		t.Fatalf("expected error code %s, got %s (%s)", want, ae.Code, ae.Message)
	}
}
