package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
)

func missing(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return &c.Error{Code: c.NotFound, Message: "record not found"}
	}
	return err
}

func one[T any](ctx context.Context, r reader, query string, args ...any) (T, error) {
	var v T
	var b []byte
	if err := r.q.QueryRowContext(ctx, query, args...).Scan(&b); err != nil {
		return v, missing(err)
	}
	err := json.Unmarshal(b, &v)
	return v, err
}

func list[T any](ctx context.Context, r reader, query string, args ...any) ([]T, error) {
	rows, err := r.q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		var v T
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(b, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (r reader) GetConversation(ctx context.Context, id string) (c.Conversation, error) {
	return one[c.Conversation](ctx, r, "SELECT data FROM im_v2_conversations WHERE id=?", id)
}

func (r reader) ListConversations(ctx context.Context, company string) ([]c.Conversation, error) {
	return list[c.Conversation](ctx, r, "SELECT data FROM im_v2_conversations WHERE company=? ORDER BY id", company)
}

func (r reader) GetMember(ctx context.Context, id, member string) (c.Member, error) {
	return one[c.Member](ctx, r, "SELECT data FROM im_v2_members WHERE conv=? AND id=?", id, member)
}

func (r reader) ListMembers(ctx context.Context, id string) ([]c.Member, error) {
	return list[c.Member](ctx, r, "SELECT data FROM im_v2_members WHERE conv=? ORDER BY id", id)
}

func (r reader) GetMessage(ctx context.Context, id, message string) (c.Message, error) {
	return one[c.Message](ctx, r, "SELECT data FROM im_v2_messages WHERE conv=? AND id=?", id, message)
}

func (r reader) ListMessages(ctx context.Context, id, root string) ([]c.Message, error) {
	if root == "" {
		return list[c.Message](ctx, r, mainQuery, id)
	}
	return list[c.Message](ctx, r, threadQuery, id, root, root)
}

func (r reader) ListPins(ctx context.Context, id string) ([]c.Pin, error) {
	return list[c.Pin](ctx, r, "SELECT data FROM im_v2_pins WHERE conv=? ORDER BY message", id)
}

func (r reader) ListSaved(ctx context.Context, id, member string) ([]c.SavedItem, error) {
	return list[c.SavedItem](ctx, r, "SELECT data FROM im_v2_personal WHERE conv=? AND member_id=? AND kind='saved' ORDER BY target", id, member)
}

func (r reader) ListDrafts(ctx context.Context, id, member string) ([]c.Draft, error) {
	return list[c.Draft](ctx, r, "SELECT data FROM im_v2_personal WHERE conv=? AND member_id=? AND kind='draft' ORDER BY target", id, member)
}

func (r reader) ListThreadFollows(ctx context.Context, id, member string) ([]c.ThreadFollow, error) {
	return list[c.ThreadFollow](ctx, r, "SELECT data FROM im_v2_personal WHERE conv=? AND member_id=? AND kind='follow' ORDER BY target", id, member)
}

func (r reader) GetReadCursor(ctx context.Context, id, member string) (c.ReadCursor, error) {
	v, err := r.GetThreadReadCursor(ctx, id, member, "")
	return c.ReadCursor{ConversationID: id, MemberID: member, Seq: v.Seq}, err
}

func (r reader) GetThreadReadCursor(ctx context.Context, id, member, root string) (c.ThreadReadCursor, error) {
	v := c.ThreadReadCursor{ConversationID: id, MemberID: member, RootID: root}
	err := r.q.QueryRowContext(ctx, "SELECT seq FROM im_v2_cursors WHERE conv=? AND member_id=? AND root=?", id, member, root).Scan(&v.Seq)
	return v, missing(err)
}

const mainQuery = "SELECT data FROM im_v2_messages WHERE conv=? AND (root_id IS NULL OR also_send=1) ORDER BY seq"
const threadQuery = "SELECT data FROM im_v2_messages WHERE conv=? AND (id=? OR root_id=?) ORDER BY seq"

func (r reader) GetAsk(ctx context.Context, id, ask string) (c.Ask, error) {
	return one[c.Ask](ctx, r, "SELECT data FROM im_v2_asks WHERE conv=? AND id=?", id, ask)
}
