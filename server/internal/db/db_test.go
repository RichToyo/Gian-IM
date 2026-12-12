package db

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RichToyo/Gian-IM/server/migrations"
)

func TestEmbeddedMigrationMatchesProtocolSchema(t *testing.T) {
	embedded, err := migrations.FS.ReadFile("001_init.sql")
	if err != nil {
		t.Fatalf("read embedded 001_init.sql: %v", err)
	}

	protoSchemaPath := filepath.Join("..", "..", "..", "protocol", "schema.sql")
	protoRaw, err := os.ReadFile(protoSchemaPath)
	if err != nil {
		t.Fatalf("read protocol/schema.sql: %v", err)
	}

	if string(embedded) != string(protoRaw) {
		t.Fatalf("server/migrations/001_init.sql diverges from protocol/schema.sql")
	}

	stmts := SplitSQLStatements(string(embedded))
	// Expect: 2 SET + 8 CREATE TABLE + 2 ALTER TABLE = 12 statements
	if len(stmts) != 12 {
		t.Fatalf("expected 12 SQL statements in 001_init.sql, got %d", len(stmts))
	}

	var createCount, alterCount int
	for _, s := range stmts {
		u := strings.ToUpper(strings.TrimSpace(s))
		if strings.HasPrefix(u, "CREATE TABLE") {
			createCount++
		}
		if strings.HasPrefix(u, "ALTER TABLE") {
			alterCount++
		}
	}
	if createCount != 8 || alterCount != 2 {
		t.Fatalf("expected 8 CREATE TABLE and 2 ALTER TABLE statements, got %d CREATE and %d ALTER", createCount, alterCount)
	}

	m2, err := migrations.FS.ReadFile("002_idempotency_keys.sql")
	if err != nil {
		t.Fatalf("read embedded 002_idempotency_keys.sql: %v", err)
	}
	m2Stmts := SplitSQLStatements(string(m2))
	if len(m2Stmts) != 1 || !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(m2Stmts[0])), "CREATE TABLE IDEMPOTENCY_KEYS") {
		t.Fatalf("expected 1 CREATE TABLE idempotency_keys statement in 002_idempotency_keys.sql, got %d", len(m2Stmts))
	}
}
