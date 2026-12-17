-- Web messaging extensions. Depends only on the 001 base schema.
ALTER TABLE messages
  ADD COLUMN kind VARCHAR(32) NOT NULL DEFAULT 'text' AFTER client_msg_id,
  ADD COLUMN also_send BOOLEAN NOT NULL DEFAULT FALSE AFTER last_reply_at,
  ADD COLUMN edited_at DATETIME(3) NULL AFTER also_send;

ALTER TABLE events MODIFY type VARCHAR(32) NOT NULL;

CREATE TABLE message_attachments (
  id              VARCHAR(64)  NOT NULL,
  conversation_id VARCHAR(64)  NOT NULL,
  uploader_id     VARCHAR(64)  NOT NULL,
  message_id      VARCHAR(64)  NULL,
  name            VARCHAR(255) NOT NULL,
  mime            VARCHAR(128) NOT NULL,
  size_bytes      BIGINT UNSIGNED NOT NULL,
  created_at      DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_message_attachments_orphans (message_id, created_at),
  KEY idx_message_attachments_message (message_id),
  CONSTRAINT fk_message_attachments_conversation FOREIGN KEY (conversation_id) REFERENCES conversations (id) ON DELETE CASCADE,
  CONSTRAINT fk_message_attachments_uploader FOREIGN KEY (uploader_id) REFERENCES members (id) ON DELETE RESTRICT,
  CONSTRAINT fk_message_attachments_message FOREIGN KEY (message_id) REFERENCES messages (id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;

CREATE TABLE message_reactions (
  message_id VARCHAR(64) NOT NULL,
  member_id  VARCHAR(64) NOT NULL,
  emoji      VARCHAR(64) NOT NULL,
  created_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (message_id, member_id, emoji),
  KEY idx_message_reactions_emoji (message_id, emoji, member_id),
  CONSTRAINT fk_message_reactions_message FOREIGN KEY (message_id) REFERENCES messages (id) ON DELETE CASCADE,
  CONSTRAINT fk_message_reactions_member FOREIGN KEY (member_id) REFERENCES members (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
