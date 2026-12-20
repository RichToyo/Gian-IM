package webadmin

import (
	"strings"
	"testing"

	"github.com/RichToyo/Gian-IM/server/migrations"
)

func TestMigration006IsStandaloneAndAppendOnly(t *testing.T) {
	data, err := migrations.FS.ReadFile("006_admin.sql")
	if err != nil {
		t.Fatal(err)
	}
	schema := string(data)
	for _, required := range []string{
		"CREATE TABLE company_member_roles", "CREATE TABLE admin_invites",
		"CREATE TABLE admin_channel_companies", "CREATE TABLE admin_bot_external_channels",
		"CREATE TABLE company_admin_settings", "CREATE TABLE audit_logs",
		"code_hash", "max_uses", "pending", "audit_logs_no_update", "audit_logs_no_delete",
	} {
		if !strings.Contains(schema, required) {
			t.Errorf("migration 006 missing %q", required)
		}
	}
	for _, forbidden := range []string{"004_web_identity", "005_web_sessions", "web_sessions (", "web_identities ("} {
		if strings.Contains(schema, forbidden) {
			t.Errorf("migration 006 depends on later track schema %q", forbidden)
		}
	}
	if strings.Contains(strings.ToLower(schema), "plaintext") || strings.Contains(strings.ToLower(schema), "totp_secret") || strings.Contains(strings.ToLower(schema), "recovery_code") {
		t.Fatal("migration includes a plaintext secret column")
	}
}

func TestMigration010AlignsDesktopEnrollmentPurpose(t *testing.T) {
	data, err := migrations.FS.ReadFile("010_admin_invite_purpose.sql")
	if err != nil {
		t.Fatal(err)
	}
	sqlText := string(data)
	for _, required := range []string{
		"ALTER TABLE admin_invites",
		"'desktop_enroll'",
		"'desktop_enrollment'",
		"UPDATE admin_invites",
		"ENUM('web_register', 'desktop_enrollment')",
	} {
		if !strings.Contains(sqlText, required) {
			t.Errorf("migration 010 missing %q", required)
		}
	}
}

func TestMigration012AdminConsoleV1(t *testing.T) {
	data, err := migrations.FS.ReadFile("012_admin_console_v1.sql")
	if err != nil {
		t.Fatal(err)
	}
	sqlText := string(data)
	for _, required := range []string{
		"CREATE TABLE IF NOT EXISTS admin_apns_config",
		"p8_key_enc",
		"CREATE TABLE IF NOT EXISTS admin_apns_deliveries",
		"CREATE TABLE IF NOT EXISTS admin_conversation_flags",
		"is_test",
	} {
		if !strings.Contains(sqlText, required) {
			t.Errorf("migration 012 missing %q", required)
		}
	}
	if strings.Contains(strings.ToLower(sqlText), "plaintext") {
		t.Fatal("migration 012 includes a plaintext secret column")
	}
}

func TestMigration013IOSPushTokens(t *testing.T) {
	data, err := migrations.FS.ReadFile("013_ios_push_tokens.sql")
	if err != nil {
		t.Fatal(err)
	}
	sqlText := string(data)
	for _, required := range []string{
		"CREATE TABLE IF NOT EXISTS device_push_tokens",
		"device_id",
		"member_id",
		"platform",
		"token",
		"environment",
		"bundle_id",
		"updated_at",
		"PRIMARY KEY (device_id, environment)",
	} {
		if !strings.Contains(sqlText, required) {
			t.Errorf("migration 013 missing %q", required)
		}
	}
}
