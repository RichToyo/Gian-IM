package asks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/id"
	"github.com/RichToyo/Gian-IM/server/internal/model"
)

type MySQLStore struct{ db *sql.DB }

func NewMySQLStore(db *sql.DB) *MySQLStore { return &MySQLStore{db: db} }

const askColumns = `id, company_id, conversation_id, message_id, bot_member_id, host_device_id,
 target_member_id, source_host_label, question, description, options_json, allow_text, required_text,
 status, answer_id, answer_option, answer_text, answered_by, answered_at, expires_at, created_at, updated_at, acked_at`

type scanner interface{ Scan(...any) error }

func scanAsk(row scanner) (Ask, error) {
	var a Ask
	var hostLabel, description, answerID, option, text, answeredBy sql.NullString
	var answeredAt, ackedAt sql.NullTime
	var options []byte
	err := row.Scan(&a.ID, &a.CompanyID, &a.ConversationID, &a.MessageID, &a.BotMemberID, &a.HostDeviceID,
		&a.TargetMemberID, &hostLabel, &a.Question, &description, &options, &a.AllowText, &a.RequiredText,
		&a.Status, &answerID, &option, &text, &answeredBy, &answeredAt, &a.ExpiresAt, &a.CreatedAt, &a.UpdatedAt, &ackedAt)
	if err != nil {
		return Ask{}, err
	}
	if err := json.Unmarshal(options, &a.Options); err != nil {
		return Ask{}, fmt.Errorf("decode ask options: %w", err)
	}
	a.SourceHostLabel = nullString(hostLabel)
	a.Description = nullString(description)
	a.AnswerID = nullString(answerID)
	a.SelectedOptionID = nullString(option)
	a.AnswerText = nullString(text)
	a.AnsweredBy = nullString(answeredBy)
	a.AnsweredAt = nullTime(answeredAt)
	a.AckedAt = nullTime(ackedAt)
	return a, nil
}

func nullString(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	out := v.String
	return &out
}
func nullTime(v sql.NullTime) *time.Time {
	if !v.Valid {
		return nil
	}
	out := v.Time.UTC()
	return &out
}

func getAsk(ctx context.Context, tx *sql.Tx, companyID, askID string, lock bool) (Ask, error) {
	q := `SELECT ` + askColumns + ` FROM im_asks WHERE company_id = ? AND id = ?`
	if lock {
		q += ` FOR UPDATE`
	}
	a, err := scanAsk(tx.QueryRowContext(ctx, q, companyID, askID))
	if errors.Is(err, sql.ErrNoRows) {
		return Ask{}, ErrNotFound
	}
	return a, err
}

// GetByMessageID loads the im_asks record backing a kind='ask' message.
func (s *MySQLStore) GetByMessageID(ctx context.Context, messageID string) (Ask, error) {
	a, err := scanAsk(s.db.QueryRowContext(ctx, `SELECT `+askColumns+` FROM im_asks WHERE message_id = ?`, messageID))
	if errors.Is(err, sql.ErrNoRows) {
		return Ask{}, ErrNotFound
	}
	return a, err
}

