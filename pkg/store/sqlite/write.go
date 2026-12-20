package sqlite

import c "github.com/RichToyo/Gian-IM/pkg/contract"

func (t *transaction) InsertConversation(v c.Conversation) error {
	return t.write(v, "INSERT INTO conversations(id,company,dm_key,discoverable,data) VALUES(?,?,NULLIF(?,''),?,?)", v.ID, v.CompanyID, v.DMKey, v.Discoverable)
}

func (t *transaction) UpdateConversation(v c.Conversation) error {
	return t.write(v, "UPDATE conversations SET dm_key=NULLIF(?2,''), discoverable=?3, data=?4 WHERE id=?1", v.ID, v.DMKey, v.Discoverable)
}

func (t *transaction) DeleteConversation(id string) error {
	return t.exec("DELETE FROM conversations WHERE id=?", id)
}

func (t *transaction) PutMember(id string, m c.Member) error {
	return t.write(m, "INSERT INTO members VALUES(?,?,?) ON CONFLICT(conv,id) DO UPDATE SET data=excluded.data", id, m.Actor.ID)
}

func (t *transaction) RemoveMember(id, member string) error {
	return t.exec("DELETE FROM members WHERE conv=? AND id=?", id, member)
}

func (t *transaction) InsertMessage(m c.Message) error {
	m.ReplyCount = 0
	m.LastReplyAt = nil
	return t.write(m, "INSERT INTO messages VALUES(?,?,?,?,?,NULLIF(?,''),?,?)", m.ID, m.ConversationID, m.Sender.ID, m.ClientMsgID, m.Seq, m.RootID, m.AlsoSend)
}

func (t *transaction) UpdateMessage(m c.Message) error {
	m.ReplyCount = 0
	m.LastReplyAt = nil
	return t.write(m, "UPDATE messages SET data=?3 WHERE conv=?1 AND id=?2", m.ConversationID, m.ID)
}

func (t *transaction) SetPin(v c.Pin, on bool) error {
	if !on {
		return t.exec("DELETE FROM pins WHERE conv=? AND message=?", v.ConversationID, v.MessageID)
	}
	return t.write(v, "INSERT INTO pins VALUES(?,?,?) ON CONFLICT(conv,message) DO UPDATE SET data=excluded.data", v.ConversationID, v.MessageID)
}

func (t *transaction) Advance(v c.ThreadReadCursor) error {
	return t.exec("INSERT INTO cursors VALUES(?,?,?,?) ON CONFLICT(conv,member,root) DO UPDATE SET seq=MAX(seq,excluded.seq)", v.ConversationID, v.MemberID, v.RootID, v.Seq)
}

func (t *transaction) ThreadRoots(id string) ([]string, error) {
	rows, err := t.tx.QueryContext(t.ctx, "SELECT DISTINCT root_id FROM messages WHERE conv=? AND root_id IS NOT NULL ORDER BY root_id", id)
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
		return t.exec("DELETE FROM personal WHERE conv=? AND member=? AND kind=? AND target=?", id, member, kind, target)
	}
	return t.write(value, "INSERT INTO personal(conv,member,kind,target,done,data) VALUES(?,?,?,?,?,?) ON CONFLICT(conv,member,kind,target) DO UPDATE SET done=excluded.done, data=excluded.data", id, member, kind, target, done)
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
	return t.write(v, "INSERT INTO asks(conv,id,data) VALUES(?,?,?) ON CONFLICT(conv,id) DO UPDATE SET data=excluded.data", v.ConversationID, v.ID)
}
