// Package sqlitequeue provides a durable FIFO. Use one file per account and server.
package sqlitequeue

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
	"github.com/RichToyo/Gian-IM/pkg/sdk"
	_ "github.com/mattn/go-sqlite3"
)

type Queue struct{ db *sql.DB }

var _ sdk.OfflineQueue = (*Queue)(nil)

func Open(path string) (*Queue, error) {
	if path == "" || strings.Contains(path, "?") {
		return nil, errors.New("expected SQLite filename")
	}
	db, err := sql.Open("sqlite3", path+"?_txlock=immediate&_busy_timeout=5000")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS im_v2_outbox(
 position INTEGER PRIMARY KEY AUTOINCREMENT,
 conversation TEXT NOT NULL, client_id TEXT NOT NULL, command BLOB NOT NULL,
 failure BLOB, UNIQUE(conversation,client_id));
 CREATE INDEX IF NOT EXISTS im_v2_pending ON im_v2_outbox(position) WHERE failure IS NULL;`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Queue{db}, nil
}

func (q *Queue) Close() error { return q.db.Close() }

func (q *Queue) Enqueue(ctx context.Context, cmd c.SendMessageCmd) error {
	if strings.TrimSpace(cmd.ClientMsgID) == "" || cmd.ConversationID == "" {
		return &c.Error{Code: c.Invalid, Message: "missing pending send ID"}
	}
	b, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var old, failed []byte
	err = tx.QueryRowContext(ctx, "SELECT command,failure FROM im_v2_outbox WHERE conversation=? AND client_id=?", cmd.ConversationID, cmd.ClientMsgID).Scan(&old, &failed)
	if err == nil {
		if failed != nil || !bytes.Equal(b, old) {
			return &c.Error{Code: c.Conflict, Message: "client message ID already used"}
		}
		return sdk.ErrAlreadyPending
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO im_v2_outbox(conversation,client_id,command) VALUES(?,?,?)", cmd.ConversationID, cmd.ClientMsgID, b); err != nil {
		return err
	}
	return tx.Commit()
}

const first = "SELECT position FROM im_v2_outbox WHERE failure IS NULL ORDER BY position LIMIT 1"

func (q *Queue) Head(ctx context.Context) (cmd c.SendMessageCmd, ok bool, err error) {
	var data []byte
	err = q.db.QueryRowContext(ctx, "SELECT command FROM im_v2_outbox WHERE position=("+first+")").Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return cmd, false, nil
	}
	if err != nil {
		return cmd, false, err
	}
	err = json.Unmarshal(data, &cmd)
	return cmd, err == nil, err
}

func (q *Queue) Complete(ctx context.Context, id string, terminal *c.Error) error {
	const where = " WHERE position=(" + first + ") AND client_id=?"
	query := "DELETE FROM im_v2_outbox"
	args := []any{id}
	if terminal != nil {
		if terminal.Retryable() {
			return terminal
		}
		data, err := json.Marshal(terminal)
		if err != nil {
			return err
		}
		query = "UPDATE im_v2_outbox SET failure=?"
		args = []any{data, id}
	}
	res, err := q.db.ExecContext(ctx, query+where, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("pending head changed")
	}
	return nil
}

type Failure struct {
	Command c.SendMessageCmd
	Error   c.Error
}

func (q *Queue) Failures(ctx context.Context) ([]Failure, error) {
	rows, err := q.db.QueryContext(ctx, "SELECT command,failure FROM im_v2_outbox WHERE failure IS NOT NULL ORDER BY position")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Failure
	for rows.Next() {
		var cmd, reason []byte
		if err := rows.Scan(&cmd, &reason); err != nil {
			return nil, err
		}
		var f Failure
		if err := json.Unmarshal(cmd, &f.Command); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(reason, &f.Error); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
