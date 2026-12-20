package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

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

func (r reader) GetConversationByDMKey(ctx context.Context, companyID, dmKey string) (c.Conversation, error) {
	return one[c.Conversation](ctx, r, "SELECT data FROM im_v2_conversations WHERE company=? AND dm_key=?", companyID, dmKey)
}

func (r reader) ListConversations(ctx context.Context, company string) ([]c.Conversation, error) {
	return list[c.Conversation](ctx, r, "SELECT data FROM im_v2_conversations WHERE company=? ORDER BY id", company)
}

func (r reader) ListDiscoverableChannels(ctx context.Context, companyID, query string) ([]c.Conversation, error) {
	all, err := list[c.Conversation](ctx, r, "SELECT data FROM im_v2_conversations WHERE company=? AND discoverable=1 ORDER BY id", companyID)
	if err != nil {
		return nil, err
	}
	needle := strings.ToLower(strings.TrimSpace(query))
	out := []c.Conversation{}
	for _, v := range all {
		if v.Kind != c.Channel || v.Archived || !v.Discoverable {
			continue
		}
		if needle != "" && !strings.Contains(strings.ToLower(v.Name), needle) && !strings.Contains(strings.ToLower(v.Topic), needle) {
			continue
		}
		out = append(out, v)
	}
	return out, nil
}

func (r reader) GetMember(ctx context.Context, id, member string) (c.Member, error) {
	return one[c.Member](ctx, r, "SELECT data FROM im_v2_members WHERE conv=? AND id=?", id, member)
}

func (r reader) ListMembers(ctx context.Context, id string) ([]c.Member, error) {
	return list[c.Member](ctx, r, "SELECT data FROM im_v2_members WHERE conv=? ORDER BY id", id)
}

func (r reader) GetMessage(ctx context.Context, id, message string) (c.Message, error) {
	v, err := one[c.Message](ctx, r, "SELECT data FROM im_v2_messages WHERE conv=? AND id=?", id, message)
	if err != nil {
		return v, err
	}
	if v.RootID == "" {
		msgs := []c.Message{v}
		if err := r.attachReplySummaries(ctx, id, msgs); err != nil {
			return c.Message{}, err
		}
		v = msgs[0]
	}
	return v, nil
}

func (r reader) ListMessages(ctx context.Context, id, root string) ([]c.Message, error) {
	if root == "" {
		msgs, err := list[c.Message](ctx, r, mainQuery, id)
		if err != nil {
			return nil, err
		}
		if err := r.attachReplySummaries(ctx, id, msgs); err != nil {
			return nil, err
		}
		return msgs, nil
	}
	return list[c.Message](ctx, r, threadQuery, id, root, root)
}

type replySummary struct {
	count       int
	lastReplyAt time.Time
}

