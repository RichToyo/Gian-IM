package reactions

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type MySQLRepository struct{ db *sql.DB }

func NewMySQLRepository(db *sql.DB) *MySQLRepository { return &MySQLRepository{db: db} }

func (r *MySQLRepository) MessageConversation(ctx context.Context, messageID string) (string, error) {
	var conversationID string
	err := r.db.QueryRowContext(ctx, "SELECT conversation_id FROM messages WHERE id = ?", messageID).Scan(&conversationID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return conversationID, err
}

func (r *MySQLRepository) IsActiveMember(ctx context.Context, conversationID, memberID string) (bool, error) {
	var one int
	err := r.db.QueryRowContext(ctx, `SELECT 1 FROM conversation_members cm
		JOIN members m ON m.id = cm.member_id
		WHERE cm.conversation_id = ? AND cm.member_id = ? AND m.status = 'active'`, conversationID, memberID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (r *MySQLRepository) Set(ctx context.Context, messageID, memberID, emoji string, on bool, at time.Time) error {
	var err error
	if on {
		_, err = r.db.ExecContext(ctx, `INSERT INTO message_reactions (message_id, member_id, emoji, created_at)
			VALUES (?, ?, ?, ?) ON DUPLICATE KEY UPDATE message_id = VALUES(message_id)`, messageID, memberID, emoji, at)
	} else {
		_, err = r.db.ExecContext(ctx, "DELETE FROM message_reactions WHERE message_id = ? AND member_id = ? AND emoji = ?", messageID, memberID, emoji)
	}
	return err
}

func (r *MySQLRepository) Aggregate(ctx context.Context, messageID, viewerID string) ([]Aggregate, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT emoji, member_id FROM message_reactions
		WHERE message_id = ? ORDER BY emoji, member_id`, messageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Aggregate{}
	index := map[string]int{}
	for rows.Next() {
		var emoji, memberID string
		if err := rows.Scan(&emoji, &memberID); err != nil {
			return nil, err
		}
		i, ok := index[emoji]
		if !ok {
			i = len(out)
			index[emoji] = i
			out = append(out, Aggregate{Emoji: emoji, MemberIDs: []string{}})
		}
		out[i].Count++
		out[i].MemberIDs = append(out[i].MemberIDs, memberID)
		out[i].Mine = out[i].Mine || memberID == viewerID
	}
	return out, rows.Err()
}
