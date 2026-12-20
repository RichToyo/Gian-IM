package mysql

import (
	"encoding/json"

	c "github.com/RichToyo/Gian-IM/pkg/contract"
)

func (t *transaction) update(v any, query string, args ...any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return t.exec(query, append([]any{data}, args...)...)
}

func (t *transaction) InsertConversation(v c.Conversation) error {
	return t.write(v, "INSERT INTO im_v2_conversations(id,company,dm_key,discoverable,data) VALUES(?,?,NULLIF(?,''),?,?)", v.ID, v.CompanyID, v.DMKey, v.Discoverable)
}

func (t *transaction) UpdateConversation(v c.Conversation) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return t.exec("UPDATE im_v2_conversations SET dm_key=NULLIF(?,''), discoverable=?, data=? WHERE id=?", v.DMKey, v.Discoverable, data, v.ID)
}

func (t *transaction) DeleteConversation(id string) error {
	return t.exec("DELETE FROM im_v2_conversations WHERE id=?", id)
}

func (t *transaction) PutMember(id string, m c.Member) error {
	return t.write(m, "INSERT INTO im_v2_members VALUES(?,?,?) ON DUPLICATE KEY UPDATE data=VALUES(data)", id, m.Actor.ID)
}

func (t *transaction) RemoveMember(id, member string) error {
	return t.exec("DELETE FROM im_v2_members WHERE conv=? AND id=?", id, member)
}

func (t *transaction) InsertMessage(m c.Message) error {
	m.ReplyCount = 0
	m.LastReplyAt = nil
	return t.write(m, "INSERT INTO im_v2_messages VALUES(?,?,?,?,?,NULLIF(?,''),?,?)", m.ID, m.ConversationID, m.Sender.ID, m.ClientMsgID, m.Seq, m.RootID, m.AlsoSend)
}

func (t *transaction) UpdateMessage(m c.Message) error {
	m.ReplyCount = 0
	m.LastReplyAt = nil
	return t.update(m, "UPDATE im_v2_messages SET data=? WHERE conv=? AND id=?", m.ConversationID, m.ID)
}

func (t *transaction) SetPin(v c.Pin, on bool) error {
	if !on {
		return t.exec("DELETE FROM im_v2_pins WHERE conv=? AND message=?", v.ConversationID, v.MessageID)
	}
	return t.write(v, "INSERT INTO im_v2_pins VALUES(?,?,?) ON DUPLICATE KEY UPDATE data=VALUES(data)", v.ConversationID, v.MessageID)
}

func (t *transaction) Advance(v c.ThreadReadCursor) error {
	return t.exec("INSERT INTO im_v2_cursors VALUES(?,?,?,?) ON DUPLICATE KEY UPDATE seq=GREATEST(seq,VALUES(seq))", v.ConversationID, v.MemberID, v.RootID, v.Seq)
}

func (t *transaction) ThreadRoots(id string) ([]string, error) {
	rows, err := t.tx.QueryContext(t.ctx, "SELECT DISTINCT root_id FROM im_v2_messages WHERE conv=? AND root_id IS NOT NULL ORDER BY root_id", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var root string
		if err := rows.Scan(&root); err != nil {
			return nil, err
		}
		ids = append(ids, root)
	}
	return ids, rows.Err()
}

func (t *transaction) personal(id, member, kind, target string, done bool, value any, on bool) error {
	if !on {
		return t.exec("DELETE FROM im_v2_personal WHERE conv=? AND member_id=? AND kind=? AND target=?", id, member, kind, target)
	}
	return t.write(value, "INSERT INTO im_v2_personal(conv,member_id,kind,target,done,data) VALUES(?,?,?,?,?,?) ON DUPLICATE KEY UPDATE done=VALUES(done), data=VALUES(data)", id, member, kind, target, done)
}

func (t *transaction) SetSaved(v c.SavedItem, on bool) error {
	return t.personal(v.ConversationID, v.MemberID, "saved", v.MessageID, v.Done, v, on)
}

func (t *transaction) SaveDraft(v c.Draft) error {
	return t.personal(v.ConversationID, v.MemberID, "draft", v.RootID, false, v, v.Body != "")
}

func (t *transaction) SetThreadFollow(v c.ThreadFollow) error {
	return t.personal(v.ConversationID, v.MemberID, "follow", v.RootID, false, v, v.Following)
}

func (t *transaction) PutAsk(v c.Ask) error {
	return t.write(v, "INSERT INTO im_v2_asks(conv,id,data) VALUES(?,?,?) ON DUPLICATE KEY UPDATE data=VALUES(data)", v.ConversationID, v.ID)
}
