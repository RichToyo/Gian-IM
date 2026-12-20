package slack

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

const mappingSchema = `
CREATE TABLE IF NOT EXISTS channel_map (
	gian_conv_id TEXT PRIMARY KEY,
	slack_channel_id TEXT NOT NULL UNIQUE,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS message_map (
	gian_msg_id TEXT PRIMARY KEY,
	gian_conv_id TEXT NOT NULL,
	gian_root_id TEXT NOT NULL DEFAULT '',
	slack_channel_id TEXT NOT NULL,
	slack_ts TEXT NOT NULL UNIQUE,
	slack_thread_ts TEXT NOT NULL DEFAULT '',
	origin TEXT NOT NULL,
	slack_token_kind TEXT NOT NULL DEFAULT 'bot',
	last_body TEXT NOT NULL DEFAULT '',
	deleted INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_message_map_slack_chan_ts
	ON message_map(slack_channel_id, slack_ts);

CREATE INDEX IF NOT EXISTS idx_message_map_gian_conv
	ON message_map(gian_conv_id);

CREATE TABLE IF NOT EXISTS message_reactions (
	gian_msg_id TEXT NOT NULL,
	emoji TEXT NOT NULL,
	token_kind TEXT NOT NULL DEFAULT 'bot',
	PRIMARY KEY (gian_msg_id, emoji)
);

CREATE TABLE IF NOT EXISTS sync_state (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`

const (
	OriginGian  = "gian"
	OriginSlack = "slack"

	TokenKindBot          = "bot"
	TokenKindUser         = "user"
	TokenKindBotAppPrefix = "bot:"

	SyncKeyLastEventSeq = "last_event_seq"
)

// ChannelMapping maps a Gian-IM conversation to a Slack channel.
type ChannelMapping struct {
	GianConvID     string
	SlackChannelID string
	CreatedAt      string
}

// MessageMapping links a Gian-IM message to its mirrored Slack message.
type MessageMapping struct {
	GianMsgID      string
	GianConvID     string
	GianRootID     string
	SlackChannelID string
	SlackTS        string
	SlackThreadTS  string
	Origin         string
	SlackTokenKind string
	LastBody       string
	Deleted        bool
	CreatedAt      string
}

// Store persists channel mappings, message mappings, synced reactions, and sync cursors in SQLite.
type Store struct {
	db *sql.DB
}

// OpenStore opens (or creates) the SQLite mapping database at path (or ":memory:").
// For file-backed databases, parent directories are created with 0700 and the DB file is chmod 0600.
func OpenStore(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" || strings.Contains(path, "?") {
		return nil, errors.New("expected a valid SQLite path or :memory:")
	}
	isFile := path != ":memory:"
	if isFile {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("create mapping db directory: %w", err)
		}
	}
	db, err := sql.Open("sqlite3", path+"?_foreign_keys=on&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(mappingSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init mapping schema: %w", err)
	}
	if isFile {
		if err := os.Chmod(path, 0o600); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("chmod mapping db 0600: %w", err)
		}
	}
	return &Store{db: db}, nil
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// SetChannelMap inserts or updates the mapping between gianConvID and slackChannelID.
func (s *Store) SetChannelMap(gianConvID, slackChannelID string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.Exec(
		`INSERT INTO channel_map (gian_conv_id, slack_channel_id, created_at)
		 VALUES (?, ?, ?)
		 ON CONFLICT(gian_conv_id) DO UPDATE SET slack_channel_id = excluded.slack_channel_id`,
		gianConvID, slackChannelID, now,
	)
	return err
}

