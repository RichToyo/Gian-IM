package mysql

import (
	"context"
	"database/sql"
	"os"
	"reflect"
	"strings"
	"testing"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/store"
	"github.com/RichToyo/Gian-IM/pkg/store/storetest"
)

func TestOffline(t *testing.T) {
	if _, err := Open("user@tcp(localhost)/"); err == nil {
		t.Fatal("missing database")
	}
	db, err := Open("user@tcp(localhost:3306)/test?parseTime=true")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	n := 0
	for _, s := range strings.Split(schema, ";") {
		s = strings.TrimSpace(s)
		if s == "" || s == "INSERT INTO im_v2_counter VALUES(1,0) ON DUPLICATE KEY UPDATE id=1" {
			continue
		}
		if !strings.HasPrefix(s, "CREATE TABLE IF NOT EXISTS im_v2_") || !strings.HasSuffix(s, "ENGINE=InnoDB") {
			t.Fatal(s)
		}
		n++
	}
	if n != 10 || len(scopeHash("key")) != 32 {
		t.Fatal(n)
	}
	if !strings.Contains(mainQuery, "root_id IS NULL OR also_send=1") || strings.Count(threadQuery, "?") != 3 {
		t.Fatal("incorrect projection")
	}
}

// Savepoints keep each conformance case in its own rolled-back transaction.
// Use an empty disposable test database; schema creation persists.
type isolated struct {
	reader
	tx *sql.Tx
}

func (s isolated) Update(ctx context.Context, fn func(store.Tx) error) error {
	if _, err := s.tx.ExecContext(ctx, "SAVEPOINT operation"); err != nil {
		return err
	}
	if err := run(ctx, s.tx, fn); err != nil {
		if _, rollback := s.tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT operation"); rollback != nil {
			return rollback
		}
		return err
	}
	return nil
}

func TestMySQL(t *testing.T) {
	dsn := os.Getenv("GIAN_IM_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("GIAN_IM_TEST_MYSQL_DSN not set")
	}
	db, err := Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for range 2 {
		if err := db.Migrate(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	storetest.Run(t, func(t *testing.T) store.Store {
		tx, err := db.db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { tx.Rollback() })
		return isolated{reader{tx}, tx}
	})
	t.Run("ask", func(t *testing.T) {
		ctx := t.Context()
		err := db.Update(ctx, func(tx store.Tx) error {
			if err := tx.InsertConversation(c.Conversation{ID: "ask-test", CompanyID: "co"}); err != nil {
				return err
			}
			ask := c.Ask{ConversationID: "ask-test", ID: "a", Prompt: "test"}
			if err := tx.PutAsk(ask); err != nil {
				return err
			}
			got, err := tx.GetAsk(ctx, "ask-test", "a")
			if err != nil || !reflect.DeepEqual(got, ask) {
				t.Fatal(got, err)
			}
			return tx.DeleteConversation("ask-test")
		})
		if err != nil {
			t.Fatal(err)
		}
	})
	t.Run("idempotent upgrade from legacy im_v2 tables", func(t *testing.T) {
		ctx := t.Context()
		// Drop the new columns & indexes if present, then verify Migrate re-adds them cleanly and idempotently.
		for _, stmt := range []string{
			"ALTER TABLE im_v2_conversations DROP INDEX uq_im_v2_company_dm_key",
			"ALTER TABLE im_v2_conversations DROP INDEX idx_im_v2_company_discoverable",
			"ALTER TABLE im_v2_conversations DROP COLUMN dm_key",
			"ALTER TABLE im_v2_conversations DROP COLUMN discoverable",
			"ALTER TABLE im_v2_personal DROP COLUMN done",
		} {
			if _, err := db.db.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("simulate legacy schema (%s): %v", stmt, err)
			}
		}
		for range 2 {
			if err := db.Migrate(ctx); err != nil {
				t.Fatalf("upgrade Migrate failed: %v", err)
			}
		}
	})
}