func (r reader) attachReplySummaries(ctx context.Context, convID string, msgs []c.Message) error {
	rootIDs := make([]string, 0, len(msgs))
	for i := range msgs {
		msgs[i].ReplyCount = 0
		msgs[i].LastReplyAt = nil
		if msgs[i].RootID == "" && msgs[i].ID != "" {
			rootIDs = append(rootIDs, msgs[i].ID)
		}
	}
	if len(rootIDs) == 0 {
		return nil
	}
	summaries := make(map[string]replySummary, len(rootIDs))
	const batchSize = 500
	for start := 0; start < len(rootIDs); start += batchSize {
		end := start + batchSize
		if end > len(rootIDs) {
			end = len(rootIDs)
		}
		batch := rootIDs[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
		args := make([]any, 0, 1+len(batch))
		args = append(args, convID)
		for _, rid := range batch {
			args = append(args, rid)
		}
		rows, err := r.q.QueryContext(ctx, `SELECT s.root_id, s.cnt, m.data
			FROM (
				SELECT root_id, COUNT(*) AS cnt, MAX(seq) AS max_seq
				FROM im_v2_messages
				WHERE conv = ? AND root_id IN (`+placeholders+`)
				  AND (JSON_EXTRACT(CONVERT(data USING utf8mb4), '$.deleted_at') IS NULL
				       OR JSON_TYPE(JSON_EXTRACT(CONVERT(data USING utf8mb4), '$.deleted_at')) = 'NULL')
				GROUP BY root_id
			) s
			JOIN im_v2_messages m ON m.seq = s.max_seq`, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var rid string
			var cnt int
			var raw []byte
			if err := rows.Scan(&rid, &cnt, &raw); err != nil {
				rows.Close()
				return err
			}
			var latest c.Message
			if err := json.Unmarshal(raw, &latest); err != nil {
				rows.Close()
				return err
			}
			summaries[rid] = replySummary{count: cnt, lastReplyAt: latest.CreatedAt}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}
	for i := range msgs {
		if msgs[i].RootID != "" {
			continue
		}
		if sum, ok := summaries[msgs[i].ID]; ok && sum.count > 0 {
			msgs[i].ReplyCount = sum.count
			t := sum.lastReplyAt
			msgs[i].LastReplyAt = &t
		}
	}
	return nil
}

func (r reader) SearchMessages(ctx context.Context, companyID, convID string, visibleActorIDs []string, query string, limit int) ([]c.Message, error) {
	needle := strings.ToLower(strings.TrimSpace(query))
	if needle == "" || len(visibleActorIDs) == 0 {
		return []c.Message{}, nil
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(visibleActorIDs)), ",")
	q := `SELECT m.data FROM im_v2_messages m
		JOIN im_v2_conversations c ON c.id = m.conv
		WHERE c.company = ?`
	args := make([]any, 0, 2+len(visibleActorIDs))
	args = append(args, companyID)
	if convID != "" {
		q += " AND m.conv = ?"
		args = append(args, convID)
	}
	q += ` AND EXISTS (SELECT 1 FROM im_v2_members mb WHERE mb.conv = m.conv AND mb.id IN (` + placeholders + `))
		ORDER BY m.seq DESC`
	for _, id := range visibleActorIDs {
		args = append(args, id)
	}
	rows, err := r.q.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []c.Message{}
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		var v c.Message
		if err := json.Unmarshal(b, &v); err != nil {
			return nil, err
		}
		if v.DeletedAt != nil {
			continue
		}
		if strings.Contains(strings.ToLower(v.Body), needle) {
			out = append(out, v)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, rows.Err()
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

func (r reader) ListPendingAsks(ctx context.Context, companyID, convID string, visibleActorIDs []string) ([]c.Ask, error) {
	if len(visibleActorIDs) == 0 {
		return []c.Ask{}, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(visibleActorIDs)), ",")
	q := `SELECT a.data FROM im_v2_asks a
		JOIN im_v2_conversations c ON c.id = a.conv
		WHERE c.company = ?`
	args := make([]any, 0, 2+len(visibleActorIDs))
	args = append(args, companyID)
	if convID != "" {
		q += " AND a.conv = ?"
		args = append(args, convID)
	}
	q += ` AND EXISTS (SELECT 1 FROM im_v2_members mb WHERE mb.conv = a.conv AND mb.id IN (` + placeholders + `))
		ORDER BY a.id`
	for _, id := range visibleActorIDs {
		args = append(args, id)
	}
	all, err := list[c.Ask](ctx, r, q, args...)
	if err != nil {
		return nil, err
	}
	out := []c.Ask{}
	for _, a := range all {
		if a.Status != c.AskStatusPending && a.Status != c.AskStatusAnswered {
			continue
		}
		if slices.Contains(visibleActorIDs, a.RecipientID) || (a.SourceMemberID != "" && slices.Contains(visibleActorIDs, a.SourceMemberID)) {
			out = append(out, a)
		}
	}
	return out, nil
}
