package attachments

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

type MySQLRepository struct{ db *sql.DB }

func NewMySQLRepository(db *sql.DB) *MySQLRepository { return &MySQLRepository{db: db} }

func (r *MySQLRepository) IsMember(ctx context.Context, conversationID, memberID string) (bool, error) {
	var one int
	err := r.db.QueryRowContext(ctx, "SELECT 1 FROM conversation_members WHERE conversation_id = ? AND member_id = ?", conversationID, memberID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (r *MySQLRepository) Create(ctx context.Context, a Record) error {
	_, err := r.db.ExecContext(ctx, `INSERT INTO message_attachments
		(id, conversation_id, uploader_id, message_id, name, mime, size_bytes, created_at)
		VALUES (?, ?, ?, NULL, ?, ?, ?, ?)`, a.ID, a.ConversationID, a.UploaderID, a.Name, a.MIME, a.Size, a.CreatedAt)
	return err
}

func (r *MySQLRepository) Get(ctx context.Context, conversationID, attachmentID string) (Record, error) {
	return scanRecord(r.db.QueryRowContext(ctx, `SELECT id, conversation_id, uploader_id, message_id, name, mime, size_bytes, created_at
		FROM message_attachments WHERE id = ? AND conversation_id = ?`, attachmentID, conversationID))
}

func (r *MySQLRepository) Bind(ctx context.Context, conversationID, uploaderID, messageID string, ids []string) ([]Record, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var exists int
	if err := tx.QueryRowContext(ctx, "SELECT 1 FROM messages WHERE id = ? AND conversation_id = ?", messageID, conversationID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	records := make([]Record, 0, len(ids))
	for _, id := range ids {
		if !validOpaqueID(id) {
			return nil, ErrNotFound
		}
		record, err := scanRecord(tx.QueryRowContext(ctx, `SELECT id, conversation_id, uploader_id, message_id, name, mime, size_bytes, created_at
			FROM message_attachments WHERE id = ? AND conversation_id = ? AND uploader_id = ? FOR UPDATE`, id, conversationID, uploaderID))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		if record.MessageID != nil && *record.MessageID != messageID {
			return nil, ErrConflict
		}
		if record.MessageID == nil {
			if _, err := tx.ExecContext(ctx, "UPDATE message_attachments SET message_id = ? WHERE id = ? AND message_id IS NULL", messageID, id); err != nil {
				return nil, err
			}
			record.MessageID = &messageID
		}
		records = append(records, record)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return records, nil
}

func (r *MySQLRepository) ListForMessage(ctx context.Context, messageID string) ([]Record, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id, conversation_id, uploader_id, message_id, name, mime, size_bytes, created_at
		FROM message_attachments WHERE message_id = ? ORDER BY created_at, id`, messageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Record{}
	for rows.Next() {
		record, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, record)
	}
	return out, rows.Err()
}

func (r *MySQLRepository) DeleteOrphans(ctx context.Context, before time.Time) ([]string, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT id FROM message_attachments WHERE message_id IS NULL AND created_at < ? FOR UPDATE", before)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(ids) > 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
		args := make([]any, len(ids))
		for i := range ids {
			args[i] = ids[i]
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM message_attachments WHERE message_id IS NULL AND id IN ("+placeholders+")", args...); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

type scanner interface{ Scan(...any) error }

func scanRecord(row scanner) (Record, error) {
	var a Record
	var messageID sql.NullString
	if err := row.Scan(&a.ID, &a.ConversationID, &a.UploaderID, &messageID, &a.Name, &a.MIME, &a.Size, &a.CreatedAt); err != nil {
		return Record{}, err
	}
	if messageID.Valid {
		a.MessageID = &messageID.String
	}
	return a, nil
}
