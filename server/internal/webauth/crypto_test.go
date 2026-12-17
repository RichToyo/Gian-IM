package webauth

import (
	"strings"
	"testing"
	"time"
)

func TestPasswordArgon2id(t *testing.T) {
	hash, err := HashPassword("a secure password")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=65536,t=3,p=2$") {
		t.Fatalf("unexpected parameters: %s", hash)
	}
	if !VerifyPassword(hash, "a secure password") {
		t.Fatal("valid password rejected")
	}
	if VerifyPassword(hash, "a wrong password") {
		t.Fatal("wrong password accepted")
	}
	if VerifyPassword("not-a-hash", "a secure password") {
		t.Fatal("malformed hash accepted")
	}
	if _, err := HashPassword("too short"); err == nil {
		t.Fatal("short password accepted")
	}
}

func TestTOTPRFC6238AndWindow(t *testing.T) {
	// RFC 6238 SHA-1 test secret, reduced from eight digits to the V1 six digits.
	secret := base32NoPadding.EncodeToString([]byte("12345678901234567890"))
	code, err := TOTPCode(secret, time.Unix(59, 0))
	if err != nil {
		t.Fatal(err)
	}
	if code != "287082" {
		t.Fatalf("got %s, want RFC vector suffix 287082", code)
	}
	step, ok := MatchTOTP(secret, code, time.Unix(89, 0))
	if !ok || step != 1 {
		t.Fatalf("previous step rejected: step=%d ok=%v", step, ok)
	}
	if _, ok := MatchTOTP(secret, code, time.Unix(120, 0)); ok {
		t.Fatal("code outside +/-1 step accepted")
	}
	if _, ok := MatchTOTP(secret, "28708x", time.Unix(59, 0)); ok {
		t.Fatal("non-numeric code accepted")
	}
}

func TestRecoveryAndOpaqueTokens(t *testing.T) {
	codes, err := GenerateRecoveryCodes()
	if err != nil {
		t.Fatal(err)
	}
	if len(codes) != 10 {
		t.Fatalf("got %d codes", len(codes))
	}
	seen := map[string]bool{}
	for _, code := range codes {
		if len(code) != 11 || code[5] != '-' || seen[code] {
			t.Fatalf("invalid or duplicate code %q", code)
		}
		seen[code] = true
		if HashToken(NormalizeRecoveryCode(strings.ToLower(code))) != HashToken(NormalizeRecoveryCode(code)) {
			t.Fatal("normalization changed hash")
		}
	}
	a, err := NewOpaqueToken()
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewOpaqueToken()
	if err != nil {
		t.Fatal(err)
	}
	if len(a) < 43 || a == b {
		t.Fatal("opaque tokens are not independent CSPRNG values")
	}
}
