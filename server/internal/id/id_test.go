package id

import (
	"strings"
	"testing"
)

func TestULIDPrefixesAndMonotonicity(t *testing.T) {
	prev := NewULID()
	if len(prev) != 26 {
		t.Fatalf("expected 26-char ULID, got %d (%q)", len(prev), prev)
	}
	for i := 0; i < 1000; i++ {
		cur := NewULID()
		if len(cur) != 26 {
			t.Fatalf("unexpected ULID length: %d", len(cur))
		}
		if cur <= prev {
			t.Fatalf("ULID not strictly monotonic: prev=%s cur=%s", prev, cur)
		}
		prev = cur
	}

	if !strings.HasPrefix(NewMemberID(), "mem_") ||
		!strings.HasPrefix(NewDeviceID(), "dev_") ||
		!strings.HasPrefix(NewEnrollmentCodeID(), "enr_") ||
		!strings.HasPrefix(NewConversationID(), "conv_") ||
		!strings.HasPrefix(NewMessageID(), "msg_") ||
		!strings.HasPrefix(NewEventID(), "evt_") {
		t.Fatal("unexpected entity ID prefix")
	}
}

func TestEnrollmentCodeGenerationAndNormalization(t *testing.T) {
	code, err := NewEnrollmentCode()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(code, "GIAN-") || len(code) != 19 {
		t.Fatalf("unexpected code format: %q", code)
	}
	h1 := HashEnrollmentCode(code)
	h2 := HashEnrollmentCode("  " + strings.ToLower(code) + "\n")
	if h1 != h2 || len(h1) != 64 {
		t.Fatalf("code normalization/hashing mismatch: %q vs %q", h1, h2)
	}
}
