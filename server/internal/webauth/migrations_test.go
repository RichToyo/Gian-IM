package webauth

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/RichToyo/Gian-IM/server/internal/db"
	"github.com/RichToyo/Gian-IM/server/migrations"
)

func TestWebMigrationsAreEmbeddedAndSplittable(t *testing.T) {
	for _, name := range []string{"004_web_identity.sql", "005_web_sessions.sql", "011_backfill_security_notice_events.sql"} {
		raw, err := fs.ReadFile(migrations.FS, name)
		if err != nil {
			t.Fatal(err)
		}
		statements := db.SplitSQLStatements(string(raw))
		if len(statements) < 3 {
			t.Fatalf("%s has only %d statements", name, len(statements))
		}
		for _, statement := range statements {
			if strings.TrimSpace(statement) == "" {
				t.Fatalf("%s contains an empty statement", name)
			}
		}
	}
}

func TestIdentityMigrationSecurityInvariants(t *testing.T) {
	raw, err := fs.ReadFile(migrations.FS, "004_web_identity.sql")
	if err != nil {
		t.Fatal(err)
	}
	sql := string(raw)
	for _, required := range []string{
		"CREATE TABLE web_companies", "UNIQUE KEY uq_web_companies_name",
		"CREATE TABLE web_identities", "password_hash", "totp_last_step", "must_rebind_totp",
		"CREATE TABLE web_recovery_codes", "consumed_at", "CREATE TABLE web_invites", "'web_registration'",
		"MODIFY sender_device_id VARCHAR(64) NULL", "ADD COLUMN kind", "ADD COLUMN data JSON",
	} {
		if !strings.Contains(sql, required) {
			t.Errorf("identity migration missing %q", required)
		}
	}
}

func TestSessionMigrationSecurityInvariants(t *testing.T) {
	raw, err := fs.ReadFile(migrations.FS, "005_web_sessions.sql")
	if err != nil {
		t.Fatal(err)
	}
	sql := string(raw)
	for _, required := range []string{
		"CREATE TABLE web_sessions", "token_hash", "UNIQUE KEY uq_web_sessions_token",
		"csrf_hash", "absolute_expires_at", "revoked_at", "CREATE TABLE web_login_failures", "CREATE TABLE web_clients",
	} {
		if !strings.Contains(sql, required) {
			t.Errorf("session migration missing %q", required)
		}
	}
	if strings.Contains(sql, "token VARCHAR") || strings.Contains(sql, "csrf_token") {
		t.Fatal("migration appears to persist plaintext bearer tokens")
	}
}
