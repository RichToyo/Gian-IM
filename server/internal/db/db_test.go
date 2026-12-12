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
}
