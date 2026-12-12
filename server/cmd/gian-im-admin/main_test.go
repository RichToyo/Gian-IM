package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/RichToyo/Gian-IM/server/internal/admin"
	"github.com/RichToyo/Gian-IM/server/internal/id"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/store"
)

func TestAdminCLIWorkflow(t *testing.T) {
	ctx := context.Background()
	st := store.NewMemoryStore()
	svc := admin.NewService(st, nil)

	// 1. Mint enrollment code via CLI (--json)
	var buf bytes.Buffer
	if err := runCLI(ctx, []string{"enroll", "create", "--new-human", "--handle", "alice", "--name", "Alice Chen", "--ttl", "15m", "--json"}, &buf, svc); err != nil {
		t.Fatalf("enroll create failed: %v", err)
	}
	var created struct {
		CodeID         string `json:"code_id"`
		EnrollmentCode string `json:"enrollment_code"`
		Mode           string `json:"mode"`
	}
	if err := json.Unmarshal(buf.Bytes(), &created); err != nil {
		t.Fatalf("decode JSON output: %v (raw=%q)", err, buf.String())
	}
	if !strings.HasPrefix(created.CodeID, "enr_") || !strings.HasPrefix(created.EnrollmentCode, "GIAN-") {
		t.Fatalf("unexpected CLI output: %+v", created)
	}

	// Enroll a device using the CLI-minted code
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	enrolled, err := st.EnrollDevice(ctx, store.EnrollInput{
		CodeHash:    id.HashEnrollmentCode(created.EnrollmentCode),
		PublicKey:   base64.RawURLEncoding.EncodeToString(pub),
		DeviceLabel: "Mac mini",
		Platform:    model.DevicePlatformMacOS,
	})
	if err != nil {
		t.Fatalf("enroll device: %v", err)
	}

	// 2. Mint second-device code & revoke it via CLI
	buf.Reset()
	if err := runCLI(ctx, []string{"enroll", "create", "--member", enrolled.Member.ID, "--json"}, &buf, svc); err != nil {
		t.Fatalf("enroll create --member failed: %v", err)
	}
	var second struct {
		CodeID string `json:"code_id"`
	}
	_ = json.Unmarshal(buf.Bytes(), &second)

	buf.Reset()
	if err := runCLI(ctx, []string{"enroll", "list"}, &buf, svc); err != nil {
		t.Fatalf("enroll list failed: %v", err)
	}
	if !strings.Contains(buf.String(), created.CodeID) || !strings.Contains(buf.String(), second.CodeID) {
		t.Fatalf("enroll list missing expected IDs: %s", buf.String())
	}

	buf.Reset()
	if err := runCLI(ctx, []string{"enroll", "revoke", second.CodeID}, &buf, svc); err != nil {
		t.Fatalf("enroll revoke failed: %v", err)
	}

	// 3. List & revoke device via CLI
	buf.Reset()
	if err := runCLI(ctx, []string{"devices", "list", "--member", enrolled.Member.ID}, &buf, svc); err != nil {
		t.Fatalf("devices list failed: %v", err)
	}
	if !strings.Contains(buf.String(), enrolled.Device.ID) {
		t.Fatalf("devices list missing device ID: %s", buf.String())
	}

	buf.Reset()
	if err := runCLI(ctx, []string{"devices", "revoke", enrolled.Device.ID}, &buf, svc); err != nil {
		t.Fatalf("devices revoke failed: %v", err)
	}

	// 4. List & offboard member via CLI
	buf.Reset()
	if err := runCLI(ctx, []string{"members", "list"}, &buf, svc); err != nil {
		t.Fatalf("members list failed: %v", err)
	}
	if !strings.Contains(buf.String(), enrolled.Member.ID) {
		t.Fatalf("members list missing member ID: %s", buf.String())
	}

	buf.Reset()
	if err := runCLI(ctx, []string{"members", "offboard", enrolled.Member.ID}, &buf, svc); err != nil {
		t.Fatalf("members offboard failed: %v", err)
	}

	// 5. hash-password helper
	buf.Reset()
	if err := runCLI(ctx, []string{"hash-password", "--password", "my-secret"}, &buf, nil); err != nil {
		t.Fatalf("hash-password failed: %v", err)
	}
	if !strings.HasPrefix(strings.TrimSpace(buf.String()), "$argon2id$") {
		t.Fatalf("expected argon2id hash, got %q", buf.String())
	}
}