// SlackChannelForGian looks up the Slack channel ID for a Gian-IM conversation ID.
func (s *Store) SlackChannelForGian(gianConvID string) (string, bool, error) {
	var slackID string
	err := s.db.QueryRow(`SELECT slack_channel_id FROM channel_map WHERE gian_conv_id = ?`, gianConvID).Scan(&slackID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return slackID, true, nil
}

// GianConvForSlack looks up the Gian-IM conversation ID for a Slack channel ID.
func (s *Store) GianConvForSlack(slackChannelID string) (string, bool, error) {
	var gianID string
	err := s.db.QueryRow(`SELECT gian_conv_id FROM channel_map WHERE slack_channel_id = ?`, slackChannelID).Scan(&gianID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return gianID, true, nil
}

// ListChannelMaps returns all persisted channel mappings sorted by gian_conv_id.
func (s *Store) ListChannelMaps() ([]ChannelMapping, error) {
	rows, err := s.db.Query(`SELECT gian_conv_id, slack_channel_id, created_at FROM channel_map ORDER BY gian_conv_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChannelMapping
	for rows.Next() {
		var m ChannelMapping
		if err := rows.Scan(&m.GianConvID, &m.SlackChannelID, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// PutMessageMap inserts a message mapping if not already present, or updates it when
// the conversation has been remapped to a different Slack channel (e.g. #dm-xxx -> native D...).
func (s *Store) PutMessageMap(m MessageMapping) error {
	if m.CreatedAt == "" {
		m.CreatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if m.SlackTokenKind == "" {
		m.SlackTokenKind = TokenKindBot
	}
	deletedInt := 0
	if m.Deleted {
		deletedInt = 1
	}
	_, err := s.db.Exec(
		`INSERT INTO message_map (
			gian_msg_id, gian_conv_id, gian_root_id,
			slack_channel_id, slack_ts, slack_thread_ts,
			origin, slack_token_kind, last_body, deleted, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(gian_msg_id) DO UPDATE SET
			gian_conv_id = excluded.gian_conv_id,
			gian_root_id = excluded.gian_root_id,
			slack_channel_id = excluded.slack_channel_id,
			slack_ts = excluded.slack_ts,
			slack_thread_ts = excluded.slack_thread_ts,
			origin = excluded.origin,
			slack_token_kind = excluded.slack_token_kind,
			last_body = excluded.last_body,
			deleted = excluded.deleted,
			created_at = excluded.created_at
		WHERE message_map.slack_channel_id != excluded.slack_channel_id`,
		m.GianMsgID, m.GianConvID, m.GianRootID,
		m.SlackChannelID, m.SlackTS, m.SlackThreadTS,
		m.Origin, m.SlackTokenKind, m.LastBody, deletedInt, m.CreatedAt,
	)
	return err
}

func scanMessageMapping(row *sql.Row) (MessageMapping, bool, error) {
	var m MessageMapping
	var deletedInt int
	err := row.Scan(
		&m.GianMsgID, &m.GianConvID, &m.GianRootID,
		&m.SlackChannelID, &m.SlackTS, &m.SlackThreadTS,
		&m.Origin, &m.SlackTokenKind, &m.LastBody, &deletedInt, &m.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return MessageMapping{}, false, nil
	}
	if err != nil {
		return MessageMapping{}, false, err
	}
	m.Deleted = deletedInt != 0
	return m, true, nil
}

// GetMessageByGianID looks up a message mapping by Gian-IM message ID.
func (s *Store) GetMessageByGianID(gianMsgID string) (MessageMapping, bool, error) {
	row := s.db.QueryRow(
		`SELECT gian_msg_id, gian_conv_id, gian_root_id,
		        slack_channel_id, slack_ts, slack_thread_ts,
		        origin, slack_token_kind, last_body, deleted, created_at
		 FROM message_map WHERE gian_msg_id = ?`,
		gianMsgID,
	)
	return scanMessageMapping(row)
}

// GetMessageByGianIDInChannel looks up a message mapping by Gian-IM message ID scoped to a
// specific Slack channel ID, avoiding collisions with stale mappings from a previous channel.
func (s *Store) GetMessageByGianIDInChannel(gianMsgID, slackChannelID string) (MessageMapping, bool, error) {
	row := s.db.QueryRow(
		`SELECT gian_msg_id, gian_conv_id, gian_root_id,
		        slack_channel_id, slack_ts, slack_thread_ts,
		        origin, slack_token_kind, last_body, deleted, created_at
		 FROM message_map WHERE gian_msg_id = ? AND slack_channel_id = ?`,
		gianMsgID, slackChannelID,
	)
	return scanMessageMapping(row)
}

// GetMessageBySlackTS looks up a message mapping by Slack channel and message timestamp.
func (s *Store) GetMessageBySlackTS(slackChannelID, slackTS string) (MessageMapping, bool, error) {
	row := s.db.QueryRow(
		`SELECT gian_msg_id, gian_conv_id, gian_root_id,
		        slack_channel_id, slack_ts, slack_thread_ts,
		        origin, slack_token_kind, last_body, deleted, created_at
		 FROM message_map WHERE slack_channel_id = ? AND slack_ts = ?`,
		slackChannelID, slackTS,
	)
	return scanMessageMapping(row)
}

// UpdateMessageBody records the latest synced text body for loop-free edit mirroring.
func (s *Store) UpdateMessageBody(gianMsgID, body string) error {
	_, err := s.db.Exec(`UPDATE message_map SET last_body = ? WHERE gian_msg_id = ?`, body, gianMsgID)
	return err
}

// MarkMessageDeleted marks a mapped message as deleted to suppress duplicate delete echoes.
func (s *Store) MarkMessageDeleted(gianMsgID string) error {
	_, err := s.db.Exec(`UPDATE message_map SET deleted = 1 WHERE gian_msg_id = ?`, gianMsgID)
	return err
}

// GetSyncedReactions returns the map of Unicode emoji -> Slack token kind currently synced for gianMsgID.
func (s *Store) GetSyncedReactions(gianMsgID string) (map[string]string, error) {
	rows, err := s.db.Query(`SELECT emoji, token_kind FROM message_reactions WHERE gian_msg_id = ?`, gianMsgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var emoji, kind string
		if err := rows.Scan(&emoji, &kind); err != nil {
			return nil, err
		}
		out[emoji] = kind
	}
	return out, rows.Err()
}

// SetSyncedReaction records a synced reaction for gianMsgID.
func (s *Store) SetSyncedReaction(gianMsgID, emoji, tokenKind string) error {
	if tokenKind == "" {
		tokenKind = TokenKindBot
	}
	_, err := s.db.Exec(
		`INSERT INTO message_reactions (gian_msg_id, emoji, token_kind)
		 VALUES (?, ?, ?)
		 ON CONFLICT(gian_msg_id, emoji) DO UPDATE SET token_kind = excluded.token_kind`,
		gianMsgID, emoji, tokenKind,
	)
	return err
}

// DeleteSyncedReaction removes a synced reaction record for gianMsgID.
func (s *Store) DeleteSyncedReaction(gianMsgID, emoji string) error {
	_, err := s.db.Exec(`DELETE FROM message_reactions WHERE gian_msg_id = ? AND emoji = ?`, gianMsgID, emoji)
	return err
}

// GetSyncState fetches a key from sync_state.
func (s *Store) GetSyncState(key string) (string, bool, error) {
	var val string
	err := s.db.QueryRow(`SELECT value FROM sync_state WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val, true, nil
}

// SetSyncState upserts a key in sync_state.
func (s *Store) SetSyncState(key, value string) error {
	_, err := s.db.Exec(
		`INSERT INTO sync_state (key, value) VALUES (?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value,
	)
	return err
}

// GetLastEventSeq returns the last processed Gian-IM event sequence number (0 if unset).
func (s *Store) GetLastEventSeq() (int64, error) {
	val, ok, err := s.GetSyncState(SyncKeyLastEventSeq)
	if err != nil || !ok {
		return 0, err
	}
	seq, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse last_event_seq %q: %w", val, err)
	}
	return seq, nil
}

// SetLastEventSeq persists the last processed Gian-IM event sequence number.
func (s *Store) SetLastEventSeq(seq int64) error {
	return s.SetSyncState(SyncKeyLastEventSeq, strconv.FormatInt(seq, 10))
}
