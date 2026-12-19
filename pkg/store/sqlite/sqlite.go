// Package sqlite implements the local store. The driver requires CGO.
package sqlite

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"strings"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/store"
	_ "github.com/mattn/go-sqlite3"
)

//go:embed schema.sql
var schema string

type Store struct {
	reader
	db *sql.DB
}

var _ store.Store = (*Store)(nil)

type reader struct {
	q interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}
}
type transaction struct {
	reader
	tx  *sql.Tx
	ctx context.Context
}

// Open accepts a SQLite filename or :memory:, without DSN parameters.
func Open(path string) (*Store, error) {
	if path == "" || strings.Contains(path, "?") {
		return nil, errors.New("expected a SQLite filename")
	}
	db, err := sql.Open("sqlite3", path+"?_foreign_keys=on&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	// A single connection keeps :memory: reads on the writer's database.
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	if err = migrateSQLite(db); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{reader{db}, db}, nil
}

func migrateSQLite(db *sql.DB) error {
	for _, col := range []struct {
		table, name, ddl string
	}{
		{"conversations", "dm_key", "ALTER TABLE conversations ADD COLUMN dm_key TEXT"},
		{"conversations", "discoverable", "ALTER TABLE conversations ADD COLUMN discoverable INTEGER NOT NULL DEFAULT 0"},
		{"personal", "done", "ALTER TABLE personal ADD COLUMN done INTEGER NOT NULL DEFAULT 0"},
	} {
		has, err := hasSQLiteColumn(db, col.table, col.name)
		if err != nil {
			return err
		}
		if !has {
			if _, err := db.Exec(col.ddl); err != nil {
				return err
			}
		}
	}
	for _, idx := range []string{
		"CREATE UNIQUE INDEX IF NOT EXISTS company_dm_key ON conversations(company, dm_key) WHERE dm_key IS NOT NULL",
		"CREATE INDEX IF NOT EXISTS company_discoverable ON conversations(company, discoverable)",
	} {
		if _, err := db.Exec(idx); err != nil {
			return err
		}
	}
	return nil
}

func hasSQLiteColumn(db *sql.DB, table, column string) (bool, error) {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Update(ctx context.Context, fn func(store.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = fn(&transaction{reader{tx}, tx, ctx}); err != nil {
		return err
	}
	return tx.Commit()
}

func (t *transaction) exec(query string, args ...any) error {
	_, err := t.tx.ExecContext(t.ctx, query, args...)
	return err
}

func (t *transaction) write(value any, query string, args ...any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return t.exec(query, append(args, data)...)
}

func (t *transaction) Lookup(key string) (store.Receipt, bool, error) {
	var r store.Receipt
	err := t.tx.QueryRowContext(t.ctx, "SELECT digest,result FROM receipts WHERE key=?", key).Scan(&r.Digest, &r.ResultID)
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	return r, err == nil, err
}

func (t *transaction) Record(key string, r store.Receipt) error {
	return t.exec("INSERT INTO receipts VALUES(?,?,?)", key, r.Digest, r.ResultID)
}

func (t *transaction) ReserveSeq() (int64, error) {
	var seq int64
	err := t.tx.QueryRowContext(t.ctx, "UPDATE counter SET seq=seq+1 WHERE id=1 RETURNING seq").Scan(&seq)
	return seq, err
}

func (t *transaction) Append(e c.Event) error {
	return t.write(e, "INSERT INTO events VALUES(?,?,?)", e.Seq, e.CompanyID)
}

func (s *Store) LatestSeq(ctx context.Context, company string) (int64, error) {
	var seq int64
	err := s.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq),0) FROM events WHERE company=?", company).Scan(&seq)
	return seq, err
}

func (s *Store) ListEvents(ctx context.Context, company string, after int64, limit int) ([]c.Event, error) {
	if limit <= 0 || after < 0 {
		return nil, &c.Error{Code: c.Invalid, Message: "invalid event page"}
	}
	return list[c.Event](ctx, s.reader, "SELECT data FROM events WHERE company=? AND seq>? ORDER BY seq LIMIT ?", company, after, limit)
}
