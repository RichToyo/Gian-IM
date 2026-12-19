// Package mysql implements the cloud store on MySQL 8.
package mysql

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"strings"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/store"
	driver "github.com/go-sql-driver/mysql"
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

// AskTx extends store.Tx until Ask commands enter the shared core API.
type AskTx interface {
	store.Tx
	PutAsk(c.Ask) error
	GetAsk(context.Context, string, string) (c.Ask, error)
}

var _ AskTx = (*transaction)(nil)

type transaction struct {
	reader
	tx  *sql.Tx
	ctx context.Context
}

// New borrows the server pool. Migration is always explicit.
func New(db *sql.DB) *Store { return &Store{reader{db}, db} }

func Open(dsn string) (*Store, error) {
	cfg, err := driver.ParseDSN(dsn)
	if err != nil || cfg.DBName == "" {
		return nil, errors.New("expected MySQL DSN with database")
	}
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return nil, err
	}
	return New(db), nil
}

// Close is for pools owned by Open.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Migrate(ctx context.Context) error {
	for _, stmt := range strings.Split(schema, ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	for _, col := range []struct {
		table, name, ddl string
	}{
		{"im_v2_conversations", "dm_key", "ALTER TABLE im_v2_conversations ADD COLUMN dm_key VARBINARY(512) NULL"},
		{"im_v2_conversations", "discoverable", "ALTER TABLE im_v2_conversations ADD COLUMN discoverable BOOLEAN NOT NULL DEFAULT FALSE"},
		{"im_v2_personal", "done", "ALTER TABLE im_v2_personal ADD COLUMN done BOOLEAN NOT NULL DEFAULT FALSE"},
	} {
		var count int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.COLUMNS
			WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND COLUMN_NAME = ?`, col.table, col.name).Scan(&count); err != nil {
			return err
		}
		if count == 0 {
			if _, err := s.db.ExecContext(ctx, col.ddl); err != nil {
				return err
			}
		}
	}
	for _, idx := range []struct {
		table, name, ddl string
	}{
		{"im_v2_conversations", "uq_im_v2_company_dm_key", "ALTER TABLE im_v2_conversations ADD UNIQUE KEY uq_im_v2_company_dm_key (company, dm_key)"},
		{"im_v2_conversations", "idx_im_v2_company_discoverable", "ALTER TABLE im_v2_conversations ADD INDEX idx_im_v2_company_discoverable (company, discoverable)"},
	} {
		var count int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.STATISTICS
			WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND INDEX_NAME = ?`, idx.table, idx.name).Scan(&count); err != nil {
			return err
		}
		if count == 0 {
			if _, err := s.db.ExecContext(ctx, idx.ddl); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) Update(ctx context.Context, fn func(store.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = run(ctx, tx, fn); err != nil {
		return err
	}
	return tx.Commit()
}

// Lock before the first snapshot read, including receipt lookup. This
// serializes writers across processes and orders sequences by commit.
func run(ctx context.Context, tx *sql.Tx, fn func(store.Tx) error) error {
	var seq int64
	if err := tx.QueryRowContext(ctx, "SELECT seq FROM im_v2_counter WHERE id=1 FOR UPDATE").Scan(&seq); err != nil {
		return err
	}
	return fn(&transaction{reader{tx}, tx, ctx})
}

func scopeHash(key string) []byte { h := sha256.Sum256([]byte(key)); return h[:] }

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
	err := t.tx.QueryRowContext(t.ctx, "SELECT digest,result FROM im_v2_receipts WHERE scope_hash=?", scopeHash(key)).Scan(&r.Digest, &r.ResultID)
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	return r, err == nil, err
}

func (t *transaction) Record(key string, r store.Receipt) error {
	return t.exec("INSERT INTO im_v2_receipts VALUES(?,?,?)", scopeHash(key), r.Digest, r.ResultID)
}

func (t *transaction) ReserveSeq() (int64, error) {
	var seq int64
	if err := t.exec("UPDATE im_v2_counter SET seq=seq+1 WHERE id=1"); err != nil {
		return 0, err
	}
	err := t.tx.QueryRowContext(t.ctx, "SELECT seq FROM im_v2_counter WHERE id=1").Scan(&seq)
	return seq, err
}

func (t *transaction) Append(e c.Event) error {
	return t.write(e, "INSERT INTO im_v2_events VALUES(?,?,?)", e.Seq, e.CompanyID)
}

func (s reader) LatestSeq(ctx context.Context, company string) (int64, error) {
	var seq int64
	err := s.q.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq),0) FROM im_v2_events WHERE company=?", company).Scan(&seq)
	return seq, err
}

func (s reader) ListEvents(ctx context.Context, company string, after int64, limit int) ([]c.Event, error) {
	if limit <= 0 || after < 0 {
		return nil, &c.Error{Code: c.Invalid, Message: "invalid event page"}
	}
	return list[c.Event](ctx, s, "SELECT data FROM im_v2_events WHERE company=? AND seq>? ORDER BY seq LIMIT ?", company, after, limit)
}