func insertDomainEventTx(ctx context.Context, tx *sql.Tx, evType, convID string, actorID, affectedID *string, payloadObj any, now time.Time) (uint64, string, json.RawMessage, error) {
	payload, err := json.Marshal(payloadObj)
	if err != nil {
		return 0, "", nil, err
	}
	eventID := id.NewEventID()
	res, err := tx.ExecContext(ctx, `INSERT INTO events (event_id, type, conversation_id, actor_member_id, affected_member_id, payload, occurred_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, eventID, evType, convID, actorID, affectedID, payload, now)
	if err != nil {
		return 0, "", nil, err
	}
	var seq uint64
	if lastID, err := res.LastInsertId(); err == nil && lastID > 0 {
		seq = uint64(lastID)
	}
	return seq, eventID, payload, nil
}

func insertEvent(ctx context.Context, tx *sql.Tx, ask Ask, now time.Time) (*Event, error) {
	affected := ask.TargetMemberID
	seq, eventID, payload, err := insertDomainEventTx(ctx, tx, "ask.updated", ask.ConversationID, nil, &affected, map[string]any{"ask": ask}, now)
	if err != nil {
		return nil, err
	}
	return &Event{
		Seq:              seq,
		EventID:          eventID,
		Type:             "ask.updated",
		CompanyID:        ask.CompanyID,
		ConversationID:   ask.ConversationID,
		MessageID:        ask.MessageID,
		AffectedMemberID: &affected,
		Payload:          payload,
		Ask:              ask,
		CreatedAt:        now,
	}, nil
}

func rollback(tx *sql.Tx) { _ = tx.Rollback() }

func (s *MySQLStore) Publish(ctx context.Context, in PublishInput) (Ask, []Event, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Ask{}, nil, false, err
	}
	defer rollback(tx)
	existing, err := getAsk(ctx, tx, in.CompanyID, in.AskID, true)
	if err == nil {
		if existing.BotMemberID != in.SourceMemberID || existing.TargetMemberID != in.RecipientID || existing.HostDeviceID != in.HostDeviceID ||
			existing.Question != in.Question || !existing.ExpiresAt.Equal(in.ExpiresAt) || !reflect.DeepEqual(existing.Options, in.Options) {
			return Ask{}, nil, false, ErrConflict
		}
		return existing, nil, false, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return Ask{}, nil, false, err
	}
	var ownerID string
	err = tx.QueryRowContext(ctx, `SELECT owner_member_id FROM members WHERE id = ? AND kind = 'bot' AND host_device_id = ? AND status = 'active'`, in.SourceMemberID, in.HostDeviceID).Scan(&ownerID)
	if errors.Is(err, sql.ErrNoRows) || ownerID != in.RecipientID {
		return Ask{}, nil, false, ErrForbidden
	}
	if err != nil {
		return Ask{}, nil, false, err
	}
	var human int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM members WHERE id = ? AND kind = 'human' AND status = 'active'`, in.RecipientID).Scan(&human); err != nil || human != 1 {
		if err == nil {
			err = ErrNotFound
		}
		return Ask{}, nil, false, err
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	dmKey := in.RecipientID + ":" + in.SourceMemberID
	memberIDs := []string{in.RecipientID, in.SourceMemberID}
	if in.SourceMemberID < in.RecipientID {
		dmKey = in.SourceMemberID + ":" + in.RecipientID
		memberIDs = []string{in.SourceMemberID, in.RecipientID}
	}
	newConvID := id.NewConversationID()
	_, err = tx.ExecContext(ctx, `INSERT INTO conversations (id, kind, dm_key, created_by_member_id, created_at, updated_at)
		VALUES (?, 'dm', ?, ?, ?, ?) ON DUPLICATE KEY UPDATE id = id`, newConvID, dmKey, in.SourceMemberID, now, now)
	if err != nil {
		return Ask{}, nil, false, err
	}
	var conversationID string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM conversations WHERE dm_key = ?`, dmKey).Scan(&conversationID); err != nil {
		return Ask{}, nil, false, err
	}
	convCreated := conversationID == newConvID
	for _, memberID := range memberIDs {
		if _, err := tx.ExecContext(ctx, `INSERT IGNORE INTO conversation_members (conversation_id, member_id, added_by_member_id) VALUES (?, ?, ?)`, conversationID, memberID, in.SourceMemberID); err != nil {
			return Ask{}, nil, false, err
		}
	}
	messageID := id.NewMessageID()
	options, _ := json.Marshal(in.Options)
	if _, err := tx.ExecContext(ctx, `INSERT INTO messages (id, conversation_id, sender_member_id, sender_device_id, kind, client_msg_id, body, mentions, created_at)
		VALUES (?, ?, ?, ?, 'ask', ?, ?, '[]', ?)`, messageID, conversationID, in.SourceMemberID, in.HostDeviceID, in.AskID, in.Question, now); err != nil {
		return Ask{}, nil, false, err
	}
	ask := Ask{ID: in.AskID, CompanyID: in.CompanyID, ConversationID: conversationID, MessageID: messageID,
		BotMemberID: in.SourceMemberID, HostDeviceID: in.HostDeviceID, TargetMemberID: in.RecipientID,
		SourceHostLabel: in.SourceHostLabel, Question: in.Question, Description: in.Description, Options: in.Options,
		AllowText: in.AllowText, RequiredText: in.RequiredText, Status: StatusPending, ExpiresAt: in.ExpiresAt.UTC(), CreatedAt: now, UpdatedAt: now}
	_, err = tx.ExecContext(ctx, `INSERT INTO im_asks (id, company_id, conversation_id, message_id, bot_member_id, host_device_id,
		target_member_id, source_host_label, question, description, options_json, allow_text, required_text, status, expires_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', ?, ?, ?)`, ask.ID, ask.CompanyID, ask.ConversationID, ask.MessageID,
		ask.BotMemberID, ask.HostDeviceID, ask.TargetMemberID, ask.SourceHostLabel, ask.Question, ask.Description, options,
		ask.AllowText, ask.RequiredText, ask.ExpiresAt, now, now)
	if err != nil {
		return Ask{}, nil, false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE conversations SET last_message_id = ?, last_message_at = ? WHERE id = ?`, messageID, now, conversationID); err != nil {
		return Ask{}, nil, false, err
	}

	events := make([]Event, 0, 3)
	actorID := in.SourceMemberID
	if convCreated {
		ts := model.NewTimestamp(now)
		seq, eventID, payload, err := insertDomainEventTx(ctx, tx, string(model.EventConversationCreated), conversationID, &actorID, nil, model.ConversationCreatedPayload{
			Conversation: model.Conversation{
				ID:                conversationID,
				Kind:              model.ConversationKindDM,
				DMKey:             &dmKey,
				CreatedByMemberID: in.SourceMemberID,
				MemberIDs:         memberIDs,
				CreatedAt:         ts,
				UpdatedAt:         ts,
			},
			ActorMemberID: in.SourceMemberID,
		}, now)
		if err != nil {
			return Ask{}, nil, false, err
		}
		events = append(events, Event{
			Seq:            seq,
			EventID:        eventID,
			Type:           string(model.EventConversationCreated),
			CompanyID:      ask.CompanyID,
			ConversationID: conversationID,
			ActorMemberID:  &actorID,
			Payload:        payload,
			Ask:            ask,
			CreatedAt:      now,
		})
	}

	msgSeq, msgEventID, msgPayload, err := insertDomainEventTx(ctx, tx, string(model.EventMessageCreated), conversationID, &actorID, nil, model.MessageCreatedPayload{
		Message: model.Message{
			ID:             messageID,
			ConversationID: conversationID,
			SenderMemberID: in.SourceMemberID,
			SenderDeviceID: in.HostDeviceID,
			ClientMsgID:    in.AskID,
			Body:           in.Question,
			Mentions:       []string{},
			ReplyCount:     0,
			CreatedAt:      model.NewTimestamp(now),
		},
	}, now)
	if err != nil {
		return Ask{}, nil, false, err
	}
	events = append(events, Event{
		Seq:            msgSeq,
		EventID:        msgEventID,
		Type:           string(model.EventMessageCreated),
		CompanyID:      ask.CompanyID,
		ConversationID: conversationID,
		MessageID:      messageID,
		ActorMemberID:  &actorID,
		Payload:        msgPayload,
		Ask:            ask,
		CreatedAt:      now,
	})

	ev, err := insertEvent(ctx, tx, ask, now)
	if err != nil {
		return Ask{}, nil, false, err
	}
	events = append(events, *ev)

	if err := tx.Commit(); err != nil {
		return Ask{}, nil, false, err
	}
	return ask, events, true, nil
}

func validateAnswer(ask Ask, in AnswerInput) error {
	valid := false
	for _, opt := range ask.Options {
		valid = valid || opt.ID == in.OptionID
	}
	if !valid || (!ask.AllowText && in.Text != nil) || (ask.RequiredText && (in.Text == nil || *in.Text == "")) {
		return ErrValidation
	}
	return nil
}

func (s *MySQLStore) Answer(ctx context.Context, in AnswerInput, now time.Time) (Ask, *Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Ask{}, nil, err
	}
	defer rollback(tx)
	ask, err := getAsk(ctx, tx, in.CompanyID, in.AskID, true)
	if err != nil {
		return Ask{}, nil, err
	}
	if ask.TargetMemberID != in.MemberID {
		return ask, nil, ErrForbidden
	}
	if ask.Status == StatusCancelled {
		return ask, nil, ErrCancelled
	}
	if ask.Status == StatusExpired || (ask.Status == StatusPending && !ask.ExpiresAt.After(now)) {
		if ask.Status == StatusPending {
			_, _ = tx.ExecContext(ctx, `UPDATE im_asks SET status = 'expired', updated_at = ? WHERE company_id = ? AND id = ?`, now, in.CompanyID, in.AskID)
			ask.Status = StatusExpired
			_ = tx.Commit()
		}
		return ask, nil, ErrExpired
	}
	if ask.AnswerID != nil {
		if *ask.AnswerID == in.AnswerID {
			return ask, nil, nil
		}
		return ask, nil, ErrAlreadyAnswered
	}
	if ask.Status != StatusPending {
		return ask, nil, ErrAlreadyAnswered
	}
	if err := validateAnswer(ask, in); err != nil {
		return ask, nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE im_asks SET status = 'awaiting_device', answer_id = ?, answer_option = ?, answer_text = ?, answered_by = ?, answered_at = ?, updated_at = ? WHERE company_id = ? AND id = ?`,
		in.AnswerID, in.OptionID, in.Text, in.MemberID, now, now, in.CompanyID, in.AskID); err != nil {
		return Ask{}, nil, err
	}
	ask, err = getAsk(ctx, tx, in.CompanyID, in.AskID, false)
	if err != nil {
		return Ask{}, nil, err
	}
	ev, err := insertEvent(ctx, tx, ask, now)
	if err != nil {
		return Ask{}, nil, err
	}
	if err := tx.Commit(); err != nil {
		return Ask{}, nil, err
	}
	return ask, ev, nil
}

func (s *MySQLStore) Pending(ctx context.Context, companyID, hostDeviceID string) ([]Ask, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+askColumns+` FROM im_asks WHERE company_id = ? AND host_device_id = ? AND status = 'awaiting_device' ORDER BY created_at, id`, companyID, hostDeviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Ask{}
	for rows.Next() {
		ask, err := scanAsk(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ask)
	}
	return out, rows.Err()
}

func (s *MySQLStore) Ack(ctx context.Context, in AckInput, now time.Time) (Ask, *Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Ask{}, nil, err
	}
	defer rollback(tx)
	ask, err := getAsk(ctx, tx, in.CompanyID, in.AskID, true)
	if err != nil {
		return Ask{}, nil, err
	}
	if ask.HostDeviceID != in.HostDeviceID {
		return ask, nil, ErrForbidden
	}
	if ask.Status == StatusAnswered {
		return ask, nil, nil
	}
	if ask.Status != StatusAwaitingDevice {
		return ask, nil, ErrConflict
	}
	_, err = tx.ExecContext(ctx, `UPDATE im_asks SET status = 'answered', acked_at = ?, updated_at = ?,
		answer_option = COALESCE(?, answer_option), answer_text = COALESCE(?, answer_text),
		answered_by = COALESCE(?, answered_by), answered_at = COALESCE(?, answered_at) WHERE company_id = ? AND id = ?`,
		now, now, in.SelectedOptionID, in.AnswerText, in.AnsweredBy, in.AnsweredAt, in.CompanyID, in.AskID)
	if err != nil {
		return Ask{}, nil, err
	}
	ask, err = getAsk(ctx, tx, in.CompanyID, in.AskID, false)
	if err != nil {
		return Ask{}, nil, err
	}
	ev, err := insertEvent(ctx, tx, ask, now)
	if err != nil {
		return Ask{}, nil, err
	}
	if err := tx.Commit(); err != nil {
		return Ask{}, nil, err
	}
	return ask, ev, nil
}

func (s *MySQLStore) Cancel(ctx context.Context, companyID, hostDeviceID, askID string, now time.Time) (Ask, *Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Ask{}, nil, err
	}
	defer rollback(tx)
	ask, err := getAsk(ctx, tx, companyID, askID, true)
	if err != nil {
		return Ask{}, nil, err
	}
	if ask.HostDeviceID != hostDeviceID {
		return ask, nil, ErrForbidden
	}
	if ask.Status == StatusCancelled {
		return ask, nil, nil
	}
	if ask.Status != StatusPending {
		return ask, nil, ErrConflict
	}
	if _, err := tx.ExecContext(ctx, `UPDATE im_asks SET status = 'cancelled', updated_at = ? WHERE company_id = ? AND id = ?`, now, companyID, askID); err != nil {
		return Ask{}, nil, err
	}
	ask.Status = StatusCancelled
	ask.UpdatedAt = now
	ev, err := insertEvent(ctx, tx, ask, now)
	if err != nil {
		return Ask{}, nil, err
	}
	if err := tx.Commit(); err != nil {
		return Ask{}, nil, err
	}
	return ask, ev, nil
}
